package store_test

// The fresh-cell case (docs/BACKLOG.md T12): retention used to run its first sweep before the
// projector had ever migrated the schema, dying with SQLSTATE 42P01 (undefined_table) and
// leaving clobber_retention_errors at 1 forever. Retention now waits on the projector's
// readiness instead.

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/clobberhq/clobber/gateway"
	"github.com/clobberhq/clobber/store"
	"github.com/clobberhq/clobber/store/storetest"
)

func TestRetentionWaitsForTheProjectorsFirstMigration(t *testing.T) {
	dsn := storetest.ScratchDB(t)
	st, err := store.Open(context.Background(), dsn)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(st.Close)

	// A bare journal directory: the retention side of this test never journals a command, it
	// only needs a projector that can be asked to migrate.
	dir := t.TempDir()
	cell, err := gateway.Open(dir)
	if err != nil {
		t.Fatalf("new cell: %v", err)
	}
	t.Cleanup(func() { cell.Close() })

	proj := store.NewProjector(st, dir, "cell_test")
	if proj.Ready() {
		t.Fatalf("a fresh projector must not report ready before its first migration")
	}

	ret := store.NewRetention(st, time.Hour)
	ret.Interval = 10 * time.Millisecond
	ret.Ready = proj.Ready

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	done := make(chan struct{})
	go func() {
		defer close(done)
		ret.Run(ctx)
	}()

	// Give retention several poll windows against the unmigrated database. If it raced the
	// migration this is where it would have recorded SQLSTATE 42P01.
	time.Sleep(200 * time.Millisecond)
	if h := ret.Health(); h.Errors != 0 {
		t.Fatalf("retention swept an unmigrated database: %d errors, last %q %q",
			h.Errors, h.LastState, h.LastError)
	}

	catchCtx, catchCancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer catchCancel()
	if err := proj.CatchUp(catchCtx); err != nil {
		t.Fatalf("projector catch up: %v", err)
	}
	if !proj.Ready() {
		t.Fatalf("projector did not report ready after a successful catch up")
	}

	// Retention should now be free to sweep against the migrated schema.
	deadline := time.Now().Add(5 * time.Second)
	for {
		if ret.Health().Sweeps > 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("retention never swept after the projector migrated")
		}
		time.Sleep(10 * time.Millisecond)
	}

	cancel()
	<-done

	if h := ret.Health(); h.Errors != 0 {
		t.Fatalf("retention recorded errors after the projector migrated: %d, last %q %q",
			h.Errors, h.LastState, h.LastError)
	}
}

// sweepBatchSize mirrors the unexported sweepBatch in retention.go: this test seeds rows in
// multiples of it to control exactly how many full batches a sweep runs.
const sweepBatchSize = 10_000

// The cause behind T18 (docs/BACKLOG.md, the hourly projection lag spikes measured on
// sandbox-1): a sweep with many full batches ran its DELETEs back to back, holding the pooler
// for seconds at a time. BatchPause now leaves a gap after every full batch, but never after
// the short batch that ends a step, so a step with nothing left to delete costs nothing extra.
func TestRetentionPausesBetweenBatches(t *testing.T) {
	dsn := storetest.ScratchDB(t)
	st, err := store.Open(context.Background(), dsn)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(st.Close)
	if err := st.Migrate(context.Background()); err != nil {
		t.Fatalf("migrate: %v", err)
	}

	conn, err := pgx.Connect(context.Background(), dsn)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(func() { conn.Close(context.Background()) })

	// Two full batches, then a short one: exactly the shape that should produce two pauses,
	// none of them after the last (short) batch.
	const rows = 2*sweepBatchSize + 5_000
	old := time.Now().Add(-2 * time.Hour).UnixNano()
	if _, err := conn.Exec(context.Background(), `
		INSERT INTO trades (tenant_id, market_id, seq, trade_id, price, qty, taker_side, at)
		SELECT 'ten_a', 'mkt_a', i, 'trade_' || i, 61, 1, 'buy', $1
		  FROM generate_series(1, $2) AS i`, old, rows); err != nil {
		t.Fatalf("seed trades: %v", err)
	}

	ret := store.NewRetention(st, time.Hour)
	ret.BatchPause = 5 * time.Millisecond
	var mu sync.Mutex
	var pauses []time.Duration
	ret.Sleep = func(_ context.Context, d time.Duration) {
		mu.Lock()
		pauses = append(pauses, d)
		mu.Unlock()
	}

	n, err := ret.Sweep(context.Background(), time.Now())
	if err != nil {
		t.Fatalf("sweep: %v", err)
	}
	if n != rows {
		t.Fatalf("sweep deleted %d rows, want %d", n, rows)
	}

	mu.Lock()
	got := append([]time.Duration(nil), pauses...)
	mu.Unlock()
	if len(got) != 2 {
		t.Fatalf("got %d pauses, want 2 (one per full batch, none after the short one): %v", len(got), got)
	}
	for _, d := range got {
		if d != ret.BatchPause {
			t.Fatalf("pause = %v, want %v", d, ret.BatchPause)
		}
	}

	var remaining int
	if err := conn.QueryRow(context.Background(), `SELECT count(*) FROM trades`).Scan(&remaining); err != nil {
		t.Fatalf("count trades: %v", err)
	}
	if remaining != 0 {
		t.Fatalf("%d trades left after the sweep, want 0", remaining)
	}
}
