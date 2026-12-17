// Per market performance for the markets table (CLO-118), built from
// GET /v1/markets/{symbol}/candles: one call per market, bounded and fetched
// in parallel by the markets page. The endpoint already carries OHLCV plus a
// trade count per bucket, so nothing new is asked of the API. Pure shaping
// only, no IO here: marketPerformance.test.ts drives it directly, the same
// split simActivity.ts / overviewActivity.ts use.
//
// MarketsLive.tsx's own header says this screen used to fetch a per row REST
// detail, up to 25 calls per render, before the WS feed replaced it for the
// live columns (best bid/ask/last/volume 24h, which this module never
// touches). This gives the candle call the same discipline: capped,
// parallel, and the page says plainly which rows it did not fetch for.

import type { Candle } from "./api";

// About a dozen, per the card: past this the row gets no chart and the page
// says so, rather than quietly reintroducing the old per row fan out.
export const MARKET_CANDLE_CAP = 12;

export interface MarketPerformance {
  changePct: number | null; // first candle's open to the last candle's close
  volume: number; // sum of each candle's volume
  trades: number; // sum of each candle's trade count
  points: [number, number][]; // sparkline series, from each candle's close
}

// summarizeCandles turns one market's candle window into the table's row.
// Null means the endpoint answered with no candles at all: an open market
// still gets one bar per interval even with zero trades, so an empty array
// means this market did not exist yet over the window, not "flat".
export function summarizeCandles(candles: Candle[]): MarketPerformance | null {
  if (candles.length === 0) return null;
  const sorted = [...candles].sort((a, b) => Date.parse(a.time) - Date.parse(b.time));
  const firstOpen = Number(sorted[0].open);
  const lastClose = Number(sorted[sorted.length - 1].close);
  const changePct =
    Number.isFinite(firstOpen) && firstOpen !== 0 && Number.isFinite(lastClose)
      ? ((lastClose - firstOpen) / firstOpen) * 100
      : null;

  let volume = 0;
  let trades = 0;
  const points: [number, number][] = [];
  for (const c of sorted) {
    const v = Number(c.volume);
    if (Number.isFinite(v)) volume += v;
    trades += c.trades;
    const t = Date.parse(c.time);
    const close = Number(c.close);
    if (!Number.isNaN(t) && Number.isFinite(close)) points.push([t, close]);
  }
  return { changePct, volume, trades, points };
}

// One row's fetch outcome: the call succeeded and the market may still have
// no candles (data: null), or the call itself failed (a per market REST
// error never turns the whole table into an error).
export type MarketPerformanceEntry =
  | { ok: true; data: MarketPerformance | null }
  | { ok: false; error: string };

// capMarkets splits an already sorted (open first) list at the fan out cap:
// the caller fetches candles only for `fetch`, and the page reports how many
// rows in the rest, `skippedCount`, got none.
export function capMarkets<M>(
  markets: M[],
  cap: number = MARKET_CANDLE_CAP,
): { fetch: M[]; skippedCount: number } {
  return {
    fetch: markets.slice(0, cap),
    skippedCount: Math.max(0, markets.length - cap),
  };
}
