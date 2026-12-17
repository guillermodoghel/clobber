import "server-only";
import crypto from "node:crypto";
import postgres from "postgres";
import { cookies } from "next/headers";
import { db } from "./db";
import { ensureUser } from "./users";
import { ORG_COOKIE_NAME, resolveOrgId } from "./members";
import {
  CellError,
  createKey,
  createPublishableKey,
  createTenant,
  listTenants,
} from "./cp";
import { assertKek, encryptSecret } from "./crypto";
import { newEnvironmentId } from "./environments";
import { isOverQuota, quotaMessage } from "./quota";
import type { CreateEnvResult } from "./types";

// The one way a sandbox environment comes to exist: row first, tenant on the
// cell (which mints the first admin key, shown once), then the dashboard's own
// management key and the publishable key. Extracted from the create form's
// server action on 2026-08-18 so the operator admin (direct provisioning, and
// invites claimed at first sign-in) provisions through the identical path
// instead of a parallel one that would drift.
//
// Sandbox environments mint test keys (ck_test_ prefix on the cell side).
const KEY_KIND = "test" as const;

// QuotaReached carries the cap out of the transaction that found it, so the
// caller can tell "this org is full" from "the database is unreachable" and say
// the right thing. It never leaves this file.
class QuotaReached extends Error {
  constructor(readonly cap: number) {
    super(`org is at its environment limit of ${cap}`);
    this.name = "QuotaReached";
  }
}

function errorMessage(err: unknown): string {
  if (err instanceof CellError) return err.message;
  if (err instanceof Error) return err.message;
  return String(err);
}

export async function provisionEnvironment(
  orgId: number,
  name: string,
  note?: string | null,
  // The fleet region to place this environment in (W6-D2, from the create
  // form's region picker, fed by GET /cp/v1/fleet). Omitted (the operator
  // admin's provisioning paths that predate the picker) leaves it to
  // createTenant, which falls back to the fleet's first region so placement
  // still succeeds.
  region?: string,
  // The cell class to place this environment on: "shared" (default, the
  // self-serve form always sends this) or "dedicated", picked by the
  // operator admin's own provisioning form. CLAUDE.md's tier list, not the
  // environment kind.
  tier?: "shared" | "dedicated",
  // Skip the org's environment quota (CLO-102). True on the three operator
  // paths: staff provisioning an environment directly, an invited user
  // claiming an invite, and (CLO-246) staff creating one in their own org
  // through the self-serve form. All three are the operator having already
  // decided this person gets an environment, and the quota exists to bound
  // what a stranger can take without anybody deciding anything. Every other
  // self-serve path (the create form for everybody who is not staff, and the
  // e2e route that deliberately mirrors it) leaves this false.
  bypassQuota = false,
): Promise<CreateEnvResult> {
  if (!name) return { ok: false, error: "Give the environment a name." };
  if (name.length > 64) {
    return { ok: false, error: "Keep the name under 64 characters." };
  }

  // Fail before anything exists: an environment whose management key cannot be
  // encrypted is an environment the management screens cannot serve.
  try {
    assertKek();
  } catch (err) {
    return { ok: false, error: errorMessage(err) };
  }

  const envId = newEnvironmentId();
  // The id the cell knows this environment by: its own format, its own
  // namespace, never shown in the dashboard.
  const cellTenantId = "env_" + crypto.randomBytes(6).toString("hex");

  let sql;
  try {
    sql = await db();
    // The quota check and the insert share a transaction, and the org row is
    // locked for the length of it, so two tabs clicking create at the same
    // moment cannot both read a count under the cap and both write. Counting
    // outside a transaction would leave exactly that race, and the whole point
    // of the cap is a number that cannot be walked past.
    await sql.begin(async (tx) => {
      if (!bypassQuota) {
        const [org] = await tx<{ max_environments: number }[]>`
          select max_environments from orgs where id = ${orgId} for update
        `;
        const [{ count }] = await tx<{ count: number }[]>`
          select count(*)::int as count from environments where org_id = ${orgId}
        `;
        if (org && isOverQuota(count, org.max_environments)) {
          throw new QuotaReached(org.max_environments);
        }
      }
      await tx`
        insert into environments (id, org_id, name, kind, cell_tenant_id, note)
        values (${envId}, ${orgId}, ${name}, 'sandbox', ${cellTenantId}, ${note ?? null})
      `;
    });
  } catch (err) {
    if (err instanceof QuotaReached) {
      return { ok: false, error: quotaMessage(err.cap) };
    }
    return {
      ok: false,
      error: `Could not reach the dashboard database: ${errorMessage(err)}`,
    };
  }

  // Create the environment on the cell. That call mints its first admin key in
  // the same request, so success hands back the key material directly. If it
  // fails the environment must not exist: remove the row and say so, no fake
  // success.
  let key;
  try {
    key = await createTenant(cellTenantId, {
      kind: "sandbox",
      tier: tier ?? "shared",
      region: region || undefined,
    });
  } catch (err) {
    await sql`delete from environments where id = ${envId}`.catch(() => {});
    return {
      ok: false,
      error: `Environment not created. ${errorMessage(err)}`,
    };
  }

  // Persist where the control plane actually put this (W6-D2): read-only on
  // the environment overview. Best-effort: the environment and its key
  // already exist on the cell, so a write failure here must not undo that,
  // and the overview simply shows "not recorded" for a row this update
  // never reaches.
  await sql`
    update environments set region = ${key.region}, cell_id = ${key.cellId}
    where id = ${envId}
  `.catch(() => {});

  // The dashboard's own management key: a SECOND admin key, minted through the
  // same documented path, encrypted at rest and never shown to anyone. Every
  // management screen calls the public API with it.
  let mgmtError: string | undefined;
  try {
    const mgmt = await createKey(cellTenantId, "admin", KEY_KIND);
    await sql`
      update environments
      set mgmt_key_id = ${mgmt.id},
          mgmt_key_encrypted = ${encryptSecret(mgmt.secret, envId)}
      where id = ${envId}
    `;
  } catch (err) {
    mgmtError = `The environment exists and your key below works, but the dashboard could not store its own management key: ${errorMessage(
      err,
    )} The currencies, markets and accounts screens will report the key as missing until you recreate the environment.`;
  }

  // The publishable key, minted alongside and stored in the clear: it is a
  // browser credential designed to be published. A failure here is non-fatal;
  // the live market screens mint one lazily when first needed.
  try {
    const pk = await createPublishableKey(cellTenantId);
    await sql`
      update environments set publishable_key = ${pk.secret}
      where id = ${envId}
    `;
  } catch {
    // ensurePublishableKey backfills on first use.
  }

  // Record the user key's metadata (id, role, kind; never the secret). The key
  // already exists on the cell, so a metadata failure must not hide it: show
  // the secret anyway and note the bookkeeping gap honestly.
  const adminKey = {
    id: key.id,
    secret: key.secret,
    role: key.role || "admin",
  };
  try {
    await sql`
      insert into api_keys (id, environment_id, role, kind)
      values (${key.id}, ${envId}, ${key.role || "admin"}, ${key.kind || KEY_KIND})
      on conflict (id) do nothing
    `;
    return { ok: true, envId, name, adminKey, mgmtError };
  } catch (err) {
    return {
      ok: true,
      envId,
      name,
      adminKey,
      mgmtError,
      keyError: `The key exists on the cell, but recording its metadata here failed: ${errorMessage(
        err,
      )} It will not appear in the key list until the database recovers.`,
    };
  }
}

// adoptEnvironment gives an org an environment row for a tenant the cell
// ALREADY holds (CLO-105). It is provisionEnvironment without the createTenant
// at the head: the tenant exists, so what is missing is the bookkeeping row and
// the dashboard's own management key, which is the pair that makes the markets,
// accounts, currencies and limits screens able to serve it.
//
// It exists because a cell can hold tenants the dashboard never created. On
// sandbox-1 three of the four are like that (`env_demo`, `env_solada`,
// `env_load`), minted by the bootstrap flag or straight through the admin API,
// and the operator screen can list them but nothing can work on them.
//
// Two things it deliberately does not do. It mints no user-facing admin key:
// provisioning returns one only because createTenant makes it in the same call,
// and putting a second admin credential on a live tenant nobody asked for is
// not a side effect an adoption should have. And it does not check the org's
// environment quota, on the same rule as the other operator paths (CLO-102):
// staff adopting a tenant is the operator deciding, which is the decision the
// quota exists to require.
//
// region and cell_id stay null. They come from createTenant's answer and there
// is none here; the environment overview already renders "not recorded" for
// that rather than guessing.
export async function adoptEnvironment(
  orgId: number,
  cellTenantId: string,
  name: string,
  note?: string | null,
): Promise<CreateEnvResult> {
  if (!name) return { ok: false, error: "Give the environment a name." };
  if (name.length > 64) {
    return { ok: false, error: "Keep the name under 64 characters." };
  }
  if (!cellTenantId) return { ok: false, error: "Name the tenant to adopt." };

  // Same order as provisioning: fail before anything exists if the management
  // key could not be encrypted, since that key is the whole point here.
  try {
    assertKek();
  } catch (err) {
    return { ok: false, error: errorMessage(err) };
  }

  // The cell is the truth about what tenants exist. Without this check a typo
  // writes a row pointing at nothing, which is the exact shape the operator
  // screen calls out at the bottom of its table as broken.
  try {
    const onCell = await listTenants();
    if (!onCell.some((t) => t.id === cellTenantId)) {
      return {
        ok: false,
        error: `The cell does not hold a tenant called ${cellTenantId}.`,
      };
    }
  } catch (err) {
    return {
      ok: false,
      error: `Could not ask the cell what it holds: ${errorMessage(err)}`,
    };
  }

  const envId = newEnvironmentId();
  let sql;
  try {
    sql = await db();
    // environments.cell_tenant_id is unique, so this is a race the database
    // would catch anyway. Checking first is for the message: "already adopted,
    // here is where" beats a constraint violation.
    const [taken] = await sql<{ id: string; name: string }[]>`
      select id, name from environments where cell_tenant_id = ${cellTenantId}
    `;
    if (taken) {
      return {
        ok: false,
        error: `${cellTenantId} is already adopted, as the environment "${taken.name}" (${taken.id}).`,
      };
    }
    await sql`
      insert into environments (id, org_id, name, kind, cell_tenant_id, note)
      values (${envId}, ${orgId}, ${name}, 'sandbox', ${cellTenantId}, ${note ?? null})
    `;
  } catch (err) {
    return {
      ok: false,
      error: `Could not reach the dashboard database: ${errorMessage(err)}`,
    };
  }

  // The management key, exactly as provisioning mints it: a second admin key on
  // the tenant, encrypted at rest, never shown. Without it the row exists and
  // every management screen reports the key as missing, so this failure is
  // reported and the row is kept rather than rolled back: the adoption is still
  // half done and re-running it would hit the "already adopted" refusal above.
  let mgmtError: string | undefined;
  try {
    const mgmt = await createKey(cellTenantId, "admin", KEY_KIND);
    await sql`
      update environments
      set mgmt_key_id = ${mgmt.id},
          mgmt_key_encrypted = ${encryptSecret(mgmt.secret, envId)}
      where id = ${envId}
    `;
  } catch (err) {
    mgmtError = `Adopted, but the dashboard could not store its own management key: ${errorMessage(
      err,
    )} The currencies, markets and accounts screens will report the key as missing until it is adopted again from a clean state.`;
  }

  // Best effort, like provisioning: ensurePublishableKey backfills on first use.
  try {
    const pk = await createPublishableKey(cellTenantId);
    await sql`
      update environments set publishable_key = ${pk.secret} where id = ${envId}
    `;
  } catch {
    // left to the lazy backfill
  }

  return { ok: true, envId, name, adminKey: null, mgmtError };
}

// requireOrg resolves the signed-in user's org, shared by the user-facing and
// the operator server actions.
export type OrgLookup =
  | { ok: true; userId: number; orgId: number }
  | { ok: false; error: string };

// Membership-aware since 2026-08-28 (W5-D1 in docs/BACKLOG.md): a user can
// belong to more than one org (their own owned org, always; any org they
// were invited into as a member, see src/app/dashboard/members). Which one
// orgOf answers is decided by selectOrg (src/lib/members.ts, pure and
// unit-tested): exactly one membership wins outright; more than one is
// broken by the clobber_org cookie the org switcher writes, falling back to
// the owned org when the cookie is absent or names an org the user is not
// actually a member of. The membership list itself always comes from an
// org_members query, never from the cookie, so a forged or stale cookie can
// at most pick among orgs the query already confirmed membership in.
export async function orgOf(
  session: import("next-auth").Session | null,
): Promise<OrgLookup> {
  if (!session?.githubId) {
    return { ok: false, error: "You are signed out. Sign in again." };
  }
  try {
    const { userId, orgId: ownedOrgId } = await ensureUser(session);
    const sql = await db();
    const cookieRaw = cookies().get(ORG_COOKIE_NAME)?.value ?? "";
    const cookieOrgId = /^[0-9]+$/.test(cookieRaw) ? Number(cookieRaw) : null;
    const orgId = await resolveOrgId(sql, userId, ownedOrgId, cookieOrgId);
    return { ok: true, userId, orgId };
  } catch (err) {
    return {
      ok: false,
      error: `Could not reach the dashboard database: ${errorMessage(err)}`,
    };
  }
}
