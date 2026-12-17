import { db } from "@/lib/db";
import {
  cellSnapshot,
  listTenants,
  type CellSnapshot,
  type CellTenantRow,
} from "@/lib/cp";
import { AdminSimToggle } from "@/components/AdminSimToggle";
import { AdminAdoptButton } from "@/components/AdminAdoptButton";
import { AdminLimitsPreset } from "@/components/AdminLimitsPreset";
import { capsSummary, limitsToViewModel } from "@/lib/limits";

export const dynamic = "force-dynamic";

interface EnvJoin {
  id: string;
  name: string;
  kind: string;
  cell_tenant_id: string;
  simulate_activity: boolean;
  note: string | null;
  owner_login: string | null;
}

// The reconciliation view: what the CELL holds (the truth) joined against what
// the dashboard knows (the bookkeeping). A tenant only the cell knows is an
// orphan (a reset that was never reconciled, or the demo tenant, which is
// deliberate); an environment only the dashboard knows points at a tenant that
// does not exist and needs recreating.
export default async function AdminTenantsPage() {
  let cellRows: CellTenantRow[] | null = null;
  let cellError: string | null = null;
  try {
    cellRows = await listTenants();
  } catch (err) {
    cellError = err instanceof Error ? err.message : String(err);
  }

  let snap: CellSnapshot | null = null;
  try {
    snap = await cellSnapshot();
  } catch {
    snap = null; // the table renders without rates; the cell column tells the story
  }

  let envs: EnvJoin[] = [];
  let dbError: string | null = null;
  try {
    const sql = await db();
    envs = await sql<EnvJoin[]>`
      select e.id, e.name, e.kind, e.cell_tenant_id, e.simulate_activity,
             e.note, u.login as owner_login
      from environments e
      join orgs o on o.id = e.org_id
      join users u on u.id = o.owner_user_id
      order by e.created_at
    `;
  } catch (err) {
    dbError = err instanceof Error ? err.message : String(err);
  }

  const byTenant = new Map(envs.map((e) => [e.cell_tenant_id, e]));
  const onCell = new Set((cellRows ?? []).map((r) => r.id));

  // Every tenant either side knows, cell order first, dashboard-only leftovers
  // after: those are the broken rows and belong at the bottom, flagged.
  const rows: {
    tenant: string;
    env: EnvJoin | null;
    limits: CellTenantRow["limits"];
    missingOnCell: boolean;
  }[] = (cellRows ?? []).map((r) => ({
    tenant: r.id,
    env: byTenant.get(r.id) ?? null,
    limits: r.limits,
    missingOnCell: false,
  }));
  for (const e of envs) {
    if (!onCell.has(e.cell_tenant_id) && cellRows !== null) {
      rows.push({ tenant: e.cell_tenant_id, env: e, limits: null, missingOnCell: true });
    }
  }

  const fmt = (n: number | undefined, digits = 0) =>
    n === undefined ? "-" : n.toLocaleString(undefined, { maximumFractionDigits: digits });

  return (
    <section>
      <h2 className="text-base font-semibold">Tenants on sandbox-1</h2>
      <p className="mt-1 text-sm text-dim">
        The cell&apos;s own listing, joined with the dashboard&apos;s
        bookkeeping. Rates are measured at page load.
      </p>

      {cellError ? (
        <div className="mt-4 rounded-md border border-danger/40 bg-danger/10 px-3 py-2 text-sm text-danger">
          The cell&apos;s tenant listing is unreachable: {cellError}
        </div>
      ) : null}
      {dbError ? (
        <div className="mt-4 rounded-md border border-danger/40 bg-danger/10 px-3 py-2 text-sm text-danger">
          The dashboard database is unreachable: {dbError}
        </div>
      ) : null}

      {rows.length > 0 ? (
        <div className="panel mt-4 overflow-x-auto">
          <table className="w-full text-left text-sm">
            <thead>
              <tr className="border-b border-edge text-xs text-dim">
                <th className="px-4 py-2 font-medium">Tenant</th>
                <th className="px-4 py-2 font-medium">Environment</th>
                <th className="px-4 py-2 font-medium">Owner</th>
                <th
                  className="px-4 py-2 font-medium"
                  title="The caps the CELL enforces for this tenant, named by preset. Setting one here needs no environment row and no shared org, which is what the environment overview's picker needs."
                >
                  Plan
                </th>
                <th className="px-4 py-2 font-medium">Cmd/s</th>
                <th className="px-4 py-2 font-medium">Commands</th>
                <th className="px-4 py-2 font-medium">Refusals</th>
                <th className="px-4 py-2 font-medium">Resting</th>
                <th className="px-4 py-2 font-medium">Levels</th>
                <th
                  className="px-4 py-2 font-medium"
                  title="What the sim fleet was asked for. What is actually trading is Cmd/s: a rate with this off means the tenant is animated from outside the fleet."
                >
                  Bots asked
                </th>
                <th className="px-4 py-2 font-medium">Note</th>
              </tr>
            </thead>
            <tbody className="font-mono text-xs">
              {rows.map((row) => {
                const t = snap?.tenants[row.tenant];
                return (
                  <tr key={row.tenant} className="border-b border-edge/50">
                    <td className="px-4 py-2">{row.tenant}</td>
                    <td className="px-4 py-2">
                      {row.missingOnCell ? (
                        <span className="text-danger" title="The dashboard row points at a tenant the cell does not hold; recreate it (a reset happened without reconciliation).">
                          {row.env?.name} (missing on cell)
                        </span>
                      ) : row.env ? (
                        row.env.name
                      ) : (
                        <div className="space-y-1">
                          <span className="text-dim" title="The cell holds this tenant but no dashboard environment points at it. env_demo is deliberate; anything else is an orphan.">
                            (cell only)
                          </span>
                          <AdminAdoptButton tenant={row.tenant} />
                        </div>
                      )}
                    </td>
                    <td className="px-4 py-2">{row.env?.owner_login ?? "-"}</td>
                    <td className="px-4 py-2">
                      {row.limits ? (
                        <>
                          <span title={capsSummary(row.limits)}>
                            {limitsToViewModel(row.limits).preset}
                          </span>
                          <AdminLimitsPreset
                            tenant={row.tenant}
                            current={limitsToViewModel(row.limits).preset}
                          />
                        </>
                      ) : (
                        <span
                          className="text-dim"
                          title="The cell reported no caps for this tenant, so there is nothing to name and nothing to change from here."
                        >
                          -
                        </span>
                      )}
                    </td>
                    <td className="px-4 py-2">{fmt(t?.commandsPerSecond, 1)}</td>
                    <td className="px-4 py-2">{fmt(t?.commandsTotal)}</td>
                    <td className="px-4 py-2">{fmt(t?.refusalsTotal)}</td>
                    <td className="px-4 py-2">{fmt(t?.restingOrders)}</td>
                    <td className="px-4 py-2">{fmt(t?.priceLevels)}</td>
                    <td className="px-4 py-2">
                      {row.env && !row.missingOnCell && row.env.kind === "sandbox" ? (
                        <AdminSimToggle
                          envId={row.env.id}
                          enabled={row.env.simulate_activity}
                        />
                      ) : (
                        "-"
                      )}
                    </td>
                    <td className="px-4 py-2 text-dim">{row.env?.note ?? ""}</td>
                  </tr>
                );
              })}
            </tbody>
          </table>
        </div>
      ) : cellError === null ? (
        <div className="panel mt-4 p-6 text-sm text-dim">
          The cell holds no tenants.
        </div>
      ) : null}

      <p className="mt-3 text-xs text-dim">
        env_demo is the public /demo tenant and lives outside the dashboard on
        purpose, so adopting THAT one changes a decision; the other cell-only
        rows are just tenants the dashboard never created. Adopt gives a tenant
        an environment row in your org plus a management key, which is what the
        markets, accounts and limits screens need to serve it. Bots: the toggle
        the sim fleet polls; flipping it here is the same switch the
        environment&apos;s owner has. Plan: the caps the cell enforces, set by
        tenant id, so it reaches environments in anybody&apos;s org and the
        cell-only rows too. Lowering a cap keeps what already exists and stops
        it growing; raising one is a billing decision this screen does not ask
        about.
      </p>
    </section>
  );
}
