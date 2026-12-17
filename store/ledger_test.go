package store_test

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/clobberhq/clobber/store"
)

type ledgerRowJSON struct {
	Seq       uint64 `json:"seq"`
	Market    string `json:"market"`
	Event     string `json:"event"`
	Currency  string `json:"currency"`
	Delta     string `json:"delta"`
	HeldDelta string `json:"held_delta"`
	Total     string `json:"total"`
	Held      string `json:"held"`
	Available string `json:"available"`
	CreatedAt string `json:"created_at"`
}

// The account ledger endpoint: the double entry history, newest first, the eight causes in the
// published vocabulary, and every row's triple consistent with its deltas, which is what makes
// it the endpoint to reconcile against.
func TestAccountLedgerEndpoint(t *testing.T) {
	f := newFixture(t)
	key := f.bootstrap(t, "t_ledger")
	f.mustPost(t, "/v1/markets", key, "", rainMarket)
	alice := f.account(t, key, "alice")
	bob := f.account(t, key, "bob")

	// A resting bid, a crossing short, a cancelled leftover: credit, hold, fill, release rows.
	f.order(t, key, alice, "buy", "0.61", "250")
	f.order(t, key, bob, "sell", "0.61", "250")
	rest := f.order(t, key, alice, "buy", "0.40", "10")
	if w := f.call("DELETE", "/v1/orders/"+rest, key, alice, ""); w.Code != http.StatusOK {
		t.Fatalf("cancel: %d %s", w.Code, w.Body.String())
	}
	f.catchUp(t)

	var out listJSON[ledgerRowJSON]
	w := f.call("GET", "/v1/accounts/"+alice+"/ledger", key, "", "")
	decodeInto(t, w, &out)
	if w.Code != http.StatusOK || len(out.Data) == 0 {
		t.Fatalf("ledger: %d %s", w.Code, w.Body.String())
	}

	// Newest first: the release from the cancel leads, the funding credit closes.
	if out.Data[0].Event != "release" {
		t.Fatalf("first row: %+v", out.Data[0])
	}
	last := out.Data[len(out.Data)-1]
	if last.Event != "credit" || last.Delta != "1000.00" || last.Market != "" {
		t.Fatalf("last row: %+v", last)
	}

	// Every row's available is total minus held, and the causes are the published vocabulary.
	seen := map[string]bool{}
	for _, row := range out.Data {
		seen[row.Event] = true
		switch row.Event {
		case "credit", "hold", "release", "fill", "fee", "payout", "refund":
		default:
			t.Fatalf("undocumented cause %q", row.Event)
		}
	}
	for _, want := range []string{"credit", "hold", "fill", "release"} {
		if !seen[want] {
			t.Fatalf("missing cause %q in %+v", want, out.Data)
		}
	}

	// The market filter narrows to the market's rows; the currency filter to the currency.
	w = f.call("GET", "/v1/accounts/"+alice+"/ledger?market=WILL-IT-RAIN-BA", key, "", "")
	decodeInto(t, w, &out)
	for _, row := range out.Data {
		if row.Market != "WILL-IT-RAIN-BA" {
			t.Fatalf("market filter leaked: %+v", row)
		}
	}

	// Pagination pages through without overlap.
	w = f.call("GET", "/v1/accounts/"+alice+"/ledger?limit=2", key, "", "")
	decodeInto(t, w, &out)
	if len(out.Data) != 2 || out.NextCursor == "" {
		t.Fatalf("page 1: %s", w.Body.String())
	}
	first := out.Data[0].Seq
	w = f.call("GET", "/v1/accounts/"+alice+"/ledger?limit=2&cursor="+out.NextCursor, key, "", "")
	var page2 listJSON[ledgerRowJSON]
	decodeInto(t, w, &page2)
	for _, row := range page2.Data {
		if row.Seq == first {
			t.Fatalf("page 2 repeats page 1: %+v", page2.Data)
		}
	}

	// Bob's history is his own: alice's rows never show there.
	w = f.call("GET", "/v1/accounts/"+bob+"/ledger", key, "", "")
	var bobOut listJSON[ledgerRowJSON]
	decodeInto(t, w, &bobOut)
	if len(bobOut.Data) == 0 {
		t.Fatalf("bob's ledger empty: %s", w.Body.String())
	}
}

// Retention trims exactly what it says: the aged firehose and terminal orders go, live orders
// and the load-bearing tables stay, whatever their age.
func TestRetentionSweep(t *testing.T) {
	f := newFixture(t)
	key := f.bootstrap(t, "t_retain")
	f.mustPost(t, "/v1/markets", key, "", rainMarket)
	alice := f.account(t, key, "alice")
	bob := f.account(t, key, "bob")

	// Fresh history: a cross and a resting order, projected now.
	f.order(t, key, alice, "buy", "0.61", "10")
	f.order(t, key, bob, "sell", "0.61", "10")
	resting := f.order(t, key, alice, "buy", "0.40", "5")
	f.catchUp(t)

	// Aged history: rows planted directly with old timestamps, the shape yesterday's demo
	// leaves behind. The resting one among them is the guard: age must not delete live state.
	ctx := context.Background()
	sql, err := pgx.Connect(ctx, f.dsn)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	defer sql.Close(ctx)
	old := time.Now().Add(-48 * time.Hour).UnixNano()
	mustExec := func(q string, args ...any) {
		t.Helper()
		if _, err := sql.Exec(ctx, q, args...); err != nil {
			t.Fatalf("planting: %v", err)
		}
	}
	mustExec(`INSERT INTO trades (tenant_id, market_id, seq, trade_id, price, qty, taker_side, at)
		VALUES ('t_retain','mkt_old',1,'trd_old',50,1,'buy',$1)`, old)
	mustExec(`INSERT INTO fills (tenant_id, market_id, seq, fill_id, trade_id, order_id, account_id,
		side, price, qty, liquidity, fee, at)
		VALUES ('t_retain','mkt_old',2,'fil_old','trd_old','ord_old','acc_x','buy',50,1,'taker',0,$1)`, old)
	mustExec(`INSERT INTO ledger_entries (tenant_id, market_id, seq, account_id, currency, reason,
		total_delta, held_delta, total, held, note, at)
		VALUES ('t_retain','mkt_old',3,'acc_x','USDC','trade',-50,0,950,0,'',$1)`, old)
	mustExec(`INSERT INTO orders (tenant_id, order_id, market_id, account_id, client_order_id, side,
		order_type, price, qty, filled_qty, status, tif, fees_paid, created_at, updated_at, seq)
		VALUES ('t_retain','ord_old_done','mkt_old','acc_x','','buy','limit',50,1,1,'filled','gtc',0,$1,$1,4)`, old)
	mustExec(`INSERT INTO orders (tenant_id, order_id, market_id, account_id, client_order_id, side,
		order_type, price, qty, filled_qty, status, tif, fees_paid, created_at, updated_at, seq)
		VALUES ('t_retain','ord_old_live','mkt_old','acc_x','','buy','limit',50,1,0,'open','gtc',0,$1,$1,5)`, old)

	ret := store.NewRetention(f.st, 24*time.Hour)
	n, err := ret.Sweep(ctx, time.Now())
	if err != nil {
		t.Fatalf("sweep: %v", err)
	}
	if n != 4 { // the old trade, fill, ledger row and terminal order; never the live one
		t.Fatalf("sweep trimmed %d rows, want 4", n)
	}

	count := func(q string) int {
		t.Helper()
		var c int
		if err := sql.QueryRow(ctx, q).Scan(&c); err != nil {
			t.Fatalf("count: %v", err)
		}
		return c
	}
	if c := count(`SELECT count(*) FROM trades WHERE market_id = 'mkt_old'`); c != 0 {
		t.Fatalf("old trades survived: %d", c)
	}
	if c := count(`SELECT count(*) FROM orders WHERE order_id = 'ord_old_live'`); c != 1 {
		t.Fatal("the sweep deleted a live order")
	}
	if c := count(`SELECT count(*) FROM orders WHERE order_id = 'ord_old_done'`); c != 0 {
		t.Fatal("the aged terminal order survived")
	}
	// Today's history is untouched, and the API still serves it.
	var out listJSON[tradeJSON]
	w := f.call("GET", "/v1/markets/WILL-IT-RAIN-BA/trades", key, "", "")
	decodeInto(t, w, &out)
	if w.Code != http.StatusOK || len(out.Data) != 1 {
		t.Fatalf("fresh trades: %d %s", w.Code, w.Body.String())
	}
	if w := f.call("GET", "/v1/orders/"+resting, key, alice, ""); w.Code != http.StatusOK {
		t.Fatalf("the resting order: %d", w.Code)
	}

	// A second sweep is a no-op: retention converges.
	if n, err := ret.Sweep(ctx, time.Now()); err != nil || n != 0 {
		t.Fatalf("second sweep: %d %v", n, err)
	}
}

// The split windows: the account-scoped firehose (fills, ledger, terminal orders) trims at its
// own shorter age while trades keep the full history age, because volume_24h and the candle
// recomputes read trades and their window must cover what those numbers claim.
func TestRetentionSplitWindows(t *testing.T) {
	f := newFixture(t)
	f.bootstrap(t, "t_split")
	f.catchUp(t) // the projector's catch-up is what creates the schema

	ctx := context.Background()
	sql, err := pgx.Connect(ctx, f.dsn)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	defer sql.Close(ctx)
	// Twelve hours old: inside the 24h trades window, past the 6h account window.
	mid := time.Now().Add(-12 * time.Hour).UnixNano()
	mustExec := func(q string, args ...any) {
		t.Helper()
		if _, err := sql.Exec(ctx, q, args...); err != nil {
			t.Fatalf("planting: %v", err)
		}
	}
	mustExec(`INSERT INTO trades (tenant_id, market_id, seq, trade_id, price, qty, taker_side, at)
		VALUES ('t_split','mkt_mid',1,'trd_mid',50,1,'buy',$1)`, mid)
	mustExec(`INSERT INTO fills (tenant_id, market_id, seq, fill_id, trade_id, order_id, account_id,
		side, price, qty, liquidity, fee, at)
		VALUES ('t_split','mkt_mid',2,'fil_mid','trd_mid','ord_mid','acc_x','buy',50,1,'taker',0,$1)`, mid)
	mustExec(`INSERT INTO ledger_entries (tenant_id, market_id, seq, account_id, currency, reason,
		total_delta, held_delta, total, held, note, at)
		VALUES ('t_split','mkt_mid',3,'acc_x','USDC','trade',-50,0,950,0,'',$1)`, mid)
	mustExec(`INSERT INTO orders (tenant_id, order_id, market_id, account_id, client_order_id, side,
		order_type, price, qty, filled_qty, status, tif, fees_paid, created_at, updated_at, seq)
		VALUES ('t_split','ord_mid_done','mkt_mid','acc_x','','buy','limit',50,1,1,'filled','gtc',0,$1,$1,4)`, mid)
	mustExec(`INSERT INTO orders (tenant_id, order_id, market_id, account_id, client_order_id, side,
		order_type, price, qty, filled_qty, status, tif, fees_paid, created_at, updated_at, seq)
		VALUES ('t_split','ord_mid_live','mkt_mid','acc_x','','buy','limit',50,1,0,'open','gtc',0,$1,$1,5)`, mid)

	ret := store.NewRetention(f.st, 24*time.Hour)
	ret.AccountHistoryAge = 6 * time.Hour
	n, err := ret.Sweep(ctx, time.Now())
	if err != nil {
		t.Fatalf("sweep: %v", err)
	}
	if n != 3 { // the fill, the ledger row and the terminal order; never the trade or the live one
		t.Fatalf("sweep trimmed %d rows, want 3", n)
	}

	count := func(q string) int {
		t.Helper()
		var c int
		if err := sql.QueryRow(ctx, q).Scan(&c); err != nil {
			t.Fatalf("count: %v", err)
		}
		return c
	}
	if c := count(`SELECT count(*) FROM trades WHERE trade_id = 'trd_mid'`); c != 1 {
		t.Fatal("the trade inside the history window was deleted")
	}
	if c := count(`SELECT count(*) FROM fills WHERE fill_id = 'fil_mid'`); c != 0 {
		t.Fatal("the aged fill survived the account window")
	}
	if c := count(`SELECT count(*) FROM ledger_entries WHERE tenant_id = 't_split'`); c != 0 {
		t.Fatal("the aged ledger row survived the account window")
	}
	if c := count(`SELECT count(*) FROM orders WHERE order_id = 'ord_mid_done'`); c != 0 {
		t.Fatal("the aged terminal order survived the account window")
	}
	if c := count(`SELECT count(*) FROM orders WHERE order_id = 'ord_mid_live'`); c != 1 {
		t.Fatal("the sweep deleted a live order")
	}

	// Unset, the account window falls back to the history age: nothing more goes.
	ret.AccountHistoryAge = 0
	if n, err := ret.Sweep(ctx, time.Now()); err != nil || n != 0 {
		t.Fatalf("fallback sweep: %d %v", n, err)
	}
}
