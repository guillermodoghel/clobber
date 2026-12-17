-- Clobber dashboard schema. Reference copy for psql / the Supabase SQL editor.
-- The app creates these tables lazily on first use; the statements it runs
-- live in src/lib/schema.ts and must stay in sync with this file.
--
-- Vocabulary: the word "tenant" survives only in cell_tenant_id, the id the
-- CELL knows an environment by. Everything else, code and UI, says environment.

create table if not exists users (
  id bigserial primary key,
  github_id text not null unique,
  email text,
  login text,
  created_at timestamptz not null default now(),
  -- Stamped on every sign-in; the admin users screen reads it.
  last_seen_at timestamptz
);

create table if not exists orgs (
  id bigserial primary key,
  name text not null,
  owner_user_id bigint not null references users (id),
  created_at timestamptz not null default now(),
  unique (owner_user_id)
);

-- Applied-once migrations, recorded by name (src/lib/schema.ts MIGRATIONS).
create table if not exists schema_migrations (
  name text primary key,
  applied_at timestamptz not null default now()
);

-- 2026-08-06: environment ids are 12 unguessable hex characters because they
-- appear in URLs. Applying this to a database created before that date drops
-- the three tables below and every row in them (sandbox test data only).
drop table if exists env_accounts;
drop table if exists api_keys;
drop table if exists environments;

create table environments (
  id text primary key,
  org_id bigint not null references orgs (id),
  name text not null,
  kind text not null default 'sandbox',
  -- The id the CELL knows this environment by (env_<random>). Internal.
  cell_tenant_id text not null unique,
  -- The dashboard's own admin key for this environment: id in the clear, secret
  -- encrypted with AES-256-GCM under DASHBOARD_KEK. Never shown, never logged.
  mgmt_key_id text,
  mgmt_key_encrypted text,
  -- The environment's pk_, plaintext by design: a browser credential made to
  -- be published (2026-08-10).
  publishable_key text,
  -- The sandbox bots toggle; the sim fleet reads it (2026-08-10). The
  -- timestamp is when it was last turned on, null while it is off (2026-09-02,
  -- CLO-109): it is what tells a request the fleet has not polled yet from one
  -- it is not serving at all.
  simulate_activity boolean not null default false,
  simulate_activity_since timestamptz,
  -- The operator's label on a provisioned environment (2026-08-18).
  note text,
  created_at timestamptz not null default now()
);

-- Key METADATA only. The secret is shown once at mint time and never stored.
create table api_keys (
  id text primary key,
  environment_id text not null references environments (id),
  role text not null,
  kind text not null,
  created_at timestamptz not null default now(),
  revoked_at timestamptz
);

-- The accounts this dashboard created, remembered because the API has no
-- list-accounts endpoint yet. Accounts created elsewhere are not listed here.
create table env_accounts (
  environment_id text not null references environments (id),
  account_id text not null,
  reference text,
  created_at timestamptz not null default now(),
  primary key (environment_id, account_id)
);

-- 2026-08-10: the public /demo. A session maps a browser identity (passkey
-- credential id or opaque fallback token) to one demo account on the cell.
create table if not exists demo_sessions (
  id text primary key,
  credential_id text unique,
  account_id text not null,
  created_at timestamptz not null default now()
);

-- The faucet's unique constraint IS its rate limit: one grant per session per
-- currency per day, no matter how the client retries.
create table if not exists demo_faucet_grants (
  session_id text not null references demo_sessions (id),
  currency text not null,
  day date not null,
  created_at timestamptz not null default now(),
  primary key (session_id, currency, day)
);

-- Exists only to bound order throughput per demo session.
create table if not exists demo_orders (
  session_id text not null references demo_sessions (id),
  at timestamptz not null default now()
);

create index if not exists demo_orders_by_session
  on demo_orders (session_id, at desc);

-- New demo identities per address per hour: the demo answers a bearer token as
-- well as a cookie, and each session carries its own faucet and its own order
-- budget, so minting them in a loop is how one caller multiplies its own.
create table if not exists demo_session_mints (
  ip text not null,
  at timestamptz not null default now()
);

create index if not exists demo_session_mints_by_ip
  on demo_session_mints (ip, at desc);

create table if not exists demo_swaps (
  swap_id text primary key,
  session_id text not null references demo_sessions (id),
  direction text not null,
  to_address text not null,
  created jsonb not null,
  state text,
  created_at timestamptz not null default now()
);
create index if not exists demo_swaps_by_session
  on demo_swaps (session_id, created_at desc);

-- 2026-08-18: operator invites. The row waits on a GitHub login; the
-- environment is created when that login first signs in and claims it.
create table if not exists invites (
  id bigserial primary key,
  github_login text not null,
  env_name text not null,
  note text,
  invited_by bigint references users (id),
  created_at timestamptz not null default now(),
  claimed_at timestamptz,
  claimed_env_id text references environments (id)
);

create index if not exists invites_open_by_login
  on invites (lower(github_login)) where claimed_at is null;

-- 2026-08-28: CLAUDE.md's object model gets its Project layer (P8 in
-- docs/BACKLOG.md). Additive: projects table, environments.project_id added
-- nullable, backfilled with one Default project per org, then set not null.
-- The literal id 'proj_default_' || org_id must match defaultProjectId in
-- src/lib/projects.ts, which is what mints the same id for an org that has
-- no environments yet (provision.ts's ensureDefaultProject).
create table if not exists projects (
  id text primary key,
  org_id bigint not null references orgs (id),
  name text not null,
  created_at timestamptz not null default now()
);

alter table environments add column if not exists project_id text references projects (id);

insert into projects (id, org_id, name)
  select 'proj_default_' || o.id, o.id, 'Default'
  from orgs o
  where exists (
    select 1 from environments e where e.org_id = o.id and e.project_id is null
  )
  on conflict (id) do nothing;

update environments set project_id = 'proj_default_' || org_id
  where project_id is null;

alter table environments alter column project_id set not null;

-- 2026-08-28: CLAUDE.md's two dashboard roles get their own table (W5-D1 in
-- docs/BACKLOG.md). Additive: org_members backfilled with every org owner as
-- admin ("owner stays a member with admin"), plus member_invites for
-- inviting a GitHub login into an org by role (defaulting to developer, per
-- CLAUDE.md "Invitees land as developer"). See orgMembersMigrationSQL in
-- src/lib/members.ts, which this must stay in sync with.
create table if not exists org_members (
  org_id bigint not null references orgs (id),
  user_id bigint not null references users (id),
  role text not null check (role in ('admin', 'developer')),
  created_at timestamptz not null default now(),
  primary key (org_id, user_id)
);

insert into org_members (org_id, user_id, role)
  select id, owner_user_id, 'admin' from orgs
  on conflict (org_id, user_id) do nothing;

create table if not exists member_invites (
  id bigserial primary key,
  org_id bigint not null references orgs (id),
  github_login text not null,
  role text not null default 'developer' check (role in ('admin', 'developer')),
  invited_by bigint references users (id),
  created_at timestamptz not null default now(),
  claimed_at timestamptz
);

create index if not exists member_invites_open_by_login
  on member_invites (lower(github_login)) where claimed_at is null;

-- 2026-08-28: W6-D2, docs/BACKLOG.md. Environment creation places the
-- environment on a cell through the control plane, which answers with the
-- region and cell_id it chose. Additive, nullable, no backfill.
alter table environments add column if not exists region text;
alter table environments add column if not exists cell_id text;

-- 2026-09-23: the reservations demo (/demoReservasReventa, CLO-283), see
-- reservasMigrationSQL in src/lib/reservas.ts.
create table if not exists reservas_config (
  id text primary key,
  env_id text not null,
  admin_key_encrypted text not null,
  created_at timestamptz not null default now()
);
create table if not exists reservas_markets (
  symbol text primary key,
  currency text not null,
  day date not null,
  slot_time text not null,
  size int not null,
  tables int not null,
  face bigint not null,
  cap bigint not null,
  buyback bigint not null,
  closes_at timestamptz not null,
  orders jsonb not null default '[]',
  swept boolean not null default false,
  updated_at timestamptz not null default now()
);
create table if not exists reservas_events (
  id bigserial primary key,
  at timestamptz not null default now(),
  symbol text not null,
  kind text not null,
  actor text not null,
  actor_kind text not null,
  account text,
  counter text,
  counter_kind text,
  price bigint,
  qty int not null default 1
);
create index if not exists reservas_events_by_at on reservas_events (at desc);
create index if not exists reservas_events_by_account on reservas_events (account, at desc);

-- 2026-09-23 (later): see reservasGoneMigrationSQL in src/lib/reservas.ts.
alter table reservas_markets add column if not exists gone jsonb not null default '[]';

-- 2026-09-23: the pace of the simulated activity (CLO-284), see src/lib/simRate.ts.
alter table environments add column if not exists sim_rate double precision;

-- 2026-09-27: how the fleet animates the environment (CLO-286): null is maker_taker, see
-- src/lib/simRate.ts and cmd/clobbersim/flow.go.
alter table environments add column if not exists sim_mode text;

-- 2026-09-27: the concert tickets demo (/demoEntradasReventa, CLO-289), see
-- entradasMigrationSQL in src/lib/entradas.ts.
create table if not exists entradas_config (
  id text primary key,
  env_id text not null,
  admin_key_encrypted text not null,
  created_at timestamptz not null default now()
);
create table if not exists entradas_markets (
  symbol text primary key,
  currency text not null,
  day date not null,
  section text not null,
  allocation int not null,
  face bigint not null,
  cap bigint not null,
  closes_at timestamptz not null,
  orders jsonb not null default '[]',
  gone jsonb not null default '[]',
  swept boolean not null default false,
  updated_at timestamptz not null default now()
);
create table if not exists entradas_events (
  id bigserial primary key,
  at timestamptz not null default now(),
  symbol text not null,
  kind text not null,
  actor text not null,
  actor_kind text not null,
  account text,
  counter text,
  counter_kind text,
  price bigint,
  qty int not null default 1,
  ref text
);
create index if not exists entradas_events_by_at on entradas_events (at desc);
create index if not exists entradas_events_by_account on entradas_events (account, at desc);
create index if not exists entradas_events_by_symbol on entradas_events (symbol, id desc);
create unique index if not exists entradas_events_ref on entradas_events (ref) where ref is not null;
create table if not exists entradas_sync (
  id text primary key,
  synced_at timestamptz not null default 'epoch',
  reconciled_at timestamptz not null default 'epoch',
  fills_mark bigint not null default 0,
  orders_mark bigint not null default 0,
  owners jsonb not null default '[]',
  hot jsonb not null default '{}'
);
insert into entradas_sync (id) values ('main') on conflict (id) do nothing;
create table if not exists entradas_agents (
  token_hash text primary key,
  name text not null,
  account text not null,
  created_at timestamptz not null default now()
);
create index if not exists entradas_agents_by_created on entradas_agents (created_at desc);

-- 2026-09-27: environments hang off the org again, with no Project layer in
-- between (DECISIONS, "Environments without projects"). Nothing writes
-- project_id any more; the table and the values already written stay, inert.
alter table environments alter column project_id drop not null;
