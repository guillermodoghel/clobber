package difftest

// The trades meter has two sources and they have to agree, or the invoice and the screen tell a
// customer two different stories about the same month. This is the test that makes the agreement
// a gate rather than an intention:
//
//	A. the live counter on the cell, clobber_trades_total, read the way the control plane reads
//	   it (out of the rendered exposition, through the scraper's own parser);
//	B. the projection, which counts trades on the way past and rolls them into market_minutes;
//	C. the journal recompute, clobberd -meter's engine, which is what an invoice stands on.
//
// Size: CLOBBER_RECONCILE_N, the same knob TestProjectionReconciliation uses (default 10000; the
// nightly step runs a million).

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/clobberhq/clobber/controlplane"
	"github.com/clobberhq/clobber/engine"
	"github.com/clobberhq/clobber/gateway"
	"github.com/clobberhq/clobber/journal/meter"
	"github.com/clobberhq/clobber/store"
	"github.com/clobberhq/clobber/store/storetest"
)

func TestTradesMeterReconciliation(t *testing.T) {
	if testing.Short() {
		t.Skip("drives tens of thousands of commands; skipped in -short")
	}
	n := reconcileN()
	dsn := storetest.ScratchDB(t)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
	defer cancel()
	st, err := store.Open(ctx, dsn)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()

	dir := t.TempDir()
	cell, err := gateway.Open(dir)
	if err != nil {
		t.Fatalf("new cell: %v", err)
	}
	tenants := []engine.TenantID{"ten_meter_a", "ten_meter_b"}
	for i, tenant := range tenants {
		submitScript(t, cell, tenant, commandScript(20260907+int64(i), n))
	}

	// A. The live counter, through the exposition and the scraper's parser rather than out of
	// the map: rendering and parsing are both on the path a real scrape takes, and a counter
	// that renders wrong is a counter the control plane stores wrong.
	live := map[engine.TenantID]int64{}
	var body strings.Builder
	cell.Metrics().Render(&body)
	families, err := controlplane.ParsePromText([]byte(body.String()))
	if err != nil {
		t.Fatalf("parsing the cell's exposition: %v", err)
	}
	fam := families["clobber_trades_total"]
	if fam == nil {
		t.Fatal("the cell renders no clobber_trades_total family at all")
	}
	for _, m := range fam.Metrics {
		live[engine.TenantID(m.Labels["tenant"])] += int64(m.Value)
	}
	if err := cell.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	// B. The projection.
	proj := store.NewProjector(st, dir, "cell_meter")
	if err := proj.CatchUp(ctx); err != nil {
		t.Fatalf("catch up: %v", err)
	}
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	defer conn.Close(ctx)

	// C. The recompute, over a window wide enough to hold the whole run.
	res, err := meter.Run(ctx, dir, meter.Window{
		From: time.Unix(0, 0).UTC(), To: time.Now().UTC().Add(time.Hour),
	})
	if err != nil {
		t.Fatalf("meter: %v", err)
	}
	if !res.Covered {
		t.Fatalf("the meter could not cover a directory it just watched being written: %s", res.Coverage)
	}
	recomputed := map[engine.TenantID]int64{}
	for _, c := range res.Tenants {
		recomputed[c.Tenant] = c.Trades
	}

	var total int64
	for _, tenant := range tenants {
		var rows, minutes int64
		if err := conn.QueryRow(ctx, `SELECT
			(SELECT count(*) FROM trades WHERE tenant_id = $1),
			(SELECT COALESCE(sum(trades), 0) FROM market_minutes WHERE tenant_id = $1)`,
			tenant).Scan(&rows, &minutes); err != nil {
			t.Fatalf("%s: reading the projection: %v", tenant, err)
		}
		if rows != minutes {
			t.Errorf("%s: the projection disagrees with its own rollup: %d trade rows, %d in market_minutes",
				tenant, rows, minutes)
		}
		if live[tenant] != rows {
			t.Errorf("%s: the live counter says %d trades, the projection %d", tenant, live[tenant], rows)
		}
		if recomputed[tenant] != rows {
			t.Errorf("%s: the journal recompute says %d trades, the projection %d", tenant, recomputed[tenant], rows)
		}
		total += rows
	}
	// A run that traded nothing reconciles vacuously, which is the way this test could pass
	// while proving nothing.
	if total == 0 {
		t.Fatal("the script produced no trades at all; there is nothing to reconcile")
	}
	if res.Total != total {
		t.Errorf("the recompute's total is %d, the projection's %d", res.Total, total)
	}
}

// The retry, on all three sources at once and without the size knob: a client that resends an
// order with the same idempotency key is answered from the record, and none of the three may
// count that answer as a second match.
func TestTradesMeterCountsAReplayOnceEverywhere(t *testing.T) {
	dsn := storetest.ScratchDB(t)
	ctx := context.Background()
	st, err := store.Open(ctx, dsn)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()

	dir := t.TempDir()
	cell, err := gateway.Open(dir)
	if err != nil {
		t.Fatalf("new cell: %v", err)
	}
	tenant := engine.TenantID("ten_meter_replay")
	submit := func(body engine.CommandBody) {
		t.Helper()
		if _, err := cell.Submit(ctx, engine.Command{Tenant: tenant, Body: body}); err != nil {
			t.Fatalf("submit %T: %v", body, err)
		}
	}
	submit(engine.CreateMarket{
		Market: "mkt_r", Symbol: "REPLAY", MarketKd: engine.MarketKindBinary,
		Status: engine.MarketStatusOpen, SettlementCurrency: "USDC",
		TickSize: 1, LotSize: 1, QtyScale: 0, MinPrice: 0, MaxPrice: 100,
	})
	for _, acc := range []engine.AccountID{"acc_m", "acc_t"} {
		submit(engine.CreateAccount{Account: acc, Reference: string(acc)})
		submit(engine.Credit{Account: acc, Currency: "USDC", Amount: 1_000_000})
	}
	submit(engine.PlaceOrder{
		Order: "ord_m", Account: "acc_m", Market: "mkt_r", Side: engine.SideSell,
		OrderTp: engine.OrderTypeLimit, Price: 50, Qty: 1, TIF: engine.TIFGTC,
	})
	taker := engine.Command{
		Tenant: tenant, IdemKey: "key_once", RequestHash: [32]byte{3},
		Body: engine.PlaceOrder{
			Order: "ord_t", Account: "acc_t", Market: "mkt_r", Side: engine.SideBuy,
			OrderTp: engine.OrderTypeLimit, Price: 50, Qty: 1, TIF: engine.TIFGTC,
		},
	}
	if _, err := cell.Submit(ctx, taker); err != nil {
		t.Fatalf("the crossing order: %v", err)
	}
	if _, err := cell.Submit(ctx, taker); err == nil {
		t.Fatal("the repeat was applied a second time instead of being replayed")
	}

	var body strings.Builder
	cell.Metrics().Render(&body)
	families, err := controlplane.ParsePromText([]byte(body.String()))
	if err != nil {
		t.Fatalf("parsing the exposition: %v", err)
	}
	var live int64
	for _, m := range families["clobber_trades_total"].Metrics {
		if m.Labels["tenant"] == string(tenant) {
			live += int64(m.Value)
		}
	}
	if err := cell.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	if err := store.NewProjector(st, dir, "cell_meter_replay").CatchUp(ctx); err != nil {
		t.Fatalf("catch up: %v", err)
	}
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	defer conn.Close(ctx)
	var projected int64
	if err := conn.QueryRow(ctx, `SELECT count(*) FROM trades WHERE tenant_id = $1`, tenant).Scan(&projected); err != nil {
		t.Fatalf("reading the projection: %v", err)
	}

	res, err := meter.Run(ctx, dir, meter.Window{From: time.Unix(0, 0).UTC(), To: time.Now().UTC().Add(time.Hour)})
	if err != nil {
		t.Fatalf("meter: %v", err)
	}

	if live != 1 || projected != 1 || res.Total != 1 {
		t.Fatalf("one match answered a retry and was counted live=%d projection=%d recompute=%d, want 1 everywhere",
			live, projected, res.Total)
	}
}
