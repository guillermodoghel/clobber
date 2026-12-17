import "server-only";
import crypto from "node:crypto";
import { cache } from "react";
import { cookies } from "next/headers";
import { auth } from "@/auth";
import { db } from "./db";
import { ensureUser } from "./users";
import { ORG_COOKIE_NAME, resolveOrgId } from "./members";
import { KekError, decryptSecret } from "./crypto";

// Environment ids are 12 unguessable hex characters, because they are what a
// URL carries (/dashboard/env/e88cb19870c5). A sequential id would invite
// walking the range; access is still checked against the signed-in user's org
// on every load, the id's shape is defence in depth, not the defence.
export function newEnvironmentId(): string {
  return crypto.randomBytes(6).toString("hex");
}

const ID_SHAPE = /^[0-9a-f]{12}$/;

export function isEnvironmentId(id: string): boolean {
  return ID_SHAPE.test(id);
}

export interface EnvironmentRow {
  id: string;
  name: string;
  kind: string;
  // The id the CELL knows this environment by. Internal: never shown, never
  // routed on. The dashboard speaks environment ids everywhere else.
  cell_tenant_id: string;
  mgmt_key_id: string | null;
  mgmt_key_encrypted: string | null;
  // The environment's pk_, plaintext by design: a browser credential made to be
  // published. Null for environments created before 2026-08-10; minted lazily.
  publishable_key: string | null;
  simulate_activity: boolean;
  // When the toggle was last turned on, null while it is off and for rows that
  // predate the column (2026-09-02, CLO-109). simActivity.ts reads a null as
  // "asked for long ago", never as "asked for just now".
  simulate_activity_since: string | null;
  // The pace the fleet animates it at, taker arrivals per second per market;
  // null is the fleet's default (src/lib/simRate.ts, CLO-284).
  sim_rate: number | null;
  // How the fleet animates it (CLO-286): null is maker_taker, "flow" is a
  // crowd of traders against the environment's own book, with sim_rate then
  // counted across the environment. See src/lib/simRate.ts.
  sim_mode: string | null;
  // Where the control plane placed this environment (W6-D2). Null for rows
  // created before 2026-08-28, or when the write after placement failed; the
  // overview says "not recorded" rather than guessing.
  region: string | null;
  cell_id: string | null;
  created_at: string;
}

export type EnvLookup =
  | { ok: true; orgId: number; env: EnvironmentRow }
  | { ok: false; notFound: true }
  | { ok: false; notFound?: false; error: string };

// loadEnvironment resolves the environment in the URL against the signed-in
// user's org. Wrapped in React cache so a layout and its page share one query
// per request.
export const loadEnvironment = cache(async function loadEnvironment(
  id: string,
): Promise<EnvLookup> {
  if (!isEnvironmentId(id)) {
    return { ok: false, notFound: true };
  }
  const session = await auth();
  if (!session?.githubId) {
    return { ok: false, error: "You are signed out. Sign in again." };
  }
  try {
    const { userId, orgId: ownedOrgId } = await ensureUser(session);
    const sql = await db();
    // Membership-aware, same as provision.ts's orgOf (W5-D1 in
    // docs/BACKLOG.md): an environment belongs to whichever org the
    // clobber_org cookie names, among the orgs the user actually is a
    // member of, so a developer or admin who joined a team org can open
    // that org's environments, not only their own.
    const cookieRaw = cookies().get(ORG_COOKIE_NAME)?.value ?? "";
    const cookieOrgId = /^[0-9]+$/.test(cookieRaw) ? Number(cookieRaw) : null;
    const orgId = await resolveOrgId(sql, userId, ownedOrgId, cookieOrgId);
    const [env] = await sql<EnvironmentRow[]>`
      select id, name, kind, cell_tenant_id, mgmt_key_id, mgmt_key_encrypted,
             publishable_key, simulate_activity, simulate_activity_since::text,
             sim_rate, sim_mode, region, cell_id, created_at::text
      from environments
      where id = ${id} and org_id = ${orgId}
    `;
    if (!env) {
      return { ok: false, notFound: true };
    }
    return { ok: true, orgId, env };
  } catch (err) {
    const detail = err instanceof Error ? err.message : String(err);
    return {
      ok: false,
      error: `Could not reach the dashboard database: ${detail}`,
    };
  }
});

// ensurePublishableKey returns the environment's pk_, minting and storing one
// on demand for environments created before the column existed. Lazy on
// purpose: the backfill happens the first time a screen actually needs the
// key, with no migration step an operator has to remember.
export async function ensurePublishableKey(
  env: EnvironmentRow,
): Promise<{ ok: true; key: string } | { ok: false; error: string }> {
  if (env.publishable_key) {
    return { ok: true, key: env.publishable_key };
  }
  try {
    const { createPublishableKey } = await import("./cp");
    const minted = await createPublishableKey(env.cell_tenant_id);
    const sql = await db();
    await sql`
      update environments set publishable_key = ${minted.secret}
      where id = ${env.id} and publishable_key is null
    `;
    // A concurrent mint may have won the update; the stored one is the truth.
    const [row] = await sql<{ publishable_key: string | null }[]>`
      select publishable_key from environments where id = ${env.id}
    `;
    return { ok: true, key: row?.publishable_key ?? minted.secret };
  } catch (err) {
    const detail = err instanceof Error ? err.message : String(err);
    return { ok: false, error: `No publishable key: ${detail}` };
  }
}

export type ManagementKey =
  | { ok: true; secret: string }
  | { ok: false; missing: true }
  | { ok: false; missing?: false; error: string };

// managementKey decrypts the environment's stored management key. Environments
// created before the dashboard held one report missing, honestly, rather than
// crashing a screen that cannot work without it.
export function managementKey(env: EnvironmentRow): ManagementKey {
  if (!env.mgmt_key_encrypted) {
    return { ok: false, missing: true };
  }
  try {
    return { ok: true, secret: decryptSecret(env.mgmt_key_encrypted, env.id) };
  } catch (err) {
    if (err instanceof KekError) {
      return { ok: false, error: err.message };
    }
    const detail = err instanceof Error ? err.message : String(err);
    return {
      ok: false,
      error: `The management key could not be read: ${detail}`,
    };
  }
}

// requireManagementKey is the server-action side of the same thing: one string
// error, ready to hand back to the form.
export function requireManagementKey(
  env: EnvironmentRow,
): { ok: true; secret: string } | { ok: false; error: string } {
  const key = managementKey(env);
  if (key.ok) return key;
  if (key.missing) {
    return {
      ok: false,
      error:
        "This environment has no management key, so the dashboard cannot call the API for it. Recreate the environment.",
    };
  }
  return { ok: false, error: key.error };
}
