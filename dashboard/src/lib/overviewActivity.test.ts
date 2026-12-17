// Run with: npm test (node --test, type stripping, no runner to install).

import assert from "node:assert/strict";
import { test } from "node:test";
import { activityHeadline } from "./overviewActivity.ts";
import { readActivity, metricsReading } from "./simActivity.ts";

const NOW = new Date("2026-09-02T12:00:00Z");

test("activityHeadline: no reading at all says why, not a dash", () => {
  const said = activityHeadline(null, NOW);
  assert.equal(said.tone, "quiet");
  assert.match(said.text, /No reading/);
});

test("activityHeadline: trading now, usage source", () => {
  const reading = readActivity([
    { minute: "2026-09-02T11:59:00Z", commands: 30, refusals: 0, engineNanos: 0, priceLevels: 4, restingOrders: 2 },
  ]);
  const said = activityHeadline(reading, NOW);
  assert.equal(said.tone, "live");
  assert.match(said.text, /^Trading now:/);
  assert.match(said.text, /0\.5 commands\/s/);
});

test("activityHeadline: trading now, metrics fallback source", () => {
  const reading = metricsReading(3.2, NOW);
  const said = activityHeadline(reading, NOW);
  assert.equal(said.tone, "live");
  assert.match(said.text, /measured now/);
});

test("activityHeadline: control plane wrote nothing for the window", () => {
  const reading = readActivity([]);
  const said = activityHeadline(reading, NOW);
  assert.equal(said.tone, "quiet");
  assert.match(said.text, /wrote no usage minute/);
});

test("activityHeadline: fresh reading, no trades in the window", () => {
  const reading = readActivity([
    { minute: "2026-09-02T11:59:00Z", commands: 0, refusals: 0, engineNanos: 0, priceLevels: 0, restingOrders: 0 },
  ]);
  const said = activityHeadline(reading, NOW);
  assert.equal(said.tone, "quiet");
  assert.match(said.text, /Nothing has traded here in the last hour/);
});

test("activityHeadline: stale reading warns instead of claiming quiet", () => {
  const reading = readActivity([
    { minute: "2026-09-02T11:50:00Z", commands: 0, refusals: 0, engineNanos: 0, priceLevels: 0, restingOrders: 0 },
  ]);
  const said = activityHeadline(reading, NOW);
  assert.equal(said.tone, "warn");
  assert.match(said.text, /stale/);
});
