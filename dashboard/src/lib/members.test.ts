// Run with: npm test (node --test, type stripping, no runner to install).

import assert from "node:assert/strict";
import { test } from "node:test";
import {
  DEFAULT_INVITE_ROLE,
  GITHUB_LOGIN_SHAPE,
  isRole,
  orgMembersMigrationSQL,
  roleSatisfies,
  selectOrg,
} from "./members.ts";

test("roleSatisfies: admin satisfies both admin and developer gates", () => {
  assert.equal(roleSatisfies("admin", "admin"), true);
  assert.equal(roleSatisfies("admin", "developer"), true);
});

test("roleSatisfies: developer satisfies only the developer gate", () => {
  assert.equal(roleSatisfies("developer", "developer"), true);
  assert.equal(roleSatisfies("developer", "admin"), false);
});

test("roleSatisfies: a non-member satisfies nothing", () => {
  assert.equal(roleSatisfies(null, "developer"), false);
  assert.equal(roleSatisfies(null, "admin"), false);
});

test("isRole accepts only the two roles CLAUDE.md defines", () => {
  assert.equal(isRole("admin"), true);
  assert.equal(isRole("developer"), true);
  assert.equal(isRole("owner"), false);
  assert.equal(isRole(""), false);
  assert.equal(isRole(undefined), false);
});

test("DEFAULT_INVITE_ROLE is developer, per CLAUDE.md", () => {
  assert.equal(DEFAULT_INVITE_ROLE, "developer");
});

test("GITHUB_LOGIN_SHAPE matches the shape admin-actions.ts already uses", () => {
  assert.match("octocat", GITHUB_LOGIN_SHAPE);
  assert.match("octo-cat", GITHUB_LOGIN_SHAPE);
  assert.doesNotMatch("octo cat", GITHUB_LOGIN_SHAPE);
  assert.doesNotMatch("", GITHUB_LOGIN_SHAPE);
  assert.doesNotMatch("a".repeat(40), GITHUB_LOGIN_SHAPE);
});

test("orgMembersMigrationSQL creates org_members before touching it", () => {
  const statements = orgMembersMigrationSQL();
  assert.equal(statements.length, 4);
  assert.match(statements[0], /create table if not exists org_members/);
  assert.match(statements[0], /primary key \(org_id, user_id\)/);
  assert.match(statements[0], /role text not null check \(role in \('admin', 'developer'\)\)/);
});

test("orgMembersMigrationSQL backfills every org owner as admin", () => {
  const statements = orgMembersMigrationSQL();
  const insert = statements[1];
  assert.match(insert, /insert into org_members/);
  assert.match(insert, /select id, owner_user_id, 'admin' from orgs/);
  assert.match(insert, /on conflict \(org_id, user_id\) do nothing/);
});

test("orgMembersMigrationSQL adds member_invites defaulting to developer", () => {
  const statements = orgMembersMigrationSQL();
  const create = statements[2];
  assert.match(create, /create table if not exists member_invites/);
  assert.match(create, /role text not null default 'developer'/);
});

test("orgMembersMigrationSQL indexes open invites by login, like invites", () => {
  const statements = orgMembersMigrationSQL();
  const index = statements[3];
  assert.match(index, /create index if not exists member_invites_open_by_login/);
  assert.match(index, /where claimed_at is null/);
});

test("orgMembersMigrationSQL is stable across calls", () => {
  assert.deepEqual(orgMembersMigrationSQL(), orgMembersMigrationSQL());
});

test("selectOrg: no memberships falls back to the owned org", () => {
  assert.equal(selectOrg([], 1, null), 1);
  assert.equal(selectOrg([], 1, 9), 1);
});

test("selectOrg: exactly one membership wins regardless of the cookie", () => {
  assert.equal(selectOrg([5], 1, null), 5);
  assert.equal(selectOrg([5], 1, 1), 5);
  assert.equal(selectOrg([5], 1, 9), 5);
});

test("selectOrg: more than one membership, a valid cookie wins", () => {
  assert.equal(selectOrg([1, 2, 3], 1, 2), 2);
  assert.equal(selectOrg([1, 2, 3], 1, 3), 3);
});

test("selectOrg: more than one membership, an invalid cookie falls back to the owned org", () => {
  assert.equal(selectOrg([1, 2, 3], 1, 99), 1);
  assert.equal(selectOrg([1, 2, 3], 1, null), 1);
});

test("selectOrg: more than one membership, no cookie and no owned org among them falls back to the first membership", () => {
  assert.equal(selectOrg([2, 3], 1, null), 2);
  assert.equal(selectOrg([2, 3], 1, 99), 2);
});
