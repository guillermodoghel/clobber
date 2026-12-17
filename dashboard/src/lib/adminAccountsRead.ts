// The IO behind the operator's Accounts screen (CLO-272), kept out of the page
// the same way simActivityRead.ts and tradingPanelRead.ts are: the page renders,
// this asks. The shaping it feeds is pure and lives in ./adminAccounts.
//
// Not a server action, for the reason simActivityRead.ts gives: exporting this
// from a "use server" file would publish an endpoint that reads every account's
// usage to anyone who can call it. The staff check is the admin layout's, and
// this is only ever called from behind it.

import {
  cellSnapshot,
  environmentUsageDaily,
  type CellSnapshot,
} from "@/lib/cp";
import { db } from "@/lib/db";
import { READ_DEADLINE_MS, withDeadline } from "@/lib/deadline";
import {
  buildAccountRows,
  unattributedTenants,
  type AccountEnvironment,
  type AccountIdentity,
  type AccountRow,
  type DailyUsage,
  type TenantLive,
} from "@/lib/adminAccounts";

const DAY_MS = 24 * 60 * 60 * 1000;

// Seven complete UTC days. usage_daily holds nothing else: the control plane
// rolls the most recently FINISHED day (controlplane/usage.go's
// maybeRollUsageDaily), so today is never in here and the screen says so.
export const USAGE_WINDOW_DAYS = 7;

// The control plane answers per environment, so this screen is the one place in
// the dashboard that fans out. Six at a time keeps a busy fleet from opening
// forty sockets at once, and the whole fan-out carries a deadline of its own on
// top of the ten seconds each call already has: a slow control plane costs this
// section its usage columns, never the page.
const USAGE_CONCURRENCY = 6;
const USAGE_DEADLINE_MS = 20_000;

export interface AccountsReading {
  rows: AccountRow[];
  unattributed: { tenants: string[]; live: TenantLive };
  from: Date;
  to: Date;
  // Null when the door answered. Each one is a column that degrades, never a
  // screen that fails: the identities come from the dashboard's own database
  // and are the only read this screen cannot do without.
  cellError: string | null;
  usagePartial: boolean;
}

interface IdentityRow {
  user_id: number;
  org_id: number | null;
  max_environments: number | null;
  owner_login: string | null;
  owner_email: string | null;
  joined_at: string;
  last_seen_at: string | null;
  members: number;
}

interface EnvironmentRow {
  id: string;
  org_id: number | null;
  name: string;
  kind: string;
  cell_tenant_id: string;
  simulate_activity: boolean;
}

// startOfUtcDay is the boundary usage_daily is keyed on, so the window this
// screen asks for is exactly the set of days that exist.
function startOfUtcDay(now: Date): Date {
  return new Date(Date.UTC(now.getUTCFullYear(), now.getUTCMonth(), now.getUTCDate()));
}

// The ids are bigserial, and this joins on them in JavaScript, so they are cast
// once here rather than trusted to arrive as numbers.
async function readTables(): Promise<{
  identities: AccountIdentity[];
  environments: AccountEnvironment[];
}> {
  const sql = await db();
  const identities = await sql<IdentityRow[]>`
    select u.id::int as user_id,
           o.id::int as org_id,
           o.max_environments,
           u.login as owner_login,
           u.email as owner_email,
           u.created_at::text as joined_at,
           u.last_seen_at::text as last_seen_at,
           (select count(*)::int from org_members m where m.org_id = o.id) as members
    from users u
    left join orgs o on o.owner_user_id = u.id
    order by u.created_at desc
  `;
  const environments = await sql<EnvironmentRow[]>`
    select e.id, e.org_id::int as org_id, e.name, e.kind,
           e.cell_tenant_id, e.simulate_activity
    from environments e
    order by e.created_at
  `;
  return {
    identities: identities.map((r) => ({
      userId: r.user_id,
      orgId: r.org_id,
      maxEnvironments: r.max_environments,
      ownerLogin: r.owner_login,
      ownerEmail: r.owner_email,
      joinedAt: r.joined_at,
      lastSeenAt: r.last_seen_at,
      members: r.members,
    })),
    environments: environments.map((r) => ({
      id: r.id,
      orgId: r.org_id,
      name: r.name,
      kind: r.kind,
      cellTenantId: r.cell_tenant_id,
      simulateActivity: r.simulate_activity,
    })),
  };
}

// readUsage fills `usage` in place, in batches, and leaves an environment it
// could not read ABSENT rather than empty: sumWindow counts an absent tenant as
// unread, and an empty one as a real zero. The deadline keeps whatever landed
// before it fired for the same reason.
async function readUsage(
  environments: AccountEnvironment[],
  from: Date,
  to: Date,
): Promise<{ usage: Record<string, DailyUsage[] | undefined>; partial: boolean }> {
  const usage: Record<string, DailyUsage[] | undefined> = {};
  let partial = false;

  const fanOut = async () => {
    for (let i = 0; i < environments.length; i += USAGE_CONCURRENCY) {
      const batch = environments.slice(i, i + USAGE_CONCURRENCY);
      await Promise.all(
        batch.map(async (env) => {
          try {
            usage[env.cellTenantId] = await environmentUsageDaily(
              env.cellTenantId,
              from,
              to,
            );
          } catch {
            partial = true;
          }
        }),
      );
    }
  };

  try {
    await withDeadline(fanOut(), USAGE_DEADLINE_MS, "the control plane");
  } catch {
    partial = true;
  }
  return { usage, partial };
}

export async function readAccounts(): Promise<AccountsReading> {
  const to = startOfUtcDay(new Date());
  const from = new Date(to.getTime() - USAGE_WINDOW_DAYS * DAY_MS);

  // The two reads that do not depend on each other go together. The database is
  // the one this screen cannot do without, so its failure is thrown to the page;
  // the cell's is a column that says so.
  const [tables, snapshot] = await Promise.all([
    withDeadline(readTables(), READ_DEADLINE_MS, "the dashboard database"),
    cellSnapshot().then(
      (snap: CellSnapshot) => ({ snap, error: null as string | null }),
      (err: unknown) => ({
        snap: null,
        error: err instanceof Error ? err.message : String(err),
      }),
    ),
  ]);

  const onCell: Record<string, TenantLive> = {};
  for (const [tenant, stats] of Object.entries(snapshot.snap?.tenants ?? {})) {
    onCell[tenant] = {
      commandsPerSecond: stats.commandsPerSecond,
      commandsTotal: stats.commandsTotal,
      refusalsTotal: stats.refusalsTotal,
      restingOrders: stats.restingOrders,
      priceLevels: stats.priceLevels,
      engineSeconds: stats.engineSeconds,
    };
  }

  const { usage, partial } = await readUsage(tables.environments, from, to);

  return {
    rows: buildAccountRows(tables.identities, tables.environments, onCell, usage),
    unattributed: unattributedTenants(onCell, tables.environments),
    from,
    to,
    cellError: snapshot.error,
    usagePartial: partial,
  };
}
