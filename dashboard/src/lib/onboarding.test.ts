// Run with: npm test (node --test, type stripping, no runner to install).

import assert from "node:assert/strict";
import { test } from "node:test";
import {
  ONBOARDING_QUESTIONS,
  answeredAnything,
  onboardingMigrationSQL,
  readAnswers,
} from "./onboarding.ts";

test("three questions, each with a field name that is also its column", () => {
  assert.equal(ONBOARDING_QUESTIONS.length, 3);
  assert.deepEqual(
    ONBOARDING_QUESTIONS.map((q) => q.id),
    ["building", "timeline", "source"],
  );
});

test("every option has a value and a label, and values are unique per question", () => {
  for (const q of ONBOARDING_QUESTIONS) {
    assert.ok(q.options.length >= 2, `${q.id} needs choices`);
    assert.ok(q.prompt.endsWith("?"), `${q.id} asks a question`);
    const values = q.options.map((o) => o.value);
    assert.equal(new Set(values).size, values.length, `${q.id} repeats a value`);
    for (const o of q.options) {
      assert.ok(o.value && o.label, `${q.id} has an empty option`);
      // The value is what lands in a column and what a later query groups by.
      assert.match(o.value, /^[a-z]+$/, `${q.id}: ${o.value} is not a plain slug`);
    }
  }
});

test("a full answer set comes back whole", () => {
  assert.deepEqual(
    readAnswers({ building: "prediction", timeline: "now", source: "x" }),
    { building: "prediction", timeline: "now", source: "x" },
  );
});

test("a partial answer keeps what it has", () => {
  assert.deepEqual(readAnswers({ building: "exchange" }), {
    building: "exchange",
    timeline: null,
    source: null,
  });
});

test("a value this file does not offer is dropped, not refused", () => {
  // Somebody hand-editing a radio button gets a sign-up, not an error page.
  assert.deepEqual(readAnswers({ building: "javascript", source: "search" }), {
    building: null,
    timeline: null,
    source: "search",
  });
});

test("whitespace and empty strings are not answers", () => {
  assert.deepEqual(readAnswers({ building: "  ", timeline: "" }), {
    building: null,
    timeline: null,
    source: null,
  });
  assert.deepEqual(readAnswers({ building: " prediction " }), {
    building: "prediction",
    timeline: null,
    source: null,
  });
});

test("fields nobody asked about are ignored", () => {
  assert.deepEqual(readAnswers({ email: "someone@example.com" } as Record<string, string>), {
    building: null,
    timeline: null,
    source: null,
  });
});

test("answering anything at all is what separates answered from skipped", () => {
  assert.equal(answeredAnything(readAnswers({})), false);
  assert.equal(answeredAnything(readAnswers({ source: "x" })), true);
  assert.equal(answeredAnything(readAnswers({ source: "nonsense" })), false);
});

test("the migration creates the table and backfills every existing user", () => {
  const [create, backfill, ...rest] = onboardingMigrationSQL();
  assert.equal(rest.length, 0, "two statements, both of which must run");
  assert.match(create, /create table if not exists onboarding/);
  assert.match(create, /user_id bigint primary key references users \(id\)/);
  for (const q of ONBOARDING_QUESTIONS) {
    assert.match(create, new RegExp(`\\b${q.id} text`), `no column for ${q.id}`);
  }
  // The load-bearing half: an account that existed before the questions is
  // never asked them, which is also why this runs once, as a migration.
  assert.match(backfill, /insert into onboarding \(user_id, status\)/);
  assert.match(backfill, /select id, 'before' from users/);
  assert.match(backfill, /on conflict \(user_id\) do nothing/);
});

test("the migration is stable across calls, so a rerun cannot differ", () => {
  assert.deepEqual(onboardingMigrationSQL(), onboardingMigrationSQL());
});
