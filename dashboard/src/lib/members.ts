// Org membership and the two dashboard roles (P8/W5-D1 in docs/BACKLOG.md:
// CLAUDE.md's object model gets org_members). No "server-only" import here on
// purpose, unlike users.ts/provision.ts: this module never opens a database
// connection itself, it only builds SQL and checks roles against a
// postgres.Sql client the caller already holds (from db(), which is the file
// that carries the server-only, env-var-guarded connection work). That keeps
// this module importable directly by src/lib/members.test.ts (server-only
// throws the instant it is imported outside a Server Component, which would
// break that import, the same reason projects.ts stays free of it).
//
// CLAUDE.md, "Object model above the engine": two dashboard roles only, org
// admin (billing, members, create/delete environments,
// admin-role keys, all dev powers) and developer (trading and read_only
// keys, market management, everything except billing). Invitees land as
// developer; role changes are admin-only.

import type postgres from "postgres";

export type Role = "admin" | "developer";
export const ROLES: readonly Role[] = ["admin", "developer"];

export function isRole(value: unknown): value is Role {
  return value === "admin" || value === "developer";
}

// An org admin has "all dev powers" per CLAUDE.md, so an admin satisfies a
// developer-level gate; a developer never satisfies an admin-level gate; a
// non-member satisfies nothing.
export function roleSatisfies(actual: Role | null, required: Role): boolean {
  if (actual === null) return false;
  if (actual === "admin") return true;
  return actual === required;
}

// The role a fresh invite lands as, per CLAUDE.md ("Invitees land as
// developer").
export const DEFAULT_INVITE_ROLE: Role = "developer";

// The cookie an org switcher writes when a user belongs to more than one
// org. Named here, next to selectOrg, so provision.ts's orgOf and the
// switcher component agree on the one name.
export const ORG_COOKIE_NAME = "clobber_org";

// selectOrg picks which org a session resolves to, given every org the user
// is actually a member of (checked in the query, never trusted from the
// cookie alone) and the org they own. Pure: no DB, no cookies, so this is
// the part of "membership-aware orgOf" a plain test can pin down.
//
// - No memberships at all (should not happen once ensureUser has run, kept
//   as a safe fallback): the owned org.
// - Exactly one membership: that org, regardless of the cookie.
// - More than one: the cookie's org if it is one of the memberships,
//   otherwise the owned org if it is one of the memberships, otherwise the
//   first membership (covers an owned org that somehow lost its own
//   membership row, which should not happen either, but never crashes).
export function selectOrg(
  memberOrgIds: readonly number[],
  ownedOrgId: number,
  cookieOrgId: number | null,
): number {
  if (memberOrgIds.length === 0) {
    return ownedOrgId;
  }
  if (memberOrgIds.length === 1) {
    return memberOrgIds[0];
  }
  if (cookieOrgId !== null && memberOrgIds.includes(cookieOrgId)) {
    return cookieOrgId;
  }
  if (memberOrgIds.includes(ownedOrgId)) {
    return ownedOrgId;
  }
  return memberOrgIds[0];
}

// resolveOrgId is selectOrg's DB-touching half: it runs the membership query
// (never trusts the cookie alone for who is a member) and hands the result
// to selectOrg. Shared by provision.ts's orgOf and environments.ts's
// loadEnvironment, which cannot import orgOf directly (provision.ts already
// imports environments.ts, so the reverse import would be a cycle); each
// reads the clobber_org cookie itself (next/headers, not imported here, to
// keep this module's only DB-shaped dependency the sql client callers
// already hold) and passes the parsed value in.
export async function resolveOrgId(
  sql: postgres.Sql,
  userId: number,
  ownedOrgId: number,
  cookieOrgId: number | null,
): Promise<number> {
  const memberships = await sql<{ org_id: number }[]>`
    select org_id from org_members where user_id = ${userId}
  `;
  return selectOrg(memberships.map((m) => m.org_id), ownedOrgId, cookieOrgId);
}

// GitHub's own login shape: alphanumerics and hyphens, at most 39 (the same
// pattern src/app/admin-actions.ts already uses for operator invites).
export const GITHUB_LOGIN_SHAPE = /^[a-z0-9-]{1,39}$/i;

// roleOf looks up one user's role in one org. Null means "not a member",
// distinct from any Role value, so callers never have to guess whether an
// empty result means "developer" or "no access".
export async function roleOf(
  sql: postgres.Sql,
  userId: number,
  orgId: number,
): Promise<Role | null> {
  const [row] = await sql<{ role: Role }[]>`
    select role from org_members
    where org_id = ${orgId} and user_id = ${userId}
  `;
  return row ? row.role : null;
}

export type RoleCheck = { ok: true } | { ok: false; error: string };

// requireRole is the server action's half of every gate CLAUDE.md lists
// (admin-role key minting, role changes, creating or deleting
// environments): re-checked here, on the server, every time, never only in
// the UI or a layout. Callers already hold a sql client (from db()) and a
// userId (from ensureUser/orgOf) before they get here.
export async function requireRole(
  sql: postgres.Sql,
  userId: number,
  orgId: number,
  required: Role,
): Promise<RoleCheck> {
  const actual = await roleOf(sql, userId, orgId);
  if (roleSatisfies(actual, required)) {
    return { ok: true };
  }
  return {
    ok: false,
    error:
      required === "admin"
        ? "Admins only."
        : "You are not a member of this org.",
  };
}

// The 2026-08-28-org-members migration, as a pure function returning its
// statements (same pattern as projects.ts's backfillProjectsMigrationSQL, so
// a plain test can assert on the exact SQL and schema.ts / db/schema.sql
// cannot silently drift from each other). org_members is backfilled with
// every org owner as admin: "owner stays a member with admin" from
// docs/BACKLOG.md W5-D1. member_invites waits on a GitHub login the same way
// the existing operator invites table does; users.ts's ensureUser claims
// open ones on sign-in, into org_members, extending that same claim path
// rather than forking it.
export function orgMembersMigrationSQL(): string[] {
  return [
    `create table if not exists org_members (
      org_id bigint not null references orgs (id),
      user_id bigint not null references users (id),
      role text not null check (role in ('admin', 'developer')),
      created_at timestamptz not null default now(),
      primary key (org_id, user_id)
    )`,
    `insert into org_members (org_id, user_id, role)
      select id, owner_user_id, 'admin' from orgs
      on conflict (org_id, user_id) do nothing`,
    `create table if not exists member_invites (
      id bigserial primary key,
      org_id bigint not null references orgs (id),
      github_login text not null,
      role text not null default 'developer' check (role in ('admin', 'developer')),
      invited_by bigint references users (id),
      created_at timestamptz not null default now(),
      claimed_at timestamptz
    )`,
    `create index if not exists member_invites_open_by_login
      on member_invites (lower(github_login)) where claimed_at is null`,
  ];
}
