package store_test

// The projection's obligations, end to end over HTTP: the documented reads come out right, the
// writes are idempotent and rebuildable, order lookup falls back to the projection after the
// engine evicts, tenant isolation holds on the query side, and a database that is down degrades
// history while trading never notices.

import (
	"bytes"
	"context"
	"encoding/json"
	stderrors "errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/clobberhq/clobber/engine"
	"github.com/clobberhq/clobber/gateway"
	"github.com/clobberhq/clobber/internal/clog"
	"github.com/clobberhq/clobber/journal"
	"github.com/clobberhq/clobber/store"
	"github.com/clobberhq/clobber/store/storetest"
)

// logLines decodes every JSON line a test logger has written so far, one map per line.
func logLines(t *testing.T, buf *bytes.Buffer) []map[string]any {
	t.Helper()
	var out []map[string]any
	for _, line := range strings.Split(strings.TrimRight(buf.String(), "\n"), "\n") {
		if line == "" {
			continue
		}
		var m map[string]any
		if err := json.Unmarshal([]byte(line), &m); err != nil {
			t.Fatalf("log line is not JSON: %v\n%s", err, line)
		}
		out = append(out, m)
	}
	return out
}

// testWebhookRoot is the region root the fixtures derive webhook secrets from.
const testWebhookRoot = "test-webhook-root"

type fixture struct {
	cell *gateway.Gateway
	srv  *gateway.Server
	st   *store.Store
	proj *store.Projector
	dir  string
	dsn  string
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	dsn := storetest.ScratchDB(t)
	st, err := store.Open(context.Background(), dsn)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(st.Close)

	dir := t.TempDir()
	cell, err := gateway.Open(dir)
	if err != nil {
		t.Fatalf("new cell: %v", err)
	}
	t.Cleanup(func() { cell.Close() })

	srv := gateway.NewServer(cell)
	gateway.RegisterV1(srv, cell, gateway.WithHistory(st),
		gateway.WithWebhooks([]byte(testWebhookRoot)))
	return &fixture{
		cell: cell, srv: srv, st: st,
		proj: store.NewProjector(st, dir, "cell_test"),
		dir:  dir, dsn: dsn,
	}
}

func (f *fixture) catchUp(t *testing.T) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := f.proj.CatchUp(ctx); err != nil {
		t.Fatalf("catch up: %v", err)
	}
}

func (f *fixture) call(method, path, key, account, body string) *httptest.ResponseRecorder {
	var r *http.Request
	if body == "" {
		r = httptest.NewRequest(method, path, nil)
	} else {
		r = httptest.NewRequest(method, path, strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
	}
	r.Header.Set("Authorization", "Bearer "+key)
	if account != "" {
		r.Header.Set("Clobber-Account", account)
	}
	w := httptest.NewRecorder()
	f.srv.ServeHTTP(w, r)
	return w
}

func decodeInto(t *testing.T, w *httptest.ResponseRecorder, dst any) {
	t.Helper()
	if err := json.Unmarshal(w.Body.Bytes(), dst); err != nil {
		t.Fatalf("decoding %q: %v", w.Body.String(), err)
	}
}

func (f *fixture) bootstrap(t *testing.T, tenant string) string {
	t.Helper()
	key, err := f.cell.Bootstrap(engine.TenantID(tenant))
	if err != nil {
		t.Fatalf("bootstrap %s: %v", tenant, err)
	}
	if _, err := f.cell.Submit(context.Background(), engine.Command{
		Tenant: engine.TenantID(tenant),
		Body:   engine.ConfigureCurrency{Code: "USDC", Scale: 2},
	}); err != nil {
		t.Fatalf("configure USDC: %v", err)
	}
	return key
}

const rainMarket = `{"symbol":"WILL-IT-RAIN-BA","kind":"binary","tick_size":"0.01","settlement_currency":"USDC"}`

func (f *fixture) mustPost(t *testing.T, path, key, account, body string) *httptest.ResponseRecorder {
	t.Helper()
	w := f.call("POST", path, key, account, body)
	if w.Code != http.StatusCreated {
		t.Fatalf("POST %s: %d %s", path, w.Code, w.Body.String())
	}
	return w
}

func (f *fixture) account(t *testing.T, key, ref string) string {
	t.Helper()
	var resp struct {
		ID string `json:"id"`
	}
	decodeInto(t, f.mustPost(t, "/v1/accounts", key, "", `{"reference":"`+ref+`"}`), &resp)
	f.mustPost(t, "/v1/accounts/"+resp.ID+"/credits", key, "", `{"currency":"USDC","amount":"1000.00"}`)
	return resp.ID
}

func (f *fixture) order(t *testing.T, key, account, side, price, qty string) string {
	t.Helper()
	var resp struct {
		ID string `json:"id"`
	}
	decodeInto(t, f.mustPost(t, "/v1/orders", key, account,
		`{"market":"WILL-IT-RAIN-BA","side":"`+side+`","type":"limit","price":"`+price+`","qty":"`+qty+`"}`), &resp)
	return resp.ID
}

type tradeJSON struct {
	ID        string `json:"id"`
	Price     string `json:"price"`
	Qty       string `json:"qty"`
	Side      string `json:"side"`
	Seq       uint64 `json:"seq"`
	CreatedAt string `json:"created_at"`
}

type fillJSON struct {
	ID        string `json:"id"`
	Trade     string `json:"trade"`
	Order     string `json:"order"`
	Market    string `json:"market"`
	Side      string `json:"side"`
	Price     string `json:"price"`
	Qty       string `json:"qty"`
	Liquidity string `json:"liquidity"`
	Fee       string `json:"fee"`
	Seq       uint64 `json:"seq"`
	CreatedAt string `json:"created_at"`
}

type listJSON[T any] struct {
	Data       []T    `json:"data"`
	NextCursor string `json:"next_cursor"`
}

// The happy path against the contract's own examples: tape newest first with a working cursor,
// fills with liquidity and fee, last_price and volume_24h on the market detail, and the fills
// array on the order object.
func TestProjectionServesTheDocumentedReads(t *testing.T) {
	f := newFixture(t)
	key := f.bootstrap(t, "ten_proj")
	f.mustPost(t, "/v1/markets", key, "", rainMarket)
	alice := f.account(t, key, "alice")
	bob := f.account(t, key, "bob")

	aliceOrder := f.order(t, key, alice, "buy", "0.61", "100")
	f.order(t, key, bob, "sell", "0.61", "40")
	f.order(t, key, bob, "sell", "0.61", "60")
	f.catchUp(t)

	// The tape: two trades, newest first, taker side sell, no account anywhere in the body.
	var tape listJSON[tradeJSON]
	w := f.call("GET", "/v1/markets/WILL-IT-RAIN-BA/trades", key, "", "")
	if w.Code != http.StatusOK {
		t.Fatalf("trades: %d %s", w.Code, w.Body.String())
	}
	decodeInto(t, w, &tape)
	if len(tape.Data) != 2 || tape.NextCursor != "" {
		t.Fatalf("tape: %+v", tape)
	}
	if tape.Data[0].Qty != "60" || tape.Data[1].Qty != "40" {
		t.Fatalf("tape is not newest first: %+v", tape.Data)
	}
	for _, tr := range tape.Data {
		if tr.Price != "0.61" || tr.Side != "sell" || tr.Seq == 0 || !strings.HasPrefix(tr.ID, "trd") {
			t.Fatalf("trade row: %+v", tr)
		}
	}
	if strings.Contains(w.Body.String(), alice) || strings.Contains(w.Body.String(), bob) {
		t.Fatal("the public tape leaked an account id")
	}

	// Cursor pagination walks the same two rows one at a time.
	var page listJSON[tradeJSON]
	w = f.call("GET", "/v1/markets/WILL-IT-RAIN-BA/trades?limit=1", key, "", "")
	decodeInto(t, w, &page)
	if len(page.Data) != 1 || page.NextCursor == "" || page.Data[0].Qty != "60" {
		t.Fatalf("page 1: %+v", page)
	}
	w = f.call("GET", "/v1/markets/WILL-IT-RAIN-BA/trades?limit=1&cursor="+page.NextCursor, key, "", "")
	decodeInto(t, w, &page)
	if len(page.Data) != 1 || page.Data[0].Qty != "40" {
		t.Fatalf("page 2: %+v", page)
	}

	// Fills: alice made, bob took, fees and symbol present, filters narrow correctly.
	var fills listJSON[fillJSON]
	w = f.call("GET", "/v1/fills", key, alice, "")
	if w.Code != http.StatusOK {
		t.Fatalf("fills: %d %s", w.Code, w.Body.String())
	}
	decodeInto(t, w, &fills)
	if len(fills.Data) != 2 {
		t.Fatalf("alice's fills: %+v", fills)
	}
	for _, fl := range fills.Data {
		if fl.Liquidity != "maker" || fl.Market != "WILL-IT-RAIN-BA" || fl.Side != "buy" ||
			fl.Order != aliceOrder || fl.Trade == "" || fl.Fee == "" {
			t.Fatalf("alice's fill: %+v", fl)
		}
	}
	w = f.call("GET", "/v1/fills", key, bob, "")
	decodeInto(t, w, &fills)
	if len(fills.Data) != 2 || fills.Data[0].Liquidity != "taker" {
		t.Fatalf("bob's fills: %+v", fills)
	}
	w = f.call("GET", "/v1/fills?order="+aliceOrder, key, bob, "")
	decodeInto(t, w, &fills)
	if len(fills.Data) != 0 {
		t.Fatalf("bob filtered by alice's order should see nothing of his own: %+v", fills)
	}
	w = f.call("GET", "/v1/fills?since="+time.Now().Add(time.Hour).UTC().Format(time.RFC3339), key, alice, "")
	decodeInto(t, w, &fills)
	if len(fills.Data) != 0 {
		t.Fatalf("future since returned rows: %+v", fills)
	}

	// Market detail: last_price is the last trade, volume_24h the day's quantity.
	var detail struct {
		LastPrice string `json:"last_price"`
		Volume24h string `json:"volume_24h"`
	}
	w = f.call("GET", "/v1/markets/WILL-IT-RAIN-BA", key, "", "")
	decodeInto(t, w, &detail)
	if detail.LastPrice != "0.61" || detail.Volume24h != "100" {
		t.Fatalf("market detail: %+v", detail)
	}

	// The order object now carries its executions.
	var ord struct {
		Status       string `json:"status"`
		AvgFillPrice string `json:"avg_fill_price"`
		Fills        []struct {
			ID        string `json:"id"`
			Qty       string `json:"qty"`
			Liquidity string `json:"liquidity"`
		} `json:"fills"`
	}
	w = f.call("GET", "/v1/orders/"+aliceOrder, key, "", "")
	decodeInto(t, w, &ord)
	if ord.Status != "filled" || len(ord.Fills) != 2 || ord.AvgFillPrice == "" {
		t.Fatalf("order with fills: %s", w.Body.String())
	}
	if ord.Fills[0].Liquidity != "maker" || ord.Fills[0].Qty != "40" || ord.Fills[1].Qty != "60" {
		t.Fatalf("order fills detail: %+v", ord.Fills)
	}
}

// Idempotency, both flavours: projecting the same log again through a live projector is a no-op,
// and a brand-new projector against the same database (the migration-overlap shape, and the
// restart-after-error shape) changes nothing either.
func TestProjectionIsIdempotentAndRebuildable(t *testing.T) {
	f := newFixture(t)
	key := f.bootstrap(t, "ten_idem")
	f.mustPost(t, "/v1/markets", key, "", rainMarket)
	alice := f.account(t, key, "alice")
	bob := f.account(t, key, "bob")
	f.order(t, key, alice, "buy", "0.61", "50")
	f.order(t, key, bob, "sell", "0.61", "50")
	f.catchUp(t)

	counts := func() string {
		ctx := context.Background()
		conn, err := pgx.Connect(ctx, f.dsn)
		if err != nil {
			t.Fatalf("connecting to count: %v", err)
		}
		defer conn.Close(ctx)
		var trades, fills, orders int
		var progress int64
		if err := conn.QueryRow(ctx,
			`SELECT (SELECT count(*) FROM trades), (SELECT count(*) FROM fills),
			        (SELECT count(*) FROM orders), (SELECT seq FROM progress WHERE cell='cell_test')`).
			Scan(&trades, &fills, &orders, &progress); err != nil {
			t.Fatalf("counting: %v", err)
		}
		return fmt.Sprintf("trades=%d fills=%d orders=%d progress=%d", trades, fills, orders, progress)
	}
	before := counts()

	f.catchUp(t)
	if got := counts(); got != before {
		t.Fatalf("a second catch-up changed the projection: %s -> %s", before, got)
	}

	rebuilt := store.NewProjector(f.st, f.dir, "cell_test")
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := rebuilt.CatchUp(ctx); err != nil {
		t.Fatalf("rebuild catch-up: %v", err)
	}
	if got := counts(); got != before {
		t.Fatalf("a from-scratch rebuild changed the projection: %s -> %s", before, got)
	}
}

// The retention handoff: the engine evicts terminal orders past its window, and the lookup falls
// back to the projection, fills array and all. The evicted order was filled long before the
// flood, so its projected row can never be stale, which is the whole reason the fallback is safe.
func TestOrderLookupFallsBackToProjectionAfterEviction(t *testing.T) {
	if testing.Short() {
		t.Skip("floods the retirement window; skipped in -short")
	}
	f := newFixture(t)
	key := f.bootstrap(t, "ten_evict")
	f.mustPost(t, "/v1/markets", key, "", rainMarket)
	alice := f.account(t, key, "alice")
	bob := f.account(t, key, "bob")

	filled := f.order(t, key, alice, "buy", "0.61", "10")
	f.order(t, key, bob, "sell", "0.61", "10")

	// The flood: enough terminal orders to push the filled one out of the engine's window.
	// IOC limit orders against an empty book expire immediately, so every one is terminal.
	const flood = 10_100
	var wg sync.WaitGroup
	errs := make(chan error, 32)
	per := flood / 32
	for w := 0; w < 32; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for i := 0; i < per; i++ {
				_, err := f.cell.Submit(context.Background(), engine.Command{
					Tenant: "ten_evict",
					Body: engine.PlaceOrder{
						Order:   engine.OrderID(fmt.Sprintf("ord_flood_%d_%d", w, i)),
						Account: engine.AccountID(alice), Market: marketIDOf(t, f, "ten_evict"),
						Side: engine.SideBuy, OrderTp: engine.OrderTypeLimit,
						Price: 1, Qty: 1, TIF: engine.TIFIOC,
					},
				})
				if err != nil {
					errs <- err
					return
				}
			}
		}(w)
	}
	wg.Wait()
	close(errs)
	if err := <-errs; err != nil {
		t.Fatalf("flood: %v", err)
	}

	// The engine must have let go of the filled order; the API must not have.
	var inEngine bool
	if err := f.cell.LocalCell().Read(func(st *engine.State) {
		_, inEngine = st.Order("ten_evict", engine.OrderID(filled))
	}); err != nil {
		t.Fatalf("read: %v", err)
	}
	if inEngine {
		t.Fatalf("the flood did not evict the order; the fallback path was never exercised")
	}

	f.catchUp(t)
	var ord struct {
		ID           string `json:"id"`
		Status       string `json:"status"`
		FilledQty    string `json:"filled_qty"`
		RemainingQty string `json:"remaining_qty"`
		FeesPaid     string `json:"fees_paid"`
		AvgFillPrice string `json:"avg_fill_price"`
		Fills        []struct {
			Qty string `json:"qty"`
		} `json:"fills"`
	}
	w := f.call("GET", "/v1/orders/"+filled, key, "", "")
	if w.Code != http.StatusOK {
		t.Fatalf("evicted order lookup: %d %s", w.Code, w.Body.String())
	}
	decodeInto(t, w, &ord)
	if ord.ID != filled || ord.Status != "filled" || ord.FilledQty != "10" ||
		ord.RemainingQty != "0" || len(ord.Fills) != 1 || ord.Fills[0].Qty != "10" ||
		ord.AvgFillPrice == "" {
		t.Fatalf("projected order: %s", w.Body.String())
	}

	// The contract's idempotent cancel, past the window: a DELETE retry for the evicted (and
	// long-terminal) order answers 200 with the order, not 404. KNOWN-ISSUES 3's last gap.
	w = f.call("DELETE", "/v1/orders/"+filled, key, "", "")
	if w.Code != http.StatusOK {
		t.Fatalf("cancel retry on evicted order: %d %s", w.Code, w.Body.String())
	}
	decodeInto(t, w, &ord)
	if ord.Status != "filled" || ord.FilledQty != "10" {
		t.Fatalf("cancel retry body: %s", w.Body.String())
	}

	// A genuinely unknown id still answers 404 through both layers.
	if w := f.call("GET", "/v1/orders/ord_never_existed", key, "", ""); w.Code != http.StatusNotFound {
		t.Fatalf("unknown order: %d %s", w.Code, w.Body.String())
	}
	if w := f.call("DELETE", "/v1/orders/ord_never_existed", key, "", ""); w.Code != http.StatusNotFound {
		t.Fatalf("cancel of unknown order: %d %s", w.Code, w.Body.String())
	}

	// The LISTING reaches past the retention window too: the evicted filled order appears in
	// the account's filtered history, merged from the projection under the same cursor order.
	var list struct {
		Data []struct {
			ID     string `json:"id"`
			Status string `json:"status"`
		} `json:"data"`
	}
	w = f.call("GET", "/v1/orders?status=filled", key, alice, "")
	decodeInto(t, w, &list)
	foundEvicted := false
	for _, row := range list.Data {
		if row.ID == filled && row.Status == "filled" {
			foundEvicted = true
		}
	}
	if !foundEvicted {
		t.Fatalf("the evicted order is missing from the listing: %s", w.Body.String())
	}
}

func marketIDOf(t *testing.T, f *fixture, tenant engine.TenantID) engine.MarketID {
	t.Helper()
	var id engine.MarketID
	if err := f.cell.LocalCell().Read(func(st *engine.State) {
		if m, ok := st.MarketBySymbol(tenant, "WILL-IT-RAIN-BA"); ok {
			id = m.ID
		}
	}); err != nil {
		t.Fatalf("read: %v", err)
	}
	if id == "" {
		t.Fatal("market not found")
	}
	return id
}

// The adversarial suite, query-side edition: two tenants own the same symbol, and neither can
// read the other's tape, fills or orders through the projection.
func TestProjectionTenantIsolation(t *testing.T) {
	f := newFixture(t)
	keyA := f.bootstrap(t, "ten_iso_a")
	keyB := f.bootstrap(t, "ten_iso_b")
	f.mustPost(t, "/v1/markets", keyA, "", rainMarket)
	f.mustPost(t, "/v1/markets", keyB, "", rainMarket)

	aliceA := f.account(t, keyA, "alice_a")
	bobA := f.account(t, keyA, "bob_a")
	eveB := f.account(t, keyB, "eve_b")
	mallB := f.account(t, keyB, "mall_b")

	// Distinguishable volumes: 30 crossed in A, 70 in B, same symbol, same price.
	f.order(t, keyA, aliceA, "buy", "0.61", "30")
	f.order(t, keyA, bobA, "sell", "0.61", "30")
	orderB := f.order(t, keyB, eveB, "buy", "0.61", "70")
	f.order(t, keyB, mallB, "sell", "0.61", "70")
	f.catchUp(t)

	var tape listJSON[tradeJSON]
	w := f.call("GET", "/v1/markets/WILL-IT-RAIN-BA/trades", keyA, "", "")
	decodeInto(t, w, &tape)
	if len(tape.Data) != 1 || tape.Data[0].Qty != "30" {
		t.Fatalf("A's tape: %+v", tape.Data)
	}
	w = f.call("GET", "/v1/markets/WILL-IT-RAIN-BA/trades", keyB, "", "")
	decodeInto(t, w, &tape)
	if len(tape.Data) != 1 || tape.Data[0].Qty != "70" {
		t.Fatalf("B's tape: %+v", tape.Data)
	}

	// B's account under A's key reads not_found, exactly like every other foreign reference.
	if w := f.call("GET", "/v1/fills", keyA, eveB, ""); w.Code != http.StatusNotFound {
		t.Fatalf("foreign account on fills: %d %s", w.Code, w.Body.String())
	}
	// B's order id under A's key: not_found through engine AND projection.
	if w := f.call("GET", "/v1/orders/"+orderB, keyA, "", ""); w.Code != http.StatusNotFound {
		t.Fatalf("foreign order: %d %s", w.Code, w.Body.String())
	}
	// A's own volume figure never absorbs B's, symbol collision or not.
	var detail struct {
		Volume24h string `json:"volume_24h"`
	}
	w = f.call("GET", "/v1/markets/WILL-IT-RAIN-BA", keyA, "", "")
	decodeInto(t, w, &detail)
	if detail.Volume24h != "30" {
		t.Fatalf("A's volume_24h: %+v", detail)
	}
}

// Postgres being down degrades history and touches nothing else: orders keep acking, the market
// detail omits the projection's fields, and the endpoints that cannot exist without it answer
// 500 instead of hanging.
func TestPostgresDownNeverBlocksTrading(t *testing.T) {
	badStore, err := store.Open(context.Background(), "postgres://127.0.0.1:1/void?connect_timeout=1")
	if err != nil {
		t.Fatalf("open with unreachable dsn should succeed lazily: %v", err)
	}
	defer badStore.Close()

	dir := t.TempDir()
	cell, err := gateway.Open(dir)
	if err != nil {
		t.Fatalf("new cell: %v", err)
	}
	defer cell.Close()
	srv := gateway.NewServer(cell)
	gateway.RegisterV1(srv, cell, gateway.WithHistory(badStore))
	f := &fixture{cell: cell, srv: srv, st: badStore, dir: dir}

	key := f.bootstrap(t, "ten_down")
	f.mustPost(t, "/v1/markets", key, "", rainMarket)
	alice := f.account(t, key, "alice")

	// Trading: unaffected, acks flow.
	f.order(t, key, alice, "buy", "0.61", "10")

	// The market detail still answers, without the projection's fields.
	w := f.call("GET", "/v1/markets/WILL-IT-RAIN-BA", key, "", "")
	if w.Code != http.StatusOK {
		t.Fatalf("market detail with db down: %d %s", w.Code, w.Body.String())
	}
	if strings.Contains(w.Body.String(), "last_price") || strings.Contains(w.Body.String(), "volume_24h") {
		t.Fatalf("market detail invented projection fields with the db down: %s", w.Body.String())
	}

	// History-only reads fail loudly rather than hanging.
	if w := f.call("GET", "/v1/markets/WILL-IT-RAIN-BA/trades", key, "", ""); w.Code != http.StatusInternalServerError {
		t.Fatalf("trades with db down: %d %s", w.Code, w.Body.String())
	}

	// The projector reports the failure and leaves the cell alone.
	proj := store.NewProjector(badStore, dir, "cell_down")
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := proj.CatchUp(ctx); err == nil {
		t.Fatal("catch-up against an unreachable database reported success")
	}

	// And trading still works after all of it.
	f.order(t, key, alice, "buy", "0.60", "5")
}

// The projector over a sealed journal, which is what a behaviour upgrade leaves behind: the
// journal starts at the snapshot's position, so the projector must stand on the snapshot for
// its own engine state instead of replaying from a sequence 1 that no longer exists. Found
// live on the first sealed deploy (2026-08-16), fixed the same hour.
func TestProjectorStandsOnASealedJournal(t *testing.T) {
	f := newFixture(t)
	key := f.bootstrap(t, "t_sealed")
	f.mustPost(t, "/v1/markets", key, "", rainMarket)
	alice := f.account(t, key, "alice")
	bob := f.account(t, key, "bob")
	f.order(t, key, alice, "buy", "0.61", "10")
	f.order(t, key, bob, "sell", "0.61", "10")
	f.catchUp(t) // the projection converges while the journal is whole

	// The upgrade's shape: a clean close writes the shutdown snapshot, and the old segments
	// leave (sealed away; moving them out is what the seal does to the read path).
	if err := f.cell.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	if err := journal.SealSegments(f.dir, "sealed-test"); err != nil {
		t.Fatalf("seal: %v", err)
	}

	// A fresh projector (fresh in-memory state, watermark already at the frontier) must come
	// up on the snapshot and converge instead of looping on the missing prefix.
	proj := store.NewProjector(f.st, f.dir, "cell_test")
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := proj.CatchUp(ctx); err != nil {
		t.Fatalf("catch up over the sealed journal: %v", err)
	}

	// And life continues: the cell reopens (recovery continues the journal at the snapshot),
	// trades more, and the same projector follows the new records.
	cell, err := gateway.Open(f.dir)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer cell.Close()
	srv := gateway.NewServer(cell)
	gateway.RegisterV1(srv, cell, gateway.WithHistory(f.st))
	f.cell, f.srv = cell, srv
	f.order(t, key, alice, "buy", "0.30", "3")
	f.order(t, key, bob, "sell", "0.30", "3")
	if err := proj.CatchUp(ctx); err != nil {
		t.Fatalf("catch up after the reopen: %v", err)
	}
	var out listJSON[tradeJSON]
	w := f.call("GET", "/v1/markets/WILL-IT-RAIN-BA/trades", key, "", "")
	decodeInto(t, w, &out)
	if w.Code != http.StatusOK || len(out.Data) != 2 {
		t.Fatalf("trades after the sealed continuation: %d %s", w.Code, w.Body.String())
	}
}

// The night's second deploy lesson, frozen: a projector whose watermark is BEHIND the newest
// snapshot, while the journal still holds the span between, must stand on a snapshot at or
// below the watermark and project the span, not skip to the newest and lose it.
func TestProjectorHealsTheSkippedSpan(t *testing.T) {
	f := newFixture(t)
	key := f.bootstrap(t, "t_heal")
	f.mustPost(t, "/v1/markets", key, "", rainMarket)
	alice := f.account(t, key, "alice")
	bob := f.account(t, key, "bob")
	f.order(t, key, alice, "buy", "0.61", "10")
	f.order(t, key, bob, "sell", "0.61", "10")
	f.catchUp(t) // watermark at the frontier

	// The seal: clean close (shutdown snapshot at the watermark), segments sealed away.
	if err := f.cell.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	if err := journal.SealSegments(f.dir, "sealed-test"); err != nil {
		t.Fatalf("seal: %v", err)
	}

	// The afternoon: the cell reopens and trades with NO projector following.
	cell, err := gateway.Open(f.dir)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	srv := gateway.NewServer(cell)
	gateway.RegisterV1(srv, cell, gateway.WithHistory(f.st))
	f.cell, f.srv = cell, srv
	f.order(t, key, alice, "buy", "0.30", "3")
	f.order(t, key, bob, "sell", "0.30", "3")
	// The stop that triggered the incident: a newer shutdown snapshot lands.
	if err := cell.Close(); err != nil {
		t.Fatalf("second close: %v", err)
	}

	// A fresh projector must bridge from the watermark and heal the afternoon.
	proj := store.NewProjector(f.st, f.dir, "cell_test")
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := proj.CatchUp(ctx); err != nil {
		t.Fatalf("catch up: %v", err)
	}
	cell, err = gateway.Open(f.dir)
	if err != nil {
		t.Fatalf("third open: %v", err)
	}
	defer cell.Close()
	srv = gateway.NewServer(cell)
	gateway.RegisterV1(srv, cell, gateway.WithHistory(f.st))
	f.cell, f.srv = cell, srv
	var out listJSON[tradeJSON]
	w := f.call("GET", "/v1/markets/WILL-IT-RAIN-BA/trades", key, "", "")
	decodeInto(t, w, &out)
	if w.Code != http.StatusOK || len(out.Data) != 2 {
		t.Fatalf("the afternoon stayed lost: %d %s", w.Code, w.Body.String())
	}
}

// A skipped tenant's commands still feed the projector's state (the state must stay exact for
// every other tenant's rows) and never become rows of its own: this is what keeps a load tenant
// out of the regional database.
func TestProjectionSkipsTheTenantsItIsToldTo(t *testing.T) {
	f := newFixture(t)
	keyA := f.bootstrap(t, "ten_skip_keep")
	keyB := f.bootstrap(t, "ten_skip_load")
	f.mustPost(t, "/v1/markets", keyA, "", rainMarket)
	f.mustPost(t, "/v1/markets", keyB, "", rainMarket)
	aliceA := f.account(t, keyA, "alice_a")
	bobA := f.account(t, keyA, "bob_a")
	eveB := f.account(t, keyB, "eve_b")
	mallB := f.account(t, keyB, "mall_b")
	f.order(t, keyA, aliceA, "buy", "0.61", "30")
	f.order(t, keyA, bobA, "sell", "0.61", "30")
	f.order(t, keyB, eveB, "buy", "0.61", "70")
	f.order(t, keyB, mallB, "sell", "0.61", "70")

	f.proj.SkipTenants = map[engine.TenantID]bool{"ten_skip_load": true}
	f.catchUp(t)

	var tape listJSON[tradeJSON]
	w := f.call("GET", "/v1/markets/WILL-IT-RAIN-BA/trades", keyA, "", "")
	decodeInto(t, w, &tape)
	if len(tape.Data) != 1 || tape.Data[0].Qty != "30" {
		t.Fatalf("the kept tenant's tape: %+v", tape.Data)
	}
	w = f.call("GET", "/v1/markets/WILL-IT-RAIN-BA/trades", keyB, "", "")
	decodeInto(t, w, &tape)
	if len(tape.Data) != 0 {
		t.Fatalf("the skipped tenant must have no projected tape, got %+v", tape.Data)
	}
	if w := f.call("GET", "/v1/fills", keyB, eveB, ""); w.Code != http.StatusOK {
		t.Fatalf("fills for the skipped tenant: %d %s", w.Code, w.Body.String())
	} else {
		var fills listJSON[fillJSON]
		decodeInto(t, w, &fills)
		if len(fills.Data) != 0 {
			t.Fatalf("the skipped tenant must have no projected fills, got %+v", fills.Data)
		}
	}
	// The order itself is still answered by the engine: skipping the projection never hides
	// live state, only history.
	if w := f.call("GET", "/v1/accounts/"+eveB+"/balances", keyB, "", ""); w.Code != http.StatusOK {
		t.Fatalf("live balances of the skipped tenant: %d %s", w.Code, w.Body.String())
	}
}

// ResetCell clears a cell's progress row so a recreated cell of the same name starts clean, and
// refuses (naming the count) while a webhook_deliveries row for that cell is still pending: the
// delivery is a real, undelivered obligation and ResetCell must not make it disappear (CLO-40).
func TestResetCellClearsProgressAndRefusesWithPendingDeliveries(t *testing.T) {
	f := newFixture(t)
	key := f.bootstrap(t, "ten_reset")
	f.mustPost(t, "/v1/markets", key, "", rainMarket)
	alice := f.account(t, key, "alice")
	bob := f.account(t, key, "bob")
	f.order(t, key, alice, "buy", "0.61", "10")
	f.order(t, key, bob, "sell", "0.61", "10")
	f.catchUp(t) // a progress row for "cell_test" now exists

	ctx := context.Background()
	conn, err := pgx.Connect(ctx, f.dsn)
	if err != nil {
		t.Fatalf("connecting: %v", err)
	}
	defer conn.Close(ctx)

	var seq int64
	if err := conn.QueryRow(ctx, `SELECT seq FROM progress WHERE cell = 'cell_test'`).Scan(&seq); err != nil {
		t.Fatalf("progress row missing before reset: %v", err)
	}

	// A pending delivery for the same cell: the refusal is the point.
	if _, err := conn.Exec(ctx, `INSERT INTO webhook_deliveries
		(tenant_id, webhook_id, event_id, cell, url, event_type, payload, status, next_at, created_at)
		VALUES ('ten_reset', 'wh1', 'ev1', 'cell_test', 'https://example.test/hook', 'order.filled',
		        '{}', 'pending', 0, 0)`); err != nil {
		t.Fatalf("seeding pending delivery: %v", err)
	}

	err = f.st.ResetCell(ctx, "cell_test")
	if err == nil {
		t.Fatal("ResetCell with a pending delivery reported success")
	}
	if !strings.Contains(err.Error(), "1") || !strings.Contains(err.Error(), "pending") {
		t.Fatalf("refusal does not name the count: %v", err)
	}
	// The refusal must not have touched the progress row.
	var stillThere int64
	if err := conn.QueryRow(ctx, `SELECT seq FROM progress WHERE cell = 'cell_test'`).Scan(&stillThere); err != nil {
		t.Fatalf("progress row disappeared despite the refusal: %v", err)
	}
	if stillThere != seq {
		t.Fatalf("progress row changed despite the refusal: got %d, want %d", stillThere, seq)
	}

	// Deliver it (out of ResetCell's scope to do this automatically) and reset again.
	if _, err := conn.Exec(ctx, `UPDATE webhook_deliveries SET status = 'delivered'
		WHERE tenant_id = 'ten_reset' AND webhook_id = 'wh1' AND event_id = 'ev1'`); err != nil {
		t.Fatalf("marking delivered: %v", err)
	}
	if err := f.st.ResetCell(ctx, "cell_test"); err != nil {
		t.Fatalf("ResetCell after the delivery cleared: %v", err)
	}
	err = conn.QueryRow(ctx, `SELECT seq FROM progress WHERE cell = 'cell_test'`).Scan(&seq)
	if !stderrors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("progress row survived ResetCell: err=%v seq=%d", err, seq)
	}
}

// A watermark strictly past the journal's own last sequence is a reused cell id, not lag: the
// projector must log the error naming the remedy and refuse the pass rather than silently
// skipping the whole log forever (CLO-40).
func TestProjectorRefusesAWatermarkPastTheJournalsEnd(t *testing.T) {
	f := newFixture(t)
	key := f.bootstrap(t, "ten_reused")
	f.mustPost(t, "/v1/markets", key, "", rainMarket)
	alice := f.account(t, key, "alice")
	bob := f.account(t, key, "bob")
	f.order(t, key, alice, "buy", "0.61", "10")
	f.order(t, key, bob, "sell", "0.61", "10")
	f.catchUp(t) // progress for "cell_test" lands at the journal's real frontier

	ctx := context.Background()
	conn, err := pgx.Connect(ctx, f.dsn)
	if err != nil {
		t.Fatalf("connecting: %v", err)
	}
	defer conn.Close(ctx)

	// Simulate a previous incarnation of "cell_test": a watermark far beyond anything this
	// journal ever wrote, which is what a reused cell id leaves behind.
	if _, err := conn.Exec(ctx,
		`UPDATE progress SET seq = seq + 1000000 WHERE cell = 'cell_test'`); err != nil {
		t.Fatalf("bumping the watermark: %v", err)
	}

	proj := store.NewProjector(f.st, f.dir, "cell_test")
	var buf bytes.Buffer
	proj.Log = clog.New(&buf, clog.Options{Level: clog.LevelInfo})

	if err := proj.CatchUp(ctx); err == nil {
		t.Fatal("a reused-cell-id watermark reported success")
	} else if !strings.Contains(err.Error(), "ResetCell") {
		t.Fatalf("the error does not name the remedy: %v", err)
	}

	lines := logLines(t, &buf)
	found := false
	for _, l := range lines {
		if l["level"] == "error" {
			if msg, _ := l["message"].(string); strings.Contains(msg, "ResetCell") {
				found = true
			}
		}
	}
	if !found {
		t.Fatalf("nothing in the log names the remedy:\n%+v", lines)
	}

	// It must not have silently skipped the log: the trade the reused watermark would have
	// hidden is still absent from the projection (the pass refused, it did not fabricate rows),
	// and the fix is exactly what the error says.
	var trades int
	if err := conn.QueryRow(ctx, `SELECT count(*) FROM trades`).Scan(&trades); err != nil {
		t.Fatalf("counting trades: %v", err)
	}
	if trades != 1 {
		t.Fatalf("trades = %d, want 1 (from before the watermark was corrupted)", trades)
	}

	if err := f.st.ResetCell(ctx, "cell_test"); err != nil {
		t.Fatalf("ResetCell: %v", err)
	}
	if err := proj.CatchUp(ctx); err != nil {
		t.Fatalf("catch up after ResetCell: %v", err)
	}
}
