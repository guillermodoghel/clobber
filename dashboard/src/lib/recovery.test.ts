// Run with: npm test (node --test, type stripping, no runner to install).

import assert from "node:assert/strict";
import { test } from "node:test";
import { formatSeconds, recoveryPoint } from "./recovery.ts";

// Half an hour of gauges, the window statusMetrics uses, at the rate sandbox-1 was actually
// writing on 2026-08-30: 10,479 commands in 1,800 s, 5.8 a second.
const gauges = {
  journal_seq: { value: 17_086_055, windowS: 1800 },
  journal_seq_first: { value: 17_075_576, windowS: 1800 },
  shipped_seq: { value: 17_086_019, windowS: 1800 },
  ship_lag_commands: { value: 31, windowS: 1800 },
};

test("the peak gauge is the number, not the subtraction of the two watermarks", () => {
  const rp = recoveryPoint(gauges);
  assert.ok(rp);
  assert.equal(rp.commands, 31); // not 36, which is what the watermarks happen to say
  assert.equal(rp.peak, true);
  assert.equal(rp.windowS, 1800);
});

test("commands become seconds at the rate the journal itself moved", () => {
  const rp = recoveryPoint(gauges);
  assert.ok(rp?.seconds);
  // 31 commands over 5.822 commands/s, which is a shade over one 5 s shipping cadence.
  assert.ok(rp.seconds > 5 && rp.seconds < 5.5, `got ${rp.seconds}`);
});

test("without the peak gauge it falls back to the watermarks, and says it is not a peak", () => {
  const { ship_lag_commands: _peak, ...rest } = gauges;
  const rp = recoveryPoint(rest);
  assert.ok(rp);
  assert.equal(rp.commands, 36);
  assert.equal(rp.peak, false);
});

test("a cell that wrote nothing in the window gets no seconds rather than a divide by zero", () => {
  const rp = recoveryPoint({
    ...gauges,
    journal_seq_first: { value: 17_086_055, windowS: 1800 },
  });
  assert.ok(rp);
  assert.equal(rp.commands, 31);
  assert.equal(rp.seconds, null);
});

test("no lag reading at all leaves the tile off the page", () => {
  assert.equal(recoveryPoint({}), null);
  assert.equal(recoveryPoint({ journal_seq: { value: 10, windowS: 1800 } }), null);
});

test("watermarks that disagree about which is ahead are not a negative recovery point", () => {
  const rp = recoveryPoint({
    journal_seq: { value: 100, windowS: 1800 },
    shipped_seq: { value: 140, windowS: 1800 },
  });
  assert.equal(rp, null);
});

test("seconds are rounded at the scale they are read", () => {
  assert.equal(formatSeconds(5.234), "5.2 s");
  assert.equal(formatSeconds(0.04), "0.0 s");
  assert.equal(formatSeconds(9.99), "10.0 s");
  assert.equal(formatSeconds(12.4), "12 s");
  assert.equal(formatSeconds(618), "618 s");
});
