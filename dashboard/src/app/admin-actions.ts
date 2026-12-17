"use server";

// Server actions behind the staff flag (the M5.4 ops screens). Every one
// re-checks isStaff on the server: the layout hiding the screens is
// navigation, this is the gate.

import { revalidatePath } from "next/cache";
import { auth } from "@/auth";
import { db } from "@/lib/db";
import { isStaff } from "@/lib/staff";
import { adoptEnvironment, orgOf, provisionEnvironment } from "@/lib/provision";
import {
  cellCommandsTotal,
  createMigration,
  dismissProposal,
  executeProposal,
  setTenantLimits,
} from "@/lib/cp";
import { capsSummary, isLimitPreset, LIMIT_PRESETS } from "@/lib/limits";
import { confirmationMatches } from "@/lib/migrations";
import type {
  ActionResult,
  CreateEnvResult,
  ProvisionAccessResult,
  StartMigrationResult,
} from "@/lib/types";

// GitHub's own login shape: alphanumerics and hyphens, at most 39.
const LOGIN_SHAPE = /^[a-z0-9-]{1,39}$/i;

function errorMessage(err: unknown): string {
  return err instanceof Error ? err.message : String(err);
}

type StaffLookup =
  | { ok: true; userId: number; orgId: number }
  | { ok: false; error: string };

async function requireStaff(): Promise<StaffLookup> {
  const session = await auth();
  if (!session?.githubId) {
    return { ok: false, error: "You are signed out. Sign in again." };
  }
  if (!isStaff(session)) {
    return { ok: false, error: "Staff only." };
  }
  const who = await orgOf(session);
  if (!who.ok) return who;
  // orgId rides along because adoptTenant needs somewhere to put the
  // environment, and orgOf has already resolved it. Callers that only gate on
  // staffness ignore it.
  return { ok: true, userId: who.userId, orgId: who.orgId };
}

// Adopt a tenant the cell already holds into the operator's own org (CLO-105),
// which is what makes the markets, accounts, currencies and limits screens able
// to serve it. Everything the adoption decides lives in adoptEnvironment; this
// is the staff gate and the name.
//
// The name is derived from the tenant id (env_solada becomes solada) rather
// than asked for. This is an operator screen, adopting is a one-off, and a
// rename is a separate concern that does not justify a form inside a table
// cell.
export async function adoptTenant(cellTenantId: string): Promise<ActionResult> {
  const staff = await requireStaff();
  if (!staff.ok) return { ok: false, error: staff.error };

  const name = cellTenantId.replace(/^env_/, "") || cellTenantId;
  const result = await adoptEnvironment(
    staff.orgId,
    cellTenantId,
    name,
    "adopted from the cell",
  );
  if (!result.ok) return { ok: false, error: result.error };

  revalidatePath("/dashboard/admin/tenants");
  revalidatePath("/dashboard");
  // A management key that could not be stored is not a failed adoption, but it
  // is the difference between a row that works and one that cannot serve a
  // single screen, so it is said rather than swallowed.
  return {
    ok: true,
    message: result.mgmtError ?? `Adopted ${cellTenantId} as "${name}".`,
  };
}

// The alta: grant a GitHub login access to the sandbox. If that login has
// signed in before, the environment is provisioned into their org right now
// and the admin key comes back to the operator, shown once, to hand over. If
// not, an invite row waits; the environment is created when they first sign
// in and claim it, which puts the key in front of its owner instead.
export async function provisionAccess(
  _prev: ProvisionAccessResult | null,
  formData: FormData,
): Promise<ProvisionAccessResult> {
  const staff = await requireStaff();
  if (!staff.ok) return { ok: false, error: staff.error };

  const login = String(formData.get("github_login") ?? "")
    .trim()
    .replace(/^@/, "");
  const name = String(formData.get("name") ?? "").trim();
  const note = String(formData.get("note") ?? "").trim() || null;
  const tierRaw = String(formData.get("tier") ?? "shared").trim();
  if (!LOGIN_SHAPE.test(login)) {
    return { ok: false, error: "Give a GitHub login (letters, digits, hyphens)." };
  }
  if (!name) return { ok: false, error: "Give the environment a name." };
  if (name.length > 64) {
    return { ok: false, error: "Keep the name under 64 characters." };
  }
  if (tierRaw !== "shared" && tierRaw !== "dedicated") {
    return { ok: false, error: "Tier must be shared or dedicated." };
  }
  const tier = tierRaw;

  let sql;
  let user: { id: number } | undefined;
  try {
    sql = await db();
    [user] = await sql<{ id: number }[]>`
      select id from users where lower(login) = ${login.toLowerCase()}
    `;
  } catch (err) {
    return {
      ok: false,
      error: `Could not reach the dashboard database: ${errorMessage(err)}`,
    };
  }

  if (!user) {
    try {
      await sql`
        insert into invites (github_login, env_name, note, invited_by)
        values (${login}, ${name}, ${note}, ${staff.userId})
      `;
    } catch (err) {
      return {
        ok: false,
        error: `Could not record the invite: ${errorMessage(err)}`,
      };
    }
    revalidatePath("/dashboard/admin/access");
    return { ok: true, mode: "invited", login, name };
  }

  // The login has signed in before, so their org exists (ensureUser creates it
  // on first sign-in); the backstop insert covers a row from before that rule.
  let orgId: number;
  try {
    let [org] = await sql<{ id: number }[]>`
      select id from orgs where owner_user_id = ${user.id}
    `;
    if (!org) {
      [org] = await sql<{ id: number }[]>`
        insert into orgs (name, owner_user_id)
        values ('personal', ${user.id})
        on conflict (owner_user_id) do nothing
        returning id
      `;
      org =
        org ??
        (
          await sql<{ id: number }[]>`
            select id from orgs where owner_user_id = ${user.id}
          `
        )[0];
    }
    orgId = org.id;
  } catch (err) {
    return {
      ok: false,
      error: `Could not resolve the user's org: ${errorMessage(err)}`,
    };
  }

  // bypassQuota: staff provisioning directly is the operator deciding this
  // person gets an environment, which is the decision the quota exists to
  // require rather than to override (CLO-102).
  const result = await provisionEnvironment(orgId, name, note, undefined, tier, true);
  if (!result.ok) return result;
  revalidatePath("/dashboard/admin/tenants");
  revalidatePath("/dashboard");
  return { ...result, mode: "created", login };
}

// The invite's other half, run by the invited user, not by staff: the banner
// on /dashboard posts here. Claiming is an atomic flip of claimed_at, so a
// double click cannot provision twice; a provisioning failure flips it back
// rather than burning the invite.
export async function claimInvite(
  _prev: CreateEnvResult | null,
  formData: FormData,
): Promise<CreateEnvResult> {
  const session = await auth();
  if (!session?.githubId || !session.login) {
    return { ok: false, error: "You are signed out. Sign in again." };
  }
  const inviteId = Number(formData.get("inviteId"));
  if (!Number.isInteger(inviteId) || inviteId <= 0) {
    return { ok: false, error: "Unknown invite." };
  }
  const who = await orgOf(session);
  if (!who.ok) return { ok: false, error: who.error };

  let sql;
  let invite: { id: number; env_name: string; note: string | null } | undefined;
  try {
    sql = await db();
    [invite] = await sql<
      { id: number; env_name: string; note: string | null }[]
    >`
      update invites set claimed_at = now()
      where id = ${inviteId}
        and lower(github_login) = ${session.login.toLowerCase()}
        and claimed_at is null
      returning id, env_name, note
    `;
  } catch (err) {
    return {
      ok: false,
      error: `Could not reach the dashboard database: ${errorMessage(err)}`,
    };
  }
  if (!invite) {
    return { ok: false, error: "This invite was already claimed, or is not yours." };
  }

  // bypassQuota, for the same reason the direct path above sets it: an invite
  // IS the operator's decision, already made and already recorded, so a full
  // org must not turn it into a dead link (CLO-102).
  const result = await provisionEnvironment(
    who.orgId,
    invite.env_name,
    invite.note,
    undefined,
    undefined,
    true,
  );
  if (!result.ok) {
    await sql`
      update invites set claimed_at = null where id = ${invite.id}
    `.catch(() => {});
    return result;
  }
  await sql`
    update invites set claimed_env_id = ${result.envId} where id = ${invite.id}
  `.catch(() => {});
  revalidatePath("/dashboard");
  return result;
}

// Cancel an invite nobody claimed yet.
export async function cancelInvite(inviteId: number): Promise<ActionResult> {
  const staff = await requireStaff();
  if (!staff.ok) return { ok: false, error: staff.error };
  try {
    const sql = await db();
    const rows = await sql`
      delete from invites where id = ${inviteId} and claimed_at is null
      returning id
    `;
    if (rows.length === 0) {
      return { ok: false, error: "Invite not found, or already claimed." };
    }
  } catch (err) {
    return { ok: false, error: `Could not cancel: ${errorMessage(err)}` };
  }
  revalidatePath("/dashboard/admin/access");
  return { ok: true, message: "Invite cancelled." };
}

// The operator's hand on the bots toggle, any environment, same rules as the
// owner's toggle: sandbox only, a request the sim fleet polls rather than a
// reading of what trades, and the same timestamp beside it (CLO-109).
export async function adminSetSimulateActivity(
  envId: string,
  enabled: boolean,
): Promise<ActionResult> {
  const staff = await requireStaff();
  if (!staff.ok) return { ok: false, error: staff.error };
  try {
    const sql = await db();
    const rows = await sql<{ kind: string }[]>`
      select kind from environments where id = ${envId}
    `;
    if (rows.length === 0) return { ok: false, error: "Unknown environment." };
    if (rows[0].kind !== "sandbox") {
      return { ok: false, error: "Only sandbox environments simulate activity." };
    }
    await sql`
      update environments
      set simulate_activity = ${enabled},
          simulate_activity_since = ${enabled ? new Date() : null}
      where id = ${envId}
    `;
  } catch (err) {
    return { ok: false, error: `Could not save the toggle: ${errorMessage(err)}` };
  }
  revalidatePath("/dashboard/admin/tenants");
  revalidatePath(`/dashboard/env/${envId}/activity`);
  revalidatePath(`/dashboard/env/${envId}`);
  return {
    ok: true,
    message: enabled ? "Bots requested." : "Bots off.",
  };
}

// The operator's hand on ANY tenant's caps, which is the half the environment
// overview cannot do. That picker (env-actions.ts's setEnvironmentLimitsAction)
// is staff-gated too, but it resolves the environment through loadEnvironment,
// which filters by the signed-in user's org, so it can only ever serve the
// operator's OWN environments. A stranger's self-serve sandbox had no path
// through the dashboard at all: the five that were born on Basic, before
// controlplane/placement.go started applying a preset at creation, had to be
// corrected by hand against the control plane (2026-09-15, CLO-281).
//
// It takes the CELL TENANT id, not a dashboard environment id, because that is
// what the cell knows and because the tenants table has rows the dashboard has
// no environment for at all (env_demo is deliberate, and an orphan is the thing
// the screen exists to show). Nothing here can invent a tenant: the control
// plane resolves the id to a placement first and answers 404 when it has none.
export async function adminSetTenantLimits(
  cellTenantId: string,
  preset: string,
): Promise<ActionResult> {
  const staff = await requireStaff();
  if (!staff.ok) return { ok: false, error: staff.error };
  if (!isLimitPreset(preset)) {
    return { ok: false, error: `Preset must be one of ${LIMIT_PRESETS.join(", ")}.` };
  }

  let limits;
  try {
    limits = await setTenantLimits(cellTenantId, preset);
  } catch (err) {
    return { ok: false, error: errorMessage(err) };
  }

  revalidatePath("/dashboard/admin/tenants");
  // The environment's own overview prints the same caps, when a dashboard row
  // points at this tenant. Best effort on purpose: the cell has already been
  // written, so a database that cannot answer here is a stale page, not a
  // failed change, and must not be reported as one.
  try {
    const sql = await db();
    const rows = await sql<{ id: string }[]>`
      select id from environments where cell_tenant_id = ${cellTenantId}
    `;
    for (const row of rows) revalidatePath(`/dashboard/env/${row.id}`);
  } catch {
    // The caps changed anyway; the overview catches up on its next load.
  }

  return {
    ok: true,
    message: `${cellTenantId} is on ${preset}: ${capsSummary(limits)}.`,
  };
}

// The "migrate environment" form's submit: env, target cell and now/window, gated on typing the
// environment id exactly (checked here, server side, not just by disabling the button).
export async function startMigration(
  _prev: StartMigrationResult | null,
  formData: FormData,
): Promise<StartMigrationResult> {
  const staff = await requireStaff();
  if (!staff.ok) return { ok: false, error: staff.error };

  const env = String(formData.get("env") ?? "").trim();
  const targetCell = String(formData.get("target_cell") ?? "").trim();
  const when = String(formData.get("when") ?? "now").trim();
  const confirm = String(formData.get("confirm") ?? "");

  if (!env) return { ok: false, error: "Give the environment id." };
  if (!targetCell) return { ok: false, error: "Pick a target cell." };
  if (when !== "now" && when !== "window") {
    return { ok: false, error: "when must be now or window." };
  }
  if (!confirmationMatches(env, confirm)) {
    return { ok: false, error: "Type the environment id exactly to confirm." };
  }

  try {
    const mig = await createMigration(env, targetCell, when);
    revalidatePath("/dashboard/admin/migrations");
    return { ok: true, migrationId: mig.id, state: mig.state, detail: mig.detail };
  } catch (err) {
    return { ok: false, error: errorMessage(err) };
  }
}

// Dismissing a rebalance proposal (W8-B7) needs no confirmation: it discards a suggestion,
// nothing the fleet is currently doing.
export async function dismissRebalanceProposal(id: string): Promise<ActionResult> {
  const staff = await requireStaff();
  if (!staff.ok) return { ok: false, error: staff.error };
  try {
    await dismissProposal(id);
  } catch (err) {
    return { ok: false, error: errorMessage(err) };
  }
  revalidatePath("/dashboard/admin/migrations");
  return { ok: true, message: "Proposal dismissed." };
}

// Executing a proposal actually moves a tenant, so it carries the same typed-confirmation gate
// as the migrate form: envId is the proposal's own environment, checked against confirm here,
// server side, before the control plane is ever called.
export async function executeRebalanceProposal(
  id: string,
  envId: string,
  confirm: string,
): Promise<ActionResult> {
  const staff = await requireStaff();
  if (!staff.ok) return { ok: false, error: staff.error };
  if (!confirmationMatches(envId, confirm)) {
    return { ok: false, error: "Type the environment id exactly to confirm." };
  }
  try {
    await executeProposal(id);
  } catch (err) {
    return { ok: false, error: errorMessage(err) };
  }
  revalidatePath("/dashboard/admin/migrations");
  return { ok: true, message: "Proposal executed." };
}

// The admin's live throughput tile polls this every few seconds (LiveThroughput,
// liveRate.ts). The stamp is the server's, taken right after the scrape, so the
// interval between two readings is the server's too and a slow round trip to
// the browser does not bend the rate.
export async function readCellCommandsAction(): Promise<
  { ok: true; t: number; total: number } | { ok: false; error: string }
> {
  const who = await requireStaff();
  if (!who.ok) return who;
  try {
    const total = await cellCommandsTotal();
    return { ok: true, t: Date.now(), total };
  } catch (err) {
    return { ok: false, error: errorMessage(err) };
  }
}
