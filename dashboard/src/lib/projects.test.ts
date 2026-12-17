// Run with: npm test (node --test, type stripping, no runner to install).

import assert from "node:assert/strict";
import { test } from "node:test";
import {
  DEFAULT_PROJECT_NAME,
  backfillProjectsMigrationSQL,
  defaultProjectId,
  newProjectId,
} from "./projects.ts";

test("newProjectId is 12 unguessable hex characters", () => {
  const id = newProjectId();
  assert.match(id, /^[0-9a-f]{12}$/);
  // Not a fixed value: two calls do not collide.
  assert.notEqual(id, newProjectId());
});

test("defaultProjectId is deterministic from the org id", () => {
  assert.equal(defaultProjectId(1), "proj_default_1");
  assert.equal(defaultProjectId(42), "proj_default_42");
  // Same org, same id, every time: the migration's backfill and
  // ensureDefaultProject must agree without talking to each other.
  assert.equal(defaultProjectId(42), defaultProjectId(42));
  assert.notEqual(defaultProjectId(1), defaultProjectId(2));
});

test("backfillProjectsMigrationSQL creates the table before touching it", () => {
  const statements = backfillProjectsMigrationSQL();
  assert.equal(statements.length, 5);
  assert.match(statements[0], /create table if not exists projects/);
  assert.match(statements[0], /id text primary key/);
  assert.match(statements[0], /org_id bigint not null references orgs \(id\)/);
});

test("backfillProjectsMigrationSQL adds project_id nullable first", () => {
  const statements = backfillProjectsMigrationSQL();
  assert.match(
    statements[1],
    /alter table environments add column if not exists project_id text references projects \(id\)/,
  );
  // Nullable at this point: no "not null" yet, that comes only in the last
  // statement, after every row has a value.
  assert.doesNotMatch(statements[1], /not null/);
});

test("backfillProjectsMigrationSQL inserts one Default project per org, using defaultProjectId's own prefix", () => {
  const statements = backfillProjectsMigrationSQL();
  const insert = statements[2];
  assert.match(insert, /insert into projects/);
  assert.match(insert, /from orgs o/);
  assert.match(insert, /on conflict \(id\) do nothing/);
  // The literal id expression must be the same prefix defaultProjectId(orgId)
  // builds, or a row inserted here and a row inserted by
  // ensureDefaultProject for a brand new org would never collide, and the
  // dashboard would grow two "Default" projects for one org.
  const prefix = defaultProjectId(1).replace("1", "");
  assert.ok(insert.includes(`'${prefix}' || o.id`));
  assert.ok(insert.includes(`'${DEFAULT_PROJECT_NAME}'`));
});

test("backfillProjectsMigrationSQL points existing environments at the same id shape", () => {
  const statements = backfillProjectsMigrationSQL();
  const update = statements[3];
  assert.match(update, /update environments set project_id/);
  assert.match(update, /where project_id is null/);
  const prefix = defaultProjectId(7).replace("7", "");
  assert.ok(update.includes(`'${prefix}' || org_id`));
});

test("backfillProjectsMigrationSQL only tightens the column to not null last", () => {
  const statements = backfillProjectsMigrationSQL();
  const last = statements[statements.length - 1];
  assert.match(
    last,
    /alter table environments alter column project_id set not null/,
  );
});

test("backfillProjectsMigrationSQL is stable across calls", () => {
  assert.deepEqual(backfillProjectsMigrationSQL(), backfillProjectsMigrationSQL());
});
