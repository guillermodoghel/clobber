// Package store holds the Postgres query side: projections of orders, fills and trades derived
// from the journal, plus the reads the gateway serves from them (public tape, fills history,
// last_price, volume_24h, orders past the engine's retention window).
//
// Projections are derived, never authoritative. They are rebuilt from the command log, and any
// drift between a projection and engine state is a bug in the projector, fixed by rebuilding,
// never by patching a row in place. The write path never waits for this package: a database that
// is down, slow or missing degrades history reads and nothing else.
//
// Everything numeric is scaled int64, exactly as the engine speaks it, never NUMERIC and never a
// float: the scales live on the markets row, formatting happens at the HTTP edge, and any
// aggregation this side computes (volume, candles) is integer arithmetic on the same numbers the
// engine used, so two computations of the same figure are byte-identical.
package store

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Store is one regional projection database. Several cells may write it (one projector each);
// reads are tenant-scoped like everything else in the system.
type Store struct {
	pool    *pgxpool.Pool
	schema  string
	breaker *WebhookBreaker
}

// Option configures Open.
type Option func(*Store)

// WithSchema pins every connection of the pool to one Postgres schema, and Migrate creates it.
// It is how a projection shares a database that belongs to something else (the sandbox rides
// the dashboard's Supabase in a schema of its own, decided 2026-08-16) without either side
// seeing the other's tables. The pin is a per-connection SET search_path, which requires a
// direct or session-pooled connection: a transaction-mode pooler swaps the server connection
// underneath and the setting with it.
func WithSchema(name string) Option {
	return func(s *Store) { s.schema = name }
}

// Open prepares a connection pool for dsn. It does not dial: a database that is unreachable at
// process start must not stop the cell from serving, so the first actual connection happens on
// the first query, and its failure is that caller's to handle.
func Open(ctx context.Context, dsn string, opts ...Option) (*Store, error) {
	s := &Store{}
	for _, o := range opts {
		o(s)
	}
	if s.schema != "" && !validSchemaName(s.schema) {
		return nil, fmt.Errorf("store: schema %q is not a plain identifier", s.schema)
	}
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		return nil, fmt.Errorf("store: parsing dsn: %w", err)
	}
	if s.schema != "" {
		schema := s.schema
		cfg.AfterConnect = func(ctx context.Context, conn *pgx.Conn) error {
			_, err := conn.Exec(ctx, `SET search_path TO `+schema)
			return err
		}
	}
	// One QueryTracer for the pool puts a client span on every statement this package runs
	// (store/trace.go), so the database shows up as something the cell talks to rather than as
	// unexplained time inside a projector pass.
	cfg.ConnConfig.Tracer = newDBTracer(cfg.ConnConfig)
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("store: preparing pool: %w", err)
	}
	s.pool = pool
	s.breaker = newWebhookBreaker(s)
	return s, nil
}

// validSchemaName admits exactly the names that need no quoting, which is what lets the SET
// and the CREATE SCHEMA concatenate without an injection surface.
func validSchemaName(name string) bool {
	for i, r := range name {
		switch {
		case r >= 'a' && r <= 'z', r == '_':
		case r >= '0' && r <= '9':
			if i == 0 {
				return false
			}
		default:
			return false
		}
	}
	return name != ""
}

func (s *Store) Close() { s.pool.Close() }

// migrateLockKey serialises Migrate across processes: several cells in a region share the
// database and may start at once.
const migrateLockKey = 0x0c10bbe7

// schema is the projection's DDL, idempotent by IF NOT EXISTS. tenant_id leads every key, which
// is what makes a per-tenant extract filtering rather than surgery and keeps the adversarial
// isolation tests expressible against the query side.
var schema = []string{
	`CREATE TABLE IF NOT EXISTS progress (
		cell text PRIMARY KEY,
		seq  bigint NOT NULL
	)`,

	// The idempotency window's cold half: the events a keyed command produced, under the key
	// hash the engine arbitrates by, for the replay that arrives after the engine let the
	// bytes go (engine.idemHotNanos). Written by the projector from the same events every
	// other table is built from, so it is a projection like the rest: rebuilt from the
	// stream, never source of truth. The engine still decides whether a key is a replay; this
	// table only says what the answer was. Purged by the projector on the journal's own
	// clock at the contract's window plus an hour of grace (see purgeReplays).
	`CREATE TABLE IF NOT EXISTS idem_replays (
		tenant_id  text   NOT NULL,
		key_hash   bytea  NOT NULL,
		seq        bigint NOT NULL,
		num_events int    NOT NULL,
		events     bytea  NOT NULL,
		at         bigint NOT NULL,
		PRIMARY KEY (tenant_id, key_hash)
	)`,
	`CREATE INDEX IF NOT EXISTS idem_replays_by_at ON idem_replays (at)`,

	// The scales live here: price_scale is the settlement currency's, qty_scale the market's
	// own. seq is the market's event seq at the last projected change, the monotone guard.
	`CREATE TABLE IF NOT EXISTS markets (
		tenant_id           text   NOT NULL,
		market_id           text   NOT NULL,
		symbol              text   NOT NULL,
		kind                text   NOT NULL,
		status              text   NOT NULL,
		settlement_currency text   NOT NULL,
		price_scale         int    NOT NULL,
		qty_scale           int    NOT NULL,
		created_at          bigint NOT NULL,
		seq                 bigint NOT NULL,
		PRIMARY KEY (tenant_id, market_id)
	)`,

	// Append-only: one row per public trade, keyed by the market seq of its event, so double
	// delivery and migration overlap are no-ops by ON CONFLICT DO NOTHING.
	`CREATE TABLE IF NOT EXISTS trades (
		tenant_id  text   NOT NULL,
		market_id  text   NOT NULL,
		seq        bigint NOT NULL,
		trade_id   text   NOT NULL,
		price      bigint NOT NULL,
		qty        bigint NOT NULL,
		taker_side text   NOT NULL,
		at         bigint NOT NULL,
		PRIMARY KEY (tenant_id, market_id, seq)
	)`,
	`CREATE INDEX IF NOT EXISTS trades_by_time ON trades (tenant_id, market_id, at)`,

	`CREATE TABLE IF NOT EXISTS fills (
		tenant_id  text   NOT NULL,
		market_id  text   NOT NULL,
		seq        bigint NOT NULL,
		fill_id    text   NOT NULL,
		trade_id   text   NOT NULL,
		order_id   text   NOT NULL,
		account_id text   NOT NULL,
		side       text   NOT NULL,
		price      bigint NOT NULL,
		qty        bigint NOT NULL,
		liquidity  text   NOT NULL,
		fee        bigint NOT NULL,
		at         bigint NOT NULL,
		PRIMARY KEY (tenant_id, market_id, seq)
	)`,
	`CREATE INDEX IF NOT EXISTS fills_by_account ON fills (tenant_id, account_id, at DESC, market_id DESC, seq DESC)`,
	`CREATE INDEX IF NOT EXISTS fills_by_order ON fills (tenant_id, order_id, seq)`,

	// Mutable rows: the whole row is a snapshot of the order taken from the projector's engine
	// state right after the command that touched it, upserted monotonically by the market seq
	// of that touch. A stale double delivery loses the WHERE and changes nothing.
	`CREATE TABLE IF NOT EXISTS orders (
		tenant_id       text   NOT NULL,
		order_id        text   NOT NULL,
		market_id       text   NOT NULL,
		account_id      text   NOT NULL,
		client_order_id text   NOT NULL,
		side            text   NOT NULL,
		order_type      text   NOT NULL,
		price           bigint NOT NULL,
		qty             bigint NOT NULL,
		filled_qty      bigint NOT NULL,
		status          text   NOT NULL,
		tif             text   NOT NULL,
		fees_paid       bigint NOT NULL,
		created_at      bigint NOT NULL,
		updated_at      bigint NOT NULL,
		seq             bigint NOT NULL,
		PRIMARY KEY (tenant_id, order_id)
	)`,
	`CREATE INDEX IF NOT EXISTS orders_by_account ON orders (tenant_id, account_id, created_at DESC)`,

	// Append-only, like trades: one row per balance movement, keyed by the seq of its event.
	// market_id is empty for environment scoped entries (credits, which ride the tenant
	// sequence), so the primary key covers both sequence spaces without colliding.
	`CREATE TABLE IF NOT EXISTS ledger_entries (
		tenant_id   text   NOT NULL,
		market_id   text   NOT NULL,
		seq         bigint NOT NULL,
		account_id  text   NOT NULL,
		currency    text   NOT NULL,
		reason      text   NOT NULL,
		total_delta bigint NOT NULL,
		held_delta  bigint NOT NULL,
		total       bigint NOT NULL,
		held        bigint NOT NULL,
		note        text   NOT NULL,
		at          bigint NOT NULL,
		PRIMARY KEY (tenant_id, market_id, seq)
	)`,
	`CREATE INDEX IF NOT EXISTS ledger_by_account
		ON ledger_entries (tenant_id, account_id, at DESC, market_id DESC, seq DESC)`,

	// The webhook delivery queue: enqueued exactly once by the projector (the event id keys the
	// row) inside the projection transaction, drained by the cell's dispatcher. cell scopes the
	// drain, because only a delivery's own cell can answer whether its registration still
	// exists.
	`CREATE TABLE IF NOT EXISTS webhook_deliveries (
		tenant_id    text   NOT NULL,
		webhook_id   text   NOT NULL,
		event_id     text   NOT NULL,
		cell         text   NOT NULL,
		url          text   NOT NULL,
		event_type   text   NOT NULL,
		payload      text   NOT NULL,
		status       text   NOT NULL DEFAULT 'pending',
		attempts     int    NOT NULL DEFAULT 0,
		next_at      bigint NOT NULL,
		created_at   bigint NOT NULL,
		delivered_at bigint,
		PRIMARY KEY (tenant_id, webhook_id, event_id)
	)`,
	`CREATE INDEX IF NOT EXISTS webhook_due
		ON webhook_deliveries (cell, next_at) WHERE status = 'pending'`,
	// The dispatcher picks its batch per registration rather than by taking the oldest rows on
	// the cell (store/webhooks.go, due), so both halves of that read, which endpoints owe
	// something and what one of them owes next, walk this index instead of the whole backlog.
	`CREATE INDEX IF NOT EXISTS webhook_due_by_endpoint
		ON webhook_deliveries (cell, tenant_id, webhook_id, next_at) WHERE status = 'pending'`,

	// The breaker's state, one row per registration it has ever suspended (store/webhook_endpoints.go).
	// Keyed without a cell: a suspension is a fact about a customer's server, so a tenant that
	// migrates within the region carries it, unlike the queue rows, which are drained by the cell
	// that queued them.
	`CREATE TABLE IF NOT EXISTS webhook_endpoints (
		tenant_id  text   NOT NULL,
		webhook_id text   NOT NULL,
		suspended  bool   NOT NULL DEFAULT false,
		since      bigint NOT NULL,
		reason     text   NOT NULL DEFAULT '',
		dropped    bigint NOT NULL DEFAULT 0,
		PRIMARY KEY (tenant_id, webhook_id)
	)`,

	// retried_at is when a hand retry put a terminal delivery back in the queue (CLO-267), and
	// the only reason it exists is the 24 hour window: the dispatcher gives up on age, so a row
	// requeued three days after it was created would be abandoned on its first failure if the
	// age still ran from created_at. The window runs from COALESCE(retried_at, created_at),
	// which is created_at for every row nobody has retried. Additive DDL, so a deployed
	// database picks it up without a rebuild.
	`ALTER TABLE webhook_deliveries ADD COLUMN IF NOT EXISTS retried_at bigint`,

	// What the endpoint answered on the last attempt that reached the wire (CLO-266). Four
	// columns because a customer debugging a webhook asks four questions in a row: did it answer,
	// what did it say, how long did it take, and what was in the body. Until now the answer lived
	// in a span and in one log line on the give-up, neither of which a customer can read.
	//
	// last_status is NULL while no attempt has been recorded and 0 when the request never got a
	// response at all (a bad URL, a refused connection, a timeout); that distinction is the one
	// between "your server is rejecting us" and "your server is not there", and last_error
	// carries the transport failure behind the 0. last_body is a prefix, sanitized: it is
	// somebody else's server's output, so it is cut to webhookBodyKeep bytes on a rune boundary
	// and stripped of NUL, which Postgres text cannot hold at all.
	//
	// Additive DDL, so a deployed database picks it up without a rebuild, and every row that
	// predates it reads NULL, which is exactly "we did not record this".
	`ALTER TABLE webhook_deliveries ADD COLUMN IF NOT EXISTS last_status int`,
	`ALTER TABLE webhook_deliveries ADD COLUMN IF NOT EXISTS last_duration_ms int`,
	`ALTER TABLE webhook_deliveries ADD COLUMN IF NOT EXISTS last_error text NOT NULL DEFAULT ''`,
	`ALTER TABLE webhook_deliveries ADD COLUMN IF NOT EXISTS last_body text NOT NULL DEFAULT ''`,

	// The 1m candle materialization (DECISIONS, "Candles: the published readings"). bucket is the
	// unix second of the minute's open, UTC by integer arithmetic. first_seq and last_seq exist so
	// a rollup's open comes from the smallest first_seq and its close from the largest last_seq,
	// independent of arrival order. Rows are recomputed from the trades table inside the same
	// transaction that inserted the trades, so a stale recompute (from a smaller trade set) is
	// refused by the last_seq guard and double delivery cannot double-count volume.
	`CREATE TABLE IF NOT EXISTS candles_1m (
		tenant_id text   NOT NULL,
		market_id text   NOT NULL,
		bucket    bigint NOT NULL,
		open      bigint NOT NULL,
		high      bigint NOT NULL,
		low       bigint NOT NULL,
		close     bigint NOT NULL,
		volume    bigint NOT NULL,
		trades    bigint NOT NULL,
		first_seq bigint NOT NULL,
		last_seq  bigint NOT NULL,
		PRIMARY KEY (tenant_id, market_id, bucket)
	)`,

	// Per market minute rollups (docs/DECISIONS.md, "Per market minute rollups live in the
	// projection", M5.4). One row per market per UTC minute: counts and sums added to at flush,
	// never overwritten, guarded by last_seq the same way the other idempotent writes are.
	// book_levels_end and ws_subs_end stay null until an event kind carries that information;
	// no per-market label ever reaches Prometheus (the cardinality rule), this table is where
	// the per-market numbers live instead.
	`CREATE TABLE IF NOT EXISTS market_minutes (
		tenant_id      text        NOT NULL,
		market_id      text        NOT NULL,
		minute         timestamptz NOT NULL,
		orders         bigint      NOT NULL DEFAULT 0,
		cancels        bigint      NOT NULL DEFAULT 0,
		trades         bigint      NOT NULL DEFAULT 0,
		volume_lots    bigint      NOT NULL DEFAULT 0,
		notional_minor bigint      NOT NULL DEFAULT 0,
		book_levels_end int,
		ws_subs_end     int,
		last_seq       bigint      NOT NULL DEFAULT 0,
		PRIMARY KEY (tenant_id, market_id, minute)
	)`,

	// engine_nanos (W6-E2, ROADMAP.md "The three per tenant numbers, with their roles kept
	// separate"): the sampled engine time the gateway's per market accumulator drains once per
	// projector flush, added into the CURRENT minute by wall clock. It is not derived from an
	// event and carries no seq, so it never gates on last_seq the way the columns above do, and
	// it is additive DDL on an existing table rather than a field on the original CREATE TABLE,
	// so a deployed database picks it up without a rebuild.
	`ALTER TABLE market_minutes ADD COLUMN IF NOT EXISTS engine_nanos bigint NOT NULL DEFAULT 0`,

	// Hourly rollups of market_minutes (docs/BACKLOG.md W6-E1, M5.4's 13 month billing
	// window). Built by the retention sweep, not by the projector: every complete hour still
	// present in market_minutes gets its sums recomputed from scratch and upserted here, so a
	// stale rerun changes nothing once that hour's minutes are gone. book_levels_end and
	// ws_subs_end carry the latest non-null minute's value in the hour, the same "last
	// observed" reading market_minutes itself keeps. minutes_rolled is how many minute rows
	// contributed, which on a sparse market is less than 60.
	`CREATE TABLE IF NOT EXISTS market_hours (
		tenant_id       text        NOT NULL,
		market_id       text        NOT NULL,
		hour            timestamptz NOT NULL,
		orders          bigint      NOT NULL DEFAULT 0,
		cancels         bigint      NOT NULL DEFAULT 0,
		trades          bigint      NOT NULL DEFAULT 0,
		volume_lots     bigint      NOT NULL DEFAULT 0,
		notional_minor  bigint      NOT NULL DEFAULT 0,
		book_levels_end int,
		ws_subs_end     int,
		minutes_rolled  int         NOT NULL DEFAULT 0,
		PRIMARY KEY (tenant_id, market_id, hour)
	)`,
}

// Migrate creates or completes the schema, under an advisory lock so concurrent projectors do
// not race the DDL.
func (s *Store) Migrate(ctx context.Context) error {
	conn, err := s.pool.Acquire(ctx)
	if err != nil {
		return fmt.Errorf("store: acquiring connection for migrate: %w", err)
	}
	defer conn.Release()
	if _, err := conn.Exec(ctx, `SELECT pg_advisory_lock($1)`, migrateLockKey); err != nil {
		return fmt.Errorf("store: taking the migrate lock: %w", err)
	}
	defer conn.Exec(context.WithoutCancel(ctx), `SELECT pg_advisory_unlock($1)`, migrateLockKey)
	if s.schema != "" {
		if _, err := conn.Exec(ctx, `CREATE SCHEMA IF NOT EXISTS `+s.schema); err != nil {
			return fmt.Errorf("store: creating schema %s: %w", s.schema, err)
		}
	}
	for _, ddl := range schema {
		if _, err := conn.Exec(ctx, ddl); err != nil {
			return fmt.Errorf("store: migrating: %w", err)
		}
	}
	return nil
}

// watermark reads a cell's projection progress: the highest journal sequence whose rows are
// durably in the database. Zero for a cell never seen.
func (s *Store) watermark(ctx context.Context, cell string) (uint64, error) {
	var seq int64
	err := s.pool.QueryRow(ctx, `SELECT seq FROM progress WHERE cell = $1`, cell).Scan(&seq)
	if err == pgx.ErrNoRows {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("store: reading progress for %s: %w", cell, err)
	}
	return uint64(seq), nil
}

// ResetCell clears cell's progress row so the next projector to claim that id starts from
// sequence zero against whatever journal now lives there, rather than inheriting the previous
// incarnation's watermark (CLO-40: a cell id is not unique across time, only slot naming makes
// reuse the normal case, and a stale watermark stood against a fresh journal looks like lag
// forever, or worse, silently skips the whole log).
//
// It refuses, loudly and by count, while any webhook_deliveries row for cell is still pending: a
// pending delivery queued against the cell being recycled is a real, undelivered obligation, and
// deleting it out from under the caller is not this method's job. Whoever provisions a cell must
// drain or otherwise account for those rows first; ResetCell will not do it silently.
func (s *Store) ResetCell(ctx context.Context, cell string) error {
	var pending int64
	err := s.pool.QueryRow(ctx,
		`SELECT count(*) FROM webhook_deliveries WHERE cell = $1 AND status = 'pending'`,
		cell).Scan(&pending)
	if err != nil {
		return fmt.Errorf("store: counting pending deliveries for %s: %w", cell, err)
	}
	if pending > 0 {
		return fmt.Errorf("store: refusing to reset cell %s: %d webhook_deliveries row(s) are "+
			"still pending for it; drain or reassign them before recycling this cell id", cell, pending)
	}
	if _, err := s.pool.Exec(ctx, `DELETE FROM progress WHERE cell = $1`, cell); err != nil {
		return fmt.Errorf("store: clearing progress for %s: %w", cell, err)
	}
	return nil
}
