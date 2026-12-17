// Run with: npm test (node --test, type stripping, no runner to install).

import assert from "node:assert/strict";
import { test } from "node:test";
import { buildHaltAlerts, classifyHalt } from "./halts.ts";

test("classifyHalt marks a non-halted market open regardless of halt_reason", () => {
  assert.deepEqual(classifyHalt({ status: "open" }), { kind: "open" });
  assert.deepEqual(classifyHalt({ status: "closed", halt_reason: "stale" }), {
    kind: "open",
  });
});

test("classifyHalt reads an empty or absent halt_reason as an operator halt", () => {
  assert.deepEqual(classifyHalt({ status: "halted" }), {
    kind: "operator_halted",
  });
  assert.deepEqual(classifyHalt({ status: "halted", halt_reason: "" }), {
    kind: "operator_halted",
  });
  assert.deepEqual(classifyHalt({ status: "halted", halt_reason: "   " }), {
    kind: "operator_halted",
  });
});

test("classifyHalt reads a non-empty halt_reason as an automatic halt", () => {
  assert.deepEqual(
    classifyHalt({
      status: "halted",
      halt_reason: "circuit_breaker: order rate 12x plan",
    }),
    { kind: "auto_halted", reason: "circuit_breaker: order rate 12x plan" },
  );
});

test("buildHaltAlerts lists only markets currently auto-halted, in order", () => {
  const alerts = buildHaltAlerts([
    { symbol: "OPEN-1", status: "open" },
    { symbol: "OP-HALT", status: "halted" },
    {
      symbol: "AUTO-1",
      status: "halted",
      halt_reason: "circuit_breaker: open order cap hit repeatedly",
    },
    { symbol: "CLOSED-1", status: "closed", halt_reason: "ignored" },
    {
      symbol: "AUTO-2",
      status: "halted",
      halt_reason: "circuit_breaker: order rate 10x plan",
    },
  ]);

  assert.deepEqual(alerts, [
    {
      symbol: "AUTO-1",
      reason: "circuit_breaker: open order cap hit repeatedly",
    },
    { symbol: "AUTO-2", reason: "circuit_breaker: order rate 10x plan" },
  ]);
});

test("buildHaltAlerts returns an empty list when nothing is auto-halted", () => {
  assert.deepEqual(
    buildHaltAlerts([
      { symbol: "OPEN-1", status: "open" },
      { symbol: "OP-HALT", status: "halted", halt_reason: "" },
    ]),
    [],
  );
});
