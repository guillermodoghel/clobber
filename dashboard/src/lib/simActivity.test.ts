// Run with: npm test (node --test, type stripping, no runner to install).

import assert from "node:assert/strict";
import { test } from "node:test";
import {
  ACTIVE_WINDOW_MS,
  agoLabel,
  describeSimState,
  elapsedLabel,
  FLEET_GRACE_MS,
  isTradingNow,
  isUsageFresh,
  metricsReading,
  needsDoubleBotsWarning,
  pickReading,
  rateLabel,
  readActivity,
  simState,
} from "./simActivity.ts";
import type { UsageRow } from "./usage.ts";

const NOW = new Date("2026-09-02T18:00:00Z");

// A usage minute, offset from NOW, with the only field this module reads.
function minute(minutesAgo: number, commands: number): UsageRow {
  const t = new Date(NOW.getTime() - minutesAgo * 60_000);
  t.setUTCSeconds(0, 0);
  return {
    minute: t.toISOString(),
    commands,
    refusals: 0,
    engineNanos: 0,
    priceLevels: 0,
    restingOrders: 0,
  };
}

test("readActivity averages over the minutes that have a reading, not over the window", () => {
  // Two minutes answered, 60 commands each: 1/s. The other 58 minutes of the
  // hour were never written, and must not drag the average to zero.
  const reading = readActivity([minute(1, 60), minute(2, 60)]);
  assert.equal(reading.perSecond, 1);
  assert.equal(reading.lastActive, minute(1, 60).minute);
});

test("readActivity reports no rate at all when the control plane wrote nothing", () => {
  assert.deepEqual(readActivity([]), {
    perSecond: null,
    lastActive: null,
    lastReading: null,
    source: "usage",
  });
});

test("readActivity counts an answered but idle minute as a reading of zero", () => {
  const reading = readActivity([minute(1, 0), minute(2, 0)]);
  assert.equal(reading.perSecond, 0);
  assert.equal(reading.lastActive, null);
});

test("readActivity ignores a minute whose timestamp does not parse", () => {
  const rows = [minute(1, 60), { ...minute(2, 600), minute: "not a date" }];
  const reading = readActivity(rows);
  assert.equal(reading.perSecond, 1);
  assert.equal(reading.lastActive, minute(1, 60).minute);
});

test("on plus traffic is the state that was always claimed", () => {
  const state = simState({
    enabled: true,
    reading: readActivity([minute(1, 480)]),
    since: new Date(NOW.getTime() - 3 * 60 * 60_000),
    now: NOW,
  });
  assert.equal(state.kind, "on_trading");
  assert.equal(state.perSecond, 8);
});

test("a request younger than the fleet's grace is waiting, not stalled", () => {
  const state = simState({
    enabled: true,
    reading: readActivity([minute(1, 0)]),
    since: new Date(NOW.getTime() - 30_000),
    now: NOW,
  });
  assert.equal(state.kind, "on_waiting");
  assert.equal(state.requestedForMs, 30_000);
  assert.match(describeSimState(state, NOW).text, /fleet polls every minute/);
});

test("a request older than the grace with no traffic is the fleet not serving it", () => {
  const state = simState({
    enabled: true,
    reading: readActivity([minute(1, 0), minute(2, 0)]),
    since: new Date(NOW.getTime() - FLEET_GRACE_MS - 1_000),
    now: NOW,
  });
  assert.equal(state.kind, "on_stalled");
  assert.equal(describeSimState(state, NOW).tone, "warn");
});

test("an on row with no timestamp is old, not fresh", () => {
  // simulate_activity_since arrived on 2026-09-02; rows that predate it were
  // turned on long ago, so silence there is a stall, never "wait a minute".
  const state = simState({
    enabled: true,
    reading: readActivity([minute(1, 0)]),
    since: null,
    now: NOW,
  });
  assert.equal(state.kind, "on_stalled");
  assert.equal(state.requestedForMs, null);
});

test("off plus traffic is the demo tenant: animated from outside the fleet", () => {
  const state = simState({
    enabled: false,
    reading: readActivity([minute(1, 120), minute(2, 120)]),
    since: null,
    now: NOW,
  });
  assert.equal(state.kind, "off_trading");
  const said = describeSimState(state, NOW);
  // A notice, not a warning: the demo tenant lives in this state on purpose.
  assert.equal(said.tone, "notice");
  assert.match(said.text, /Off, and trading anyway: 2\.0 commands\/s/);
  assert.match(said.text, /outside the fleet/);
});

test("traffic older than the active window is history, not a live book", () => {
  const state = simState({
    enabled: false,
    reading: readActivity([minute(ACTIVE_WINDOW_MS / 60_000 + 5, 600)]),
    since: null,
    now: NOW,
  });
  assert.equal(state.kind, "off_quiet");
});

test("off and quiet says so without inventing a rate", () => {
  const state = simState({ enabled: false, reading: readActivity([]), since: null, now: NOW });
  assert.equal(state.kind, "off_quiet");
  assert.equal(state.perSecond, null);
});

test("a usage call that failed is unknown, never a quiet environment", () => {
  const state = simState({ enabled: false, reading: null, since: null, now: NOW });
  assert.equal(state.kind, "unknown");
  assert.equal(state.source, null);
  assert.match(describeSimState(state, NOW).text, /Neither .* answered/);
});

test("the double bots warning fires only when turning on over traffic nobody requested", () => {
  const offTrading = simState({
    enabled: false,
    reading: readActivity([minute(1, 60)]),
    since: null,
    now: NOW,
  });
  const offQuiet = simState({
    enabled: false,
    reading: readActivity([minute(1, 0)]),
    since: null,
    now: NOW,
  });
  assert.equal(needsDoubleBotsWarning(offTrading, true), true);
  // Turning it OFF over the same traffic is always safe.
  assert.equal(needsDoubleBotsWarning(offTrading, false), false);
  assert.equal(needsDoubleBotsWarning(offQuiet, true), false);
});

test("a usage window whose only minute is old is not the present", () => {
  // env_demo's actual window on 2026-09-02: one minute, 45 minutes old, five
  // commands a deploy issued, over a book that never stopped moving. isTradingNow
  // is what sends the server side for a second opinion instead of publishing this
  // as silence.
  const reading = readActivity([minute(45, 5)]);
  assert.notEqual(reading.perSecond, null);
  assert.equal(isTradingNow(reading, NOW), false);
  assert.equal(isTradingNow(readActivity([minute(1, 5)]), NOW), true);
});

test("freshness is a question about the source, not about the tenant", () => {
  // The demo tenant on 2026-09-02: a five minute old minute written by a
  // deploy, saying 0.1 commands/s over a book doing 5.6. Recent enough to look
  // alive by the trading window, stale enough that the pipeline behind it had
  // stopped, which is what USAGE_FRESH_MS is for.
  const stale = readActivity([minute(5, 5)]);
  assert.equal(isTradingNow(stale, NOW), true);
  assert.equal(isUsageFresh(stale, NOW), false);
  // An idle tenant whose source is writing every minute stays trusted.
  const idleButFresh = readActivity([minute(1, 0)]);
  assert.equal(isTradingNow(idleButFresh, NOW), false);
  assert.equal(isUsageFresh(idleButFresh, NOW), true);
  // And the fallback is fresh by construction: it was sampled just now.
  assert.equal(isUsageFresh(metricsReading(0, NOW), NOW), true);
});

test("the fallback reading dates itself to now, and only when it is above zero", () => {
  const live = metricsReading(4.5, NOW);
  assert.equal(live.source, "metrics");
  assert.equal(live.lastActive, NOW.toISOString());
  assert.equal(metricsReading(0, NOW).lastActive, null);
});

test("a fallback reading is said as a sample, never as an hour of history", () => {
  // env_demo on 2026-09-02: usage minutes empty, the cell's counters climbing.
  // The panel has to report it without claiming an average it never computed.
  const state = simState({
    enabled: false,
    reading: metricsReading(4.5, NOW),
    since: null,
    now: NOW,
  });
  assert.equal(state.kind, "off_trading");
  const said = describeSimState(state, NOW);
  assert.match(said.text, /4\.5 commands\/s measured now/);
  assert.doesNotMatch(said.text, /over the last hour/);
});

test("an absence is dated by its source too, never as an hour the source never saw", () => {
  const usageQuiet = simState({
    enabled: false,
    reading: readActivity([minute(1, 0)]),
    since: null,
    now: NOW,
  });
  const metricsQuiet = simState({
    enabled: false,
    reading: metricsReading(0, NOW),
    since: null,
    now: NOW,
  });
  assert.equal(
    describeSimState(usageQuiet, NOW).text,
    "Off. Nothing has traded here in the last hour.",
  );
  assert.equal(
    describeSimState(metricsQuiet, NOW).text,
    "Off. Nothing is trading here at this moment.",
  );
});

test("the counters outrank usage, including when usage is fresh and false", () => {
  // env_demo at 19:11 UTC on 2026-09-02: the only usage minute in fifteen was
  // the one a blue-green deploy's migration wrote, five commands, while the
  // cell was doing about 340 a minute. Fresh, and off by a factor of sixty.
  const deployMinute = readActivity([minute(2, 5)]);
  const counters = metricsReading(5.7, NOW);
  assert.equal(pickReading(counters, deployMinute, NOW), counters);
  // Usage is what is left when the cell admin is not configured.
  assert.equal(pickReading(null, deployMinute, NOW), deployMinute);
  assert.equal(pickReading(null, null, NOW), null);
});

test("a silent sample does not call a slow crowd stalled", () => {
  // env_reservas on 2026-09-27: a flow crowd at 30 actions a minute, whose
  // 800 ms counter sample came back empty on most renders.
  const silent = metricsReading(0, NOW);
  const slowCrowd = readActivity([minute(1, 40), minute(2, 25), minute(3, 31)]);
  const reading = pickReading(silent, slowCrowd, NOW);
  assert.equal(reading, slowCrowd);
  const state = simState({ enabled: true, reading, since: minute(90, 0).minute, now: NOW });
  assert.equal(state.kind, "on_trading");
  assert.equal(describeSimState(state, NOW).tone, "live");

  // Usage whose last command is older than the active window does not
  // overrule the counters: the zero stands, and so does the warning.
  const longAgo = readActivity([minute(ACTIVE_WINDOW_MS / 60_000 + 5, 600)]);
  assert.equal(pickReading(silent, longAgo, NOW), silent);
  // Nor does an idle hour, or a missing one.
  assert.equal(pickReading(silent, readActivity([minute(1, 0)]), NOW), silent);
  assert.equal(pickReading(silent, null, NOW), silent);
});

test("rateLabel never turns an absent reading into a zero", () => {
  assert.equal(rateLabel(null), "no reading");
  assert.equal(rateLabel(0), "0.0 commands/s");
  assert.equal(rateLabel(8.25), "8.3 commands/s");
});

test("agoLabel and elapsedLabel are coarse and agree with each other", () => {
  assert.equal(agoLabel(new Date(NOW.getTime() - 10_000), NOW), "just now");
  assert.equal(agoLabel(new Date(NOW.getTime() - 120_000), NOW), "2 minutes ago");
  assert.equal(agoLabel(new Date(NOW.getTime() - 3 * 60 * 60_000), NOW), "3 hours ago");
  assert.equal(agoLabel(new Date(NOW.getTime() - 50 * 60 * 60_000), NOW), "2 days ago");
  assert.equal(agoLabel(null, NOW), "at an unknown time");
  assert.equal(elapsedLabel(60 * 60_000), "an hour ago");
});
