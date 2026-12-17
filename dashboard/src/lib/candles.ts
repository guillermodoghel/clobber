// The candle vocabulary shared by every chart on the dashboard: the intervals
// the contract publishes, the merge of a live frame into REST history, and the
// arithmetic the summary line needs.
//
// Two rules hold here, both borrowed from the engine's side of the house:
//
//   Every number the visitor READS is the decimal string the API sent, or a
//   sum of them computed with BigInt. Prices and volumes never round-trip
//   through a float on their way to the screen, exactly as they never do
//   through the gateway's edge.
//
//   Floats appear in exactly one place, the moving average overlay, which is a
//   drawing aid and not a quoted number. It is marked as such where it lives.
//
// The shape is structural on purpose: api.Candle and feed.CandleFrame both
// satisfy OHLCV, so the helpers take either without the two type sources
// having to know about each other.

export const INTERVALS = ["1m", "5m", "1h", "1d"] as const;
export type Interval = (typeof INTERVALS)[number];

// The bucket width of each interval, the same table the gateway and the feed
// hold (gateway/candles_endpoint.go, feed/protocol.go).
export const INTERVAL_SECONDS: Record<Interval, number> = {
  "1m": 60,
  "5m": 300,
  "1h": 3600,
  "1d": 86400,
};

// The candles endpoint defaults to this many buckets back from now, and caps a
// request at twice it. The number is the contract's, and it is why an interval
// too fine for a quiet market shows an empty chart: 500 one minute buckets are
// only about eight hours.
export const DEFAULT_BUCKETS = 500;

export function isInterval(value: string): value is Interval {
  return (INTERVALS as readonly string[]).includes(value);
}

// The window an interval's default request covers, in seconds.
export function defaultWindowSeconds(interval: Interval): number {
  return INTERVAL_SECONDS[interval] * DEFAULT_BUCKETS;
}

// humanWindow renders that window the way the empty state says it out loud.
export function humanWindow(interval: Interval): string {
  const hours = defaultWindowSeconds(interval) / 3600;
  if (hours < 24) {
    const rounded = Math.round(hours * 10) / 10;
    return `${rounded} hours`;
  }
  const days = Math.round(hours / 24);
  return days === 1 ? "1 day" : `${days} days`;
}

// One bucket, as both the REST history and the feed frame carry it.
export interface OHLCV {
  time: string;
  open: string;
  high: string;
  low: string;
  close: string;
  volume: string;
  trades: number;
  closed: boolean;
}

// ---------------------------------------------------------------------------
// Decimal strings, added and compared as integers.

interface Parsed {
  units: bigint;
  scale: number;
}

function parseDecimal(value: string): Parsed | null {
  if (!/^-?\d+(\.\d+)?$/.test(value)) return null;
  const negative = value.startsWith("-");
  const body = negative ? value.slice(1) : value;
  const [whole, frac = ""] = body.split(".");
  const units = BigInt(whole + frac);
  return { units: negative ? -units : units, scale: frac.length };
}

function rescale(units: bigint, from: number, to: number): bigint {
  if (to === from) return units;
  if (to > from) return units * 10n ** BigInt(to - from);
  return units / 10n ** BigInt(from - to);
}

function formatUnits(units: bigint, scale: number): string {
  const negative = units < 0n;
  const digits = (negative ? -units : units)
    .toString()
    .padStart(scale + 1, "0");
  const whole = digits.slice(0, digits.length - scale);
  const frac = scale > 0 ? digits.slice(digits.length - scale) : "";
  return `${negative ? "-" : ""}${whole}${frac ? "." + frac : ""}`;
}

// addDecimals sums two decimal strings at the wider of the two scales, so a
// column of volumes adds up to the number the tape would add up to by hand.
// A string that is not a plain decimal makes the sum null: a display helper
// does not get to invent a number the API did not send.
export function addDecimals(a: string, b: string): string | null {
  const x = parseDecimal(a);
  const y = parseDecimal(b);
  if (!x || !y) return null;
  const scale = Math.max(x.scale, y.scale);
  return formatUnits(
    rescale(x.units, x.scale, scale) + rescale(y.units, y.scale, scale),
    scale,
  );
}

// compareDecimals orders two decimal strings: negative, zero or positive, the
// Array.sort convention. Null inputs sort as equal rather than throwing.
export function compareDecimals(a: string, b: string): number {
  const x = parseDecimal(a);
  const y = parseDecimal(b);
  if (!x || !y) return 0;
  const scale = Math.max(x.scale, y.scale);
  const left = rescale(x.units, x.scale, scale);
  const right = rescale(y.units, y.scale, scale);
  if (left < right) return -1;
  if (left > right) return 1;
  return 0;
}

// changeBps is the move from open to close in basis points, truncated toward
// zero. Basis points and not percent because the integer IS the percent with
// two decimals, which is how the badge renders it without a division.
export function changeBps(open: string, close: string): number | null {
  const from = parseDecimal(open);
  const to = parseDecimal(close);
  if (!from || !to) return null;
  const scale = Math.max(from.scale, to.scale);
  const a = rescale(from.units, from.scale, scale);
  const b = rescale(to.units, to.scale, scale);
  if (a === 0n) return null;
  return Number(((b - a) * 10000n) / a);
}

// formatBps renders basis points as a signed percent with two decimals.
export function formatBps(bps: number): string {
  const sign = bps > 0 ? "+" : bps < 0 ? "-" : "";
  const abs = Math.abs(bps);
  return `${sign}${Math.floor(abs / 100)}.${(abs % 100)
    .toString()
    .padStart(2, "0")}%`;
}

// ---------------------------------------------------------------------------
// Bars.

export function barTime(iso: string): number | null {
  const ms = Date.parse(iso);
  return Number.isNaN(ms) ? null : Math.floor(ms / 1000);
}

// mergeLive folds the newest feed frame into the REST history: the bucket the
// history already holds is replaced in place, a newer one is appended, and one
// older than the newest bar is dropped. That last case is not hypothetical: it
// is what a frame for the previous interval looks like in the instant after a
// timeframe switch, before the refetch lands.
export function mergeLive(
  history: readonly OHLCV[],
  live?: OHLCV | null,
): OHLCV[] {
  const bars = history.slice();
  if (!live) return bars;
  const at = barTime(live.time);
  if (at === null) return bars;

  const frame: OHLCV = {
    time: live.time,
    open: live.open,
    high: live.high,
    low: live.low,
    close: live.close,
    volume: live.volume,
    trades: live.trades,
    closed: live.closed,
  };

  const existing = bars.findIndex((b) => barTime(b.time) === at);
  if (existing >= 0) {
    bars[existing] = frame;
    return bars;
  }
  const newest = bars.length > 0 ? barTime(bars[bars.length - 1].time) : null;
  if (newest !== null && at < newest) return bars;
  bars.push(frame);
  return bars;
}

// What the summary line above the chart states about the loaded window.
export interface CandleSummary {
  bars: number;
  open: string;
  close: string;
  high: string;
  low: string;
  volume: string;
  trades: number;
  // The move across the window, null when the first open is zero or unparsable.
  changeBps: number | null;
  from: string;
  to: string;
}

// summarize reduces the loaded bars to the window's own OHLCV. High and low are
// picked, never recomputed, so the strings on screen are strings the market
// actually printed; volume is the only number that is arithmetic, and it is
// integer arithmetic.
export function summarize(bars: readonly OHLCV[]): CandleSummary | null {
  if (bars.length === 0) return null;
  let high = bars[0].high;
  let low = bars[0].low;
  let volume = "0";
  let trades = 0;
  for (const bar of bars) {
    if (compareDecimals(bar.high, high) > 0) high = bar.high;
    if (compareDecimals(bar.low, low) < 0) low = bar.low;
    const summed = addDecimals(volume, bar.volume);
    if (summed !== null) volume = summed;
    trades += bar.trades;
  }
  const open = bars[0].open;
  const close = bars[bars.length - 1].close;
  return {
    bars: bars.length,
    open,
    close,
    high,
    low,
    volume,
    trades,
    changeBps: changeBps(open, close),
    from: bars[0].time,
    to: bars[bars.length - 1].time,
  };
}

// movingAverage is the one float in this file, and it draws a line rather than
// quoting a price. Note what it averages: the last `period` bars that EXIST.
// Empty buckets are omitted by the contract, so on a quiet market the average
// spans more wall clock than its name suggests, and the chart says so.
export function movingAverage(
  bars: readonly OHLCV[],
  period: number,
): (number | null)[] {
  const out: (number | null)[] = [];
  const values: number[] = [];
  let running = 0;
  for (const bar of bars) {
    const close = Number(bar.close);
    values.push(Number.isFinite(close) ? close : 0);
    running += values[values.length - 1];
    if (values.length > period) running -= values[values.length - 1 - period];
    out.push(values.length >= period ? running / period : null);
  }
  return out;
}
