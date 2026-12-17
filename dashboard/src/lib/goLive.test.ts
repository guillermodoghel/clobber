// Run with: npm test (node --test, type stripping, no runner to install).

import assert from "node:assert/strict";
import { test } from "node:test";
import {
  GO_LIVE_CHOICES,
  goLiveMigrationSQL,
  labelFor,
  readRequest,
} from "./goLive.ts";

test("the two fields a reply cannot happen without are required", () => {
  const noBuilding = readRequest({ email: "ada@example.com" });
  assert.equal(noBuilding.ok, false);
  const noEmail = readRequest({ building: "A prediction market on rainfall" });
  assert.equal(noEmail.ok, false);
  const blankEmail = readRequest({ building: "x", email: "   " });
  assert.equal(blankEmail.ok, false);
  const notAnAddress = readRequest({ building: "x", email: "ada at example" });
  assert.equal(notAnAddress.ok, false);
});

test("a complete request keeps its answers", () => {
  const out = readRequest({
    building: "  Rainfall binaries settled in USDC  ",
    volume: "10k-100k",
    when: "quarter",
    email: "ada@example.com",
    notes: " we run our own KYC ",
  });
  assert.equal(out.ok, true);
  if (!out.ok) return;
  assert.equal(out.request.building, "Rainfall binaries settled in USDC");
  assert.equal(out.request.volume, "10k-100k");
  assert.equal(out.request.when, "quarter");
  assert.equal(out.request.notes, "we run our own KYC");
});

test("an unrecognised choice is dropped, never a refusal", () => {
  // The conversation is the point. Losing it over a hand edited select would
  // trade a lead for a clean column.
  const out = readRequest({
    building: "x",
    email: "ada@example.com",
    volume: "whatever-the-console-sent",
    when: "",
  });
  assert.equal(out.ok, true);
  if (!out.ok) return;
  assert.equal(out.request.volume, null);
  assert.equal(out.request.when, null);
});

test("free text is bounded", () => {
  const out = readRequest({
    building: "y".repeat(9000),
    email: "ada@example.com",
    notes: "z".repeat(9000),
  });
  assert.equal(out.ok, true);
  if (!out.ok) return;
  assert.equal(out.request.building.length, 4000);
  assert.equal(out.request.notes?.length, 4000);
});

test("labels read back, and an unknown value prints itself", () => {
  assert.equal(labelFor("when", "quarter"), "This quarter");
  assert.equal(labelFor("volume", null), "-");
  assert.equal(labelFor("volume", "from-an-older-form"), "from-an-older-form");
  for (const choice of GO_LIVE_CHOICES) {
    assert.ok(choice.options.length >= 2, choice.id);
  }
});

test("the migration keeps the open requests findable", () => {
  const sql = goLiveMigrationSQL().join("\n");
  assert.match(sql, /create table if not exists production_requests/);
  assert.match(sql, /references users \(id\)/);
  assert.match(sql, /answered_at/);
  assert.match(sql, /where answered_at is null/);
});
