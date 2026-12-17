import { Suspense } from "react";
import Link from "next/link";
import { db } from "@/lib/db";
import { READ_DEADLINE_MS, withDeadline } from "@/lib/deadline";
import { openRequestCount } from "@/lib/goLive";
import {
  cellHealth,
  cellSnapshot,
  listFleet,
  type CellHealth,
  type CellSnapshot,
  type FleetCell,
} from "@/lib/cp";
import {
  cellTrends,
  metricsConfigured,
  metricsDashboardUrl,
  type Trend,
  type TrendKey,
} from "@/lib/newrelic";
import { LiveThroughput } from "@/components/LiveThroughput";
import { Sparkline } from "@/components/Sparkline";
import { timed } from "@/lib/timed";

export const dynamic = "force-dynamic";

// The last resort behind the Suspense boundaries below: a section that never
// arrives now costs a minute, not the platform default of five (CLO-271, where
// this page spent 300 seconds on one unbounded database wait). Nothing here
// should ever approach it: every door this page opens carries its own ten
// second ceiling.
export const maxDuration = 60;

// Every section reads its own systems and renders on its own, so one slow door
// no longer holds the page. This is the line each of them shows meanwhile.
function Pending({ what }: { what: string }) {
  return <div className="mt-4 text-sm text-dim">Reading {what}...</div>;
}

function detail(err: unknown): string {
  return err instanceof Error ? err.message : String(err);
}

// The one cell the "Cell detail" section below reads directly. Also the cell: tag every series
// the cell pushes carries, which is how the trends there find their way back.
const CELL_ID = "sandbox-1";

function fleetFormatAgo(seconds: number): string {
  const s = Math.max(0, seconds);
  if (s < 90) return `${Math.round(s)}s ago`;
  if (s < 5400) return `${Math.round(s / 60)}m ago`;
  const h = Math.floor(s / 3600);
  const m = Math.round((s % 3600) / 60);
  return `${h}h ${m}m ago`;
}

function formatBytes(n: number): string {
  if (n >= 1024 * 1024 * 1024) return `${(n / (1024 * 1024 * 1024)).toFixed(2)} GiB`;
  if (n >= 1024 * 1024) return `${(n / (1024 * 1024)).toFixed(0)} MiB`;
  if (n >= 1024) return `${(n / 1024).toFixed(0)} KiB`;
  return `${n.toFixed(0)} B`;
}

function fleetFmtPct(v: number): string {
  return `${(v * 100).toFixed(0)}%`;
}

function formatUptime(s: number): string {
  const d = Math.floor(s / 86400);
  const h = Math.floor((s % 86400) / 3600);
  const m = Math.floor((s % 3600) / 60);
  if (d > 0) return `${d}d ${h}h`;
  if (h > 0) return `${h}h ${m}m`;
  return `${m}m`;
}

function formatAgo(unix: number): string {
  const s = Math.max(0, Math.floor(Date.now() / 1000 - unix));
  if (s < 90) return `${s}s ago`;
  if (s < 5400) return `${Math.floor(s / 60)}m ago`;
  return `${formatUptime(s)} ago`;
}

const fmtCount = (v: number) => v.toFixed(1);
const fmtMs = (v: number) => `${v.toFixed(2)} ms`;
const fmtPct = (v: number) => `${v.toFixed(1)}%`;
const fmtInt = (v: number) => Math.round(v).toString();
const fmtLoad = (v: number) => v.toFixed(2);

// The fleet table (W7-D5, docs/BACKLOG.md): every registered cell, its region and kind, its last
// health scrape (or "never scraped" when the scraper has not reached it yet) and the capacity
// reading behind the rebalancer's thresholds, plus how many tenants it holds. Off the control
// plane's fleet endpoint (controlplane/cells.go's getFleet), which spans every cell, not just one.
async function FleetTable() {
  let cells: FleetCell[] = [];
  let error: string | null = null;
  try {
    cells = await timed("admin.fleet", () => listFleet());
  } catch (err) {
    error = err instanceof Error ? err.message : String(err);
  }

  return (
    <>
      {error ? (
        <div className="mt-4 rounded-md border border-danger/40 bg-danger/10 px-3 py-2 text-sm text-danger">
          The control plane is unreachable: {error}
        </div>
      ) : cells.length === 0 ? (
        <div className="mt-4 text-sm text-dim">No cells registered.</div>
      ) : (
        <div className="mt-4 overflow-x-auto">
          <table className="w-full text-sm">
            <thead>
              <tr className="border-b border-edge text-left text-xs text-dim">
                <th className="py-2 pr-4">Cell</th>
                <th className="py-2 pr-4">Region</th>
                <th className="py-2 pr-4">Kind</th>
                <th className="py-2 pr-4">Health</th>
                <th className="py-2 pr-4">Last scrape</th>
                <th className="py-2 pr-4">Queue depth</th>
                <th className="py-2 pr-4">Fsync sat.</th>
                <th className="py-2 pr-4">Mem headroom</th>
                <th className="py-2 pr-4">p99 ack (quiet)</th>
                <th className="py-2 pr-4">Tenants</th>
              </tr>
            </thead>
            <tbody>
              {cells.map((c) => (
                <tr key={c.id} className="border-b border-edge/50">
                  <td className="py-2 pr-4 font-mono">{c.id}</td>
                  <td className="py-2 pr-4">{c.region}</td>
                  <td className="py-2 pr-4">{c.kind}</td>
                  <td className="py-2 pr-4">
                    {!c.scraped ? (
                      <span className="text-dim">never scraped</span>
                    ) : c.reachable ? (
                      <span className="text-accent">reachable</span>
                    ) : (
                      <span className="text-danger">
                        unreachable{c.lastError ? `: ${c.lastError}` : ""}
                      </span>
                    )}
                  </td>
                  <td className="py-2 pr-4">
                    {c.ageS != null ? fleetFormatAgo(c.ageS) : "-"}
                  </td>
                  <td className="py-2 pr-4">
                    {c.capacity ? c.capacity.ingressQueueDepthTotal.toLocaleString() : "-"}
                  </td>
                  <td className="py-2 pr-4">
                    {c.capacity ? fleetFmtPct(c.capacity.fsyncBatchSaturation) : "-"}
                  </td>
                  <td className="py-2 pr-4">
                    {c.capacity ? formatBytes(c.capacity.memoryHeadroomBytes) : "-"}
                  </td>
                  <td className="py-2 pr-4">
                    {c.capacity ? `${c.capacity.p99AckMsQuiet.toFixed(2)} ms` : "-"}
                  </td>
                  <td className="py-2 pr-4">
                    {/* Count against ceiling (CLO-258): the number self-serve signup moves
                        on its own, next to the number placement refuses at. Amber from
                        80%, which is also where the New Relic condition warns. */}
                    <span
                      className={
                        c.tenantCeiling && c.tenantCount >= c.tenantCeiling * 0.8
                          ? "text-danger"
                          : undefined
                      }
                    >
                      {c.tenantCount}
                      {c.tenantCeiling ? ` of ${c.tenantCeiling}` : ""}
                    </span>
                  </td>
                </tr>
              ))}
            </tbody>
          </table>
        </div>
      )}
    </>
  );
}

// The operator's first glance after an OOM (DECISIONS 2026-08-18, "El admin del operador vive en
// el dashboard"): health, throughput, and the process/host resource tiles, read straight off the
// one cell CELL_ADMIN_URL points at, unchanged from the page this section replaced. Host and
// process gauges shipped with the 2026-08-18 clobberd; against an older cell they render as "not
// exposed yet" rather than a fake zero. With the intake on both ends (the cell pushing, this
// dashboard reading) every tile that has a history carries its last hour.
async function CellDetail() {
  // Four independent doors, opened at once. They used to be awaited one after
  // the other, which made this section as slow as their sum (four ten second
  // ceilings and the snapshot's own 800 ms window, so over forty seconds before
  // anything appeared) for no reason: none of them feeds another (CLO-271).
  // allSettled rather than all, because every one of them already has a place
  // on the screen to say it failed.
  const ddReads = metricsConfigured();
  const [healthRead, snapRead, botRead, trendsRead] = await Promise.allSettled([
    timed("admin.cellHealth", () => cellHealth()),
    timed("admin.cellSnapshot", () => cellSnapshot()),
    // What the fleet was ASKED for, which is all this column knows: an
    // environment animated from outside the fleet (the demo tenant's static key)
    // is not in this count and still trades. The tenants screen puts the request
    // and the measured Cmd/s in the same row (CLO-109).
    timed("admin.botEnvs", () =>
      withDeadline(
        (async () => {
          const sql = await db();
          const [row] = await sql<{ n: number }[]>`
            select count(*)::int as n from environments where simulate_activity
          `;
          return row?.n ?? 0;
        })(),
        READ_DEADLINE_MS,
        "the dashboard database",
      ),
    ),
    ddReads
      ? timed("admin.cellTrends", () => cellTrends(CELL_ID))
      : Promise.resolve({} as Partial<Record<TrendKey, Trend>>),
  ]);

  const health: CellHealth | null =
    healthRead.status === "fulfilled" ? healthRead.value : null;
  const healthError =
    healthRead.status === "rejected" ? detail(healthRead.reason) : null;

  const snap: CellSnapshot | null =
    snapRead.status === "fulfilled" ? snapRead.value : null;
  // The live tile's first reading: the snapshot's own total, stamped on the
  // same server clock the tile's polls use.
  const snapAt = Date.now();
  const snapError =
    snapRead.status === "rejected" ? detail(snapRead.reason) : null;

  // the tenants screen tells the bots story; a db hiccup here stays quiet
  const botEnvs = botRead.status === "fulfilled" ? botRead.value : 0;

  // The trends are strictly additive: any failure here leaves the tiles as
  // they were and says so in one line, never a broken page.
  const trends: Partial<Record<TrendKey, Trend>> =
    trendsRead.status === "fulfilled" ? trendsRead.value : {};
  const trendsError =
    trendsRead.status === "rejected" ? detail(trendsRead.reason) : null;
  const ddUrl = metricsDashboardUrl();

  const stat = (
    label: string,
    value: string,
    hint?: string,
    trend?: { key: TrendKey; format: (v: number) => string },
  ) => {
    const t = trend ? trends[trend.key] : undefined;
    return (
      <div className="panel px-5 py-4">
        <div className="text-xs text-dim">{label}</div>
        <div className="mt-1 font-mono text-xl">{value}</div>
        {t ? <Sparkline points={t.points} format={trend!.format} /> : null}
        {hint ? <div className="mt-1 text-xs text-dim">{hint}</div> : null}
      </div>
    );
  };

  const pending = "not exposed yet";
  const pendingHint = "deploy the 2026-08-18 clobberd to see it";

  const memUsed =
    snap?.hostMemTotalBytes != null && snap.hostMemAvailableBytes != null
      ? snap.hostMemTotalBytes - snap.hostMemAvailableBytes
      : null;
  const swapUsed =
    snap?.swapTotalBytes != null && snap.swapFreeBytes != null
      ? snap.swapTotalBytes - snap.swapFreeBytes
      : null;

  // The export line: what the cell says about its own export, then what this
  // dashboard can read back. Three states on the cell side (not configured,
  // configured but never accepted, shipping) and the failure count when it is
  // not zero, so a wrong key reads as "configured, 240 failures" and not as
  // an empty graph.
  let ddCell: { tone: "ok" | "warn" | "off"; text: string } | null = null;
  if (snap) {
    if (snap.metricsLastPushUnix == null) {
      ddCell = { tone: "off", text: "not configured on the cell" };
    } else if (snap.metricsLastPushUnix === 0) {
      ddCell = {
        tone: "warn",
        text: `configured, no push accepted yet (${snap.metricsPushFailures ?? 0} failures)`,
      };
    } else {
      const failures = snap.metricsPushFailures ?? 0;
      ddCell = {
        tone: failures > 0 ? "warn" : "ok",
        text:
          `shipping, last push ${formatAgo(snap.metricsLastPushUnix)}` +
          (failures > 0 ? `, ${failures} failed pushes lifetime` : ""),
      };
    }
  }
  const toneClass = {
    ok: "bg-accent",
    warn: "bg-signal",
    off: "bg-dim",
  };

  return (
    <>
      <div className="flex flex-wrap items-baseline justify-between gap-2">
        <h2 className="text-base font-semibold">{CELL_ID}</h2>
        {ddUrl ? (
          <a
            href={ddUrl}
            target="_blank"
            rel="noreferrer"
            className="text-xs text-dim underline-offset-2 hover:text-fg hover:underline"
          >
            Open in New Relic
          </a>
        ) : null}
      </div>

      {ddCell ? (
        <div className="mt-2 flex flex-wrap items-center gap-x-3 gap-y-1 text-xs text-dim">
          <span className="inline-flex items-center gap-1.5">
            <span
              className={`inline-block h-2 w-2 rounded-full ${toneClass[ddCell.tone]}`}
            />
            New Relic: {ddCell.text}
          </span>
          {ddReads && !trendsError ? (
            <span>trends: last hour, read back from New Relic</span>
          ) : null}
          {ddReads && trendsError ? (
            <span className="text-danger">trends unavailable: {trendsError}</span>
          ) : null}
          {!ddReads && ddCell.tone === "ok" ? (
            <span>
              set NEW_RELIC_USER_KEY on the dashboard to see the last hour under
              each number
            </span>
          ) : null}
        </div>
      ) : null}

      {healthError ? (
        <div className="mt-4 rounded-md border border-danger/40 bg-danger/10 px-3 py-2 text-sm text-danger">
          The cell&apos;s health endpoint is unreachable: {healthError}
        </div>
      ) : health ? (
        <div className="mt-4 grid grid-cols-2 gap-3 md:grid-cols-4">
          {stat(
            "Status",
            health.status,
            `engine ${health.engine ? "ok" : "DOWN"}, journal ${health.journal ? "ok" : "DOWN"}`,
          )}
          {stat("Uptime", formatUptime(health.uptime_s), "since process start")}
        </div>
      ) : null}

      {snapError ? (
        <div className="mt-4 rounded-md border border-danger/40 bg-danger/10 px-3 py-2 text-sm text-danger">
          The cell&apos;s metrics are unreachable: {snapError}
        </div>
      ) : snap ? (
        <>
          <h3 className="mt-8 text-sm font-semibold">Throughput</h3>
          <div className="mt-2 grid grid-cols-2 gap-3 md:grid-cols-4">
            <LiveThroughput initial={{ t: snapAt, total: snap.commandsTotal }} />
            {stat("Commands", snap.commandsTotal.toLocaleString(), "lifetime, all tenants")}
            {stat("Journal seq", snap.journalSeq.toLocaleString(), "durable position")}
            {stat(
              "WS connections",
              snap.wsConnections.toLocaleString(),
              "feed, identified",
              { key: "wsConnections", format: fmtInt },
            )}
            {stat(
              "Ack latency",
              snap.ackAvgMs != null ? `${snap.ackAvgMs.toFixed(2)} ms` : "-",
              trends.ackAvgMs ? "average, lifetime; trend per 15s" : "average, lifetime",
              { key: "ackAvgMs", format: fmtMs },
            )}
            {stat(
              "Ack p99",
              snap.ackP99Ms != null ? `<= ${snap.ackP99Ms.toFixed(1)} ms` : "-",
              trends.ackP99Ms
                ? "bucket bound, lifetime; trend per 15s"
                : "bucket bound, lifetime",
              { key: "ackP99Ms", format: fmtMs },
            )}
            {stat("Tenants", Object.keys(snap.tenants).length.toString(), "held by this cell")}
            {stat(
              "Bot fleet",
              botEnvs.toString(),
              "environments asking for bots, not environments trading",
            )}
          </div>

          <h3 className="mt-8 text-sm font-semibold">Process and host</h3>
          <div className="mt-2 grid grid-cols-2 gap-3 md:grid-cols-4">
            {stat(
              "CPU",
              snap.cpuPercent != null ? `${snap.cpuPercent.toFixed(1)}%` : pending,
              snap.cpuPercent != null ? "of one core, measured now" : pendingHint,
              { key: "cpuPercent", format: fmtPct },
            )}
            {stat(
              "RSS",
              snap.rssBytes != null ? formatBytes(snap.rssBytes) : pending,
              snap.rssBytes != null ? "resident, the OOM number" : pendingHint,
              { key: "rssBytes", format: formatBytes },
            )}
            {stat(
              "Heap",
              snap.heapBytes != null ? formatBytes(snap.heapBytes) : pending,
              snap.heapBytes != null ? "live Go heap" : pendingHint,
              { key: "heapBytes", format: formatBytes },
            )}
            {stat(
              "Goroutines",
              snap.goroutines != null ? snap.goroutines.toString() : pending,
              snap.goroutines != null ? undefined : pendingHint,
              { key: "goroutines", format: fmtInt },
            )}
            {stat(
              "Host memory",
              memUsed != null && snap.hostMemTotalBytes != null
                ? `${formatBytes(memUsed)} / ${formatBytes(snap.hostMemTotalBytes)}`
                : pending,
              memUsed != null ? "used / total" : pendingHint,
            )}
            {stat(
              "Available",
              snap.hostMemAvailableBytes != null
                ? formatBytes(snap.hostMemAvailableBytes)
                : pending,
              snap.hostMemAvailableBytes != null
                ? "before reclaim hurts"
                : pendingHint,
              { key: "hostMemAvailableBytes", format: formatBytes },
            )}
            {stat(
              "Swap",
              swapUsed != null && snap.swapTotalBytes != null
                ? `${formatBytes(swapUsed)} / ${formatBytes(snap.swapTotalBytes)}`
                : pending,
              swapUsed != null ? "used / total; nonzero means paging" : pendingHint,
              { key: "swapUsedBytes", format: formatBytes },
            )}
            {stat(
              "Load (1m)",
              snap.load1 != null ? snap.load1.toFixed(2) : pending,
              snap.load1 != null ? "t4g.medium has 2 vCPUs" : pendingHint,
              { key: "load1", format: fmtLoad },
            )}
          </div>
        </>
      ) : null}
    </>
  );
}

// Requests to go live send no email anywhere (CLO-262, and the subprocessor
// reason in goLive.ts), so this line is the notification. It is here rather
// than on the tab because the tab is a place somebody has to decide to open.
async function OpenRequests() {
  let count = 0;
  try {
    count = await timed("admin.openRequests", () =>
      withDeadline(
        (async () => openRequestCount(await db()))(),
        READ_DEADLINE_MS,
        "the dashboard database",
      ),
    );
  } catch {
    return null;
  }
  if (count === 0) return null;
  return (
    <Link
      href="/dashboard/admin/go-live"
      className="mb-6 block rounded-md border border-accent/40 bg-accent/10 px-3 py-2 text-sm hover:border-accent"
    >
      {count} {count === 1 ? "person wants" : "people want"} to go live and
      nobody has answered yet.
    </Link>
  );
}

// Who arrived (CLO-258). The gap this closes is not a graph: until self-serve signup the only
// accounts were ours, and now nothing anywhere says one was created. The alert watches the
// ceiling, the New Relic dashboards watch the box, and this is the screen that answers "did
// anybody sign up, and who are they" without opening a database.
//
// The answers are the welcome's three questions (lib/onboarding.ts); 'before' is an account
// that predates them, 'skipped' is somebody who did not want to say.
interface SignupRow {
  login: string | null;
  created_at: string;
  status: string | null;
  building: string | null;
  timeline: string | null;
  source: string | null;
  envs: number;
}

async function Signups() {
  let rows: SignupRow[];
  let day = 0;
  let week = 0;
  try {
    const read = async () => {
      const sql = await db();
      const newest = await sql<SignupRow[]>`
        select u.login, u.created_at::text, o.status, o.building, o.timeline, o.source,
               (select count(*)::int from environments e
                  join orgs g on g.id = e.org_id
                 where g.owner_user_id = u.id) as envs
        from users u
        left join onboarding o on o.user_id = u.id
        order by u.created_at desc
        limit 10
      `;
      const [counts] = await sql<{ day: number; week: number }[]>`
        select
          count(*) filter (where created_at > now() - interval '24 hours')::int as day,
          count(*) filter (where created_at > now() - interval '7 days')::int as week
        from users
      `;
      return { newest, day: counts?.day ?? 0, week: counts?.week ?? 0 };
    };
    const answer = await timed("admin.signups", () =>
      withDeadline(read(), READ_DEADLINE_MS, "the dashboard database"),
    );
    rows = answer.newest;
    day = answer.day;
    week = answer.week;
  } catch (err) {
    return (
      <div className="mt-4 text-sm text-danger">
        Signups unavailable: {detail(err)}
      </div>
    );
  }

  return (
    <div className="mt-4">
      <p className="text-sm text-dim">
        <span className="font-mono text-fg">{day}</span> in the last 24 hours,{" "}
        <span className="font-mono text-fg">{week}</span> in the last 7 days.
      </p>
      {rows.length === 0 ? (
        <p className="mt-3 text-sm text-dim">No accounts yet.</p>
      ) : (
        <div className="mt-3 overflow-x-auto">
          <table className="w-full min-w-[46rem] text-left text-sm">
            <thead className="text-xs uppercase tracking-wide text-dim">
              <tr>
                <th className="py-2 pr-4 font-medium">Login</th>
                <th className="py-2 pr-4 font-medium">Joined</th>
                <th className="py-2 pr-4 font-medium">Building</th>
                <th className="py-2 pr-4 font-medium">To production</th>
                <th className="py-2 pr-4 font-medium">Came from</th>
                <th className="py-2 pr-4 font-medium">Envs</th>
              </tr>
            </thead>
            <tbody className="divide-y divide-edge">
              {rows.map((r) => (
                <tr key={`${r.login}-${r.created_at}`}>
                  <td className="py-2 pr-4 font-mono">{r.login ?? "-"}</td>
                  <td className="py-2 pr-4 text-dim">{r.created_at.slice(0, 16)}</td>
                  <td className="py-2 pr-4">{r.building ?? dash(r.status)}</td>
                  <td className="py-2 pr-4">{r.timeline ?? dash(r.status)}</td>
                  <td className="py-2 pr-4">{r.source ?? dash(r.status)}</td>
                  <td className="py-2 pr-4">{r.envs}</td>
                </tr>
              ))}
            </tbody>
          </table>
        </div>
      )}
    </div>
  );
}

// An empty answer is not the same absence twice: 'skipped' is a person who said no, 'before' is
// an account older than the questions, and no row at all is somebody who signed in and has not
// finished the welcome yet.
function dash(status: string | null): string {
  if (status === "skipped") return "skipped";
  if (status === "before") return "-";
  return "in progress";
}
// The page itself awaits nothing: every heading is here, in the shell, and every
// section that has to ask a remote system for its numbers sits behind its own
// Suspense boundary. This is the shape of the CLO-271 fix. Before it, one server
// component awaited the control plane, the cell twice, New Relic and Postgres
// before React could emit a single byte, so the route's only loading UI (which
// belongs to the environment list, and says "Loading environments...") was the
// whole screen until the slowest of the five answered, and the page died at the
// function timeout when one of them never did.
export default function AdminFleetPage() {
  const cellAdminConfigured = Boolean(process.env.CELL_ADMIN_URL);

  return (
    <section>
      <Suspense fallback={null}>
        <OpenRequests />
      </Suspense>

      <h2 className="text-base font-semibold">Fleet</h2>
      <p className="mt-1 text-sm text-dim">
        Every registered cell, its last health scrape and its capacity reading.
      </p>
      <Suspense fallback={<Pending what="the control plane" />}>
        <FleetTable />
      </Suspense>

      <h2 className="mt-10 text-base font-semibold">Signups</h2>
      <p className="mt-1 text-sm text-dim">
        Accounts that came through the landing&apos;s own door, newest first, with what they said
        on the way in.
      </p>
      <Suspense fallback={<Pending what="the dashboard database" />}>
        <Signups />
      </Suspense>

      <h2 className="mt-10 text-base font-semibold">Cell detail</h2>
      <p className="mt-1 text-sm text-dim">
        The operator&apos;s direct read of one cell (CELL_ADMIN_URL), the first glance after an
        OOM: process, host and export trend tiles.
      </p>
      {cellAdminConfigured ? (
        <div className="mt-4">
          <Suspense fallback={<Pending what="the cell" />}>
            <CellDetail />
          </Suspense>
        </div>
      ) : (
        <div className="mt-4 text-sm text-dim">
          CELL_ADMIN_URL is not configured, so there is no cell to read directly.
        </div>
      )}
    </section>
  );
}
