// Run with: npm test (node --test, type stripping, no runner to install).

import assert from "node:assert/strict";
import { test } from "node:test";
import {
  addDecimals,
  changeBps,
  compareDecimals,
  formatBps,
  humanWindow,
  mergeLive,
  movingAverage,
  summarize,
  type OHLCV,
} from "./candles.ts";

function bar(over: Partial<OHLCV> & { time: string }): OHLCV {
  return {
    open: "1",
    high: "1",
    low: "1",
    close: "1",
    volume: "0",
    trades: 0,
    closed: true,
    ...over,
  };
}

test("addDecimals sums at the wider scale", () => {
  assert.equal(addDecimals("0.010", "0.100"), "0.110");
  assert.equal(addDecimals("0.110", "0.012"), "0.122");
  assert.equal(addDecimals("0", "0.012"), "0.012");
  assert.equal(addDecimals("1", "2"), "3");
  assert.equal(addDecimals("-0.5", "0.25"), "-0.25");
});

test("addDecimals refuses what it cannot parse", () => {
  assert.equal(addDecimals("0.1", "1e3"), null);
  assert.equal(addDecimals("", "1"), null);
});

test("addDecimals does not drift where a float would", () => {
  // 0.1 + 0.2 is the canonical float lie, and volumes are added exactly.
  assert.equal(addDecimals("0.1", "0.2"), "0.3");
});

test("compareDecimals orders across scales", () => {
  assert.equal(compareDecimals("461.570000", "457.34"), 1);
  assert.equal(compareDecimals("457.34", "461.570000"), -1);
  assert.equal(compareDecimals("1.50", "1.5"), 0);
});

test("changeBps is the percent with two decimals", () => {
  // 3.89 on 457.68 is 84.99 bps, and the truncation is toward zero.
  assert.equal(changeBps("457.680000", "461.570000"), 84);
  assert.equal(formatBps(84), "+0.84%");
  assert.equal(changeBps("461.57", "457.68"), -84);
  assert.equal(formatBps(-84), "-0.84%");
  assert.equal(formatBps(0), "0.00%");
  assert.equal(formatBps(1234), "+12.34%");
});

test("changeBps refuses to divide by a zero open", () => {
  assert.equal(changeBps("0", "1"), null);
  assert.equal(changeBps("nope", "1"), null);
});

test("humanWindow says what the default request covers", () => {
  assert.equal(humanWindow("1m"), "8.3 hours");
  assert.equal(humanWindow("5m"), "2 days");
  assert.equal(humanWindow("1h"), "21 days");
  assert.equal(humanWindow("1d"), "500 days");
});

test("mergeLive replaces the bucket the history already holds", () => {
  const history = [
    bar({ time: "2026-08-26T00:00:00Z", close: "457.68" }),
    bar({ time: "2026-08-26T01:00:00Z", close: "458.00" }),
  ];
  const merged = mergeLive(
    history,
    bar({ time: "2026-08-26T01:00:00Z", close: "461.57", closed: false }),
  );
  assert.equal(merged.length, 2);
  assert.equal(merged[1].close, "461.57");
  assert.equal(merged[1].closed, false);
  // The history it was handed is not touched.
  assert.equal(history[1].close, "458.00");
});

test("mergeLive appends a newer bucket", () => {
  const merged = mergeLive(
    [bar({ time: "2026-08-26T00:00:00Z" })],
    bar({ time: "2026-08-26T01:00:00Z", close: "9" }),
  );
  assert.equal(merged.length, 2);
  assert.equal(merged[1].close, "9");
});

test("mergeLive drops a frame older than the newest bar", () => {
  // The shape of a stale frame: the previous interval's last candle, still in
  // hand for the instant between picking a timeframe and the refetch landing.
  const merged = mergeLive(
    [bar({ time: "2026-08-26T04:00:00Z" })],
    bar({ time: "2026-08-26T00:00:00Z", close: "9" }),
  );
  assert.equal(merged.length, 1);
  assert.equal(merged[0].time, "2026-08-26T04:00:00Z");
});

test("mergeLive with no history and no frame", () => {
  assert.deepEqual(mergeLive([], null), []);
  assert.equal(mergeLive([], bar({ time: "2026-08-26T00:00:00Z" })).length, 1);
  assert.equal(mergeLive([], bar({ time: "not a time" })).length, 0);
});

test("summarize is the window's own OHLCV", () => {
  // The corridor's real day: three trades, three one hour buckets.
  const bars = [
    bar({
      time: "2026-08-26T00:00:00Z",
      open: "457.680000",
      high: "457.680000",
      low: "457.680000",
      close: "457.680000",
      volume: "0.010",
      trades: 1,
    }),
    bar({
      time: "2026-08-26T03:00:00Z",
      open: "457.340000",
      high: "457.340000",
      low: "457.340000",
      close: "457.340000",
      volume: "0.100",
      trades: 1,
    }),
    bar({
      time: "2026-08-26T04:00:00Z",
      open: "461.570000",
      high: "461.570000",
      low: "461.570000",
      close: "461.570000",
      volume: "0.012",
      trades: 1,
    }),
  ];
  const s = summarize(bars);
  assert.ok(s);
  assert.equal(s.bars, 3);
  assert.equal(s.open, "457.680000");
  assert.equal(s.close, "461.570000");
  assert.equal(s.high, "461.570000");
  assert.equal(s.low, "457.340000");
  // The daily candle the cell serves for the same day, to the digit.
  assert.equal(s.volume, "0.122");
  assert.equal(s.trades, 3);
  assert.equal(s.changeBps, 84);
});

test("summarize has nothing to say about an empty window", () => {
  assert.equal(summarize([]), null);
});

test("movingAverage is null until it has its period", () => {
  const bars = ["1", "2", "3", "4"].map((close, i) =>
    bar({ time: `2026-08-26T0${i}:00:00Z`, close }),
  );
  assert.deepEqual(movingAverage(bars, 2), [null, 1.5, 2.5, 3.5]);
  assert.deepEqual(movingAverage(bars, 5), [null, null, null, null]);
});
