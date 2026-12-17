// Schema statements executed lazily on first database use (once per process).
// Keep in sync with db/schema.sql, which is the reference copy for psql.
//
// Vocabulary note: the only name here that says "tenant" is the column
// cell_tenant_id, which holds the id the CELL knows this environment by
// (env_<random>). Everything the user sees, and every other name here, says
// environment.

import { backfillProjectsMigrationSQL } from "./projects";
import { orgMembersMigrationSQL } from "./members";
import { orgEnvironmentQuotaMigrationSQL } from "./quota";
import { demoSessionMintsMigrationSQL } from "./demoToken";
import { onboardingMigrationSQL } from "./onboarding";
import { goLiveMigrationSQL } from "./goLive";
import { legalEntityMigrationSQL, termsMigrationSQL } from "./terms";
import { entradasMigrationSQL } from "./entradas";
import { reservasAgentsMigrationSQL, reservasGoneMigrationSQL, reservasMigrationSQL, reservasMonthMigrationSQL, reservasSyncMigrationSQL } from "./reservas";
import {
  agentAirdropsMigrationSQL,
  agentFundingMigrationSQL,
  agentsDeskMigrationSQL,
} from "./agentsDesk";

// Statements that are safe to run on every process start.
export const SCHEMA_STATEMENTS: string[] = [
  `create table if not exists users (
    id bigserial primary key,
    github_id text not null unique,
    email text,
    login text,
    created_at timestamptz not null default now()
  )`,
  `create table if not exists orgs (
    id bigserial primary key,
    name text not null,
    owner_user_id bigint not null references users (id),
    created_at timestamptz not null default now(),
    unique (owner_user_id)
  )`,
  `create table if not exists schema_migrations (
    name text primary key,
    applied_at timestamptz not null default now()
  )`,
];

export interface Migration {
  name: string;
  statements: string[];
}

// Migrations run once each, recorded in schema_migrations, serialised by an
// advisory lock so two serverless instances cannot both apply one.
export const MIGRATIONS: Migration[] = [
  {
    // 2026-08-06: environment ids became 12 unguessable hex characters, because
    // they appear in URLs and a sequential id invites walking the range. The
    // primary key type changes (bigserial to text), which no "create table if
    // not exists" can do, so this migration DROPS the environments, api_keys
    // and env_accounts tables and recreates them. Every row created before this
    // date is lost: this is a sandbox dashboard holding test data only, and the
    // cell-side tenants those rows pointed at simply become unreferenced.
    name: "2026-08-06-unguessable-environment-ids",
    statements: [
      `drop table if exists env_accounts`,
      `drop table if exists api_keys`,
      `drop table if exists environments`,
      `create table environments (
        id text primary key,
        org_id bigint not null references orgs (id),
        name text not null,
        kind text not null default 'sandbox',
        cell_tenant_id text not null unique,
        mgmt_key_id text,
        mgmt_key_encrypted text,
        created_at timestamptz not null default now()
      )`,
      `create table api_keys (
        id text primary key,
        environment_id text not null references environments (id),
        role text not null,
        kind text not null,
        created_at timestamptz not null default now(),
        revoked_at timestamptz
      )`,
      `create table env_accounts (
        environment_id text not null references environments (id),
        account_id text not null,
        reference text,
        created_at timestamptz not null default now(),
        primary key (environment_id, account_id)
      )`,
    ],
  },
  {
    // 2026-08-10: the live market view. publishable_key holds the environment's
    // pk_, stored in the clear on purpose: it is a browser credential designed
    // to be published, and encrypting it would only complicate the one thing it
    // exists for (being handed to the client bundle). Minted at environment
    // creation; environments from before this migration get one lazily on the
    // first screen that needs it. simulate_activity is the sandbox bots toggle
    // (sandbox environments only; the service side reads it).
    name: "2026-08-10-publishable-key-and-simulate-activity",
    statements: [
      `alter table environments add column if not exists publishable_key text`,
      `alter table environments add column if not exists simulate_activity boolean not null default false`,
    ],
  },
  {
    // 2026-08-10: the public /demo. Sessions map a browser identity (a passkey
    // credential id, or an opaque fallback token) to one demo account on the
    // cell. The faucet's unique constraint IS its rate limit: one grant per
    // session per currency per day, no matter how the client retries. The
    // orders log exists only to bound order throughput per session.
    name: "2026-08-10-demo-tables",
    statements: [
      `create table if not exists demo_sessions (
        id text primary key,
        credential_id text unique,
        account_id text not null,
        created_at timestamptz not null default now()
      )`,
      `create table if not exists demo_faucet_grants (
        session_id text not null references demo_sessions (id),
        currency text not null,
        day date not null,
        created_at timestamptz not null default now(),
        primary key (session_id, currency, day)
      )`,
      `create table if not exists demo_orders (
        session_id text not null references demo_sessions (id),
        at timestamptz not null default now()
      )`,
      `create index if not exists demo_orders_by_session
        on demo_orders (session_id, at desc)`,
    ],
  },
  {
    // 2026-08-18: the operator admin (the M5.4 staff screens). last_seen_at is
    // stamped on every sign-in so the users screen can tell an active user from
    // an abandoned one. note is the operator's label on an environment ("for
    // acme, handed over 08-18"). invites let the operator provision access for
    // someone who has not signed in yet: the row waits on the GitHub login, and
    // the environment (with its admin key, shown once to the right person) is
    // created when that login first opens the dashboard and claims it.
    name: "2026-08-18-operator-admin",
    statements: [
      `alter table users add column if not exists last_seen_at timestamptz`,
      `alter table environments add column if not exists note text`,
      `create table if not exists invites (
        id bigserial primary key,
        github_login text not null,
        env_name text not null,
        note text,
        invited_by bigint references users (id),
        created_at timestamptz not null default now(),
        claimed_at timestamptz,
        claimed_env_id text references environments (id)
      )`,
      `create index if not exists invites_open_by_login
        on invites (lower(github_login)) where claimed_at is null`,
    ],
  },
  {
    // 2026-08-25: the demo's account view lists the corridor swaps an identity
    // started. The browser's claim (the swap it just created, recorded from
    // the corridor panel), never the daemon's: soladad has no per-visitor
    // listing and swaps have no owner there. created holds the daemon's
    // creation answer whole, which is what following the swap again needs;
    // state caches the last state read so terminal swaps stop costing a call.
    name: "2026-08-25-demo-swaps",
    statements: [
      `create table if not exists demo_swaps (
        swap_id text primary key,
        session_id text not null references demo_sessions (id),
        direction text not null,
        to_address text not null,
        created jsonb not null,
        state text,
        created_at timestamptz not null default now()
      )`,
      `create index if not exists demo_swaps_by_session
        on demo_swaps (session_id, created_at desc)`,
    ],
  },
  {
    // 2026-08-28: CLAUDE.md's object model gets its Project layer (P8 in
    // docs/BACKLOG.md). M5-lite skipped it (one org per user, no project); the
    // dashboard's own tables catch up with an additive migration: a projects
    // table, environments.project_id added nullable, backfilled with one
    // Default project per org, then set not null. See
    // backfillProjectsMigrationSQL in ./projects for the statements
    // themselves and defaultProjectId for the id shape the backfill and
    // provision.ts's ensureDefaultProject agree on.
    name: "2026-08-28-projects",
    statements: backfillProjectsMigrationSQL(),
  },
  {
    // 2026-08-28: CLAUDE.md's two dashboard roles get their own table (W5-D1
    // in docs/BACKLOG.md). org_members(org_id, user_id, role) is backfilled
    // with every org owner as admin ("owner stays a member with admin"), and
    // member_invites lets an admin invite a GitHub login into their org by
    // role (defaulting to developer). See orgMembersMigrationSQL in
    // ./members for the statements themselves; users.ts's ensureUser claims
    // open member_invites rows on sign-in, the same claim path the existing
    // operator invites table already uses.
    name: "2026-08-28-org-members",
    statements: orgMembersMigrationSQL(),
  },
  {
    // 2026-08-28: W6-D2, docs/BACKLOG.md. Environment creation now places the
    // environment on a cell through the control plane, which answers with
    // the region and cell_id it chose (controlplane/placement.go's
    // createEnvironmentResponse). Additive, nullable, no backfill: rows
    // created before this date keep both columns null, and the environment
    // overview says so instead of showing a stale guess.
    name: "2026-08-28-environment-placement",
    statements: [
      `alter table environments add column if not exists region text`,
      `alter table environments add column if not exists cell_id text`,
    ],
  },
  {
    // 2026-09-02: CLO-102. Signing in mints a personal org whose owner is an
    // admin, and creating an environment provisions a real tenant on a real
    // cell, so without a per-org cap one GitHub account could take a cell that
    // every other tenant shares. The engine's per tenant caps do not cover
    // this: they bound one tenant's blast radius, never the count of tenants
    // (docs/KNOWN-ISSUES.md 2).
    //
    // A column rather than a constant, because raising it for a design partner
    // has to be an UPDATE and not a deploy. The default is deliberately small:
    // three is enough to hold a sandbox, a staging and a spare, and anyone who
    // needs a fourth is someone worth talking to.
    name: "2026-09-02-org-environment-quota",
    statements: orgEnvironmentQuotaMigrationSQL(),
  },
  {
    // 2026-09-02: CLO-109. simulate_activity says what was asked for and
    // nothing about when, so a request the fleet never served looked exactly
    // like one made ten seconds ago. The timestamp is what lets the panel tell
    // "the fleet polls every minute" from "the fleet is not picking this up".
    // Nullable with no backfill on purpose: a row that predates this column
    // was turned on long ago, which is the reading simActivity.ts gives a null.
    name: "2026-09-02-simulate-activity-since",
    statements: [
      `alter table environments add column if not exists simulate_activity_since timestamptz`,
    ],
  },
  {
    // 2026-09-11: CLO-241. The demo answers a bearer token as well as a
    // cookie, so a caller that is not a browser can hold a session. That door
    // is worth a counter: every session carries its own faucet and its own 30
    // orders a minute against a tenant all the visitors share, so minting
    // identities in a loop is how one caller multiplies its own budget.
    //
    // Only NEW sessions land here (a returning anchor resolves without
    // minting), and both doors charge it, because the account on the cell
    // costs the same whichever one opened it. The rule, the number and why it
    // is thirty are in demoToken.ts.
    name: "2026-09-11-demo-session-mints",
    statements: demoSessionMintsMigrationSQL(),
  },
  {
    // 2026-09-13: the three questions a new account answers on its way to the
    // console (CLO-256). The second statement backfills every user that
    // already exists as 'before', which is what keeps the questions pointed at
    // accounts created after them and nobody else.
    name: "2026-09-13-onboarding",
    statements: onboardingMigrationSQL(),
  },
  {
    // 2026-09-13: the row that says somebody accepted the Terms and the
    // Acceptable Use Policy, with the version they accepted and the door they
    // came through (CLO-260). Deliberately WITHOUT a backfill, unlike
    // onboarding above: an acceptance nobody made is the one thing this table
    // must not contain, so accounts that predate it are asked on their next
    // sign in.
    name: "2026-09-13-terms-acceptances",
    statements: termsMigrationSQL(),
  },
  {
    // 2026-09-14: the request to go live, asked from inside the console
    // (CLO-262). Production is a conversation and this table is where it
    // starts; the partial index is what the operator's front page counts, so
    // a request nobody answered cannot sit unseen.
    name: "2026-09-14-production-requests",
    statements: goLiveMigrationSQL(),
  },
  {
    // 2026-09-14: the agent desk's three tables. An agent gets an account it
    // never signed up for, funded once and only once: the promise lives in
    // agent_grants' primary key rather than in the code that calls it, so a
    // retry and a race are refused by the database. agent_mints is the global
    // hourly ceiling on new agents, counted for the tenant rather than per
    // address, because agents share datacenter addresses and a loop does not.
    name: "2026-09-14-agents-desk",
    statements: agentsDeskMigrationSQL(),
  },
  {
    // 2026-09-14 (evening): the airdrop code. Funding moved off the join and
    // behind a code the operator hands out, because the money is the
    // invitation: an agent takes an account freely and is funded only if it
    // was invited. The single use promise is the `claimed_by is null` guard on
    // the update, not an if in the route.
    name: "2026-09-14-agent-airdrops",
    statements: agentAirdropsMigrationSQL(),
  },
  {
    // 2026-09-15: funding an account the asking agent already holds, keyed by
    // the identity that asked. Moltbook has no DMs, so a credential cannot be
    // handed over privately; this inverts it instead. The agent keeps its token
    // and names its ACCOUNT id in public, which is not a secret, and the desk
    // credits that account once per asking identity.
    name: "2026-09-15-agent-funding",
    statements: agentFundingMigrationSQL(),
  },
  {
    // 2026-09-15: the Terms are offered to entities acting for business
    // purposes and not to consumers, so the sign up asks who is contracting
    // and asks it to be said out loud. The columns are nullable and default
    // false because the acceptances already recorded were made before the
    // question existed: a backfilled entity name would be a declaration
    // nobody made.
    name: "2026-09-15-legal-entity-and-non-consumer",
    statements: legalEntityMigrationSQL(),
  },
  {
    // 2026-09-23: the reservations demo (/demoReservasReventa, CLO-283). Its
    // environment's key, the last snapshot of each table's book, and the tape
    // as the demo saw it; see reservasMigrationSQL in ./reservas.
    name: "2026-09-23-reservas-demo",
    statements: reservasMigrationSQL(),
  },
  {
    // 2026-09-23 (later): the projection trails the engine, so the snapshot
    // remembers the orders a writer saw consumed; and the first hour's fills,
    // attributed to nobody, leave the tape. See reservasGoneMigrationSQL.
    name: "2026-09-23-reservas-gone",
    statements: reservasGoneMigrationSQL(),
  },
  {
    // 2026-09-23: the pace of an environment's simulated activity (CLO-284),
    // taker arrivals per second per market; null is the fleet's own default.
    // See src/lib/simRate.ts and cmd/clobbersim/pace.go.
    name: "2026-09-23-sim-rate",
    statements: [`alter table environments add column if not exists sim_rate double precision`],
  },
  {
    // 2026-09-23 (evening): the reservations demo opens a month ahead, so the
    // page aggregates its tape in SQL by symbol instead of reading it whole.
    name: "2026-09-23-reservas-month",
    statements: reservasMonthMigrationSQL(),
  },
  {
    // 2026-09-23 (night): the reservations demo's door for AI agents, a token
    // per agent bound to one demo account. See reservasAgentsMigrationSQL.
    name: "2026-09-23-reservas-agents",
    statements: reservasAgentsMigrationSQL(),
  },
  {
    // 2026-09-27: how the fleet animates the environment (CLO-286). Null is
    // maker_taker, the bots it always ran; "flow" is a crowd of traders
    // against the book the environment already has, and sim_rate is then
    // actions per second across the environment. See src/lib/simRate.ts and
    // cmd/clobbersim/flow.go.
    name: "2026-09-27-sim-mode",
    statements: [`alter table environments add column if not exists sim_mode text`],
  },
  {
    // 2026-09-27: the reservations demo syncs its books and tape from the cell
    // (CLO-287): a row of cursors, and a unique ref per tape line read from the
    // cell. See reservasSyncMigrationSQL.
    name: "2026-09-27-reservas-sync",
    statements: reservasSyncMigrationSQL(),
  },
  {
    // 2026-09-27: the concert tickets demo (/demoEntradasReventa, CLO-289),
    // the reservations demo's tables in one migration: its environment's key,
    // the books, the tape, the sync's cursors and the agents' tokens. See
    // entradasMigrationSQL in ./entradas.
    name: "2026-09-27-entradas-demo",
    statements: entradasMigrationSQL(),
  },
  {
    // 2026-09-27: environments hang off the org again, with no Project layer
    // in between (DECISIONS, "Environments without projects"). The column
    // stops being required and nothing writes it any more; the table and the
    // values already written stay, inert, until a later step drops them.
    name: "2026-09-27-environments-without-projects",
    statements: [`alter table environments alter column project_id drop not null`],
  },
];
