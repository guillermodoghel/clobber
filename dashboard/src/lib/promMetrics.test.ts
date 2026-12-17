// Run with: npm test (node --test, type stripping, no runner to install).

import assert from "node:assert/strict";
import { test } from "node:test";
import { parseMetricByKind } from "./promMetrics.ts";

test("parseMetricByKind sums each kind's lines separately for one tenant", () => {
  const text = [
    'clobber_commands_total{tenant="ten_a",kind="place_order"} 10',
    'clobber_commands_total{tenant="ten_a",kind="place_order"} 5',
    'clobber_commands_total{tenant="ten_a",kind="cancel_order"} 3',
    'clobber_commands_total{tenant="ten_b",kind="place_order"} 100',
  ].join("\n");
  const result = parseMetricByKind(text, "clobber_commands_total", "ten_a");
  assert.deepEqual(
    result.sort((a, b) => a.kind.localeCompare(b.kind)),
    [
      { kind: "cancel_order", count: 3 },
      { kind: "place_order", count: 15 },
    ],
  );
});

test("parseMetricByKind never lets a tenant prefix match a longer tenant id", () => {
  const text = [
    'clobber_commands_total{tenant="ten_a",kind="place_order"} 7',
    'clobber_commands_total{tenant="ten_abc",kind="place_order"} 99',
  ].join("\n");
  const result = parseMetricByKind(text, "clobber_commands_total", "ten_a");
  assert.deepEqual(result, [{ kind: "place_order", count: 7 }]);
});

test("parseMetricByKind returns an empty list when the tenant has no lines", () => {
  const text = 'clobber_commands_total{tenant="ten_b",kind="place_order"} 5';
  assert.deepEqual(
    parseMetricByKind(text, "clobber_commands_total", "ten_a"),
    [],
  );
});

test("parseMetricByKind labels a line with no kind label as unlabelled", () => {
  const text = 'clobber_commands_total{tenant="ten_a"} 4';
  assert.deepEqual(
    parseMetricByKind(text, "clobber_commands_total", "ten_a"),
    [{ kind: "unlabelled", count: 4 }],
  );
});
