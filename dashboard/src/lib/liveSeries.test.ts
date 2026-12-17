// Run with: npm test (node --test, type stripping, no runner to install).

import assert from "node:assert/strict";
import { test } from "node:test";
import { appendSample, toSparklinePoints, type LiveSample } from "./liveSeries.ts";

test("appendSample grows the buffer up to the cap", () => {
  let buf: LiveSample[] = [];
  buf = appendSample(buf, { t: 1, perSecond: 1 }, 3);
  buf = appendSample(buf, { t: 2, perSecond: 2 }, 3);
  assert.equal(buf.length, 2);
  assert.deepEqual(buf, [
    { t: 1, perSecond: 1 },
    { t: 2, perSecond: 2 },
  ]);
});

test("appendSample drops the oldest sample once the cap is exceeded", () => {
  let buf: LiveSample[] = [];
  for (let i = 1; i <= 5; i++) {
    buf = appendSample(buf, { t: i, perSecond: i }, 3);
  }
  assert.equal(buf.length, 3);
  assert.deepEqual(
    buf.map((s) => s.t),
    [3, 4, 5],
  );
});

test("toSparklinePoints maps samples to [t, perSecond] pairs in order", () => {
  const buf: LiveSample[] = [
    { t: 10, perSecond: 1.5 },
    { t: 20, perSecond: 2.5 },
  ];
  assert.deepEqual(toSparklinePoints(buf), [
    [10, 1.5],
    [20, 2.5],
  ]);
});
