import {
  listFleet,
  listMigrations,
  listProposals,
  ProposalsUnavailableError,
  type FleetCell,
  type MigrationRow,
  type RebalanceProposal,
} from "@/lib/cp";
import { db } from "@/lib/db";
import { formatHaltDuration, shapeSteps } from "@/lib/migrations";
import { MigrateEnvironmentForm } from "@/components/MigrateEnvironmentForm";
import { RebalanceProposals } from "@/components/RebalanceProposals";

export const dynamic = "force-dynamic";

function when(ts: string): string {
  const d = new Date(ts);
  if (Number.isNaN(d.getTime())) return ts;
  return d.toLocaleString("en-US", {
    month: "short",
    day: "numeric",
    hour: "2-digit",
    minute: "2-digit",
    second: "2-digit",
  });
}

const stateTone: Record<string, string> = {
  succeeded: "text-accent",
  running: "text-dim",
  scheduled: "text-dim",
  failed: "text-danger",
};

function MigrationCard({ mig }: { mig: MigrationRow }) {
  const steps = shapeSteps(mig.steps);
  return (
    <div className="panel p-4">
      <div className="flex flex-wrap items-baseline justify-between gap-2">
        <div className="text-sm">
          <span className="font-mono">{mig.env}</span>: {mig.sourceCell} to {mig.targetCell}
        </div>
        <div className="text-xs text-dim">
          <span className={stateTone[mig.state] ?? ""}>{mig.state}</span>
          {" - "}
          {when(mig.createdAt)}
        </div>
      </div>
      <div className="mt-1 text-xs text-dim">
        halt duration: {formatHaltDuration(mig.haltDurationMs)}
        {mig.when === "window" ? " - scheduled for the maintenance window" : ""}
      </div>
      {mig.detail ? <div className="mt-1 text-xs text-dim">{mig.detail}</div> : null}
      {steps.length > 0 ? (
        <table className="mt-3 w-full text-xs">
          <thead>
            <tr className="border-b border-edge text-left text-dim">
              <th className="py-1 pr-4">Step</th>
              <th className="py-1 pr-4">Duration</th>
              <th className="py-1 pr-4">OK</th>
              <th className="py-1 pr-4">Detail</th>
            </tr>
          </thead>
          <tbody>
            {steps.map((s) => (
              <tr key={s.step} className="border-b border-edge/50">
                <td className="py-1 pr-4 font-mono">{s.step}</td>
                <td className="py-1 pr-4">{formatHaltDuration(s.durationMs)}</td>
                <td className={`py-1 pr-4 ${s.ok ? "text-accent" : "text-danger"}`}>
                  {s.ok ? "ok" : "failed"}
                </td>
                <td className="py-1 pr-4 text-dim">{s.detail}</td>
              </tr>
            ))}
          </tbody>
        </table>
      ) : null}
    </div>
  );
}

// The migrations screen (W7-D5, docs/BACKLOG.md): every migration with its per-step timings and
// halt duration, a form to start a new one (gated on typing the environment id), and the
// rebalancer's proposals (W8-B7, built alongside this card) with dismiss/execute.
export default async function AdminMigrationsPage() {
  let cells: FleetCell[] = [];
  let cellsError: string | null = null;
  try {
    cells = await listFleet();
  } catch (err) {
    cellsError = err instanceof Error ? err.message : String(err);
  }

  let migrations: MigrationRow[] = [];
  let migrationsError: string | null = null;
  try {
    migrations = await listMigrations();
  } catch (err) {
    migrationsError = err instanceof Error ? err.message : String(err);
  }

  let proposals: RebalanceProposal[] = [];
  let proposalsUnavailable = false;
  let proposalsError: string | null = null;
  try {
    proposals = await listProposals();
  } catch (err) {
    if (err instanceof ProposalsUnavailableError) {
      proposalsUnavailable = true;
    } else {
      proposalsError = err instanceof Error ? err.message : String(err);
    }
  }

  // envNames: the dashboard's own name for a proposal's tenant, keyed by cell_tenant_id, so
  // RebalanceProposals can show it alongside the raw tenant id when it knows it. A db hiccup
  // here just means every proposal falls back to its raw tenant id.
  let envNames: Record<string, string> = {};
  if (proposals.length > 0) {
    try {
      const sql = await db();
      const rows = await sql<{ cell_tenant_id: string; name: string }[]>`
        select cell_tenant_id, name from environments
        where cell_tenant_id = any(${proposals.map((p) => p.tenant)})
      `;
      envNames = Object.fromEntries(rows.map((r) => [r.cell_tenant_id, r.name]));
    } catch {
      envNames = {};
    }
  }

  return (
    <section>
      <h2 className="text-base font-semibold">Migrations</h2>
      <p className="mt-1 text-sm text-dim">
        Move an environment between cells, and act on the rebalancer&apos;s proposals.
      </p>

      <h3 className="mt-6 text-sm font-semibold">Migrate an environment</h3>
      {cellsError ? (
        <div className="mt-2 rounded-md border border-danger/40 bg-danger/10 px-3 py-2 text-sm text-danger">
          The fleet is unreachable, so no target cell can be picked: {cellsError}
        </div>
      ) : (
        <div className="mt-2">
          <MigrateEnvironmentForm cells={cells} />
        </div>
      )}

      <h3 className="mt-8 text-sm font-semibold">Rebalance proposals</h3>
      {proposalsError ? (
        <div className="mt-2 rounded-md border border-danger/40 bg-danger/10 px-3 py-2 text-sm text-danger">
          {proposalsError}
        </div>
      ) : (
        <div className="mt-2">
          <RebalanceProposals
            proposals={proposals}
            unavailable={proposalsUnavailable}
            envNames={envNames}
          />
        </div>
      )}

      <h3 className="mt-8 text-sm font-semibold">History</h3>
      {migrationsError ? (
        <div className="mt-2 rounded-md border border-danger/40 bg-danger/10 px-3 py-2 text-sm text-danger">
          {migrationsError}
        </div>
      ) : migrations.length === 0 ? (
        <div className="mt-2 text-sm text-dim">No migrations yet.</div>
      ) : (
        <div className="mt-2 flex flex-col gap-3">
          {migrations.map((m) => (
            <MigrationCard key={m.id} mig={m} />
          ))}
        </div>
      )}
    </section>
  );
}
