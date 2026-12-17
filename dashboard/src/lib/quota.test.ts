// Run with: npm test (node --test, type stripping, no runner to install).

import assert from "node:assert/strict";
import { test } from "node:test";
import {
  DEFAULT_MAX_ENVIRONMENTS,
  isOverQuota,
  orgEnvironmentQuotaMigrationSQL,
  quotaMessage,
} from "./quota.ts";

// schema.ts is deliberately not imported here: its own imports carry no file
// extensions, so `node --test` cannot resolve them. That is why the migration
// SQL lives in this file at all, the same arrangement members.ts already has
// with orgMembersMigrationSQL.

test("a fresh org can create up to the cap and no further", () => {
  const cap = DEFAULT_MAX_ENVIRONMENTS;
  for (let held = 0; held < cap; held++) {
    assert.equal(isOverQuota(held, cap), false, `holding ${held} of ${cap}`);
  }
  assert.equal(isOverQuota(cap, cap), true);
});

test("raising the cap lets the next one through", () => {
  assert.equal(isOverQuota(3, 3), true);
  assert.equal(isOverQuota(3, 4), false);
});

test("an org already over its cap keeps what it has and cannot add", () => {
  // The migration is additive and existing orgs may hold more than the default.
  // Same rule engine.SetLimits follows: lowering a cap never destroys anything.
  assert.equal(isOverQuota(9, 3), true);
});

test("a cap of zero or less means no limit, as engine.Limits.Unlimited does", () => {
  assert.equal(isOverQuota(1000, 0), false);
  assert.equal(isOverQuota(1000, -1), false);
});

test("the refusal names the number and both ways out", () => {
  const msg = quotaMessage(3);
  assert.match(msg, /limit of 3 environments/);
  assert.match(msg, /Delete one/);
  assert.match(msg, /raised/);
});

test("the refusal does not say '1 environments'", () => {
  assert.match(quotaMessage(1), /limit of 1 environment\./);
});

test("the migration is additive, idempotent and carries the default", () => {
  const [stmt, ...rest] = orgEnvironmentQuotaMigrationSQL();
  assert.equal(rest.length, 0, "one statement, so it cannot half-apply");
  assert.match(stmt, /alter table orgs/);
  assert.match(stmt, /add column if not exists max_environments/);
  assert.match(stmt, new RegExp(`default ${DEFAULT_MAX_ENVIRONMENTS}\\b`));
  assert.match(stmt, /not null/);
});

test("the migration is stable across calls, so a rerun cannot differ", () => {
  assert.deepEqual(
    orgEnvironmentQuotaMigrationSQL(),
    orgEnvironmentQuotaMigrationSQL(),
  );
});
