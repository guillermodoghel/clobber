// Project id shape and the exact SQL the 2026-08-28 migration runs (P8 in
// docs/BACKLOG.md: CLAUDE.md's object model gets its Project layer). No
// "server-only" import here on purpose, unlike environments.ts: this module
// is pure (id generation, string building), never touches the database, and
// is imported directly by src/lib/projects.test.ts (server-only throws the
// instant it is imported outside a Server Component, which would break that
// import). Database-touching project code lives in provision.ts instead.

import crypto from "node:crypto";

// New projects (created after the migration, through the create-project form)
// get 12 unguessable hex characters, the same shape newEnvironmentId uses in
// environments.ts.
export function newProjectId(): string {
  return crypto.randomBytes(6).toString("hex");
}

export const DEFAULT_PROJECT_NAME = "Default";

// The Default project's id is deterministic from the org, not random: the
// migration's backfill computes it in plain SQL (one INSERT per org, no
// per-row app loop) and provisionEnvironment's ensureDefaultProject computes
// the identical id for an org that has no environments yet, so both writers
// land on the same row (insert ... on conflict do nothing) instead of two
// "Default" projects racing into existence.
const DEFAULT_PROJECT_ID_PREFIX = "proj_default_";

export function defaultProjectId(orgId: number): string {
  return `${DEFAULT_PROJECT_ID_PREFIX}${orgId}`;
}

// The 2026-08-28 migration, as a pure function returning its statements: adds
// the projects table, adds environments.project_id nullable, backfills one
// Default project per org that has environments still missing one, points
// those environments at it, then makes the column not null. Kept as a
// function (not only a string literal buried in schema.ts) so a plain test
// can assert on the exact SQL, and so schema.ts and db/schema.sql cannot
// silently drift from each other or from defaultProjectId's id shape.
export function backfillProjectsMigrationSQL(): string[] {
  return [
    `create table if not exists projects (
      id text primary key,
      org_id bigint not null references orgs (id),
      name text not null,
      created_at timestamptz not null default now()
    )`,
    `alter table environments add column if not exists project_id text references projects (id)`,
    `insert into projects (id, org_id, name)
      select '${DEFAULT_PROJECT_ID_PREFIX}' || o.id, o.id, '${DEFAULT_PROJECT_NAME}'
      from orgs o
      where exists (
        select 1 from environments e where e.org_id = o.id and e.project_id is null
      )
      on conflict (id) do nothing`,
    `update environments set project_id = '${DEFAULT_PROJECT_ID_PREFIX}' || org_id
      where project_id is null`,
    `alter table environments alter column project_id set not null`,
  ];
}
