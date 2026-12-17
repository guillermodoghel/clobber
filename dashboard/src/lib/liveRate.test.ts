// Run with: npm test (node --test, type stripping, no runner to install).

import assert from "node:assert/strict";
import { test } from "node:test";
import { appendReading, rateAt, ratePoints, type CounterReading } from "./liveRate.ts";

function build(pairs: [number, number][]): CounterReading[] {
  return pairs.reduce<CounterReading[]>(
    (b, [t, total]) => appendReading(b, { t, total }),
    [],
  );
}

test("no rate until there are two readings", () => {
  assert.equal(rateAt([]), null);
  assert.equal(rateAt(build([[0, 100]])), null);
});

test("a bursty counter reads as its steady rate over the window, not as the last interval", () => {
  // The cell on 2026-09-27, sampled every 2.5 s: bursts of 0, 25, 0, 20, 0
  // around a steady 9 a second. The last interval alone reads zero.
  const b = build([
    [0, 1000],
    [2500, 1000],
    [5000, 1025],
    [7500, 1025],
    [10000, 1090],
    [12500, 1090],
  ]);
  // Window ending at 12.5 s reaches back to 2.5 s: 90 commands in 10 s.
  assert.equal(rateAt(b), 9);
});

test("the window uses the reading just before it when none falls inside", () => {
  // A poll that came back late: the only earlier reading is 20 s old.
  const b = build([
    [0, 0],
    [20_000, 200],
  ]);
  assert.equal(rateAt(b), 10);
});

test("a counter that goes backwards starts the buffer over", () => {
  const b = build([
    [0, 5000],
    [2500, 5020],
    [5000, 10], // the cell restarted
    [7500, 40],
  ]);
  assert.equal(b.length, 2);
  assert.equal(rateAt(b), 12);
});

test("an out of order or repeated stamp is dropped", () => {
  const b = build([
    [0, 0],
    [2500, 25],
    [2500, 30],
    [1000, 40],
  ]);
  assert.equal(b.length, 2);
});

test("the buffer stays bounded", () => {
  let b: CounterReading[] = [];
  for (let i = 0; i < 10; i++) b = appendReading(b, { t: i * 1000, total: i }, 4);
  assert.deepEqual(
    b.map((r) => r.t),
    [6000, 7000, 8000, 9000],
  );
});

test("ratePoints plots the windowed rate at every reading after the first", () => {
  const b = build([
    [0, 0],
    [1000, 10],
    [2000, 30],
  ]);
  assert.deepEqual(ratePoints(b), [
    [1000, 10],
    [2000, 15],
  ]);
});
