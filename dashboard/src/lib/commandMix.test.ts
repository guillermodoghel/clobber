// Run with: npm test (node --test, type stripping, no runner to install).

import assert from "node:assert/strict";
import { test } from "node:test";
import { commandMix } from "./commandMix.ts";

test("commandMix returns null when every count is zero or the input is empty", () => {
  assert.equal(commandMix([]), null);
  assert.equal(
    commandMix([
      { kind: "place_order", count: 0 },
      { kind: "cancel_order", count: 0 },
    ]),
    null,
  );
});

test("commandMix shares add to 1 and sort by count descending", () => {
  const rows = commandMix([
    { kind: "place_order", count: 6 },
    { kind: "cancel_order", count: 3 },
    { kind: "cancel_all", count: 1 },
  ]);
  assert.ok(rows);
  assert.deepEqual(
    rows!.map((r) => r.kind),
    ["place_order", "cancel_order", "cancel_all"],
  );
  const sum = rows!.reduce((s, r) => s + r.share, 0);
  assert.ok(Math.abs(sum - 1) < 1e-9);
  assert.equal(rows![0].share, 0.6);
});

test("commandMix collapses everything past the top rows into one other row", () => {
  const rows = commandMix([
    { kind: "a", count: 10 },
    { kind: "b", count: 9 },
    { kind: "c", count: 8 },
    { kind: "d", count: 7 },
    { kind: "e", count: 6 },
    { kind: "f", count: 5 },
  ]);
  assert.ok(rows);
  assert.equal(rows!.length, 5); // 4 head rows + 1 other
  assert.equal(rows![4].kind, "other");
  assert.equal(rows![4].count, 6 + 5);
});

test("commandMix ignores negative counts (a scrape ordering glitch)", () => {
  const rows = commandMix([
    { kind: "place_order", count: 4 },
    { kind: "cancel_order", count: -1 },
  ]);
  assert.deepEqual(rows, [{ kind: "place_order", count: 4, share: 1 }]);
});
