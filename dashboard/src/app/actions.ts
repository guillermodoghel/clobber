"use server";

import { revalidatePath } from "next/cache";
import { auth } from "@/auth";
import { db } from "@/lib/db";
import { CellError, createKey, listRegions, revokeKey } from "@/lib/cp";
import { isEnvironmentId } from "@/lib/environments";
import { requireRole } from "@/lib/members";
import { orgOf, provisionEnvironment } from "@/lib/provision";
import { isStaff } from "@/lib/staff";
import type {
  CreateEnvResult,
  MintKeyResult,
  RevokeResult,
} from "@/lib/types";

const ROLES = ["admin", "trading", "read_only"] as const;
type Role = (typeof ROLES)[number];

// Sandbox environments mint test keys (ck_test_ prefix on the cell side).
const KEY_KIND = "test" as const;

function errorMessage(err: unknown): string {
  if (err instanceof CellError) return err.message;
  if (err instanceof Error) return err.message;
  return String(err);
}

type OrgLookup =
  | { ok: true; userId: number; orgId: number }
  | { ok: false; error: string };

async function requireOrg(): Promise<OrgLookup> {
  return orgOf(await auth());
}

export async function createEnvironment(
  _prev: CreateEnvResult | null,
  formData: FormData,
): Promise<CreateEnvResult> {
  // The session itself, not only requireOrg's answer: the environment quota
  // asks who is clicking, not just which org they are in (CLO-246).
  const session = await auth();
  const who = await orgOf(session);
  if (!who.ok) return { ok: false, error: who.error };

  // CLAUDE.md: creating environments is admin-only. Re-checked here, on the
  // server, never only in the create-environment form.
  try {
    const sql = await db();
    const gate = await requireRole(sql, who.userId, who.orgId, "admin");
    if (!gate.ok) return { ok: false, error: gate.error };
  } catch (err) {
    return {
      ok: false,
      error: `Could not reach the dashboard database: ${errorMessage(err)}`,
    };
  }

  const name = String(formData.get("name") ?? "").trim();
  const region = String(formData.get("region") ?? "").trim() || undefined;
  // The provisioning itself (row, tenant on the cell, management key,
  // publishable key) is shared with the operator admin: lib/provision.ts.
  //
  // The last argument is the environment quota bypass (CLO-102), and staff
  // gets it here as well as on the two operator paths that already had it: the
  // cap bounds what a stranger takes before anybody decides anything, and the
  // operator is the person who decides. Tier stays undefined, so an operator
  // creating their own environment still lands on a shared cell like everyone
  // else; only the counting changes.
  const result = await provisionEnvironment(
    who.orgId,
    name,
    null,
    region,
    undefined,
    isStaff(session),
  );
  if (result.ok) {
    revalidatePath("/dashboard");
  }
  return result;
}

// listRegionsAction is a thin server action wrapper around lib/cp's
// listRegions, so the create-environment form (a client component, screen
// 2's region picker) can populate it without a page-level prop thread
// through dashboard/page.tsx.
export async function listRegionsAction(): Promise<
  { ok: true; regions: string[] } | { ok: false; error: string }
> {
  const who = await requireOrg();
  if (!who.ok) return { ok: false, error: who.error };
  try {
    return { ok: true, regions: await listRegions() };
  } catch (err) {
    return { ok: false, error: errorMessage(err) };
  }
}

export async function mintKey(
  _prev: MintKeyResult | null,
  formData: FormData,
): Promise<MintKeyResult> {
  const who = await requireOrg();
  if (!who.ok) return { ok: false, error: who.error };

  const envId = String(formData.get("envId") ?? "");
  const role = String(formData.get("role") ?? "") as Role;
  if (!isEnvironmentId(envId)) {
    return { ok: false, error: "Unknown environment." };
  }
  if (!ROLES.includes(role)) {
    return { ok: false, error: "Pick a role: admin, trading or read_only." };
  }

  let sql;
  let cellTenantId: string;
  try {
    sql = await db();
    // CLAUDE.md: minting an admin-role key is admin-only; trading and
    // read_only keys are ordinary developer powers. Re-checked here, on the
    // server, never only by hiding the option in MintKeyForm.
    if (role === "admin") {
      const gate = await requireRole(sql, who.userId, who.orgId, "admin");
      if (!gate.ok) return { ok: false, error: gate.error };
    }
    const [env] = await sql<{ cell_tenant_id: string }[]>`
      select cell_tenant_id from environments
      where id = ${envId} and org_id = ${who.orgId}
    `;
    if (!env) return { ok: false, error: "Unknown environment." };
    cellTenantId = env.cell_tenant_id;
  } catch (err) {
    return {
      ok: false,
      error: `Could not reach the dashboard database: ${errorMessage(err)}`,
    };
  }

  try {
    const key = await createKey(cellTenantId, role, KEY_KIND);
    await sql`
      insert into api_keys (id, environment_id, role, kind)
      values (${key.id}, ${envId}, ${role}, ${KEY_KIND})
      on conflict (id) do nothing
    `;
    revalidatePath(`/dashboard/env/${envId}/keys`);
    return { ok: true, key: { id: key.id, secret: key.secret, role } };
  } catch (err) {
    return { ok: false, error: `Key not minted. ${errorMessage(err)}` };
  }
}

export async function revokeKeyAction(
  envId: string,
  keyId: string,
): Promise<RevokeResult> {
  const who = await requireOrg();
  if (!who.ok) return { ok: false, error: who.error };

  let sql;
  let cellTenantId: string;
  try {
    sql = await db();
    const [row] = await sql<{ cell_tenant_id: string }[]>`
      select e.cell_tenant_id
      from api_keys k
      join environments e on e.id = k.environment_id
      where k.id = ${keyId} and e.id = ${envId} and e.org_id = ${who.orgId}
    `;
    if (!row) return { ok: false, error: "Unknown key." };
    cellTenantId = row.cell_tenant_id;
  } catch (err) {
    return {
      ok: false,
      error: `Could not reach the dashboard database: ${errorMessage(err)}`,
    };
  }

  try {
    await revokeKey(cellTenantId, keyId);
  } catch (err) {
    return { ok: false, error: `Key not revoked. ${errorMessage(err)}` };
  }

  await sql`
    update api_keys set revoked_at = now()
    where id = ${keyId} and revoked_at is null
  `;
  revalidatePath(`/dashboard/env/${envId}/keys`);
  return { ok: true };
}
