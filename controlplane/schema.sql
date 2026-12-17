-- controlplane schema (P2, docs/BACKLOG.md "Decisions this plan takes"): its own schema,
-- "controlplane", on the regional projection database, never the dashboard's own tables (P2, P3).
-- Applied by PGStore.Open via Migrate, idempotent (IF NOT EXISTS throughout, same discipline as
-- store/store.go), and tracked in schema_migrations so a future migration can tell what has
-- already run.

CREATE TABLE IF NOT EXISTS schema_migrations (
	version    int PRIMARY KEY,
	applied_at timestamptz NOT NULL DEFAULT now()
);

-- admin_url and admin_token_ref are additive (W6-B2): only Publish's projection into
-- routing_versions ever leaves this table, and it only ever takes id/region/kind/api_url/
-- router_url/feed_url, never these two. admin_token_ref is a NAME (an env var or a file path),
-- never the admin bearer token itself.
CREATE TABLE IF NOT EXISTS cells (
	id              text PRIMARY KEY,
	region          text NOT NULL,
	kind            text NOT NULL,
	api_url         text NOT NULL,
	router_url      text NOT NULL,
	feed_url        text NOT NULL,
	admin_url       text NOT NULL DEFAULT '',
	admin_token_ref text NOT NULL DEFAULT '',
	max_tenants     integer NOT NULL DEFAULT 0
);

-- ALTER ... ADD COLUMN IF NOT EXISTS, for a "cells" table that already existed before W6-B2: the
-- CREATE TABLE IF NOT EXISTS above is a no-op against it, so the columns must be added here too.
ALTER TABLE cells ADD COLUMN IF NOT EXISTS admin_url text NOT NULL DEFAULT '';
ALTER TABLE cells ADD COLUMN IF NOT EXISTS admin_token_ref text NOT NULL DEFAULT '';

-- max_tenants is how many tenants placement will put on this cell (CLO-258). 0 means the row
-- never said and controlplane.DefaultMaxTenants applies; a negative number is a cell somebody
-- deliberately uncapped. The DEFAULT is 0 rather than the number itself so the policy lives in
-- one place, in Go, where TenantCeiling and its tests are.
ALTER TABLE cells ADD COLUMN IF NOT EXISTS max_tenants integer NOT NULL DEFAULT 0;

-- kind is the environment kind (sandbox|production|staging, CLAUDE.md's object model); tier is
-- which cell class placement actually put it on (shared|dedicated, W6-B3). The two are
-- independent: a sandbox can sit on a dedicated cell and a production can sit on a shared one.
CREATE TABLE IF NOT EXISTS tenants (
	id                  text PRIMARY KEY,
	cell_id             text NOT NULL,
	kind                text NOT NULL,
	tier                text NOT NULL DEFAULT 'shared',
	region              text NOT NULL,
	maintenance_window  text NOT NULL DEFAULT ''
);

-- Additive, same discipline as cells.admin_url above: a "tenants" table from before W6-B3 gets
-- the column here since CREATE TABLE IF NOT EXISTS is a no-op against it.
ALTER TABLE tenants ADD COLUMN IF NOT EXISTS tier text NOT NULL DEFAULT 'shared';

-- A tenant's own rate ceiling, sustained requests per second per class, overriding the row its
-- plan sells (CLO-227). NULLABLE and with no default on purpose: 0 is a real value in this
-- column, ratelimit.Unmetered, "no ceiling on this class", so NULL is the only thing left to
-- mean "no exception, meter it at its plan". The two are written together or both left NULL.
ALTER TABLE tenants ADD COLUMN IF NOT EXISTS rate_orders_per_second integer;
ALTER TABLE tenants ADD COLUMN IF NOT EXISTS rate_other_per_second integer;

-- hash is the key's sha256, lowercase hex, the same encoding routing.Encode uses for
-- Table.Keys, so a row here and a canonical routing.Table entry are the same string.
CREATE TABLE IF NOT EXISTS keys (
	hash      text PRIMARY KEY,
	tenant_id text NOT NULL
);

-- key_id is additive (W6-B4): a revoke call (DELETE .../keys/{id}) arrives with the id
-- gateway/admin.go's mintKey hands back, not the hash, so the index needs a way from id to
-- hash. A "keys" table from before W6-B4 gets the column here since CREATE TABLE IF NOT EXISTS
-- is a no-op against it. The partial unique index excludes the '' default so pre-existing rows
-- never collide with each other on backfill.
ALTER TABLE keys ADD COLUMN IF NOT EXISTS key_id text NOT NULL DEFAULT '';
CREATE UNIQUE INDEX IF NOT EXISTS keys_key_id_idx ON keys (key_id) WHERE key_id <> '';

CREATE TABLE IF NOT EXISTS publishable_keys (
	key       text PRIMARY KEY,
	tenant_id text NOT NULL
);

-- The log every Publish appends to: one row per version, holding exactly what Sign produced
-- (routing.Encode's canonical bytes and the ed25519 signature over them), never recomputed.
CREATE TABLE IF NOT EXISTS routing_versions (
	version         bigint PRIMARY KEY,
	canonical_bytes bytea NOT NULL,
	signature       bytea NOT NULL,
	published_at    timestamptz NOT NULL DEFAULT now()
);

-- The single row Publish locks with SELECT ... FOR UPDATE to serialise the version bump: two
-- concurrent publishers must never hand out the same next version, and a row lock inside one
-- transaction is what makes "read the current version, compute the next, write it" atomic
-- against a second such transaction.
CREATE TABLE IF NOT EXISTS routing_publish_lock (
	id      int PRIMARY KEY,
	version bigint NOT NULL DEFAULT 0
);

INSERT INTO routing_publish_lock (id, version) VALUES (1, 0) ON CONFLICT (id) DO NOTHING;

-- One row per cell per minute, written by the health scraper (W6-B2). capacity is the raw
-- healthz "capacity" object (W5-A4), null when the cell answered without one, or did not answer
-- at all this minute.
CREATE TABLE IF NOT EXISTS cell_minutes (
	cell_id   text        NOT NULL,
	minute    timestamptz NOT NULL,
	reachable boolean     NOT NULL,
	capacity  jsonb,
	PRIMARY KEY (cell_id, minute)
);

-- One row per tenant per minute, written by the usage scraper (W6-B5, usage.go) from each cell's
-- /metrics. commands, commands_by_kind, refusals and engine_nanos are DELTAS since the previous
-- scrape of that tenant's cell (or the raw total when reset is true, meaning the cell's counters
-- were lower than last seen, so the process restarted: see docs/DECISIONS.md, "Usage is
-- aggregated by scraping, priced by nobody yet"). price_levels and resting_orders are gauges, so
-- they hold the latest reading, never a delta. cell_id is the tenant's cell at scrape time.
-- clobber_ws_connections is cell-wide, not per tenant, so it stays in cell_minutes, not here.
CREATE TABLE IF NOT EXISTS usage_minutes (
	tenant           text        NOT NULL,
	minute           timestamptz NOT NULL,
	cell_id          text        NOT NULL,
	commands         bigint      NOT NULL DEFAULT 0,
	commands_by_kind jsonb,
	refusals         bigint      NOT NULL DEFAULT 0,
	engine_nanos     bigint      NOT NULL DEFAULT 0,
	price_levels     int         NOT NULL DEFAULT 0,
	resting_orders   int         NOT NULL DEFAULT 0,
	reset            boolean     NOT NULL DEFAULT false,
	PRIMARY KEY (tenant, minute)
);

-- trades is the meter the invoice reads (matches, both legs counted once), a delta like commands
-- and subject to the same reset rule. Additive DDL on an existing table rather than a column in
-- the CREATE TABLE above, so a deployed database picks it up on the next start without a rebuild.
ALTER TABLE usage_minutes ADD COLUMN IF NOT EXISTS trades bigint NOT NULL DEFAULT 0;

-- One row per tenant per UTC day, rolled up from usage_minutes once an hour (W6-B5, usage.go),
-- idempotently: commands, refusals and engine_nanos are sums of the day's minute deltas;
-- max_resting_orders and max_price_levels are the day's peak gauge reading, never a sum.
CREATE TABLE IF NOT EXISTS usage_daily (
	tenant             text        NOT NULL,
	day                timestamptz NOT NULL,
	commands           bigint      NOT NULL DEFAULT 0,
	refusals           bigint      NOT NULL DEFAULT 0,
	engine_nanos       bigint      NOT NULL DEFAULT 0,
	max_resting_orders int         NOT NULL DEFAULT 0,
	max_price_levels   int         NOT NULL DEFAULT 0,
	PRIMARY KEY (tenant, day)
);

-- The day's trades, summed from the minute deltas, same additive reason as above.
ALTER TABLE usage_daily ADD COLUMN IF NOT EXISTS trades bigint NOT NULL DEFAULT 0;

-- One row per migration (W7-B6, migrate.go): an environment moving from source_cell to
-- target_cell, run as the ten-step choreography DECISIONS.md records. state is one of
-- scheduled|running|succeeded|failed. halt_duration_ms is halt-started to resume-finished,
-- filled in once the resume step completes.
CREATE TABLE IF NOT EXISTS migrations (
	id               text PRIMARY KEY,
	env              text        NOT NULL,
	source_cell      text        NOT NULL,
	target_cell      text        NOT NULL,
	"when"           text        NOT NULL DEFAULT 'now',
	state            text        NOT NULL DEFAULT 'scheduled',
	halt_duration_ms bigint      NOT NULL DEFAULT 0,
	detail           text        NOT NULL DEFAULT '',
	created_at       timestamptz NOT NULL DEFAULT now(),
	hold_deadline_ms integer     NOT NULL DEFAULT 0
);
-- hold_deadline_ms (schema 8): how long the routers hold the tenant's REST for this move, in
-- milliseconds, 0 for the router's default; kept on the row so a window migration runs with the
-- bound it was created with. ADD COLUMN for the migrations table that predates it.
ALTER TABLE migrations ADD COLUMN IF NOT EXISTS hold_deadline_ms integer NOT NULL DEFAULT 0;

-- One row per step of one migration's run, in the runbook's order: halt, quiesce, snapshot,
-- merge, hash, flip, resume, evict, done.
CREATE TABLE IF NOT EXISTS migration_steps (
	migration_id text        NOT NULL,
	step         text        NOT NULL,
	started_at   timestamptz NOT NULL,
	finished_at  timestamptz,
	ok           boolean     NOT NULL DEFAULT false,
	detail       text        NOT NULL DEFAULT '',
	PRIMARY KEY (migration_id, step)
);

-- One row per proposal the rebalancer (W8-B7, rebalance.go) writes for a shared cell it found
-- over the corrected M5.5 trigger (P6, ROADMAP Phase 4) for at least 8 of the last 10 minutes.
-- target_cell is '' when reason is "no headroom" (no candidate cell qualified). metrics is the
-- computed evidence (which thresholds fired, the tenant's usage share, the candidate's headroom),
-- kept as jsonb rather than its own columns because it is read-only evidence, never queried on.
-- state is one of proposed|executed|dismissed|failed: executed means a migration was created for
-- it (shadow mode never reaches this state); failed means that migration failed.
CREATE TABLE IF NOT EXISTS rebalance_proposals (
	id          text        PRIMARY KEY,
	created_at  timestamptz NOT NULL DEFAULT now(),
	cell_id     text        NOT NULL,
	tenant      text        NOT NULL,
	target_cell text        NOT NULL DEFAULT '',
	reason      text        NOT NULL DEFAULT '',
	metrics     jsonb,
	state       text        NOT NULL DEFAULT 'proposed'
);
