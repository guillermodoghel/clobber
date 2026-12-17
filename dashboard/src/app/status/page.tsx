import type { Metadata } from "next";
import { buildStatusReport, WINDOW_HOURS, type Surface, type SurfaceState } from "@/lib/status";
import { formatSeconds } from "@/lib/recovery";
import { webhookDispatch } from "@/lib/webhookDispatch";
import type { MetricReading } from "@/lib/newrelic";

// Live, on every request: no cron, no committed snapshot, no staleness clock.
// This replaces the old site/status_collect.py + hourly GitHub Actions refresh
// for the numbers that came from the metrics intake; the probes and the render happen
// here, the same way the admin Cell screen (dashboard/admin) already reads
// the intake server side, on request, with the credential never reaching the
// client bundle.
//
// Reachable two ways: dashboard.clobberhq.com/status, inside the sandbox
// chrome, and status.clobberhq.com, where the middleware rewrites every path
// here and marks the request so the root layout drops the chrome (the same
// mechanism solada.clobberhq.com uses). This page supplies its own header
// and width because on that second host it is the entire page.
export const dynamic = "force-dynamic";

export const metadata: Metadata = {
  metadataBase: new URL("https://status.clobberhq.com"),
  title: "Clobber status",
  description:
    "Live status of the Clobber order book API: the public surfaces, checked on every request, and what the engine measured about itself.",
};

const STATE_LABEL: Record<SurfaceState, string> = {
  operational: "Operational",
  degraded: "Degraded",
  down: "Down",
  unknown: "No reading",
};

const STATE_TONE: Record<SurfaceState, string> = {
  operational: "bg-accent",
  degraded: "bg-signal",
  down: "bg-danger",
  unknown: "bg-dim",
};

const STATE_TEXT: Record<SurfaceState, string> = {
  operational: "text-accent",
  degraded: "text-fg",
  down: "text-danger",
  unknown: "text-dim",
};

function headline(surfaces: Surface[]): { worst: SurfaceState; text: string } {
  const states = surfaces.map((s) => s.state);
  const downCount = states.filter((s) => s === "down").length;
  if (downCount > 0) {
    return { worst: "down", text: downCount === 1 ? "One system is down" : `${downCount} systems are down` };
  }
  if (states.includes("degraded")) return { worst: "degraded", text: "Some systems are degraded" };
  if (states.includes("unknown")) return { worst: "degraded", text: "Some systems have no reading" };
  return { worst: "operational", text: "All systems operational" };
}

function millions(n: number): string {
  if (n >= 1e9) return `${(n / 1e9).toFixed(2)}B`;
  if (n >= 1e6) return `${(n / 1e6).toFixed(2)}M`;
  if (n >= 1e3) return Math.round(n).toLocaleString();
  return `${Math.round(n)}`;
}

function ms(seconds: number): string {
  const v = seconds * 1000;
  if (v >= 100) return `${Math.round(v)} ms`;
  if (v >= 10) return `${v.toFixed(0)} ms`;
  return `${v.toFixed(1)} ms`;
}

function Tile({ value, label, tone }: { value: string; label: React.ReactNode; tone?: "zero" | "bad" }) {
  return (
    <div
      className={`panel px-5 py-4 ${
        tone === "zero" ? "border-accent/40 bg-accent/10" : tone === "bad" ? "border-danger/40" : ""
      }`}
    >
      <div className={`font-mono text-2xl font-bold ${tone === "zero" ? "text-accent" : tone === "bad" ? "text-danger" : ""}`}>
        {value}
      </div>
      <div className="mt-1 text-xs leading-relaxed text-dim">{label}</div>
    </div>
  );
}

function tiles(m: Record<string, MetricReading>) {
  const w = `the last ${WINDOW_HOURS} hours`;
  const out: React.ReactNode[] = [];

  if (m.commands) {
    out.push(
      <Tile
        key="commands"
        value={millions(m.commands.value)}
        label={`commands sequenced in ${w}. Every one of them is on disk, in order, before it is answered.`}
      />,
    );
  }
  if (m.ack_p99_seconds) {
    const worst = m.ack_p99_worst_seconds;
    out.push(
      <Tile
        key="ack"
        value={ms(m.ack_p99_seconds.value)}
        label={
          <>
            p99 from request to the engine&apos;s answer, averaged over {w}. The answer already
            carries the fills, because it is the engine&apos;s.
            {worst ? ` Worst five minutes in the window: ${ms(worst.value)}.` : ""}
          </>
        }
      />,
    );
  }
  if (m.fsync_mean_seconds && m.fsync_p99_seconds) {
    out.push(
      <Tile
        key="fsync"
        value={`${ms(m.fsync_mean_seconds.value)} / ${ms(m.fsync_p99_seconds.value)}`}
        label={`journal fsync, mean and p99 over ${w}. This is the floor under the number above, and it is set by the disk.`}
      />,
    );
  }
  if (m.invariant_violations) {
    const v = m.invariant_violations.value;
    out.push(
      <Tile
        key="invariants"
        value={`${Math.round(v)}`}
        tone={v === 0 ? "zero" : "bad"}
        label={
          <>
            ledger conservation violations in {w}. The engine re-derives every balance from its
            entries and compares.
          </>
        }
      />,
    );
  }
  // Webhook delivery, as the deadman rather than as a queue depth. The dispatcher reads the
  // queue, posts what is due and refreshes the backlog every two seconds, so this stays at the
  // tick interval on a cell that is alive with nothing to deliver, and it is the only reading
  // that separates that cell from one whose dispatcher stopped. The backlog is deliberately not
  // published here: a queue depth is mostly a number about somebody else's endpoint being down,
  // and the durable queue plus the retry window is that case working, not failing. The recovery
  // point had a tile here until 2026-09-14; it is a system's state, not a headline number, and
  // it kept its row in the table above.
  const wh = webhookDispatch(m);
  if (wh) {
    out.push(
      <Tile
        key="webhooks"
        value={formatSeconds(wh.ageS)}
        label={
          <>
            the widest gap between two clean passes of the webhook dispatcher in{" "}
            {wh.windowS >= 3600
              ? `the last ${Math.round(wh.windowS / 3600)} h`
              : `the last ${Math.round(wh.windowS / 60)} minutes`}
            . It reads the queue every two seconds whether or not anything is due, so this number
            is how stale the worst reading of it got, not how long delivery takes
            {wh.delivered === null
              ? ""
              : `. It has sent ${wh.delivered.toLocaleString()} ${
                  wh.delivered === 1 ? "delivery" : "deliveries"
                } since this cell started`}
            . Every event is a durable row before it is a POST.
          </>
        }
      />,
    );
  }
  if (m.projection_lag_seconds) {
    out.push(
      <Tile
        key="projection"
        value={`${m.projection_lag_seconds.value.toFixed(1)} s`}
        label="the query side's lag behind the engine, right now. Orders, fills and ledger history are read from there."
      />,
    );
  }
  return out;
}

export default async function StatusPage() {
  const report = await buildStatusReport();
  const { worst, text } = headline(report.surfaces);

  return (
    <main className="mx-auto max-w-3xl px-6 py-10">
      <header className="flex flex-wrap items-end justify-between gap-4">
        <a href="https://clobberhq.com" className="text-lg font-bold tracking-[-0.03em]">
          clobber<span className="text-signal">.</span>
          <span className="ml-2 font-mono text-[11px] font-medium uppercase tracking-[0.08em] text-dim">
            status
          </span>
        </a>
        <nav className="flex items-center gap-4 text-sm text-dim">
          <a href="https://clobberhq.com" className="hover:text-fg">Home</a>
          <a href="https://docs.clobberhq.com" className="hover:text-fg">Docs</a>
        </nav>
      </header>

      <div className="mt-10 flex items-start gap-3">
        <span className={`mt-2 h-3 w-3 flex-none rounded-full ${STATE_TONE[worst]}`} />
        <div>
          <h1 className="text-2xl font-bold">{text}</h1>
          <p className="mt-1 font-mono text-xs text-dim">
            Live: this page ran the checks below when it was requested,{" "}
            {new Date(report.generatedAt).toUTCString()}. There is no snapshot behind it.
          </p>
          {report.metricsError ? (
            <p className="mt-1 text-xs text-danger">Metrics unavailable: {report.metricsError}</p>
          ) : null}
        </div>
      </div>

      <h2 className="mb-3 mt-8 text-xs font-semibold uppercase tracking-wide text-dim">Systems</h2>
      <ul className="panel divide-y divide-edge overflow-hidden">
        {report.surfaces.map((s) => (
          <li key={s.key} className="grid grid-cols-1 gap-2 px-5 py-4 sm:grid-cols-[minmax(0,1fr)_auto] sm:items-center sm:gap-4">
            <div>
              <div className="font-medium">{s.name}</div>
              <div className="font-mono text-xs text-dim">{s.host}</div>
              <div className="mt-1 text-sm text-dim">{s.detail}</div>
            </div>
            <div className={`flex items-center gap-2 whitespace-nowrap font-mono text-xs uppercase tracking-wide ${STATE_TEXT[s.state]}`}>
              <span className={`h-2 w-2 rounded-full ${STATE_TONE[s.state]}`} />
              {STATE_LABEL[s.state]}
            </div>
          </li>
        ))}
      </ul>

      <h2 className="mb-1 mt-8 text-xs font-semibold uppercase tracking-wide text-dim">
        What the engine measured about itself
      </h2>
      {/* The engine has no row above on purpose. It sits behind the router, so nothing outside
          can probe it directly, and a row that could only ever say "no reading" is worse than
          none. These are its own measurements, pushed every minute, and they are the answer to
          "is it running": a number here is the engine having done the work it counts. */}
      <p className="mb-3 text-sm text-dim">
        The engine is not probed from outside: it answers through the surfaces above, not on a
        hostname of its own. These are its own measurements, and each carries the window it was
        taken over.
      </p>
      <div className="grid grid-cols-1 gap-3 sm:grid-cols-2 lg:grid-cols-3">{tiles(report.metrics)}</div>

      <p className="mt-8 text-sm text-dim">
        Every line above came out of a check that ran on this request: the systems are probed from
        this server over the same public hostnames your code uses, and a system is green because it
        answered, not because anyone believed it would. The measurements are the cell&apos;s own,
        pushed every minute, read back just now.
      </p>
    </main>
  );
}
