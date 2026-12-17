package controlplane

import (
	"context"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/clobberhq/clobber/controlplane/routing"
	"github.com/clobberhq/clobber/engine"
)

// pgSchema is the fixed Postgres schema name the control plane owns (P2: "controlplane" on
// projection-db-1), never the dashboard's own tables and never configurable, so there is exactly
// one place that answers "where do these tables live."
const pgSchema = "controlplane"

// schemaDDL is controlplane/schema.sql, applied by Migrate. Embedded rather than read from disk
// so the binary carries its own migration.
//
//go:embed schema.sql
var schemaDDL string

// schemaVersion is the current migration's version, recorded into schema_migrations once applied.
// 2: W6-B2 adds cells.admin_url, cells.admin_token_ref and the cell_minutes table.
// 3: W6-B3 adds tenants.tier (shared|dedicated), separate from tenants.kind (the environment kind).
// 4: W6-B4 adds keys.key_id, so a revoke by id can find the hash to drop.
// 5: W6-B5 adds usage_minutes and usage_daily, the per tenant usage aggregation tables.
// 6: W7-B6 adds migrations and migration_steps, the tenant migration state machine's rows.
// 7: W8-B7 adds rebalance_proposals, the rebalancer's proposal rows.
// 8: migrations.hold_deadline_ms, the routers' hold bound for one move (2026-09-01, the deploy of
// a 242 MB tenant).
// 9: usage_minutes.trades and usage_daily.trades, the meter the invoice reads (2026-09-07).
// 10: tenants.rate_orders_per_second and tenants.rate_other_per_second, a tenant's own rate
// ceiling, nullable because 0 means unmetered and NULL means "meter it at its plan" (2026-09-08).
const schemaVersion = 10

// migrateLockKey serialises Migrate across processes sharing the database, same discipline as
// store.Store.Migrate.
const migrateLockKey = 0x0c10cafe

// PGStore is the Postgres implementation of Store.
type PGStore struct {
	pool *pgxpool.Pool
}

// OpenPG prepares a connection pool for dsn, pinned to the controlplane schema, and applies the
// schema (Migrate) before returning: the card's "schema applied at Open" (this package has no
// separate serving step before that is safe, unlike store.Store, which defers Migrate to let a
// down database not block startup; the control plane is nothing but its schema, so there is no
// benefit to deferring here).
func OpenPG(ctx context.Context, dsn string) (*PGStore, error) {
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		return nil, fmt.Errorf("controlplane: parsing dsn: %w", err)
	}
	cfg.AfterConnect = func(ctx context.Context, conn *pgx.Conn) error {
		_, err := conn.Exec(ctx, `SET search_path TO `+pgSchema)
		return err
	}
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("controlplane: preparing pool: %w", err)
	}
	p := &PGStore{pool: pool}
	if err := p.migrate(ctx); err != nil {
		pool.Close()
		return nil, err
	}
	return p, nil
}

func (p *PGStore) migrate(ctx context.Context) error {
	conn, err := p.pool.Acquire(ctx)
	if err != nil {
		return fmt.Errorf("controlplane: acquiring connection for migrate: %w", err)
	}
	defer conn.Release()
	if _, err := conn.Exec(ctx, `SELECT pg_advisory_lock($1)`, migrateLockKey); err != nil {
		return fmt.Errorf("controlplane: taking the migrate lock: %w", err)
	}
	defer conn.Exec(context.WithoutCancel(ctx), `SELECT pg_advisory_unlock($1)`, migrateLockKey)

	if _, err := conn.Exec(ctx, `CREATE SCHEMA IF NOT EXISTS `+pgSchema); err != nil {
		return fmt.Errorf("controlplane: creating schema: %w", err)
	}
	if _, err := conn.Exec(ctx, schemaDDL); err != nil {
		return fmt.Errorf("controlplane: migrating: %w", err)
	}
	if _, err := conn.Exec(ctx,
		`INSERT INTO schema_migrations (version) VALUES ($1) ON CONFLICT (version) DO NOTHING`,
		schemaVersion,
	); err != nil {
		return fmt.Errorf("controlplane: recording schema_migrations: %w", err)
	}
	return nil
}

func (p *PGStore) Close() error {
	p.pool.Close()
	return nil
}

func (p *PGStore) PutCell(ctx context.Context, cell CellRecord) error {
	_, err := p.pool.Exec(ctx, `
		INSERT INTO cells (id, region, kind, api_url, router_url, feed_url, admin_url, admin_token_ref,
			max_tenants)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)
		ON CONFLICT (id) DO UPDATE SET
			region = EXCLUDED.region, kind = EXCLUDED.kind, api_url = EXCLUDED.api_url,
			router_url = EXCLUDED.router_url, feed_url = EXCLUDED.feed_url,
			admin_url = EXCLUDED.admin_url, admin_token_ref = EXCLUDED.admin_token_ref,
			max_tenants = EXCLUDED.max_tenants
	`, string(cell.Cell.ID), cell.Cell.Region, string(cell.Cell.Kind), cell.Cell.APIURL,
		cell.Cell.RouterURL, cell.Cell.FeedURL, cell.AdminURL, cell.AdminTokenRef, cell.MaxTenants)
	if err != nil {
		return fmt.Errorf("controlplane: put cell: %w", err)
	}
	return nil
}

func (p *PGStore) DeleteCell(ctx context.Context, id routing.CellID) error {
	tag, err := p.pool.Exec(ctx, `DELETE FROM cells WHERE id = $1`, string(id))
	if err != nil {
		return fmt.Errorf("controlplane: delete cell: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

func (p *PGStore) Cell(ctx context.Context, id routing.CellID) (CellRecord, error) {
	row := p.pool.QueryRow(ctx, `
		SELECT id, region, kind, api_url, router_url, feed_url, admin_url, admin_token_ref, max_tenants
		FROM cells WHERE id = $1
	`, string(id))
	rec, err := scanCellRecord(row)
	if err == pgx.ErrNoRows {
		return CellRecord{}, ErrNotFound
	}
	if err != nil {
		return CellRecord{}, fmt.Errorf("controlplane: reading cell: %w", err)
	}
	return rec, nil
}

func (p *PGStore) Cells(ctx context.Context) ([]CellRecord, error) {
	rows, err := p.pool.Query(ctx, `
		SELECT id, region, kind, api_url, router_url, feed_url, admin_url, admin_token_ref, max_tenants
		FROM cells
	`)
	if err != nil {
		return nil, fmt.Errorf("controlplane: listing cells: %w", err)
	}
	defer rows.Close()
	var out []CellRecord
	for rows.Next() {
		rec, err := scanCellRecord(rows)
		if err != nil {
			return nil, fmt.Errorf("controlplane: scanning cell: %w", err)
		}
		out = append(out, rec)
	}
	return out, rows.Err()
}

// pgxRow is the subset of pgx.Row / pgx.Rows scanCellRecord needs, so it works for both
// QueryRow's single row and Query's iterator.
type pgxRow interface {
	Scan(dest ...any) error
}

func scanCellRecord(row pgxRow) (CellRecord, error) {
	var rec CellRecord
	var id, kind string
	if err := row.Scan(&id, &rec.Cell.Region, &kind, &rec.Cell.APIURL, &rec.Cell.RouterURL,
		&rec.Cell.FeedURL, &rec.AdminURL, &rec.AdminTokenRef, &rec.MaxTenants); err != nil {
		return CellRecord{}, err
	}
	rec.Cell.ID = routing.CellID(id)
	rec.Cell.Kind = routing.CellKind(kind)
	return rec, nil
}

func (p *PGStore) PutCellMinute(ctx context.Context, cm CellMinute) error {
	_, err := p.pool.Exec(ctx, `
		INSERT INTO cell_minutes (cell_id, minute, reachable, capacity)
		VALUES ($1, $2, $3, $4)
		ON CONFLICT (cell_id, minute) DO UPDATE SET
			reachable = EXCLUDED.reachable, capacity = EXCLUDED.capacity
	`, string(cm.CellID), cm.Minute, cm.Reachable, cm.Capacity)
	if err != nil {
		return fmt.Errorf("controlplane: put cell minute: %w", err)
	}
	return nil
}

func (p *PGStore) CellMinutes(ctx context.Context, id routing.CellID) ([]CellMinute, error) {
	rows, err := p.pool.Query(ctx, `
		SELECT cell_id, minute, reachable, capacity FROM cell_minutes
		WHERE cell_id = $1 ORDER BY minute ASC
	`, string(id))
	if err != nil {
		return nil, fmt.Errorf("controlplane: listing cell minutes: %w", err)
	}
	defer rows.Close()
	var out []CellMinute
	for rows.Next() {
		var cellID string
		var cm CellMinute
		if err := rows.Scan(&cellID, &cm.Minute, &cm.Reachable, &cm.Capacity); err != nil {
			return nil, fmt.Errorf("controlplane: scanning cell minute: %w", err)
		}
		cm.CellID = routing.CellID(cellID)
		out = append(out, cm)
	}
	return out, rows.Err()
}

func (p *PGStore) PutUsageMinute(ctx context.Context, m UsageMinute) error {
	var byKind []byte
	if m.CommandsByKind != nil {
		b, err := json.Marshal(m.CommandsByKind)
		if err != nil {
			return fmt.Errorf("controlplane: encoding commands_by_kind: %w", err)
		}
		byKind = b
	}
	_, err := p.pool.Exec(ctx, `
		INSERT INTO usage_minutes
			(tenant, minute, cell_id, commands, commands_by_kind, trades, refusals, engine_nanos, price_levels, resting_orders, reset)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11)
		ON CONFLICT (tenant, minute) DO UPDATE SET
			cell_id = EXCLUDED.cell_id, commands = EXCLUDED.commands,
			commands_by_kind = EXCLUDED.commands_by_kind, trades = EXCLUDED.trades,
			refusals = EXCLUDED.refusals,
			engine_nanos = EXCLUDED.engine_nanos, price_levels = EXCLUDED.price_levels,
			resting_orders = EXCLUDED.resting_orders, reset = EXCLUDED.reset
	`, string(m.Tenant), m.Minute, string(m.CellID), m.Commands, byKind, m.Trades, m.Refusals,
		m.EngineNanos, m.PriceLevels, m.RestingOrders, m.Reset)
	if err != nil {
		return fmt.Errorf("controlplane: put usage minute: %w", err)
	}
	return nil
}

func (p *PGStore) UsageMinutes(ctx context.Context, tenant engine.TenantID, from, to time.Time) ([]UsageMinute, error) {
	rows, err := p.pool.Query(ctx, `
		SELECT tenant, minute, cell_id, commands, commands_by_kind, trades, refusals, engine_nanos, price_levels, resting_orders, reset
		FROM usage_minutes WHERE tenant = $1 AND minute >= $2 AND minute < $3 ORDER BY minute ASC
	`, string(tenant), from, to)
	if err != nil {
		return nil, fmt.Errorf("controlplane: listing usage minutes: %w", err)
	}
	defer rows.Close()
	var out []UsageMinute
	for rows.Next() {
		var um UsageMinute
		var t, cell string
		var byKind []byte
		if err := rows.Scan(&t, &um.Minute, &cell, &um.Commands, &byKind, &um.Trades, &um.Refusals,
			&um.EngineNanos, &um.PriceLevels, &um.RestingOrders, &um.Reset); err != nil {
			return nil, fmt.Errorf("controlplane: scanning usage minute: %w", err)
		}
		um.Tenant = engine.TenantID(t)
		um.CellID = routing.CellID(cell)
		if len(byKind) > 0 {
			if err := json.Unmarshal(byKind, &um.CommandsByKind); err != nil {
				return nil, fmt.Errorf("controlplane: decoding commands_by_kind: %w", err)
			}
		}
		out = append(out, um)
	}
	return out, rows.Err()
}

func (p *PGStore) PutUsageDaily(ctx context.Context, d UsageDaily) error {
	_, err := p.pool.Exec(ctx, `
		INSERT INTO usage_daily (tenant, day, commands, trades, refusals, engine_nanos, max_resting_orders, max_price_levels)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
		ON CONFLICT (tenant, day) DO UPDATE SET
			commands = EXCLUDED.commands, trades = EXCLUDED.trades, refusals = EXCLUDED.refusals,
			engine_nanos = EXCLUDED.engine_nanos, max_resting_orders = EXCLUDED.max_resting_orders,
			max_price_levels = EXCLUDED.max_price_levels
	`, string(d.Tenant), d.Day, d.Commands, d.Trades, d.Refusals, d.EngineNanos, d.MaxRestingOrders, d.MaxPriceLevels)
	if err != nil {
		return fmt.Errorf("controlplane: put usage daily: %w", err)
	}
	return nil
}

func (p *PGStore) UsageDailies(ctx context.Context, tenant engine.TenantID, from, to time.Time) ([]UsageDaily, error) {
	rows, err := p.pool.Query(ctx, `
		SELECT tenant, day, commands, trades, refusals, engine_nanos, max_resting_orders, max_price_levels
		FROM usage_daily WHERE tenant = $1 AND day >= $2 AND day < $3 ORDER BY day ASC
	`, string(tenant), from, to)
	if err != nil {
		return nil, fmt.Errorf("controlplane: listing usage daily: %w", err)
	}
	defer rows.Close()
	var out []UsageDaily
	for rows.Next() {
		var ud UsageDaily
		var t string
		if err := rows.Scan(&t, &ud.Day, &ud.Commands, &ud.Trades, &ud.Refusals, &ud.EngineNanos,
			&ud.MaxRestingOrders, &ud.MaxPriceLevels); err != nil {
			return nil, fmt.Errorf("controlplane: scanning usage daily: %w", err)
		}
		ud.Tenant = engine.TenantID(t)
		out = append(out, ud)
	}
	return out, rows.Err()
}

func (p *PGStore) PutTenant(ctx context.Context, t Tenant) error {
	// Nil pointers become NULL, which is the column's "no exception"; a RateLimit of zero
	// becomes a real 0, which is Unmetered. See the schema's note on why these are nullable.
	var orders, other *int
	if t.RateLimit != nil {
		o, ot := t.RateLimit.OrdersPerSecond, t.RateLimit.OtherPerSecond
		orders, other = &o, &ot
	}
	_, err := p.pool.Exec(ctx, `
		INSERT INTO tenants (id, cell_id, kind, tier, region, maintenance_window,
			rate_orders_per_second, rate_other_per_second)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
		ON CONFLICT (id) DO UPDATE SET
			cell_id = EXCLUDED.cell_id, kind = EXCLUDED.kind, tier = EXCLUDED.tier,
			region = EXCLUDED.region, maintenance_window = EXCLUDED.maintenance_window,
			rate_orders_per_second = EXCLUDED.rate_orders_per_second,
			rate_other_per_second = EXCLUDED.rate_other_per_second
	`, string(t.ID), string(t.Cell), string(t.Kind), string(t.Tier), t.Region, t.MaintenanceWindow,
		orders, other)
	if err != nil {
		return fmt.Errorf("controlplane: put tenant: %w", err)
	}
	return nil
}

func (p *PGStore) DeleteTenant(ctx context.Context, id engine.TenantID) error {
	tag, err := p.pool.Exec(ctx, `DELETE FROM tenants WHERE id = $1`, string(id))
	if err != nil {
		return fmt.Errorf("controlplane: delete tenant: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

func (p *PGStore) Tenants(ctx context.Context) ([]Tenant, error) {
	rows, err := p.pool.Query(ctx, `SELECT id, cell_id, kind, tier, region, maintenance_window,
		rate_orders_per_second, rate_other_per_second FROM tenants`)
	if err != nil {
		return nil, fmt.Errorf("controlplane: listing tenants: %w", err)
	}
	defer rows.Close()
	var out []Tenant
	for rows.Next() {
		var t Tenant
		var id, cell, kind, tier string
		var orders, other *int
		if err := rows.Scan(&id, &cell, &kind, &tier, &t.Region, &t.MaintenanceWindow,
			&orders, &other); err != nil {
			return nil, fmt.Errorf("controlplane: scanning tenant: %w", err)
		}
		t.ID = engine.TenantID(id)
		t.Cell = routing.CellID(cell)
		t.Kind = TenantKind(kind)
		t.Tier = Tier(tier)
		// Either column set makes an exception, for the same reason routing's decoder takes
		// half a pair: a row with one of the two is not something this package writes, and the
		// missing half reading as 0 beats dropping an operator's exception silently.
		if orders != nil || other != nil {
			var rl routing.RateLimit
			if orders != nil {
				rl.OrdersPerSecond = *orders
			}
			if other != nil {
				rl.OtherPerSecond = *other
			}
			t.RateLimit = &rl
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

func (p *PGStore) PutKey(ctx context.Context, hash [32]byte, keyID string, tenant engine.TenantID) error {
	_, err := p.pool.Exec(ctx, `
		INSERT INTO keys (hash, key_id, tenant_id) VALUES ($1, $2, $3)
		ON CONFLICT (hash) DO UPDATE SET key_id = EXCLUDED.key_id, tenant_id = EXCLUDED.tenant_id
	`, hex.EncodeToString(hash[:]), keyID, string(tenant))
	if err != nil {
		return fmt.Errorf("controlplane: put key: %w", err)
	}
	return nil
}

func (p *PGStore) DeleteKey(ctx context.Context, hash [32]byte) error {
	tag, err := p.pool.Exec(ctx, `DELETE FROM keys WHERE hash = $1`, hex.EncodeToString(hash[:]))
	if err != nil {
		return fmt.Errorf("controlplane: delete key: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

// DeleteKeyByID removes a key from the index by its id (the shape a revoke call has to work
// with, W6-B4), returning the hash removed so the caller can also drop it from the routing
// table's Keys map.
func (p *PGStore) DeleteKeyByID(ctx context.Context, keyID string) ([32]byte, error) {
	var hashHex string
	err := p.pool.QueryRow(ctx, `DELETE FROM keys WHERE key_id = $1 RETURNING hash`, keyID).Scan(&hashHex)
	if err == pgx.ErrNoRows {
		return [32]byte{}, ErrNotFound
	}
	if err != nil {
		return [32]byte{}, fmt.Errorf("controlplane: delete key by id: %w", err)
	}
	raw, err := hex.DecodeString(hashHex)
	if err != nil || len(raw) != 32 {
		return [32]byte{}, fmt.Errorf("controlplane: key hash %q is not 32 bytes of hex", hashHex)
	}
	var hash [32]byte
	copy(hash[:], raw)
	return hash, nil
}

func (p *PGStore) Keys(ctx context.Context) (map[[32]byte]engine.TenantID, error) {
	rows, err := p.pool.Query(ctx, `SELECT hash, tenant_id FROM keys`)
	if err != nil {
		return nil, fmt.Errorf("controlplane: listing keys: %w", err)
	}
	defer rows.Close()
	out := make(map[[32]byte]engine.TenantID)
	for rows.Next() {
		var hashHex, tenant string
		if err := rows.Scan(&hashHex, &tenant); err != nil {
			return nil, fmt.Errorf("controlplane: scanning key: %w", err)
		}
		raw, err := hex.DecodeString(hashHex)
		if err != nil || len(raw) != 32 {
			return nil, fmt.Errorf("controlplane: key hash %q is not 32 bytes of hex", hashHex)
		}
		var hash [32]byte
		copy(hash[:], raw)
		out[hash] = engine.TenantID(tenant)
	}
	return out, rows.Err()
}

func (p *PGStore) PutPublishableKey(ctx context.Context, key string, tenant engine.TenantID) error {
	_, err := p.pool.Exec(ctx, `
		INSERT INTO publishable_keys (key, tenant_id) VALUES ($1, $2)
		ON CONFLICT (key) DO UPDATE SET tenant_id = EXCLUDED.tenant_id
	`, key, string(tenant))
	if err != nil {
		return fmt.Errorf("controlplane: put publishable key: %w", err)
	}
	return nil
}

func (p *PGStore) DeletePublishableKey(ctx context.Context, key string) error {
	tag, err := p.pool.Exec(ctx, `DELETE FROM publishable_keys WHERE key = $1`, key)
	if err != nil {
		return fmt.Errorf("controlplane: delete publishable key: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

func (p *PGStore) PublishableKeys(ctx context.Context) (map[string]engine.TenantID, error) {
	rows, err := p.pool.Query(ctx, `SELECT key, tenant_id FROM publishable_keys`)
	if err != nil {
		return nil, fmt.Errorf("controlplane: listing publishable keys: %w", err)
	}
	defer rows.Close()
	out := make(map[string]engine.TenantID)
	for rows.Next() {
		var key, tenant string
		if err := rows.Scan(&key, &tenant); err != nil {
			return nil, fmt.Errorf("controlplane: scanning publishable key: %w", err)
		}
		out[key] = engine.TenantID(tenant)
	}
	return out, rows.Err()
}

func (p *PGStore) PutMigration(ctx context.Context, m Migration) error {
	_, err := p.pool.Exec(ctx, `
		INSERT INTO migrations (id, env, source_cell, target_cell, "when", state, halt_duration_ms, detail, created_at, hold_deadline_ms)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)
		ON CONFLICT (id) DO UPDATE SET
			env = EXCLUDED.env, source_cell = EXCLUDED.source_cell, target_cell = EXCLUDED.target_cell,
			"when" = EXCLUDED."when", state = EXCLUDED.state, halt_duration_ms = EXCLUDED.halt_duration_ms,
			detail = EXCLUDED.detail, created_at = EXCLUDED.created_at, hold_deadline_ms = EXCLUDED.hold_deadline_ms
	`, m.ID, string(m.Env), string(m.SourceCell), string(m.TargetCell), m.When, m.State,
		m.HaltDurationMS, m.Detail, m.CreatedAt, m.HoldDeadlineMS)
	if err != nil {
		return fmt.Errorf("controlplane: put migration: %w", err)
	}
	return nil
}

func scanMigration(row pgxRow) (Migration, error) {
	var m Migration
	var env, source, target string
	if err := row.Scan(&m.ID, &env, &source, &target, &m.When, &m.State, &m.HaltDurationMS, &m.Detail, &m.CreatedAt, &m.HoldDeadlineMS); err != nil {
		return Migration{}, err
	}
	m.Env = engine.TenantID(env)
	m.SourceCell = routing.CellID(source)
	m.TargetCell = routing.CellID(target)
	return m, nil
}

func (p *PGStore) Migration(ctx context.Context, id string) (Migration, error) {
	row := p.pool.QueryRow(ctx, `
		SELECT id, env, source_cell, target_cell, "when", state, halt_duration_ms, detail, created_at, hold_deadline_ms
		FROM migrations WHERE id = $1
	`, id)
	m, err := scanMigration(row)
	if err == pgx.ErrNoRows {
		return Migration{}, ErrNotFound
	}
	if err != nil {
		return Migration{}, fmt.Errorf("controlplane: reading migration: %w", err)
	}
	return m, nil
}

func (p *PGStore) Migrations(ctx context.Context, env string) ([]Migration, error) {
	var rows pgx.Rows
	var err error
	if env == "" {
		rows, err = p.pool.Query(ctx, `
			SELECT id, env, source_cell, target_cell, "when", state, halt_duration_ms, detail, created_at, hold_deadline_ms FROM migrations
		`)
	} else {
		rows, err = p.pool.Query(ctx, `
			SELECT id, env, source_cell, target_cell, "when", state, halt_duration_ms, detail, created_at, hold_deadline_ms
			FROM migrations WHERE env = $1
		`, env)
	}
	if err != nil {
		return nil, fmt.Errorf("controlplane: listing migrations: %w", err)
	}
	defer rows.Close()
	var out []Migration
	for rows.Next() {
		m, err := scanMigration(rows)
		if err != nil {
			return nil, fmt.Errorf("controlplane: scanning migration: %w", err)
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

func (p *PGStore) PutMigrationStep(ctx context.Context, step MigrationStep) error {
	var finishedAt any
	if !step.FinishedAt.IsZero() {
		finishedAt = step.FinishedAt
	}
	_, err := p.pool.Exec(ctx, `
		INSERT INTO migration_steps (migration_id, step, started_at, finished_at, ok, detail)
		VALUES ($1, $2, $3, $4, $5, $6)
		ON CONFLICT (migration_id, step) DO UPDATE SET
			started_at = EXCLUDED.started_at, finished_at = EXCLUDED.finished_at,
			ok = EXCLUDED.ok, detail = EXCLUDED.detail
	`, step.MigrationID, step.Step, step.StartedAt, finishedAt, step.OK, step.Detail)
	if err != nil {
		return fmt.Errorf("controlplane: put migration step: %w", err)
	}
	return nil
}

func (p *PGStore) MigrationSteps(ctx context.Context, migrationID string) ([]MigrationStep, error) {
	rows, err := p.pool.Query(ctx, `
		SELECT migration_id, step, started_at, finished_at, ok, detail
		FROM migration_steps WHERE migration_id = $1 ORDER BY started_at ASC
	`, migrationID)
	if err != nil {
		return nil, fmt.Errorf("controlplane: listing migration steps: %w", err)
	}
	defer rows.Close()
	var out []MigrationStep
	for rows.Next() {
		var st MigrationStep
		var finishedAt *time.Time
		if err := rows.Scan(&st.MigrationID, &st.Step, &st.StartedAt, &finishedAt, &st.OK, &st.Detail); err != nil {
			return nil, fmt.Errorf("controlplane: scanning migration step: %w", err)
		}
		if finishedAt != nil {
			st.FinishedAt = *finishedAt
		}
		out = append(out, st)
	}
	return out, rows.Err()
}

func (p *PGStore) Current(ctx context.Context) (routing.Signed, bool, error) {
	var bytes, sig []byte
	err := p.pool.QueryRow(ctx,
		`SELECT canonical_bytes, signature FROM routing_versions ORDER BY version DESC LIMIT 1`,
	).Scan(&bytes, &sig)
	if err == pgx.ErrNoRows {
		return routing.Signed{}, false, nil
	}
	if err != nil {
		return routing.Signed{}, false, fmt.Errorf("controlplane: reading current routing table: %w", err)
	}
	return routing.Signed{Bytes: bytes, Signature: sig}, true, nil
}

// Publish locks routing_publish_lock's single row for the duration of the transaction: a second
// concurrent Publish blocks on that lock until this one commits or rolls back, which is what
// makes "read the version, build the next table, write it" atomic against a second such call.
func (p *PGStore) Publish(
	ctx context.Context,
	build func(prev routing.Table) routing.Table,
	sign func(routing.Table) (routing.Signed, error),
) (routing.Signed, error) {
	tx, err := p.pool.Begin(ctx)
	if err != nil {
		return routing.Signed{}, fmt.Errorf("controlplane: publish: begin: %w", err)
	}
	defer tx.Rollback(ctx)

	var lockedVersion uint64
	if err := tx.QueryRow(ctx,
		`SELECT version FROM routing_publish_lock WHERE id = 1 FOR UPDATE`,
	).Scan(&lockedVersion); err != nil {
		return routing.Signed{}, fmt.Errorf("controlplane: publish: locking version row: %w", err)
	}

	var prev routing.Table
	if lockedVersion > 0 {
		var prevBytes []byte
		if err := tx.QueryRow(ctx,
			`SELECT canonical_bytes FROM routing_versions WHERE version = $1`, lockedVersion,
		).Scan(&prevBytes); err != nil {
			return routing.Signed{}, fmt.Errorf("controlplane: publish: reading previous table: %w", err)
		}
		decoded, err := routing.Decode(prevBytes)
		if err != nil {
			return routing.Signed{}, fmt.Errorf("controlplane: publish: decoding previous table: %w", err)
		}
		prev = decoded
	}

	next := build(prev)
	next.Version = lockedVersion + 1

	signed, err := sign(next)
	if err != nil {
		return routing.Signed{}, fmt.Errorf("controlplane: publish: signing: %w", err)
	}

	if _, err := tx.Exec(ctx,
		`INSERT INTO routing_versions (version, canonical_bytes, signature) VALUES ($1, $2, $3)`,
		next.Version, signed.Bytes, signed.Signature,
	); err != nil {
		return routing.Signed{}, fmt.Errorf("controlplane: publish: inserting version: %w", err)
	}
	if _, err := tx.Exec(ctx,
		`UPDATE routing_publish_lock SET version = $1 WHERE id = 1`, next.Version,
	); err != nil {
		return routing.Signed{}, fmt.Errorf("controlplane: publish: advancing lock row: %w", err)
	}

	if err := tx.Commit(ctx); err != nil {
		return routing.Signed{}, fmt.Errorf("controlplane: publish: commit: %w", err)
	}
	return signed, nil
}

func (p *PGStore) PutRebalanceProposal(ctx context.Context, rp RebalanceProposal) error {
	_, err := p.pool.Exec(ctx, `
		INSERT INTO rebalance_proposals (id, created_at, cell_id, tenant, target_cell, reason, metrics, state)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
		ON CONFLICT (id) DO UPDATE SET
			cell_id = EXCLUDED.cell_id, tenant = EXCLUDED.tenant, target_cell = EXCLUDED.target_cell,
			reason = EXCLUDED.reason, metrics = EXCLUDED.metrics, state = EXCLUDED.state
	`, rp.ID, rp.CreatedAt, string(rp.CellID), string(rp.Tenant), string(rp.TargetCell), rp.Reason, rp.Metrics, rp.State)
	if err != nil {
		return fmt.Errorf("controlplane: put rebalance proposal: %w", err)
	}
	return nil
}

func scanRebalanceProposal(row pgxRow) (RebalanceProposal, error) {
	var rp RebalanceProposal
	var cellID, tenant, targetCell string
	if err := row.Scan(&rp.ID, &rp.CreatedAt, &cellID, &tenant, &targetCell, &rp.Reason, &rp.Metrics, &rp.State); err != nil {
		return RebalanceProposal{}, err
	}
	rp.CellID = routing.CellID(cellID)
	rp.Tenant = engine.TenantID(tenant)
	rp.TargetCell = routing.CellID(targetCell)
	return rp, nil
}

func (p *PGStore) RebalanceProposal(ctx context.Context, id string) (RebalanceProposal, error) {
	row := p.pool.QueryRow(ctx, `
		SELECT id, created_at, cell_id, tenant, target_cell, reason, metrics, state
		FROM rebalance_proposals WHERE id = $1
	`, id)
	rp, err := scanRebalanceProposal(row)
	if err == pgx.ErrNoRows {
		return RebalanceProposal{}, ErrNotFound
	}
	if err != nil {
		return RebalanceProposal{}, fmt.Errorf("controlplane: reading rebalance proposal: %w", err)
	}
	return rp, nil
}

func (p *PGStore) RebalanceProposals(ctx context.Context, state string) ([]RebalanceProposal, error) {
	var rows pgx.Rows
	var err error
	if state == "" {
		rows, err = p.pool.Query(ctx, `
			SELECT id, created_at, cell_id, tenant, target_cell, reason, metrics, state
			FROM rebalance_proposals ORDER BY created_at DESC
		`)
	} else {
		rows, err = p.pool.Query(ctx, `
			SELECT id, created_at, cell_id, tenant, target_cell, reason, metrics, state
			FROM rebalance_proposals WHERE state = $1 ORDER BY created_at DESC
		`, state)
	}
	if err != nil {
		return nil, fmt.Errorf("controlplane: listing rebalance proposals: %w", err)
	}
	defer rows.Close()
	var out []RebalanceProposal
	for rows.Next() {
		rp, err := scanRebalanceProposal(rows)
		if err != nil {
			return nil, fmt.Errorf("controlplane: scanning rebalance proposal: %w", err)
		}
		out = append(out, rp)
	}
	return out, rows.Err()
}
