// Run with: npm test (node --test, type stripping, no runner to install).
//
// These cases exist because the page shipped three false Down rows on 2026-09-07 and nothing
// caught it: the interpretation of a probe's answer was welded to the fetch, so it was never
// exercised. The two health shapes below are copied from real responses.

import assert from "node:assert/strict";
import { test } from "node:test";
import { readFeed, readHealth, readUnauthenticated } from "./statusReadings.ts";

// What api-sandbox.clobberhq.com actually answers: the router's own health, no status field.
const ROUTER_BODY = JSON.stringify({
  version: 1894,
  cell_count: 1,
  migrating: 0,
  last_refresh_age_seconds: 18271.05,
  build: { sha: "09a28672", built_at: "2026-09-07T00:14:04Z", dirty: false },
});

// What the cell answers on its own listener.
const CELL_BODY = JSON.stringify({
  status: "ok",
  engine: true,
  journal: true,
  halted: false,
  uptime_s: 4210,
});

const REFUSAL = JSON.stringify({
  error: { code: "invalid_api_key", message: "Provide a valid API key", request_id: "req_1" },
});

test("the router's health is a healthy answer, not a missing status field", () => {
  const { reading, health } = readHealth(200, ROUTER_BODY, 12);
  assert.equal(reading, null, "a router serving a table is not a failure");
  assert.equal(health?.kind, "router");
});

test("the cell's health is still read as the cell's", () => {
  const { reading, health } = readHealth(200, CELL_BODY, 12);
  assert.equal(reading, null);
  assert.equal(health?.kind, "cell");
});

test("a cell that reports a status other than ok is down", () => {
  const { reading } = readHealth(200, JSON.stringify({ status: "halted" }), 12);
  assert.equal(reading?.state, "down");
  assert.match(reading!.detail, /"halted"/);
});

test("a router with no cells in its table routes nothing", () => {
  const { reading } = readHealth(200, JSON.stringify({ version: 3, cell_count: 0 }), 12);
  assert.equal(reading?.state, "down");
});

test("an unrecognised body says so rather than guessing", () => {
  const { reading, health } = readHealth(200, JSON.stringify({ hello: "world" }), 12);
  assert.equal(reading?.state, "down");
  assert.match(reading!.detail, /does not recognise/);
  assert.equal(health, null);
});

test("a non-200 and a non-JSON body are both down", () => {
  assert.equal(readHealth(503, "", 12).reading?.state, "down");
  assert.equal(readHealth(200, "<html>", 12).reading?.state, "down");
});

test("the unauthenticated read must be a 401 carrying the documented code", () => {
  assert.equal(readUnauthenticated(401, REFUSAL, 9), null);
  assert.equal(readUnauthenticated(200, "[]", 9)?.state, "down");
  assert.equal(
    readUnauthenticated(401, JSON.stringify({ error: { code: "forbidden" } }), 9)?.state,
    "down",
  );
});

test("the feed is up on 426 from the cell and on the router's documented 401", () => {
  assert.equal(readFeed(426, "", 5).state, "operational");
  assert.equal(readFeed(401, REFUSAL, 5).state, "operational");
});

test("the feed refusing with an undocumented code is a real failure", () => {
  assert.equal(readFeed(401, JSON.stringify({ error: { code: "nope" } }), 5).state, "down");
  assert.equal(readFeed(500, "boom", 5).state, "down");
  assert.equal(readFeed(null, "timed out", 5).state, "down");
});
