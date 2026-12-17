// Pure shaping for the operator's Accounts screen (CLO-272). No IO here, so
// adminAccounts.test.ts exercises it directly without a fixture server or a
// database, the same split usage.ts, limits.ts and members.ts already use.
//
// Vocabulary: on THIS screen an account is the customer, which in the object
// model (CLAUDE.md) is the Organization: the billing and team entity, one row
// per account here. The engine's own "account" (the ledger entity inside an
// environment) is a different thing entirely and keeps its screen at
// /dashboard/env/[id]/accounts. The collision is deliberate and staff-only:
// "cuentas" is what the operator calls their customers, and this is the
// operator's screen. Nothing a user reads says account for an organization.
//
// The screen answers two questions with two different sources, and never mixes
// them in one column:
//
//   what an account is consuming NOW   one cellSnapshot(), which already
//                                      carries every tenant on the cell, so the
//                                      whole table costs one scrape and not one
//                                      call per account
//   what an account HAS consumed       the control plane's usage_daily rollup,
//                                      one call per environment, complete UTC
//                                      days only

// One environment, as the accounts query reads it.
export interface AccountEnvironment {
  id: string;
  orgId: number | null;
  name: string;
  kind: string;
  cellTenantId: string;
  simulateActivity: boolean;
}

// Who the account is, straight off the dashboard's own tables.
export interface AccountIdentity {
  userId: number;
  // Null for a user who owns no org, which ensureUser should make impossible
  // and the join therefore does not assume.
  orgId: number | null;
  maxEnvironments: number | null;
  ownerLogin: string | null;
  ownerEmail: string | null;
  joinedAt: string;
  lastSeenAt: string | null;
  members: number;
}

// One tenant's live counters, the shape cellSnapshot returns per tenant.
export interface TenantLive {
  commandsPerSecond: number;
  commandsTotal: number;
  refusalsTotal: number;
  restingOrders: number;
  priceLevels: number;
  engineSeconds: number;
}

// One day of one tenant's rolled up usage, the shape environmentUsageDaily
// returns.
export interface DailyUsage {
  day: string;
  commands: number;
  trades: number;
  refusals: number;
  engineNanos: number;
}

// The window totals an account's row shows, summed over its environments.
export interface WindowUsage {
  commands: number;
  trades: number;
  refusals: number;
  engineNanos: number;
  // [unix ms, commands], ascending, one point per day that has a row: the
  // sparkline's series.
  daily: [number, number][];
  // Environments whose usage read failed. A row with any of these is showing a
  // floor, not a total, and the screen says so rather than quietly under
  // reporting.
  unread: number;
}

export interface AccountRow {
  identity: AccountIdentity;
  environments: AccountEnvironment[];
  // How many of this account's environments the cell actually holds. A gap
  // between this and environments.length is the tenants screen's "missing on
  // cell", surfaced here so it cannot hide behind a zero.
  onCell: number;
  botsAsked: number;
  live: TenantLive;
  window: WindowUsage;
}

export const NO_LIVE: TenantLive = {
  commandsPerSecond: 0,
  commandsTotal: 0,
  refusalsTotal: 0,
  restingOrders: 0,
  priceLevels: 0,
  engineSeconds: 0,
};

// sumLive adds up every tenant the account holds that the cell knows about.
// A tenant the snapshot does not carry contributes nothing and is counted by
// the caller as an environment the cell does not hold, which is a different
// statement from "an environment that did nothing".
export function sumLive(
  tenantIds: string[],
  onCell: Record<string, TenantLive>,
): { live: TenantLive; onCell: number } {
  const live: TenantLive = { ...NO_LIVE };
  let held = 0;
  for (const id of tenantIds) {
    const t = onCell[id];
    if (!t) continue;
    held += 1;
    live.commandsPerSecond += t.commandsPerSecond;
    live.commandsTotal += t.commandsTotal;
    live.refusalsTotal += t.refusalsTotal;
    live.restingOrders += t.restingOrders;
    live.priceLevels += t.priceLevels;
    live.engineSeconds += t.engineSeconds;
  }
  return { live, onCell: held };
}

// sumWindow adds the daily rollups of every environment into one series plus
// one set of totals. A tenant whose read failed (absent from usage, present in
// tenantIds) is counted in `unread` instead of being silently read as zero: the
// distinction between "used nothing" and "we could not ask" is the same one
// usage.ts preserves for a minute the cell never answered.
export function sumWindow(
  tenantIds: string[],
  usage: Record<string, DailyUsage[] | undefined>,
): WindowUsage {
  const byDay = new Map<number, number>();
  const out: WindowUsage = {
    commands: 0,
    trades: 0,
    refusals: 0,
    engineNanos: 0,
    daily: [],
    unread: 0,
  };
  for (const id of tenantIds) {
    const rows = usage[id];
    if (!rows) {
      out.unread += 1;
      continue;
    }
    for (const row of rows) {
      out.commands += row.commands;
      out.trades += row.trades;
      out.refusals += row.refusals;
      out.engineNanos += row.engineNanos;
      const t = Date.parse(row.day);
      if (!Number.isNaN(t)) byDay.set(t, (byDay.get(t) ?? 0) + row.commands);
    }
  }
  out.daily = [...byDay.entries()].sort((a, b) => a[0] - b[0]);
  return out;
}

// buildAccountRows joins the three sources into the table's rows, newest
// account first, which is the order the operator reads this in: the question is
// "did anybody sign up, and what are they doing", and the answer arrives at the
// top.
export function buildAccountRows(
  identities: AccountIdentity[],
  environments: AccountEnvironment[],
  onCell: Record<string, TenantLive>,
  usage: Record<string, DailyUsage[] | undefined>,
): AccountRow[] {
  const byOrg = new Map<number, AccountEnvironment[]>();
  for (const env of environments) {
    if (env.orgId === null) continue;
    const list = byOrg.get(env.orgId);
    if (list) list.push(env);
    else byOrg.set(env.orgId, [env]);
  }

  return identities.map((identity) => {
    const envs = identity.orgId === null ? [] : (byOrg.get(identity.orgId) ?? []);
    const tenantIds = envs.map((e) => e.cellTenantId);
    const live = sumLive(tenantIds, onCell);
    return {
      identity,
      environments: envs,
      onCell: live.onCell,
      botsAsked: envs.filter((e) => e.simulateActivity).length,
      live: live.live,
      window: sumWindow(tenantIds, usage),
    };
  });
}

// unattributedTenants is the reconciliation row: everything the cell is holding
// that no account owns. env_demo (the public /demo tenant, deliberately outside
// the dashboard) lives here, and so does any orphan a reset left behind. It
// exists so the sum of this table can be checked against Fleet instead of
// quietly missing whatever nobody claims.
export function unattributedTenants(
  onCell: Record<string, TenantLive>,
  environments: AccountEnvironment[],
): { tenants: string[]; live: TenantLive } {
  const owned = new Set(environments.map((e) => e.cellTenantId));
  const tenants = Object.keys(onCell)
    .filter((id) => !owned.has(id))
    .sort();
  return { tenants, live: sumLive(tenants, onCell).live };
}

// --- rendering helpers, pure and therefore tested here -------------------

// engineTime reads nanoseconds as the unit the number deserves: a tenant that
// has used four milliseconds of engine should not read as "0 s", and one that
// has used two hours should not read as "7200 s".
export function engineTime(nanos: number): string {
  const s = nanos / 1e9;
  if (s === 0) return "0";
  if (s < 1) return `${(s * 1000).toFixed(0)} ms`;
  if (s < 90) return `${s.toFixed(1)} s`;
  const m = Math.floor(s / 60);
  if (m < 90) return `${m}m ${Math.round(s % 60)}s`;
  const h = Math.floor(m / 60);
  return `${h}h ${m % 60}m`;
}

// count renders a whole number with thousands separators, and a dash for the
// zero that means "nothing", so a table of mostly idle accounts reads as
// mostly empty instead of mostly zeroes.
export function count(n: number): string {
  return n === 0 ? "-" : n.toLocaleString("en-US");
}
