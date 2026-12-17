package store_test

// The market_minutes rollup: a batch of events produces the expected row, replaying the same
// batch changes nothing, two markets in the same minute stay in two rows, and a fill lands in the
// minute of its own event timestamp, not the minute the projector happens to run in.

import (
	"context"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/clobberhq/clobber/engine"
	"github.com/clobberhq/clobber/store"
)

type minuteRow struct {
	orders, cancels, trades int64
	volumeLots              int64
	notionalMinor           int64
	bookLevelsEnd           *int64
}

func queryMinute(t *testing.T, dsn, tenant, market string, minute time.Time) (minuteRow, bool) {
	t.Helper()
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	defer conn.Close(ctx)
	var r minuteRow
	err = conn.QueryRow(ctx, `SELECT orders, cancels, trades, volume_lots, notional_minor, book_levels_end
		FROM market_minutes WHERE tenant_id = $1 AND market_id = $2 AND minute = $3`,
		tenant, market, minute).Scan(&r.orders, &r.cancels, &r.trades, &r.volumeLots, &r.notionalMinor, &r.bookLevelsEnd)
	if err == pgx.ErrNoRows {
		return minuteRow{}, false
	}
	if err != nil {
		t.Fatalf("querying minute row: %v", err)
	}
	return r, true
}

func countMinuteRows(t *testing.T, dsn, tenant string) int {
	t.Helper()
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	defer conn.Close(ctx)
	var n int
	if err := conn.QueryRow(ctx, `SELECT count(*) FROM market_minutes WHERE tenant_id = $1`, tenant).Scan(&n); err != nil {
		t.Fatalf("counting minute rows: %v", err)
	}
	return n
}

// marketIDOfSymbol is marketIDOf (store_test.go) generalized past the fixed WILL-IT-RAIN-BA
// symbol, for the two-markets test below.
func marketIDOfSymbol(t *testing.T, f *fixture, tenant engine.TenantID, symbol string) engine.MarketID {
	t.Helper()
	var id engine.MarketID
	if err := f.cell.LocalCell().Read(func(st *engine.State) {
		if m, ok := st.MarketBySymbol(tenant, symbol); ok {
			id = m.ID
		}
	}); err != nil {
		t.Fatalf("read: %v", err)
	}
	if id == "" {
		t.Fatalf("market %s not found", symbol)
	}
	return id
}

// TestRollupsBasicBatch: two accepted orders, one cross (one trade, two fills), one more order
// placed and cancelled. orders counts every accepted order, cancels the one cancel, trades and
// volume come from the cross, notional is price times qty in USDC minor units (scale 2).
func TestRollupsBasicBatch(t *testing.T) {
	f := newFixture(t)
	key := f.bootstrap(t, "ten_roll_a")
	f.mustPost(t, "/v1/markets", key, "", rainMarket)
	alice := f.account(t, key, "alice")
	bob := f.account(t, key, "bob")
	market := marketIDOf(t, f, "ten_roll_a")

	base := time.Now().UTC().Add(-48 * time.Hour).Truncate(time.Minute)
	f.cross(t, "ten_roll_a", market, bob, alice, 61, 10, base.Add(5*time.Second), 1)
	// A third order, placed and cancelled at controlled timestamps inside the same minute as the
	// cross: f.order/DELETE stamp real wall-clock time, which would land outside base.
	restID := engine.OrderID("ord_roll_a_rest")
	if _, err := f.cell.Submit(context.Background(), engine.Command{
		Tenant:   "ten_roll_a",
		IssuedAt: base.Add(10 * time.Second).UnixNano(),
		Body: engine.PlaceOrder{
			Order: restID, Account: engine.AccountID(alice), Market: market,
			Side: engine.SideBuy, OrderTp: engine.OrderTypeLimit,
			Price: 40, Qty: 5, TIF: engine.TIFGTC,
		},
	}); err != nil {
		t.Fatalf("resting order: %v", err)
	}
	if _, err := f.cell.Submit(context.Background(), engine.Command{
		Tenant:   "ten_roll_a",
		IssuedAt: base.Add(15 * time.Second).UnixNano(),
		Body:     engine.CancelOrder{Order: restID, Account: engine.AccountID(alice)},
	}); err != nil {
		t.Fatalf("cancel: %v", err)
	}
	f.catchUp(t)

	row, ok := queryMinute(t, f.dsn, "ten_roll_a", string(market), base)
	if !ok {
		t.Fatal("no row for the minute")
	}
	// 2 legs of the cross + the resting order that got cancelled = 3 accepted orders.
	if row.orders != 3 {
		t.Fatalf("orders = %d, want 3", row.orders)
	}
	if row.cancels != 1 {
		t.Fatalf("cancels = %d, want 1", row.cancels)
	}
	if row.trades != 1 {
		t.Fatalf("trades = %d, want 1", row.trades)
	}
	if row.volumeLots != 10 {
		t.Fatalf("volume_lots = %d, want 10", row.volumeLots)
	}
	// 0.61 * 10 = 6.10 USDC = 610 minor units.
	if row.notionalMinor != 610 {
		t.Fatalf("notional_minor = %d, want 610", row.notionalMinor)
	}
	if row.bookLevelsEnd != nil {
		t.Fatalf("book_levels_end = %v, want null: no event carries a level count today", row.bookLevelsEnd)
	}
}

// TestRollupsReplayIsIdempotent: a fresh projector standing on the durable watermark projects
// nothing new, so a second catch-up leaves the row exactly as it was. This is the same convergence
// candles_test.go checks for candles_1m.
func TestRollupsReplayIsIdempotent(t *testing.T) {
	f := newFixture(t)
	key := f.bootstrap(t, "ten_roll_b")
	f.mustPost(t, "/v1/markets", key, "", rainMarket)
	alice := f.account(t, key, "alice")
	bob := f.account(t, key, "bob")
	market := marketIDOf(t, f, "ten_roll_b")

	base := time.Now().UTC().Add(-48 * time.Hour).Truncate(time.Minute)
	f.cross(t, "ten_roll_b", market, bob, alice, 61, 10, base.Add(5*time.Second), 1)
	f.catchUp(t)

	before, ok := queryMinute(t, f.dsn, "ten_roll_b", string(market), base)
	if !ok {
		t.Fatal("no row after the first catch-up")
	}

	rebuilt := store.NewProjector(f.st, f.dir, "cell_test")
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := rebuilt.CatchUp(ctx); err != nil {
		t.Fatalf("rebuild catch-up: %v", err)
	}

	after, ok := queryMinute(t, f.dsn, "ten_roll_b", string(market), base)
	if !ok {
		t.Fatal("no row after the replay")
	}
	if before != after {
		t.Fatalf("replay changed the row:\n before %+v\n after %+v", before, after)
	}
}

// TestRollupsTwoMarketsOneMinute: crossing two different markets in the same minute produces two
// rows, each carrying only its own market's numbers.
func TestRollupsTwoMarketsOneMinute(t *testing.T) {
	f := newFixture(t)
	key := f.bootstrap(t, "ten_roll_c")
	f.mustPost(t, "/v1/markets", key, "",
		`{"symbol":"WILL-IT-RAIN-BA","kind":"binary","tick_size":"0.01","settlement_currency":"USDC"}`)
	f.mustPost(t, "/v1/markets", key, "",
		`{"symbol":"WILL-IT-SNOW-BA","kind":"binary","tick_size":"0.01","settlement_currency":"USDC"}`)
	alice := f.account(t, key, "alice")
	bob := f.account(t, key, "bob")
	rain := marketIDOf(t, f, "ten_roll_c")
	snow := marketIDOfSymbol(t, f, "ten_roll_c", "WILL-IT-SNOW-BA")

	base := time.Now().UTC().Add(-48 * time.Hour).Truncate(time.Minute)
	f.cross(t, "ten_roll_c", rain, bob, alice, 61, 10, base.Add(5*time.Second), 1)
	f.cross(t, "ten_roll_c", snow, bob, alice, 30, 7, base.Add(10*time.Second), 2)
	f.catchUp(t)

	if n := countMinuteRows(t, f.dsn, "ten_roll_c"); n != 2 {
		t.Fatalf("minute rows = %d, want 2", n)
	}
	rainRow, ok := queryMinute(t, f.dsn, "ten_roll_c", string(rain), base)
	if !ok || rainRow.volumeLots != 10 {
		t.Fatalf("rain row: %+v ok=%v", rainRow, ok)
	}
	snowRow, ok := queryMinute(t, f.dsn, "ten_roll_c", string(snow), base)
	if !ok || snowRow.volumeLots != 7 {
		t.Fatalf("snow row: %+v ok=%v", snowRow, ok)
	}
}

// TestRollupsFillStraddlesMinuteBoundary: two crosses a few seconds either side of a minute
// boundary land in two different rows, keyed on the trade's own timestamp, not on when the
// projector happened to run.
func TestRollupsFillStraddlesMinuteBoundary(t *testing.T) {
	f := newFixture(t)
	key := f.bootstrap(t, "ten_roll_d")
	f.mustPost(t, "/v1/markets", key, "", rainMarket)
	alice := f.account(t, key, "alice")
	bob := f.account(t, key, "bob")
	market := marketIDOf(t, f, "ten_roll_d")

	base := time.Now().UTC().Add(-48 * time.Hour).Truncate(time.Minute)
	// One trade at :59 of the base minute, one at :01 of the next: same wall-clock gap the
	// projector will process in a single pass, different minute buckets.
	f.cross(t, "ten_roll_d", market, bob, alice, 61, 4, base.Add(59*time.Second), 1)
	f.cross(t, "ten_roll_d", market, bob, alice, 61, 6, base.Add(61*time.Second), 2)
	f.catchUp(t)

	first, ok := queryMinute(t, f.dsn, "ten_roll_d", string(market), base)
	if !ok || first.volumeLots != 4 || first.trades != 1 {
		t.Fatalf("first minute: %+v ok=%v", first, ok)
	}
	second, ok := queryMinute(t, f.dsn, "ten_roll_d", string(market), base.Add(time.Minute))
	if !ok || second.volumeLots != 6 || second.trades != 1 {
		t.Fatalf("second minute: %+v ok=%v", second, ok)
	}
}
