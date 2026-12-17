import "server-only";

// The read side for the operator admin and the public status page. The cell pushes its own
// /metrics to New Relic (gateway/metricspush.go); this file reads them back with NRQL over
// NerdGraph, so a screen can put a trend under each number instead of a point in time reading.
// Server side only: the user key is read here at call time and never reaches the client bundle.
//
// One request per screen: NRQL takes many aggregates in one SELECT, each with its own alias, so
// a whole trend row or a whole status page is a single round trip. The aliases are the join key,
// which is what replaced matching an answer back to its question by metric name and tag scope.

export interface Trend {
  // [unix milliseconds, value], ascending. Buckets with no data are dropped.
  points: [number, number][];
}

export type TrendKey =
  | "commandsPerSecond"
  | "ackAvgMs"
  | "ackP99Ms"
  | "wsConnections"
  | "cpuPercent"
  | "rssBytes"
  | "heapBytes"
  | "goroutines"
  | "hostMemAvailableBytes"
  | "swapUsedBytes"
  | "load1";

// Each tile's series. The names are the exporter's translation of the cell's Prometheus names
// (clobber_x becomes clobber.x, counters get .count and ship as deltas, so rate() is a true per
// second rate). scale turns seconds into the milliseconds the tiles show.
const QUERIES: {
  key: TrendKey;
  metric: string;
  agg: "average" | "max";
  rate?: boolean;
  scale?: number;
}[] = [
  { key: "commandsPerSecond", metric: "clobber.commands.count", agg: "average", rate: true },
  { key: "ackAvgMs", metric: "clobber.ack_seconds.avg", agg: "average", scale: 1000 },
  { key: "ackP99Ms", metric: "clobber.ack_seconds.p99", agg: "max", scale: 1000 },
  { key: "wsConnections", metric: "clobber.ws_connections", agg: "average" },
  { key: "cpuPercent", metric: "clobber.process_cpu_percent", agg: "average" },
  { key: "rssBytes", metric: "clobber.process_rss_bytes", agg: "average" },
  { key: "heapBytes", metric: "clobber.process_heap_bytes", agg: "average" },
  { key: "goroutines", metric: "clobber.process_goroutines", agg: "average" },
  { key: "hostMemAvailableBytes", metric: "clobber.host_memory_available_bytes", agg: "average" },
  { key: "swapUsedBytes", metric: "clobber.host_swap_used_bytes", agg: "average" },
  { key: "load1", metric: "clobber.host_load1", agg: "average" },
];

const TIMEOUT_MS = 10_000;
const ENDPOINT = "https://api.newrelic.com/graphql";

export class MetricsError extends Error {
  constructor(message: string) {
    super(message);
    this.name = "MetricsError";
  }
}

// A USER key, not the ingest licence key the cell pushes with: the two are different objects in
// New Relic and only this one can read.
function userKey(): string | null {
  return process.env.NEW_RELIC_USER_KEY || null;
}

function accountId(): number {
  return Number(process.env.NEW_RELIC_ACCOUNT_ID || "0");
}

export function metricsConfigured(): boolean {
  return userKey() !== null;
}

// The operator's New Relic dashboard, when one is linked (deploy/newrelic/apply.py prints the
// guid; the URL is https://one.newrelic.com/redirect/entity/<guid>).
export function metricsDashboardUrl(): string | null {
  return process.env.NEW_RELIC_DASHBOARD_URL || null;
}

interface NerdGraphResponse {
  data?: { actor?: { account?: { nrql?: { results?: Record<string, unknown>[] } } } };
  errors?: { message?: string }[];
}

// nrql runs one query and returns its result rows. A row is a bucket when the query says
// TIMESERIES and the whole answer otherwise.
export async function nrql(query: string): Promise<Record<string, unknown>[]> {
  const key = userKey();
  if (!key) {
    throw new MetricsError("New Relic is not configured (NEW_RELIC_USER_KEY).");
  }
  const body = JSON.stringify({
    query: `{ actor { account(id: ${accountId()}) { nrql(query: $q) { results } } } }`.replace(
      "$q",
      JSON.stringify(query),
    ),
  });

  let res: Response;
  try {
    res = await fetch(ENDPOINT, {
      method: "POST",
      headers: { "Content-Type": "application/json", "API-Key": key },
      body,
      cache: "no-store",
      signal: AbortSignal.timeout(TIMEOUT_MS),
    });
  } catch (err) {
    const detail = err instanceof Error ? err.message : String(err);
    throw new MetricsError(`New Relic is unreachable (${detail}).`);
  }
  if (!res.ok) {
    let detail = "";
    try {
      detail = (await res.text()).slice(0, 200);
    } catch {
      // status alone
    }
    throw new MetricsError(`New Relic answered ${res.status}${detail ? `: ${detail}` : ""}`);
  }
  const parsed = (await res.json()) as NerdGraphResponse;
  if (parsed.errors?.length) {
    throw new MetricsError(`New Relic refused the query: ${parsed.errors[0]?.message ?? "unknown"}`);
  }
  return parsed.data?.actor?.account?.nrql?.results ?? [];
}

// alias makes a NRQL alias that is safe to read back off a result row: NRQL keys the row by the
// alias verbatim, so anything but letters, digits and underscores invites quoting trouble.
function alias(s: string): string {
  return s.replace(/[^A-Za-z0-9_]/g, "_");
}

function num(v: unknown): number | null {
  return typeof v === "number" && Number.isFinite(v) ? v : null;
}

// bucketTime is the middle of a TIMESERIES bucket in unix milliseconds, which is what a
// sparkline wants to plot at.
function bucketTime(row: Record<string, unknown>): number | null {
  const begin = num(row.beginTimeSeconds);
  const end = num(row.endTimeSeconds);
  if (begin == null) return null;
  return Math.round(((end ?? begin) + begin) / 2) * 1000;
}

// The last `minutes` of every tile's trend for one cell, keyed by tile. A metric with no points
// (a gauge this cell never shipped) is simply missing from the result and the tile renders
// without a trend.
export async function cellTrends(
  cell: string,
  minutes = 60,
): Promise<Partial<Record<TrendKey, Trend>>> {
  const selects = QUERIES.map((q) => {
    const expr = q.rate
      ? `rate(sum(${q.metric}), 1 second)`
      : `${q.agg}(${q.metric})`;
    return `${expr} AS '${alias(q.key)}'`;
  }).join(", ");
  const bucket = Math.max(1, Math.round(minutes / 60));
  const rows = await nrql(
    `SELECT ${selects} FROM Metric WHERE cell = '${cell}' ` +
      `SINCE ${minutes} minutes ago TIMESERIES ${bucket} minutes`,
  );

  const out: Partial<Record<TrendKey, Trend>> = {};
  for (const q of QUERIES) {
    const points: [number, number][] = [];
    for (const row of rows) {
      const t = bucketTime(row);
      const v = num(row[alias(q.key)]);
      if (t == null || v == null) continue;
      points.push([t, v * (q.scale ?? 1)]);
    }
    if (points.length >= 2) out[q.key] = { points };
  }
  return out;
}

// The corridor's gauges (solada/monitor/), one series per currency: what the vault holds on
// chain, what the chain's escrow contract holds (escrow payout mode only), what the ledger owes,
// the market maker's share of it, and the margin between reserves (vault plus escrow) and owed,
// which is the number that must stay above zero. Keyed "<gauge>:<currency>", e.g. "margin:SOL".
export type CorridorGauge = "vault" | "escrow" | "owed" | "mm" | "margin";

const CORRIDOR_METRICS: Record<CorridorGauge, string> = {
  vault: "solada.vault_onchain",
  escrow: "solada.escrow_onchain",
  owed: "solada.ledger_total",
  mm: "solada.mm_inventory",
  margin: "solada.por_margin",
};

const ALL_CORRIDOR_GAUGES = Object.keys(CORRIDOR_METRICS) as CorridorGauge[];

export function corridorTrendKey(gauge: CorridorGauge, currency: string): string {
  return `${gauge}:${currency}`;
}

export async function corridorTrends(
  corridor: string,
  currencies: string[],
  minutes = 180,
  gauges: CorridorGauge[] = ALL_CORRIDOR_GAUGES,
): Promise<Record<string, Trend>> {
  const wanted: { key: string; expr: string; alias: string }[] = [];
  for (const currency of currencies) {
    for (const gauge of gauges) {
      const key = corridorTrendKey(gauge, currency);
      wanted.push({
        key,
        // Attribute values are matched verbatim, so the filter has to use the value the
        // exporter actually emits (SOL, SOL-ADA). The lowercased form matches nothing at all,
        // which is how fifteen widgets came back empty before a test caught it.
        expr: `filter(average(${CORRIDOR_METRICS[gauge]}), WHERE currency = '${currency}')`,
        alias: alias(key),
      });
    }
  }
  if (!wanted.length) return {};
  const bucket = Math.max(1, Math.round(minutes / 60));
  const rows = await nrql(
    `SELECT ${wanted.map((w) => `${w.expr} AS '${w.alias}'`).join(", ")} ` +
      `FROM Metric WHERE corridor = '${corridor}' ` +
      `SINCE ${minutes} minutes ago TIMESERIES ${bucket} minutes`,
  );

  const out: Record<string, Trend> = {};
  for (const w of wanted) {
    const points: [number, number][] = [];
    for (const row of rows) {
      const t = bucketTime(row);
      const v = num(row[w.alias]);
      if (t == null || v == null) continue;
      points.push([t, v]);
    }
    if (points.length >= 2) out[w.key] = { points };
  }
  return out;
}

// ---- the public status page's read side ----
//
// Same series the cell pushes for the admin screen, read the same way (server side, on request),
// but for the sandbox-1 cell as a whole rather than per tenant, and windowed the way a status
// page needs: gauges over half an hour (the exporter pushes every 60s, so a one minute window
// can legitimately come back empty and read as an outage that never happened) and the day's
// throughput and latency over 24 hours.

export interface MetricReading {
  value: number;
  pick: "last" | "avg" | "max" | "sum" | "first";
  windowS: number;
  points: number;
}

type Pick = MetricReading["pick"];

// NRQL says the pick directly rather than making the caller fetch a series and reduce it,
// so two entries reading one series with different picks are just two aggregates.
const PICKS: Record<Pick, string> = {
  last: "latest",
  first: "earliest",
  max: "max",
  sum: "sum",
  avg: "average",
};

const STATUS_GAUGES: { key: string; metric: string; pick: Pick }[] = [
  { key: "journal_seq", metric: "clobber.journal_seq", pick: "last" },
  { key: "shipped_seq", metric: "clobber.shipped_seq", pick: "last" },
  // The recovery point as the peak of the shipping sawtooth rather than one sample of it. The
  // metrics push is 60s and the shipping cadence is 5s, so journal_seq minus shipped_seq gets
  // read at one phase while the real lag sweeps the whole cadence: measured at 2 Hz against
  // /healthz it swept 1 to 32 while the intake read a steady 29 (cmd/clobberd/storagegauges.go,
  // DECISIONS 2026-08-30). A recovery point is a worst case, so the page publishes the widest
  // point in the window. No sample at all before the epoch's first upload, which is why the
  // subtraction stays as the fallback.
  { key: "ship_lag_commands", metric: "clobber.ship_lag_commands", pick: "max" },
  // journal_seq at the other end of the window, so the lag in commands can be divided by the
  // rate the cell was actually writing at into a lag in seconds.
  { key: "journal_seq_first", metric: "clobber.journal_seq", pick: "first" },
  { key: "projection_lag_seconds", metric: "clobber.projection_lag_seconds", pick: "last" },
  { key: "projection_db_writable", metric: "clobber.projection_db_writable", pick: "last" },
  // Webhook delivery, read as the cell's own summary rather than as the per tenant pair that was
  // read here until 2026-09-07. That pair (clobber_webhook_queue_depth, clobber_webhook_giveups)
  // is rendered from maps keyed by tenant and is EMPTY on a cell that is delivering everything on
  // time, so the queries returned no points and the row was pinned to "no reading" for its whole
  // life. These three are published whenever the dispatcher is alive. The deadman is the peak of
  // the window, not the latest sample: it is a staleness, and a staleness is a worst case.
  // The cell also publishes clobber_webhook_pending; it is the operator's number, not this
  // page's, because a backlog is mostly a customer endpoint being down.
  { key: "webhook_dispatch_age_seconds", metric: "clobber.webhook_dispatch_age_seconds", pick: "max" },
  { key: "webhook_delivered", metric: "clobber.webhook_delivered", pick: "last" },
  { key: "webhook_gave_up", metric: "clobber.webhook_gave_up", pick: "last" },
];

// Two entries may read the same series with different picks: the cell reports p99 per push, so
// the average of those is what the surface does on an ordinary window and the maximum is the
// worst one in it.
const STATUS_WINDOWED: { key: string; metric: string; pick: Pick }[] = [
  { key: "commands", metric: "clobber.commands.count", pick: "sum" },
  { key: "ack_p99_seconds", metric: "clobber.ack_seconds.p99", pick: "avg" },
  { key: "ack_p99_worst_seconds", metric: "clobber.ack_seconds.p99", pick: "max" },
  // T10 made the journal's fsync a real histogram, so the cell publishes the derived .avg and
  // .p99 rather than the old p50/p99 gauges. The old "p50" was never a median anyway: it was the
  // upper bound of the bucket holding it, which is why it published exactly 5.0 ms every day it
  // ran while the mean of the same distribution is 2.9 ms. The mean moves when the disk does, so
  // that is what the tile publishes.
  { key: "fsync_mean_seconds", metric: "clobber.fsync_seconds.avg", pick: "avg" },
  { key: "fsync_p99_seconds", metric: "clobber.fsync_seconds.p99", pick: "avg" },
  { key: "fsync_p99_worst_seconds", metric: "clobber.fsync_seconds.p99", pick: "max" },
  { key: "invariant_violations", metric: "clobber.invariant_violations", pick: "max" },
];

async function statusQuery(
  entries: { key: string; metric: string; pick: Pick }[],
  seconds: number,
): Promise<Record<string, MetricReading>> {
  const selects = entries
    .map((e) => `${PICKS[e.pick]}(${e.metric}) AS '${alias(e.key)}'`)
    .join(", ");
  const rows = await nrql(
    `SELECT ${selects} FROM Metric SINCE ${Math.max(1, Math.round(seconds / 60))} minutes ago`,
  );
  const row = rows[0] ?? {};

  const out: Record<string, MetricReading> = {};
  for (const e of entries) {
    const v = num(row[alias(e.key)]);
    if (v == null) continue; // absent, not zero: the page leaves the number off rather than guessing
    out[e.key] = { value: v, pick: e.pick, windowS: seconds, points: 1 };
  }
  return out;
}

// The full reading for one status page render. Throws MetricsError when the credential is
// missing or the query is refused; the caller decides how the page degrades.
export async function statusMetrics(): Promise<Record<string, MetricReading>> {
  if (!metricsConfigured()) {
    throw new MetricsError("New Relic is not configured (NEW_RELIC_USER_KEY).");
  }
  const [gauges, windowed] = await Promise.all([
    statusQuery(STATUS_GAUGES, 1800),
    statusQuery(STATUS_WINDOWED, 24 * 3600),
  ]);
  return { ...gauges, ...windowed };
}
