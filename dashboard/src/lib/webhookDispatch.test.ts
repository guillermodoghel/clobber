// Run with: npm test (node --test, type stripping, no runner to install).

import assert from "node:assert/strict";
import { test } from "node:test";
import { DISPATCH_STALE_S, dispatchState, webhookDispatch } from "./webhookDispatch.ts";

// Half an hour of gauges, the window statusMetrics uses, as a cell with a live dispatcher and no
// customer registrations publishes them: the deadman is the tick interval, and the two counts are
// real zeroes rather than absences.
const gauges = {
  webhook_dispatch_age_seconds: { value: 2, windowS: 1800 },
  webhook_delivered: { value: 0, windowS: 1800 },
  webhook_gave_up: { value: 0, windowS: 1800 },
};

test("a live dispatcher with nothing to deliver reads operational", () => {
  const d = webhookDispatch(gauges);
  assert.ok(d);
  assert.equal(d.ageS, 2);
  assert.equal(d.delivered, 0);
  assert.equal(dispatchState(d), "operational");
});

test("zero is a reading and absent is not: the counts stay null when the cell does not publish them", () => {
  const d = webhookDispatch({ webhook_dispatch_age_seconds: { value: 2, windowS: 1800 } });
  assert.ok(d);
  assert.equal(d.delivered, null);
  assert.equal(d.gaveUp, null);
});

test("no deadman means no row at all, rather than a row that cannot say anything", () => {
  assert.equal(webhookDispatch({}), null);
  assert.equal(webhookDispatch({ webhook_delivered: { value: 12, windowS: 1800 } }), null);
});

test("a dispatcher that stopped completing passes is degraded", () => {
  const stopped = webhookDispatch({
    ...gauges,
    webhook_dispatch_age_seconds: { value: DISPATCH_STALE_S + 1, windowS: 1800 },
  });
  assert.ok(stopped);
  assert.equal(dispatchState(stopped), "degraded");
});

// A dead customer endpoint is not our outage. Give-ups are what the contract promises at the end
// of the retry window, and they are a monotone count that only a restart clears, so a page that
// went red on one would stay red for days over somebody else's server.
test("give-ups are reported but never turn the system red", () => {
  const d = webhookDispatch({ ...gauges, webhook_gave_up: { value: 4, windowS: 1800 } });
  assert.ok(d);
  assert.equal(d.gaveUp, 4);
  assert.equal(dispatchState(d), "operational");
});
