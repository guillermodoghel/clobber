// Run with: npm test (node --test, type stripping, no runner to install).

import assert from "node:assert/strict";
import { test } from "node:test";
import type { Candle } from "./api.ts";
import { capMarkets, summarizeCandles } from "./marketPerformance.ts";

function candle(over: Partial<Candle> = {}): Candle {
  return {
    time: "2026-09-02T00:00:00Z",
    open: "1.00",
    high: "1.00",
    low: "1.00",
    close: "1.00",
    volume: "0",
    trades: 0,
    closed: true,
    ...over,
  };
}

test("summarizeCandles returns null for an empty candle list", () => {
  assert.equal(summarizeCandles([]), null);
});

test("summarizeCandles computes change from the first open to the last close", () => {
  const perf = summarizeCandles([
    candle({ time: "2026-09-02T00:00:00Z", open: "1.00", close: "1.10" }),
    candle({ time: "2026-09-02T01:00:00Z", open: "1.10", close: "1.21" }),
  ]);
  assert.ok(perf);
  assert.ok(Math.abs(perf!.changePct! - 21) < 1e-9);
});

test("summarizeCandles sorts by time before reading the first and last bar", () => {
  const perf = summarizeCandles([
    candle({ time: "2026-09-02T01:00:00Z", open: "2.00", close: "2.20" }),
    candle({ time: "2026-09-02T00:00:00Z", open: "1.00", close: "2.00" }),
  ]);
  assert.ok(perf);
  assert.ok(Math.abs(perf!.changePct! - 120) < 1e-9);
});

test("summarizeCandles sums volume and trades across bars", () => {
  const perf = summarizeCandles([
    candle({ volume: "10", trades: 3 }),
    candle({ volume: "5.5", trades: 2 }),
  ]);
  assert.ok(perf);
  assert.equal(perf!.volume, 15.5);
  assert.equal(perf!.trades, 5);
});

test("summarizeCandles gives null changePct when the first open is zero", () => {
  const perf = summarizeCandles([candle({ open: "0", close: "1.00" })]);
  assert.ok(perf);
  assert.equal(perf!.changePct, null);
});

test("capMarkets keeps the first `cap` markets and counts the rest", () => {
  const markets = [1, 2, 3, 4, 5];
  const { fetch, skippedCount } = capMarkets(markets, 3);
  assert.deepEqual(fetch, [1, 2, 3]);
  assert.equal(skippedCount, 2);
});

test("capMarkets never reports a negative skipped count", () => {
  const { fetch, skippedCount } = capMarkets([1, 2], 12);
  assert.deepEqual(fetch, [1, 2]);
  assert.equal(skippedCount, 0);
});
