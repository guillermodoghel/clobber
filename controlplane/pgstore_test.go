package controlplane

import (
	"context"
	"encoding/json"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/clobberhq/clobber/controlplane/routing"
	"github.com/clobberhq/clobber/engine"
)

// testPGStore opens a PGStore against CLOBBER_CP_TEST_DSN, same gating pattern as
// store/storetest: skip loudly when it is unset rather than failing a machine with no Postgres.
// It truncates every table it owns before returning, so tests do not interfere with each other or
// with a previous run.
func testPGStore(t *testing.T) *PGStore {
	t.Helper()
	dsn := os.Getenv("CLOBBER_CP_TEST_DSN")
	if dsn == "" {
		t.Skip("CLOBBER_CP_TEST_DSN not set, skipping controlplane Postgres tests")
	}
	ctx := context.Background()
	p, err := OpenPG(ctx, dsn)
	if err != nil {
		t.Fatalf("OpenPG: %v", err)
	}
	if _, err := p.pool.Exec(ctx, `TRUNCATE cells, tenants, keys, publishable_keys, routing_versions, cell_minutes, usage_minutes, usage_daily, migrations, migration_steps, rebalance_proposals`); err != nil {
		t.Fatalf("truncating: %v", err)
	}
	if _, err := p.pool.Exec(ctx, `UPDATE routing_publish_lock SET version = 0 WHERE id = 1`); err != nil {
		t.Fatalf("resetting publish lock: %v", err)
	}
	t.Cleanup(func() { p.Close() })
	return p
}

func TestPGStoreCellsCRUD(t *testing.T) {
	p := testPGStore(t)
	ctx := context.Background()

	cell := CellRecord{
		Cell:          routing.Cell{ID: "cell0", Region: "us-east-1", Kind: routing.CellShared, APIURL: "https://a", RouterURL: "https://r", FeedURL: "https://f"},
		AdminURL:      "https://a-admin",
		AdminTokenRef: "CELL0_ADMIN_TOKEN",
	}
	if err := p.PutCell(ctx, cell); err != nil {
		t.Fatalf("PutCell: %v", err)
	}
	cells, err := p.Cells(ctx)
	if err != nil || len(cells) != 1 || cells[0] != cell {
		t.Fatalf("Cells: %v %+v", err, cells)
	}
	got, err := p.Cell(ctx, "cell0")
	if err != nil || got != cell {
		t.Fatalf("Cell: %v %+v", err, got)
	}
	if err := p.DeleteCell(ctx, "cell0"); err != nil {
		t.Fatalf("DeleteCell: %v", err)
	}
	if err := p.DeleteCell(ctx, "cell0"); err != ErrNotFound {
		t.Fatalf("DeleteCell of missing cell: got %v, want ErrNotFound", err)
	}
	if _, err := p.Cell(ctx, "cell0"); err != ErrNotFound {
		t.Fatalf("Cell of missing cell: got %v, want ErrNotFound", err)
	}
}

func TestPGStoreCellMinutes(t *testing.T) {
	p := testPGStore(t)
	ctx := context.Background()

	m1 := CellMinute{CellID: "cell0", Minute: time.Date(2026, 8, 28, 12, 0, 0, 0, time.UTC), Reachable: true, Capacity: []byte(`{"journal_seq":10}`)}
	m2 := CellMinute{CellID: "cell0", Minute: time.Date(2026, 8, 28, 12, 1, 0, 0, time.UTC), Reachable: false, Capacity: nil}
	if err := p.PutCellMinute(ctx, m1); err != nil {
		t.Fatalf("PutCellMinute 1: %v", err)
	}
	if err := p.PutCellMinute(ctx, m2); err != nil {
		t.Fatalf("PutCellMinute 2: %v", err)
	}
	rows, err := p.CellMinutes(ctx, "cell0")
	if err != nil {
		t.Fatalf("CellMinutes: %v", err)
	}
	if len(rows) != 2 {
		t.Fatalf("CellMinutes: got %d rows, want 2", len(rows))
	}
	var gotCapacity struct {
		JournalSeq uint64 `json:"journal_seq"`
	}
	if err := json.Unmarshal(rows[0].Capacity, &gotCapacity); err != nil || gotCapacity.JournalSeq != 10 {
		t.Fatalf("CellMinutes[0].Capacity: %v %+v", err, rows[0])
	}
	if rows[0].Reachable != true {
		t.Fatalf("CellMinutes[0]: %+v", rows[0])
	}
	if rows[1].Reachable != false || rows[1].Capacity != nil {
		t.Fatalf("CellMinutes[1]: %+v", rows[1])
	}

	// overwrite the first minute: PutCellMinute for the same (cell, minute) replaces, not appends.
	m1b := m1
	m1b.Reachable = false
	if err := p.PutCellMinute(ctx, m1b); err != nil {
		t.Fatalf("PutCellMinute overwrite: %v", err)
	}
	rows, err = p.CellMinutes(ctx, "cell0")
	if err != nil || len(rows) != 2 || rows[0].Reachable != false {
		t.Fatalf("CellMinutes after overwrite: %v %+v", err, rows)
	}
}

func TestPGStoreUsageMinutesAndDaily(t *testing.T) {
	p := testPGStore(t)
	ctx := context.Background()

	minute := time.Date(2026, 8, 28, 12, 0, 0, 0, time.UTC)
	um := UsageMinute{
		Tenant: "acme", Minute: minute, CellID: "cell0",
		Commands: 30, CommandsByKind: map[string]int64{"place_order": 25, "cancel_order": 5},
		Refusals: 2, EngineNanos: 123456, PriceLevels: 4, RestingOrders: 9, Reset: false,
	}
	if err := p.PutUsageMinute(ctx, um); err != nil {
		t.Fatalf("PutUsageMinute: %v", err)
	}
	rows, err := p.UsageMinutes(ctx, "acme", minute.Add(-time.Hour), minute.Add(time.Hour))
	if err != nil {
		t.Fatalf("UsageMinutes: %v", err)
	}
	if len(rows) != 1 {
		t.Fatalf("UsageMinutes: got %d rows, want 1", len(rows))
	}
	got := rows[0]
	if got.Commands != 30 || got.Refusals != 2 || got.EngineNanos != 123456 ||
		got.PriceLevels != 4 || got.RestingOrders != 9 || got.Reset || got.CellID != "cell0" {
		t.Fatalf("UsageMinutes[0]: %+v", got)
	}
	if got.CommandsByKind["place_order"] != 25 || got.CommandsByKind["cancel_order"] != 5 {
		t.Fatalf("UsageMinutes[0].CommandsByKind: %+v", got.CommandsByKind)
	}

	// overwrite: PutUsageMinute for the same (tenant, minute) replaces, not appends.
	um2 := um
	um2.Commands = 99
	um2.Reset = true
	if err := p.PutUsageMinute(ctx, um2); err != nil {
		t.Fatalf("PutUsageMinute overwrite: %v", err)
	}
	rows, err = p.UsageMinutes(ctx, "acme", minute.Add(-time.Hour), minute.Add(time.Hour))
	if err != nil || len(rows) != 1 || rows[0].Commands != 99 || !rows[0].Reset {
		t.Fatalf("UsageMinutes after overwrite: %v %+v", err, rows)
	}

	day := time.Date(2026, 8, 28, 0, 0, 0, 0, time.UTC)
	ud := UsageDaily{Tenant: "acme", Day: day, Commands: 500, Refusals: 10, EngineNanos: 999, MaxRestingOrders: 12, MaxPriceLevels: 6}
	if err := p.PutUsageDaily(ctx, ud); err != nil {
		t.Fatalf("PutUsageDaily: %v", err)
	}
	daily, err := p.UsageDailies(ctx, "acme", day.Add(-24*time.Hour), day.Add(24*time.Hour))
	if err != nil || len(daily) != 1 {
		t.Fatalf("UsageDailies: %v %+v", err, daily)
	}
	if got := daily[0]; got.Tenant != ud.Tenant || !got.Day.Equal(ud.Day) || got.Commands != ud.Commands ||
		got.Refusals != ud.Refusals || got.EngineNanos != ud.EngineNanos ||
		got.MaxRestingOrders != ud.MaxRestingOrders || got.MaxPriceLevels != ud.MaxPriceLevels {
		t.Fatalf("UsageDailies[0]: got %+v, want %+v", got, ud)
	}
}

func TestPGStoreTenantsCRUD(t *testing.T) {
	p := testPGStore(t)
	ctx := context.Background()

	tenant := Tenant{ID: "tenant_a", Cell: "cell0", Kind: TenantProduction, Region: "us-east-1", MaintenanceWindow: "sun 03:00-04:00"}
	if err := p.PutTenant(ctx, tenant); err != nil {
		t.Fatalf("PutTenant: %v", err)
	}
	tenants, err := p.Tenants(ctx)
	if err != nil || len(tenants) != 1 || tenants[0] != tenant {
		t.Fatalf("Tenants: %v %+v", err, tenants)
	}
	if err := p.DeleteTenant(ctx, "tenant_a"); err != nil {
		t.Fatalf("DeleteTenant: %v", err)
	}
}

func TestPGStoreKeysCRUD(t *testing.T) {
	p := testPGStore(t)
	ctx := context.Background()

	var hash [32]byte
	hash[0] = 0xCD
	if err := p.PutKey(ctx, hash, "key_a", "tenant_a"); err != nil {
		t.Fatalf("PutKey: %v", err)
	}
	keys, err := p.Keys(ctx)
	if err != nil || keys[hash] != "tenant_a" {
		t.Fatalf("Keys: %v %+v", err, keys)
	}
	if err := p.PutPublishableKey(ctx, "pk_test_x", "tenant_a"); err != nil {
		t.Fatalf("PutPublishableKey: %v", err)
	}
	pks, err := p.PublishableKeys(ctx)
	if err != nil || pks["pk_test_x"] != "tenant_a" {
		t.Fatalf("PublishableKeys: %v %+v", err, pks)
	}
	gotHash, err := p.DeleteKeyByID(ctx, "key_a")
	if err != nil || gotHash != hash {
		t.Fatalf("DeleteKeyByID: err=%v gotHash=%x wantHash=%x", err, gotHash, hash)
	}
	if _, err := p.DeleteKeyByID(ctx, "key_a"); err != ErrNotFound {
		t.Fatalf("DeleteKeyByID of missing key: got %v, want ErrNotFound", err)
	}
}

func TestPGStoreMigrationsCRUD(t *testing.T) {
	p := testPGStore(t)
	ctx := context.Background()

	mig := Migration{
		ID: "mig_a", Env: "tenant_a", SourceCell: "cell-src", TargetCell: "cell-tgt",
		When: "now", State: "running", HaltDurationMS: 0, Detail: "", CreatedAt: time.Now().UTC().Truncate(time.Microsecond),
	}
	if err := p.PutMigration(ctx, mig); err != nil {
		t.Fatalf("PutMigration: %v", err)
	}
	got, err := p.Migration(ctx, "mig_a")
	if err != nil {
		t.Fatalf("Migration: %v", err)
	}
	if !got.CreatedAt.Equal(mig.CreatedAt) {
		t.Fatalf("CreatedAt: got %v, want %v", got.CreatedAt, mig.CreatedAt)
	}
	got.CreatedAt = mig.CreatedAt
	if got != mig {
		t.Fatalf("Migration: got %+v, want %+v", got, mig)
	}

	// A step with no FinishedAt yet (mid-run), then the same step updated once it finishes: the
	// upsert-by-(migration_id, step) discipline, and the nullable finished_at round trip.
	step := MigrationStep{MigrationID: "mig_a", Step: "halt", StartedAt: time.Now().UTC().Truncate(time.Microsecond)}
	if err := p.PutMigrationStep(ctx, step); err != nil {
		t.Fatalf("PutMigrationStep (in flight): %v", err)
	}
	steps, err := p.MigrationSteps(ctx, "mig_a")
	if err != nil || len(steps) != 1 || !steps[0].FinishedAt.IsZero() {
		t.Fatalf("MigrationSteps mid-run: err=%v steps=%+v", err, steps)
	}
	step.FinishedAt = step.StartedAt.Add(5 * time.Millisecond)
	step.OK = true
	step.Detail = "halted 1 market"
	if err := p.PutMigrationStep(ctx, step); err != nil {
		t.Fatalf("PutMigrationStep (finished): %v", err)
	}
	steps, err = p.MigrationSteps(ctx, "mig_a")
	if err != nil || len(steps) != 1 || !steps[0].OK || steps[0].FinishedAt.IsZero() {
		t.Fatalf("MigrationSteps finished: err=%v steps=%+v", err, steps)
	}

	mig.State = "succeeded"
	if err := p.PutMigration(ctx, mig); err != nil {
		t.Fatalf("PutMigration (update): %v", err)
	}
	migs, err := p.Migrations(ctx, "tenant_a")
	if err != nil || len(migs) != 1 || migs[0].State != "succeeded" {
		t.Fatalf("Migrations(env): err=%v migs=%+v", err, migs)
	}
	if migs, err := p.Migrations(ctx, "no_such_tenant"); err != nil || len(migs) != 0 {
		t.Fatalf("Migrations(no such env): err=%v migs=%+v", err, migs)
	}
}

func TestPGStoreRebalanceProposalsCRUD(t *testing.T) {
	p := testPGStore(t)
	ctx := context.Background()

	rp := RebalanceProposal{
		ID: "rbp_a", CreatedAt: time.Now().UTC().Truncate(time.Microsecond),
		CellID: "cell-src", Tenant: "tenant_a", TargetCell: "cell-tgt",
		Reason: "fsync_batch_saturation", Metrics: []byte(`{"over_minutes":9}`), State: "proposed",
	}
	if err := p.PutRebalanceProposal(ctx, rp); err != nil {
		t.Fatalf("PutRebalanceProposal: %v", err)
	}
	got, err := p.RebalanceProposal(ctx, "rbp_a")
	if err != nil {
		t.Fatalf("RebalanceProposal: %v", err)
	}
	if !got.CreatedAt.Equal(rp.CreatedAt) || got.CellID != rp.CellID || got.Tenant != rp.Tenant ||
		got.TargetCell != rp.TargetCell || got.Reason != rp.Reason || got.State != rp.State {
		t.Fatalf("RebalanceProposal: got %+v, want %+v", got, rp)
	}
	// jsonb round trips through Postgres reformatted (e.g. a space after ":"), so compare decoded
	// rather than the raw bytes.
	var gotMetrics, wantMetrics map[string]any
	if err := json.Unmarshal(got.Metrics, &gotMetrics); err != nil {
		t.Fatalf("decoding got.Metrics: %v", err)
	}
	if err := json.Unmarshal(rp.Metrics, &wantMetrics); err != nil {
		t.Fatalf("decoding rp.Metrics: %v", err)
	}
	gotJSON, _ := json.Marshal(gotMetrics)
	wantJSON, _ := json.Marshal(wantMetrics)
	if string(gotJSON) != string(wantJSON) {
		t.Fatalf("Metrics: got %s, want %s", got.Metrics, rp.Metrics)
	}

	if _, err := p.RebalanceProposal(ctx, "no_such_id"); err != ErrNotFound {
		t.Fatalf("RebalanceProposal(no such id): got %v, want ErrNotFound", err)
	}

	// A second proposal, in a different state, so RebalanceProposals' state filter has something
	// to filter.
	rp2 := RebalanceProposal{
		ID: "rbp_b", CreatedAt: rp.CreatedAt.Add(time.Minute),
		CellID: "cell-src", Tenant: "tenant_b", TargetCell: "", Reason: "no headroom",
		Metrics: nil, State: "dismissed",
	}
	if err := p.PutRebalanceProposal(ctx, rp2); err != nil {
		t.Fatalf("PutRebalanceProposal (2): %v", err)
	}

	all, err := p.RebalanceProposals(ctx, "")
	if err != nil || len(all) != 2 {
		t.Fatalf("RebalanceProposals(\"\"): err=%v got %+v, want 2", err, all)
	}
	if all[0].ID != "rbp_b" {
		t.Fatalf("RebalanceProposals(\"\") order: got %+v, want newest (rbp_b) first", all)
	}

	proposed, err := p.RebalanceProposals(ctx, "proposed")
	if err != nil || len(proposed) != 1 || proposed[0].ID != "rbp_a" {
		t.Fatalf("RebalanceProposals(proposed): err=%v got %+v, want [rbp_a]", err, proposed)
	}

	// Upsert by id: rbp_a moves to "executed" with a migration id recorded in its metrics.
	rp.State = "executed"
	rp.Metrics = []byte(`{"over_minutes":9,"migration_id":"mig_x"}`)
	if err := p.PutRebalanceProposal(ctx, rp); err != nil {
		t.Fatalf("PutRebalanceProposal (update): %v", err)
	}
	executed, err := p.RebalanceProposals(ctx, "executed")
	if err != nil || len(executed) != 1 || executed[0].ID != "rbp_a" {
		t.Fatalf("RebalanceProposals(executed): err=%v got %+v, want [rbp_a]", err, executed)
	}
}

func TestPGStorePublishBumpsVersionByOne(t *testing.T) {
	p := testPGStore(t)
	ctx := context.Background()
	priv := testSigningKey(t)

	if _, ok, err := p.Current(ctx); err != nil || ok {
		t.Fatalf("Current before any publish: ok=%v err=%v, want ok=false", ok, err)
	}

	build := func(prev routing.Table) routing.Table {
		return routing.Table{Tenants: map[engine.TenantID]routing.CellID{}}
	}
	signed1, err := p.Publish(ctx, build, signWith(priv))
	if err != nil {
		t.Fatalf("Publish 1: %v", err)
	}
	t1, err := routing.Decode(signed1.Bytes)
	if err != nil || t1.Version != 1 {
		t.Fatalf("first publish version: got %d err=%v, want 1", t1.Version, err)
	}

	signed2, err := p.Publish(ctx, build, signWith(priv))
	if err != nil {
		t.Fatalf("Publish 2: %v", err)
	}
	t2, err := routing.Decode(signed2.Bytes)
	if err != nil || t2.Version != 2 {
		t.Fatalf("second publish version: got %d err=%v, want 2", t2.Version, err)
	}
}

// TestPGStorePublishConcurrentNeverDuplicatesVersion is the card's own test requirement applied
// to pgstore: the FOR UPDATE row lock in Publish must serialise concurrent publishers.
func TestPGStorePublishConcurrentNeverDuplicatesVersion(t *testing.T) {
	p := testPGStore(t)
	ctx := context.Background()
	priv := testSigningKey(t)

	const n = 20
	versions := make([]uint64, n)
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			build := func(prev routing.Table) routing.Table {
				return routing.Table{Tenants: map[engine.TenantID]routing.CellID{}}
			}
			signed, err := p.Publish(ctx, build, signWith(priv))
			if err != nil {
				t.Errorf("Publish: %v", err)
				return
			}
			tbl, err := routing.Decode(signed.Bytes)
			if err != nil {
				t.Errorf("Decode: %v", err)
				return
			}
			versions[i] = tbl.Version
		}(i)
	}
	wg.Wait()

	seen := make(map[uint64]bool, n)
	for _, v := range versions {
		if v == 0 {
			t.Fatalf("a publish never recorded a version")
		}
		if seen[v] {
			t.Fatalf("version %d handed out twice", v)
		}
		seen[v] = true
	}
	if len(seen) != n {
		t.Fatalf("got %d distinct versions, want %d", len(seen), n)
	}
}
