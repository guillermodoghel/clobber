import { db } from "@/lib/db";
import { labelFor, listRequests, type GoLiveRow } from "@/lib/goLive";

export const dynamic = "force-dynamic";

function when(ts: string | null): string {
  if (!ts) return "-";
  return new Date(ts).toLocaleString("en-US", {
    month: "short",
    day: "numeric",
    hour: "2-digit",
    minute: "2-digit",
  });
}

// Every request to go live, newest first (CLO-262). This screen is the
// notification: nothing about this feature leaves the product by email, for
// the subprocessor reason in goLive.ts, so an unanswered request is only
// visible where somebody looks. The admin front page counts the open ones.
export default async function AdminGoLivePage() {
  let rows: GoLiveRow[] = [];
  let error: string | null = null;
  try {
    const sql = await db();
    rows = await listRequests(sql);
  } catch (err) {
    error = err instanceof Error ? err.message : String(err);
  }

  if (error) {
    return (
      <div className="rounded-md border border-danger/40 bg-danger/10 px-3 py-2 text-sm text-danger">
        {error}
      </div>
    );
  }

  if (rows.length === 0) {
    return <p className="text-sm text-dim">Nobody has asked to go live yet.</p>;
  }

  return (
    <div className="space-y-4">
      {rows.map((row) => (
        <div key={row.id} className="panel p-4">
          <div className="flex flex-wrap items-baseline justify-between gap-2">
            <div className="text-sm font-semibold">
              {row.login ?? "unknown"}{" "}
              <span className="font-mono text-xs text-dim">{row.email}</span>
            </div>
            <div className="font-mono text-xs text-dim">
              {when(row.created_at)}
              {row.answered_at ? `, answered ${when(row.answered_at)}` : ""}
            </div>
          </div>
          <p className="mt-2 whitespace-pre-wrap text-sm">{row.building}</p>
          <div className="mt-3 flex flex-wrap gap-4 text-xs text-dim">
            <span>Volume: {labelFor("volume", row.volume)}</span>
            <span>When: {labelFor("when", row.when_live)}</span>
          </div>
          {row.notes ? (
            <p className="mt-3 whitespace-pre-wrap border-t border-edge pt-3 text-sm text-dim">
              {row.notes}
            </p>
          ) : null}
        </div>
      ))}
    </div>
  );
}
