// Run with: npm test (node --test, type stripping, no runner to install).

import assert from "node:assert/strict";
import { test } from "node:test";
import {
  capsSummary,
  isLimitPreset,
  planSummary,
  planUseLabel,
  limitsToViewModel,
  LIMIT_PRESETS,
  PRESET_VALUES_FOR_TEST,
} from "./limits.ts";

test("isLimitPreset accepts only the three named presets", () => {
  assert.equal(isLimitPreset("sandbox"), true);
  assert.equal(isLimitPreset("basic"), true);
  assert.equal(isLimitPreset("pro"), true);
  assert.equal(isLimitPreset("free"), false);
  assert.equal(isLimitPreset(""), false);
  assert.equal(isLimitPreset(undefined), false);
  assert.equal(isLimitPreset(3), false);
});

// The engine accepts these two forever as aliases, but the dashboard does not
// offer them: they are the pre 2026-09-06 names, and it was exactly a stale
// name carrying stale numbers that made the picker lie.
test("isLimitPreset does not accept the retired plan names", () => {
  assert.equal(isLimitPreset("production"), false);
  assert.equal(isLimitPreset("dedicated"), false);
});

test("LIMIT_PRESETS names exactly the three presets, in order", () => {
  assert.deepEqual(LIMIT_PRESETS, ["sandbox", "basic", "pro"]);
});

test("limitsToViewModel recognizes the sandbox preset's numbers", () => {
  const vm = limitsToViewModel({
    max_markets: 20,
    max_accounts: 1_000,
    max_open_orders: 5_000,
    max_open_orders_per_market: 2_000,
  });
  assert.equal(vm.preset, "sandbox");
  assert.equal(vm.maxMarkets, 20);
  assert.equal(vm.maxAccounts, 1_000);
  assert.equal(vm.maxOpenOrders, 5_000);
  assert.equal(vm.maxOpenOrdersPerMarket, 2_000);
});

test("limitsToViewModel recognizes the basic preset's numbers", () => {
  const vm = limitsToViewModel({
    max_markets: 1_000,
    max_accounts: 250_000,
    max_open_orders: 500_000,
    max_open_orders_per_market: 250_000,
  });
  assert.equal(vm.preset, "basic");
});

test("limitsToViewModel recognizes the pro preset's numbers", () => {
  const vm = limitsToViewModel({
    max_markets: 8_000,
    max_accounts: 2_000_000,
    max_open_orders: 4_000_000,
    max_open_orders_per_market: 2_000_000,
  });
  assert.equal(vm.preset, "pro");
});

// The live tenants this regression actually produced: every environment on the
// engine's defaultLimits (Basic) read back as "custom" while the mirror still
// held the pre 2026-09-06 numbers, and the picker's "no cap" option was Pro.
test("the caps a real tenant carries are not read as custom", () => {
  assert.equal(
    limitsToViewModel({
      max_markets: 1_000,
      max_accounts: 250_000,
      max_open_orders: 500_000,
      max_open_orders_per_market: 250_000,
    }).preset,
    "basic",
  );
});

// No plan is the zero value any more (engine/limits.go: a plan with no cap
// has no circuit breaker). Zero is still the decode default of a tenant that
// predates limits, and it reads as custom with "no cap" per row rather than
// being dressed up as a plan.
test("limitsToViewModel reads the all-zero uncapped tenant as custom", () => {
  const vm = limitsToViewModel({
    max_markets: 0,
    max_accounts: 0,
    max_open_orders: 0,
    max_open_orders_per_market: 0,
  });
  assert.equal(vm.preset, "custom");
});

test("limitsToViewModel reads a hand-set cap as custom", () => {
  const vm = limitsToViewModel({
    max_markets: 42,
    max_accounts: 1_000,
    max_open_orders: 5_000,
    max_open_orders_per_market: 2_000,
  });
  assert.equal(vm.preset, "custom");
  assert.equal(vm.maxMarkets, 42);
});

test("limitsToViewModel does not confuse a partial match with a preset", () => {
  // Same open-orders numbers as sandbox, but markets and accounts differ.
  const vm = limitsToViewModel({
    max_markets: 20,
    max_accounts: 1_000,
    max_open_orders: 5_000,
    max_open_orders_per_market: 2_500,
  });
  assert.equal(vm.preset, "custom");
});

test("planSummary carries the plan's name and one row per cap", () => {
  const raw = {
    max_markets: 1_000,
    max_accounts: 250_000,
    max_open_orders: 500_000,
    max_open_orders_per_market: 250_000,
  };
  const s = planSummary(raw, { openOrders: 8, markets: 34, accounts: 214 });
  assert.equal(s.preset, "basic");
  assert.deepEqual(
    s.rows.map((r) => r.label),
    ["Open orders", "Markets", "Accounts"],
  );
  assert.equal(s.rows[1].fraction, 34 / 1_000);
});

test("planSummary never divides by a cap that does not exist", () => {
  // engine/limits.go's zero value: no cap at all, which no plan is any more
  // but a tenant predating limits still can be.
  const raw = {
    max_markets: 0,
    max_accounts: 0,
    max_open_orders: 0,
    max_open_orders_per_market: 0,
  };
  const s = planSummary(raw, { openOrders: 12, markets: 3, accounts: 1 });
  assert.equal(s.preset, "custom");
  for (const r of s.rows) assert.equal(r.fraction, null);
  assert.equal(planUseLabel(s.rows[0]), "12 / no cap");
});

test("planUseLabel says which half is missing instead of showing a zero", () => {
  assert.equal(
    planUseLabel({ label: "Open orders", used: null, limit: 50_000, fraction: null }),
    "no reading / 50,000",
  );
  assert.equal(
    planUseLabel({ label: "Markets", used: 34, limit: 200, fraction: 34 / 200 }),
    "34 / 200 (17%)",
  );
  // Under one percent is not zero: a cap with something in it says so.
  assert.equal(
    planUseLabel({ label: "Accounts", used: 214, limit: 100_000, fraction: 214 / 100_000 }),
    "214 / 100,000 (<1%)",
  );
  assert.equal(
    planUseLabel({ label: "Accounts", used: 0, limit: 100_000, fraction: 0 }),
    "0 / 100,000 (0%)",
  );
});

// --- the drift test (2026-09-14) ---
//
// PRESET_VALUES is a hand-copied mirror of engine/limits.go, and on 2026-09-06
// the ladder changed there and not here. Nothing failed: the picker went on
// offering "Production (200 markets...)" while the engine applied Basic's
// 1,000, and "Dedicated (no cap)" while the engine applied Pro's real ceiling.
// A mirror with no check is a comment. This reads the Go source and compares
// the numbers, the same way members.test.ts keeps schema.ts and schema.sql
// from drifting apart.
test("PRESET_VALUES matches engine/limits.go", async () => {
  const { readFile } = await import("node:fs/promises");
  const src = await readFile(
    new URL("../../../engine/limits.go", import.meta.url),
    "utf8",
  );

  const capsOf = (name: string): Record<string, number> => {
    const block = new RegExp(`Limits${name} = Limits\\{([^}]*)\\}`).exec(src);
    assert.ok(block, `engine/limits.go has no Limits${name}`);
    const caps: Record<string, number> = {};
    for (const [, field, value] of block[1].matchAll(
      /(Max\w+):\s*([\d_]+),/g,
    )) {
      caps[field] = Number(value.replace(/_/g, ""));
    }
    return caps;
  };

  for (const [preset, goName] of [
    ["sandbox", "Sandbox"],
    ["basic", "Basic"],
    ["pro", "Pro"],
  ] as const) {
    const go = capsOf(goName);
    const vm = limitsToViewModel(PRESET_VALUES_FOR_TEST[preset]);
    assert.equal(vm.maxMarkets, go.MaxMarkets, `${preset} markets`);
    assert.equal(vm.maxAccounts, go.MaxAccounts, `${preset} accounts`);
    assert.equal(vm.maxOpenOrders, go.MaxOpenOrders, `${preset} open orders`);
    assert.equal(
      vm.maxOpenOrdersPerMarket,
      go.MaxOpenOrdersPerMarket,
      `${preset} open orders per market`,
    );
    // And the numbers still resolve back to the preset they came from, which
    // is what the overview reads to say "currently basic".
    assert.equal(vm.preset, preset);
  }
});

// capsSummary is what the operator's tenants table puts behind the preset name
// (CLO-281): the numbers a row actually enforces, in the row's own order.
test("capsSummary spells out the four caps", () => {
  assert.equal(
    capsSummary(PRESET_VALUES_FOR_TEST.sandbox),
    "markets 20, accounts 1,000, open orders 5,000, per market 2,000",
  );
});

// Zero is engine/limits.go's "no cap", not a cap of nothing, and a tenant that
// predates limits can still carry one.
test("capsSummary reads a zero as no cap", () => {
  assert.equal(
    capsSummary({
      max_markets: 0,
      max_accounts: 0,
      max_open_orders: 0,
      max_open_orders_per_market: 0,
    }),
    "markets no cap, accounts no cap, open orders no cap, per market no cap",
  );
});
