// Run with: npm test (node --test, type stripping, no runner to install).

import assert from "node:assert/strict";
import { test } from "node:test";
import {
  capLevel,
  engineSecondsSum,
  latestRow,
  minuteGrid,
  nonNullPoints,
  ordersPerSecondSeries,
  refusalRate,
  seriesFromRows,
  type UsageRow,
} from "./usage.ts";

const row = (minute: string, over: Partial<UsageRow> = {}): UsageRow => ({
  minute,
  commands: 0,
  refusals: 0,
  engineNanos: 0,
  priceLevels: 0,
  restingOrders: 0,
  ...over,
});

test("minuteGrid lists one point per minute boundary, inclusive", () => {
  const grid = minuteGrid(
    new Date("2026-08-28T10:00:00Z"),
    new Date("2026-08-28T10:03:00Z"),
  );
  assert.deepEqual(grid, [
    Date.parse("2026-08-28T10:00:00Z"),
    Date.parse("2026-08-28T10:01:00Z"),
    Date.parse("2026-08-28T10:02:00Z"),
    Date.parse("2026-08-28T10:03:00Z"),
  ]);
});

test("ordersPerSecondSeries divides commands per minute by 60", () => {
  const rows = [row("2026-08-28T10:00:00Z", { commands: 120 })];
  const series = ordersPerSecondSeries(
    rows,
    new Date("2026-08-28T10:00:00Z"),
    new Date("2026-08-28T10:00:00Z"),
  );
  assert.deepEqual(series, [[Date.parse("2026-08-28T10:00:00Z"), 2]]);
});

test("seriesFromRows fills a missing minute with null, not zero", () => {
  const rows = [
    row("2026-08-28T10:00:00Z", { commands: 60 }),
    // 10:01 missing: the cell did not answer that minute's scrape.
    row("2026-08-28T10:02:00Z", { commands: 0 }),
  ];
  const series = seriesFromRows(
    rows,
    new Date("2026-08-28T10:00:00Z"),
    new Date("2026-08-28T10:02:00Z"),
    (r) => r.commands / 60,
  );
  assert.deepEqual(series, [
    [Date.parse("2026-08-28T10:00:00Z"), 1],
    [Date.parse("2026-08-28T10:01:00Z"), null],
    [Date.parse("2026-08-28T10:02:00Z"), 0],
  ]);
});

test("nonNullPoints drops gaps for the Sparkline's continuous line", () => {
  const points = nonNullPoints([
    [1, 5],
    [2, null],
    [3, 7],
  ]);
  assert.deepEqual(points, [
    [1, 5],
    [3, 7],
  ]);
});

test("latestRow picks the row with the greatest minute", () => {
  const rows = [
    row("2026-08-28T10:00:00Z", { restingOrders: 1 }),
    row("2026-08-28T10:05:00Z", { restingOrders: 9 }),
    row("2026-08-28T10:02:00Z", { restingOrders: 3 }),
  ];
  assert.equal(latestRow(rows)?.restingOrders, 9);
  assert.equal(latestRow([]), null);
});

test("refusalRate divides refusals by commands across the rows given", () => {
  const rows = [
    row("2026-08-28T10:00:00Z", { commands: 100, refusals: 10 }),
    row("2026-08-28T10:01:00Z", { commands: 100, refusals: 0 }),
  ];
  assert.equal(refusalRate(rows), 0.05);
});

test("refusalRate with zero commands is null, not a 0% rate", () => {
  assert.equal(refusalRate([]), null);
  assert.equal(
    refusalRate([row("2026-08-28T10:00:00Z", { commands: 0, refusals: 0 })]),
    null,
  );
});

test("engineSecondsSum sums nanoseconds across rows into seconds", () => {
  const rows = [
    row("2026-08-28T10:00:00Z", { engineNanos: 1_500_000_000 }),
    row("2026-08-28T10:01:00Z", { engineNanos: 500_000_000 }),
  ];
  assert.equal(engineSecondsSum(rows), 2);
});

test("capLevel colours warn at and above 80% of cap, ok below", () => {
  assert.equal(capLevel(79, 100), "ok");
  assert.equal(capLevel(80, 100), "warn");
  assert.equal(capLevel(100, 100), "warn");
  assert.equal(capLevel(0, 100), "ok");
});

test("capLevel is null with no reading or an uncapped (0) preset", () => {
  assert.equal(capLevel(null, 100), null);
  assert.equal(capLevel(50, 0), null);
  assert.equal(capLevel(50, -1), null);
});
