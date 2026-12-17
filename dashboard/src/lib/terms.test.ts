// Run with: npm test (node --test, type stripping, no runner to install).

import assert from "node:assert/strict";
import { test } from "node:test";
import {
  LEGAL_ENTITY_MAX,
  TERMS_DOCUMENTS,
  TERMS_VERSION,
  acceptedCheckbox,
  acceptedFlag,
  confirmedNotConsumer,
  consumerRefusal,
  entityRefusal,
  legalEntityFrom,
  legalEntityMigrationSQL,
  termsMigrationSQL,
  termsRefusal,
} from "./terms.ts";

test("a checkbox that was not ticked is not an acceptance", () => {
  // An unticked checkbox is not posted at all, and every other shape a hand
  // edited form could send is a no for the same reason: this row is only worth
  // keeping if it means one thing.
  assert.equal(acceptedCheckbox({}), false);
  assert.equal(acceptedCheckbox({ accept_terms: "" }), false);
  assert.equal(acceptedCheckbox({ accept_terms: "0" }), false);
  assert.equal(acceptedCheckbox({ accept_terms: "true" }), false);
  assert.equal(acceptedCheckbox({ accept_terms: "1" }), true);
});

test("the device flow's flag is a real boolean or it is a no", () => {
  assert.equal(acceptedFlag(undefined), false);
  assert.equal(acceptedFlag("true"), false);
  assert.equal(acceptedFlag(1), false);
  assert.equal(acceptedFlag(true), true);
});

test("the refusal names both documents and where to read them", () => {
  const said = termsRefusal();
  for (const doc of TERMS_DOCUMENTS) {
    assert.ok(said.includes(doc.name), doc.name);
    assert.ok(said.includes(doc.url), doc.url);
  }
});

test("the version is a date, because it is the one the documents carry", () => {
  // site/render_legal.py's EFFECTIVE is what every published page is stamped
  // with. If that moves and this does not, everybody is accepting a version
  // that is no longer the one they read.
  assert.match(TERMS_VERSION, /^\d{4}-\d{2}-\d{2}$/);
});

test("the migration keys on user and version, so one acceptance is one row", () => {
  const sql = termsMigrationSQL().join("\n");
  assert.match(sql, /create table if not exists terms_acceptances/);
  assert.match(sql, /primary key \(user_id, version\)/);
  assert.match(sql, /references users \(id\)/);
  // No backfill. An acceptance nobody made is the one thing this table must
  // never contain, which is what separates it from onboarding's 'before'.
  assert.equal(termsMigrationSQL().some((s) => /insert into/i.test(s)), false);
});

test("the entity name is trimmed, and whitespace is not a name", () => {
  // The shape a required field actually arrives in when somebody tabs past it.
  assert.equal(legalEntityFrom({}), null);
  assert.equal(legalEntityFrom({ legal_entity: "   " }), null);
  assert.equal(legalEntityFrom({ legal_entity: "  Acme Markets Inc. " }), "Acme Markets Inc.");
  assert.equal(legalEntityFrom({ legal_entity: "x".repeat(LEGAL_ENTITY_MAX + 1) }), null);
});

test("the non-consumer confirmation is its own tick, and only our value counts", () => {
  assert.equal(confirmedNotConsumer({}), false);
  assert.equal(confirmedNotConsumer({ not_consumer: "true" }), false);
  assert.equal(confirmedNotConsumer({ not_consumer: "1" }), true);
});

test("both refusals say what to do, not what went wrong", () => {
  assert.match(entityRefusal(), /legal entity/i);
  assert.match(consumerRefusal(), /consumer/i);
});

test("the entity migration adds columns and backfills nothing", () => {
  const stmts = legalEntityMigrationSQL();
  const sql = stmts.join("\n");
  assert.match(sql, /alter table orgs add column if not exists legal_entity/);
  assert.match(sql, /alter table terms_acceptances add column if not exists legal_entity/);
  assert.match(sql, /add column if not exists not_consumer boolean not null default false/);
  // An acceptance nobody made, or an entity nobody named, is what this table
  // must never contain: the columns are nullable and there is no update.
  assert.equal(stmts.some((s) => /^\s*update|insert into/i.test(s)), false);
});
