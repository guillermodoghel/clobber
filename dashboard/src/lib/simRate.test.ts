// Run with: npm test (node --test, type stripping, no runner to install).

import assert from "node:assert/strict";
import { test } from "node:test";
import {
  DEFAULT_SIM_RATE,
  FLOW_RATE_PRESETS,
  MAX_SIM_RATE,
  MIN_SIM_RATE,
  RATE_PRESETS,
  asCount,
  commandsLabel,
  describeRate,
  estimateCommands,
  isSimMode,
  parseSimMode,
  presetsFor,
  simTarget,
  toRate,
  unitsFor,
  validateRate,
} from "./simRate.ts";

test("a count and a unit become arrivals per second", () => {
  assert.equal(toRate(3, "second"), 3);
  assert.equal(toRate(30, "minute"), 0.5);
  assert.equal(toRate(6, "day"), 6 / 86400);
});

test("a rate reads in the unit where it is at least one", () => {
  assert.deepEqual(asCount(2), { n: 2, unit: "second" });
  assert.deepEqual(asCount(0.5), { n: 30, unit: "minute" });
  assert.deepEqual(asCount(10 / 3600), { n: 10, unit: "hour" });
  assert.deepEqual(asCount(1 / 86400), { n: 1, unit: "day" });
});

test("null reads as the fleet's default", () => {
  assert.equal(describeRate(null), describeRate(DEFAULT_SIM_RATE));
  assert.equal(describeRate(6 / 86400), "6 a day per market");
});

test("the bounds are once a day and the fleet's ceiling", () => {
  assert.equal(validateRate(MIN_SIM_RATE), null);
  assert.equal(validateRate(toRate(1, "day")), null);
  assert.equal(validateRate(MAX_SIM_RATE), null);
  assert.match(validateRate(MIN_SIM_RATE / 2) ?? "", /once a day/);
  assert.match(validateRate(MAX_SIM_RATE * 2) ?? "", /fastest/);
  assert.match(validateRate(0) ?? "", /positive/);
  assert.match(validateRate(Number.NaN) ?? "", /positive/);
});

test("every preset is inside the bounds", () => {
  for (const p of RATE_PRESETS) assert.equal(validateRate(p.rate), null, p.label);
});

// CLO-286: the mode, and what the same number counts in it.
test("a missing or unknown mode is maker_taker", () => {
  assert.equal(parseSimMode(null), "maker_taker");
  assert.equal(parseSimMode("maker_taker"), "maker_taker");
  assert.equal(parseSimMode("market_maker"), "maker_taker");
  assert.equal(parseSimMode("flow"), "flow");
  assert.equal(isSimMode("flow"), true);
  assert.equal(isSimMode("nonsense"), false);
});

test("a targets entry carries only what the environment set", () => {
  assert.deepEqual(simTarget("env_a", "ck_test_a", null, null), { env: "env_a", key: "ck_test_a" });
  assert.deepEqual(simTarget("env_b", "ck_test_b", 0.25, "maker_taker"), {
    env: "env_b",
    key: "ck_test_b",
    rate: 0.25,
  });
  assert.deepEqual(simTarget("env_c", "ck_test_c", 2, "flow"), {
    env: "env_c",
    key: "ck_test_c",
    rate: 2,
    mode: "flow",
  });
});

test("in flow mode the pace reads per minute across the environment", () => {
  assert.equal(describeRate(null, "flow"), "30 actions a minute across the environment");
  assert.equal(describeRate(3, "flow"), "180 actions a minute across the environment");
  assert.equal(describeRate(1 / 60, "flow"), "1 action a minute across the environment");
  assert.equal(describeRate(10 / 3600, "flow"), "10 actions an hour across the environment");
  assert.equal(describeRate(6 / 86400, "flow"), "6 actions a day across the environment");
  // The default mode reads exactly as it did.
  assert.equal(describeRate(0.5), "30 a minute per market");
  assert.equal(describeRate(0.5, "maker_taker"), "30 a minute per market");
});

test("flow validates against the same bounds, said across the environment", () => {
  assert.equal(validateRate(MAX_SIM_RATE, "flow"), null);
  assert.match(validateRate(MAX_SIM_RATE * 2, "flow") ?? "", /180 a minute across the environment/);
  assert.match(validateRate(MIN_SIM_RATE / 2, "flow") ?? "", /once a day across the environment/);
  for (const p of FLOW_RATE_PRESETS) assert.equal(validateRate(p.rate, "flow"), null, p.label);
  assert.deepEqual(unitsFor("flow"), ["minute", "hour", "day"]);
  assert.equal(presetsFor("maker_taker"), RATE_PRESETS);
});

test("estimateCommands: maker_taker at the default is a taker order plus 11 commands per 2 s requote, per market", () => {
  const e = estimateCommands(null, "maker_taker", 3);
  assert.equal(e.perMarket, 0.5 + 5.5);
  assert.equal(e.perSecond, 18);
  assert.equal(e.budgetBound, false);
});

test("estimateCommands: past a handful of markets the fleet's request budget binds", () => {
  const e = estimateCommands(null, "maker_taker", 20);
  assert.equal(e.budgetBound, true);
  // 20 markets would want 40 requests a second; the budget leaves 7.24.
  assert.ok(Math.abs((e.perSecond ?? 0) - 20 * 6 * (7.24 / 40)) < 1e-9);
});

test("estimateCommands: a slow maker_taker requotes in proportion, never slower than 15 minutes", () => {
  const hourly = estimateCommands(1 / 3600, "maker_taker", 1);
  assert.ok(Math.abs((hourly.perMarket ?? 0) - (1 / 3600 + 11 / 900)) < 1e-12);
  const tenAMinute = estimateCommands(10 / 60, "maker_taker", 1);
  assert.ok(Math.abs((tenAMinute.perMarket ?? 0) - (10 / 60 + 11 * (10 / 60))) < 1e-12);
});

test("estimateCommands: maker_taker without a market count says per market only", () => {
  const e = estimateCommands(1, "maker_taker", null);
  assert.equal(e.perSecond, null);
  assert.equal(e.perMarket, 1 + 5.5);
});

test("estimateCommands: flow is one command per action across the environment", () => {
  assert.equal(estimateCommands(null, "flow", 400).perSecond, 0.5);
  assert.equal(estimateCommands(3, "flow", null).perSecond, 3);
});

test("commandsLabel rounds like a status line and never flattens a slow pace to zero", () => {
  assert.equal(commandsLabel(18), "~18 commands/s");
  assert.equal(commandsLabel(6), "~6 commands/s");
  assert.equal(commandsLabel(1.25), "~1.3 commands/s");
  assert.equal(commandsLabel(0.5), "~0.5 commands/s");
  assert.equal(commandsLabel(0.0167), "~0.02 commands/s");
  assert.equal(commandsLabel(1 / 86400), "under 0.01 commands/s");
  assert.equal(commandsLabel(0), "0 commands/s");
});
