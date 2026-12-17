// Pure shaping helpers for the environment overview's usage row (W7-D4, docs/BACKLOG.md).
// Turns GET /cp/v1/environments/{env}/usage's per-minute rows (controlplane/usage.go,
// cp-client.ts's environmentUsage) into what the overview screen draws: orders/s, refusal
// rate, latest gauges, an engine-time sum, and the 80% cap colouring. No IO here, so this is
// exercised directly by usage.test.ts without a fixture server, the same split members.ts and
// limits.ts use.
//
// A minute controlplane/usage.go never wrote (the cell did not answer /metrics that minute) is
// a gap, not a zero: "usage for a minute the cell did not answer is left unwritten rather than
// recorded as zero, so a cell outage never reads as 'this tenant did nothing'" (usage.go). Every
// helper here preserves that distinction: a missing minute comes back null, never 0.

export interface UsageRow {
  minute: string; // RFC3339, UTC, on the minute
  commands: number;
  refusals: number;
  engineNanos: number;
  priceLevels: number;
  restingOrders: number;
}

// One point in a series: [unix ms, value]. null means no reading for that minute.
export type SeriesPoint = [number, number | null];

const MINUTE_MS = 60_000;

// minuteGrid lists every minute boundary in [from, to], inclusive, so a series always has one
// entry per minute regardless of which minutes the control plane actually wrote.
export function minuteGrid(from: Date, to: Date): number[] {
  const start = Math.ceil(from.getTime() / MINUTE_MS) * MINUTE_MS;
  const end = Math.floor(to.getTime() / MINUTE_MS) * MINUTE_MS;
  const out: number[] = [];
  for (let t = start; t <= end; t += MINUTE_MS) out.push(t);
  return out;
}

// seriesFromRows maps rows (keyed by their RFC3339 minute) onto every minute in [from, to],
// reading value() for the minutes that have a row and leaving the rest null.
export function seriesFromRows(
  rows: UsageRow[],
  from: Date,
  to: Date,
  value: (row: UsageRow) => number,
): SeriesPoint[] {
  const byMinute = new Map<number, UsageRow>();
  for (const row of rows) {
    const t = Date.parse(row.minute);
    if (!Number.isNaN(t)) byMinute.set(t, row);
  }
  return minuteGrid(from, to).map((t) => {
    const row = byMinute.get(t);
    return [t, row ? value(row) : null];
  });
}

// ordersPerSecondSeries: commands per minute divided by 60, one point per minute, gaps null.
export function ordersPerSecondSeries(rows: UsageRow[], from: Date, to: Date): SeriesPoint[] {
  return seriesFromRows(rows, from, to, (r) => r.commands / 60);
}

// nonNullPoints drops the gaps for components (Sparkline) that only draw a continuous line;
// the gap itself is still knowable from the full series wherever that distinction matters.
export function nonNullPoints(series: SeriesPoint[]): [number, number][] {
  return series.filter((p): p is [number, number] => p[1] !== null);
}

// latestRow is the row with the greatest minute, or null when there are none: the source for
// every "latest gauge" reading (open orders, price levels).
export function latestRow(rows: UsageRow[]): UsageRow | null {
  if (rows.length === 0) return null;
  let best = rows[0];
  let bestT = Date.parse(best.minute);
  for (const row of rows) {
    const t = Date.parse(row.minute);
    if (t > bestT) {
      best = row;
      bestT = t;
    }
  }
  return best;
}

// refusalRate sums refusals and commands across rows (last hour's worth, by convention) and
// divides. A tenant with zero commands has no rate to report, not a 0% rate: null.
export function refusalRate(rows: UsageRow[]): number | null {
  let commands = 0;
  let refusals = 0;
  for (const row of rows) {
    commands += row.commands;
    refusals += row.refusals;
  }
  if (commands === 0) return null;
  return refusals / commands;
}

// engineSecondsSum: last hour's engine time, in seconds. A placement signal, never a meter (see
// usage.go's header comment and CLAUDE.md); the overview screen labels it as such.
export function engineSecondsSum(rows: UsageRow[]): number {
  let nanos = 0;
  for (const row of rows) nanos += row.engineNanos;
  return nanos / 1e9;
}

export type CapLevel = "ok" | "warn";

// capLevel colours a cap row "warn" once usage reaches 80% of its cap. used === null (no
// reading yet) and cap <= 0 (the dedicated preset's "no cap", engine/limits.go's zero value)
// both mean "nothing to colour": null.
export function capLevel(used: number | null, cap: number): CapLevel | null {
  if (used === null || !Number.isFinite(used)) return null;
  if (!Number.isFinite(cap) || cap <= 0) return null;
  return used / cap >= 0.8 ? "warn" : "ok";
}
