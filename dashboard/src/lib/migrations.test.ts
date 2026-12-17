// Run with: npm test (node --test, type stripping, no runner to install).

import assert from "node:assert/strict";
import { test } from "node:test";
import {
  confirmationMatches,
  formatHaltDuration,
  shapeSteps,
} from "./migrations.ts";

test("confirmationMatches requires the exact environment id", () => {
  assert.equal(confirmationMatches("env_abc", "env_abc"), true);
  assert.equal(confirmationMatches("env_abc", "env_ab"), false);
  assert.equal(confirmationMatches("env_abc", "env_abcx"), false);
  assert.equal(confirmationMatches("env_abc", "ENV_ABC"), false);
});

test("confirmationMatches trims only surrounding whitespace", () => {
  assert.equal(confirmationMatches("env_abc", "  env_abc  "), true);
  assert.equal(confirmationMatches("env_abc", "env abc"), false);
});

test("confirmationMatches never matches an empty environment id", () => {
  assert.equal(confirmationMatches("", ""), false);
  assert.equal(confirmationMatches("", "anything"), false);
});

test("formatHaltDuration renders '-' for null, undefined and zero", () => {
  assert.equal(formatHaltDuration(null), "-");
  assert.equal(formatHaltDuration(undefined), "-");
  assert.equal(formatHaltDuration(0), "-");
  assert.equal(formatHaltDuration(-5), "-");
});

test("formatHaltDuration renders sub-second durations in milliseconds", () => {
  assert.equal(formatHaltDuration(1), "1ms");
  assert.equal(formatHaltDuration(340), "340ms");
  assert.equal(formatHaltDuration(999), "999ms");
});

test("formatHaltDuration renders sub-minute durations in seconds", () => {
  assert.equal(formatHaltDuration(1000), "1.0s");
  assert.equal(formatHaltDuration(1234), "1.2s");
  assert.equal(formatHaltDuration(59_999), "60.0s");
});

test("formatHaltDuration renders minute-plus durations as m/s", () => {
  assert.equal(formatHaltDuration(65_000), "1m 05s");
  assert.equal(formatHaltDuration(125_400), "2m 05s");
});

test("shapeSteps computes a duration per step from started_at/finished_at", () => {
  const rows = [
    {
      step: "halt",
      startedAt: "2026-08-28T00:00:00.000Z",
      finishedAt: "2026-08-28T00:00:00.500Z",
      ok: true,
      detail: "",
    },
    {
      step: "quiesce",
      startedAt: "2026-08-28T00:00:00.500Z",
      finishedAt: "2026-08-28T00:00:02.500Z",
      ok: true,
      detail: "queued=0",
    },
  ];
  const out = shapeSteps(rows);
  assert.equal(out.length, 2);
  assert.equal(out[0].step, "halt");
  assert.equal(out[0].durationMs, 500);
  assert.equal(out[1].step, "quiesce");
  assert.equal(out[1].durationMs, 2000);
  assert.equal(out[1].detail, "queued=0");
});

test("shapeSteps leaves duration null when a timestamp is missing", () => {
  const out = shapeSteps([
    { step: "halt", startedAt: null, finishedAt: null, ok: false, detail: "unreachable" },
  ]);
  assert.equal(out[0].durationMs, null);
  assert.equal(out[0].ok, false);
});

test("shapeSteps leaves duration null on an unparseable or backwards timestamp pair", () => {
  const out = shapeSteps([
    { step: "halt", startedAt: "not-a-date", finishedAt: "also-not-a-date", ok: true, detail: "" },
    {
      step: "quiesce",
      startedAt: "2026-08-28T00:00:02.000Z",
      finishedAt: "2026-08-28T00:00:01.000Z",
      ok: true,
      detail: "",
    },
  ]);
  assert.equal(out[0].durationMs, null);
  assert.equal(out[1].durationMs, null);
});

test("shapeSteps preserves input order and does not invent missing steps", () => {
  const out = shapeSteps([
    { step: "halt", startedAt: null, finishedAt: null, ok: true, detail: "" },
    { step: "quiesce", startedAt: null, finishedAt: null, ok: false, detail: "timed out" },
  ]);
  assert.deepEqual(
    out.map((s) => s.step),
    ["halt", "quiesce"],
  );
});
