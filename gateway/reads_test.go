package gateway

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/clobberhq/clobber/engine"
	"github.com/clobberhq/clobber/errors"
)

// mintKey issues a key of the given role through the same journaled command path the admin API
// will use, so the read model and replay carry it like any credential.
func mintKey(t *testing.T, c *Gateway, tenant string, role engine.KeyRole) string {
	t.Helper()
	plaintext := NewKeyString(false)
	if _, err := c.Submit(context.Background(), engine.Command{
		Tenant: engine.TenantID(tenant),
		Body: engine.CreateAPIKey{
			Key: engine.KeyID(newID("key")), Hash: HashKey(plaintext), Role: role,
		},
	}); err != nil {
		t.Fatalf("mint %s key: %v", role, err)
	}
	return plaintext
}

func wantErrorCode(t *testing.T, w *httptest.ResponseRecorder, status int, code errors.Code) {
	t.Helper()
	if w.Code != status {
		t.Fatalf("status %d, want %d: %s", w.Code, status, w.Body.String())
	}
	var body struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	decodeInto(t, w, &body)
	if body.Error.Code != string(code) {
		t.Fatalf("code %q, want %q", body.Error.Code, code)
	}
}

func mustCreateMarket(t *testing.T, s *Server, key, body string) {
	t.Helper()
	if w := call(s, "POST", "/v1/markets", key, "", body); w.Code != http.StatusCreated {
		t.Fatalf("create market: %d %s", w.Code, w.Body.String())
	}
}

func mustCredit(t *testing.T, s *Server, key, account string) {
	t.Helper()
	if w := call(s, "POST", "/v1/accounts/"+account+"/credits", key, "",
		`{ "currency": "USDC", "amount": "1000.00" }`); w.Code != http.StatusCreated {
		t.Fatalf("credit %s: %d %s", account, w.Code, w.Body.String())
	}
}

func mustPlaceOrder(t *testing.T, s *Server, key, account, body string) string {
	t.Helper()
	w := call(s, "POST", "/v1/orders", key, account, body)
	if w.Code != http.StatusCreated {
		t.Fatalf("place order: %d %s", w.Code, w.Body.String())
	}
	var resp struct {
		ID string `json:"id"`
	}
	decodeInto(t, w, &resp)
	return resp.ID
}

type orderJSON struct {
	ID           string `json:"id"`
	Account      string `json:"account"`
	Market       string `json:"market"`
	Side         string `json:"side"`
	Price        string `json:"price"`
	Qty          string `json:"qty"`
	FilledQty    string `json:"filled_qty"`
	RemainingQty string `json:"remaining_qty"`
	Status       string `json:"status"`
	FeesPaid     string `json:"fees_paid"`
	CreatedAt    string `json:"created_at"`
}

type orderListJSON struct {
	Data       []orderJSON `json:"data"`
	NextCursor string      `json:"next_cursor"`
}

type marketListJSON struct {
	Data []struct {
		Symbol string `json:"symbol"`
		Status string `json:"status"`
		Kind   string `json:"kind"`
	} `json:"data"`
	NextCursor string `json:"next_cursor"`
}

// seededBook builds the shared fixture: one binary market with resting depth on both sides.
// Bids 0.61 x 250 and 0.60 x (100 + 50, two orders on one level); asks 0.62 x 140, 0.63 x 100.
func seededBook(t *testing.T) (*Gateway, *Server, string, string, string) {
	t.Helper()
	cell, s := cellServer(t)
	key := bootstrapTenant(t, cell, "ten_a")
	mustCreateMarket(t, s, key, rainMarket)
	alice := mustCreateAccount(t, s, key, "user_alice")
	bob := mustCreateAccount(t, s, key, "user_bob")
	mustCredit(t, s, key, alice)
	mustCredit(t, s, key, bob)
	place := func(account, side, price, qty string) {
		mustPlaceOrder(t, s, key, account, fmt.Sprintf(
			`{ "market": "WILL-IT-RAIN-BA", "side": %q, "type": "limit", "price": %q, "qty": %q }`,
			side, price, qty))
	}
	place(alice, "buy", "0.61", "250")
	place(alice, "buy", "0.60", "100")
	place(alice, "buy", "0.60", "50")
	place(bob, "sell", "0.62", "140")
	place(bob, "sell", "0.63", "100")
	return cell, s, key, alice, bob
}

func TestGetBookAggregatesLevelsAndAnchorsSeq(t *testing.T) {
	cell, s, key, _, _ := seededBook(t)
	reader := mintKey(t, cell, "ten_a", engine.KeyRoleReadOnly)

	var book struct {
		Symbol string      `json:"symbol"`
		Seq    uint64      `json:"seq"`
		Bids   [][2]string `json:"bids"`
		Asks   [][2]string `json:"asks"`
		AsOf   string      `json:"as_of"`
	}
	w := call(s, "GET", "/v1/markets/WILL-IT-RAIN-BA/book", reader, "", "")
	if w.Code != http.StatusOK {
		t.Fatalf("book: %d %s", w.Code, w.Body.String())
	}
	decodeInto(t, w, &book)

	wantBids := [][2]string{{"0.61", "250"}, {"0.60", "150"}}
	wantAsks := [][2]string{{"0.62", "140"}, {"0.63", "100"}}
	if len(book.Bids) != 2 || book.Bids[0] != wantBids[0] || book.Bids[1] != wantBids[1] {
		t.Fatalf("bids %v, want %v (two orders at 0.60 must aggregate)", book.Bids, wantBids)
	}
	if len(book.Asks) != 2 || book.Asks[0] != wantAsks[0] || book.Asks[1] != wantAsks[1] {
		t.Fatalf("asks %v, want %v", book.Asks, wantAsks)
	}
	if book.Symbol != "WILL-IT-RAIN-BA" || book.AsOf == "" {
		t.Fatalf("symbol %q as_of %q", book.Symbol, book.AsOf)
	}

	var wantSeq uint64
	if err := cell.LocalCell().Read(func(st *engine.State) {
		if m, ok := st.MarketBySymbol("ten_a", "WILL-IT-RAIN-BA"); ok {
			wantSeq = m.Seq()
		}
	}); err != nil {
		t.Fatal(err)
	}
	if wantSeq == 0 || book.Seq != wantSeq {
		t.Fatalf("seq %d, want the market's last event seq %d", book.Seq, wantSeq)
	}

	// depth caps levels per side.
	w = call(s, "GET", "/v1/markets/WILL-IT-RAIN-BA/book?depth=1", reader, "", "")
	decodeInto(t, w, &book)
	if len(book.Bids) != 1 || len(book.Asks) != 1 {
		t.Fatalf("depth=1: %d bids %d asks, want 1 and 1", len(book.Bids), len(book.Asks))
	}
	wantErrorCode(t, call(s, "GET", "/v1/markets/WILL-IT-RAIN-BA/book?depth=zero", reader, "", ""),
		http.StatusBadRequest, errors.CodeInvalidRequest)

	// not_found and the tenant boundary.
	wantErrorCode(t, call(s, "GET", "/v1/markets/NO-SUCH/book", key, "", ""),
		http.StatusNotFound, errors.CodeNotFound)
	keyB := bootstrapTenant(t, cell, "ten_b")
	wantErrorCode(t, call(s, "GET", "/v1/markets/WILL-IT-RAIN-BA/book", keyB, "", ""),
		http.StatusNotFound, errors.CodeNotFound)
}

func TestGetMarketDetail(t *testing.T) {
	cell, s, key, _, _ := seededBook(t)
	reader := mintKey(t, cell, "ten_a", engine.KeyRoleReadOnly)

	var detail struct {
		Symbol  string `json:"symbol"`
		Status  string `json:"status"`
		BestBid string `json:"best_bid"`
		BestAsk string `json:"best_ask"`
	}
	w := call(s, "GET", "/v1/markets/WILL-IT-RAIN-BA", reader, "", "")
	if w.Code != http.StatusOK {
		t.Fatalf("detail: %d %s", w.Code, w.Body.String())
	}
	decodeInto(t, w, &detail)
	if detail.Symbol != "WILL-IT-RAIN-BA" || detail.Status != "open" {
		t.Fatalf("detail %+v", detail)
	}
	if detail.BestBid != "0.61" || detail.BestAsk != "0.62" {
		t.Fatalf("top of book %q / %q, want 0.61 / 0.62", detail.BestBid, detail.BestAsk)
	}

	wantErrorCode(t, call(s, "GET", "/v1/markets/NO-SUCH", key, "", ""),
		http.StatusNotFound, errors.CodeNotFound)
	keyB := bootstrapTenant(t, cell, "ten_b")
	wantErrorCode(t, call(s, "GET", "/v1/markets/WILL-IT-RAIN-BA", keyB, "", ""),
		http.StatusNotFound, errors.CodeNotFound)
}

func TestListMarketsPaginatesStably(t *testing.T) {
	cell, s := cellServer(t)
	key := bootstrapTenant(t, cell, "ten_a")
	for i := 1; i <= 7; i++ {
		mustCreateMarket(t, s, key, fmt.Sprintf(
			`{ "symbol": "MKT-%d", "kind": "binary", "tick_size": "0.01", "settlement_currency": "USDC" }`, i))
	}

	var seen []string
	cursor := ""
	pages := 0
	for {
		path := "/v1/markets?limit=3"
		if cursor != "" {
			path += "&cursor=" + cursor
		}
		w := call(s, "GET", path, key, "", "")
		if w.Code != http.StatusOK {
			t.Fatalf("list: %d %s", w.Code, w.Body.String())
		}
		var page marketListJSON
		decodeInto(t, w, &page)
		pages++
		for _, m := range page.Data {
			seen = append(seen, m.Symbol)
		}
		if pages == 1 {
			// A market created behind the cursor mid-walk must neither appear later nor shift
			// anything: the stability offsets cannot give.
			mustCreateMarket(t, s, key,
				`{ "symbol": "AAA-EARLY", "kind": "binary", "tick_size": "0.01", "settlement_currency": "USDC" }`)
		}
		if page.NextCursor == "" {
			break
		}
		cursor = page.NextCursor
	}
	// Symbol order: MKT-1 MKT-2 ... MKT-7 (lexicographic equals numeric for single digits).
	want := []string{"MKT-1", "MKT-2", "MKT-3", "MKT-4", "MKT-5", "MKT-6", "MKT-7"}
	if pages != 3 || len(seen) != 7 {
		t.Fatalf("%d pages with %d rows %v, want 3 pages, 7 rows", pages, len(seen), seen)
	}
	for i, sym := range want {
		if seen[i] != sym {
			t.Fatalf("walk %v, want %v: mid-walk insert leaked or order broke", seen, want)
		}
	}

	// Filters.
	mustCreateMarket(t, s, key,
		`{ "symbol": "DRAFT-1", "kind": "binary", "tick_size": "0.01", "settlement_currency": "USDC", "status": "draft" }`)
	var filtered marketListJSON
	w := call(s, "GET", "/v1/markets?status=draft", key, "", "")
	decodeInto(t, w, &filtered)
	if len(filtered.Data) != 1 || filtered.Data[0].Symbol != "DRAFT-1" || filtered.Data[0].Status != "draft" {
		t.Fatalf("status filter: %+v", filtered.Data)
	}
	w = call(s, "GET", "/v1/markets?symbol_prefix=MKT-", key, "", "")
	decodeInto(t, w, &filtered)
	if len(filtered.Data) != 7 {
		t.Fatalf("symbol_prefix filter: %d rows, want 7", len(filtered.Data))
	}
	wantErrorCode(t, call(s, "GET", "/v1/markets?status=paused", key, "", ""),
		http.StatusBadRequest, errors.CodeInvalidRequest)
	wantErrorCode(t, call(s, "GET", "/v1/markets?kind=ternary", key, "", ""),
		http.StatusBadRequest, errors.CodeInvalidRequest)
	wantErrorCode(t, call(s, "GET", "/v1/markets?cursor=garbage", key, "", ""),
		http.StatusBadRequest, errors.CodeInvalidRequest)

	// The tenant boundary: another tenant sees none of these markets.
	keyB := bootstrapTenant(t, cell, "ten_b")
	w = call(s, "GET", "/v1/markets", keyB, "", "")
	if w.Code != http.StatusOK {
		t.Fatalf("tenant B list: %d", w.Code)
	}
	var other marketListJSON
	decodeInto(t, w, &other)
	if len(other.Data) != 0 {
		t.Fatalf("tenant B sees %d of tenant A's markets", len(other.Data))
	}
}

func TestListOrders(t *testing.T) {
	cell, s, key, alice, bob := seededBook(t)
	trading := mintKey(t, cell, "ten_a", engine.KeyRoleTrading)

	// Happy path: alice's open orders, newest first, shaped per the contract.
	w := call(s, "GET", "/v1/orders", trading, alice, "")
	if w.Code != http.StatusOK {
		t.Fatalf("list orders: %d %s", w.Code, w.Body.String())
	}
	var list orderListJSON
	decodeInto(t, w, &list)
	if len(list.Data) != 3 {
		t.Fatalf("alice has %d orders, want 3", len(list.Data))
	}
	var prev time.Time
	for i, o := range list.Data {
		if o.Account != alice || o.Status != "open" || o.Market != "WILL-IT-RAIN-BA" {
			t.Fatalf("row %d: %+v", i, o)
		}
		ts, err := time.Parse(time.RFC3339Nano, o.CreatedAt)
		if err != nil {
			t.Fatalf("row %d created_at %q: %v", i, o.CreatedAt, err)
		}
		if i > 0 && ts.After(prev) {
			t.Fatalf("row %d is newer than row %d: not newest first", i, i-1)
		}
		prev = ts
	}

	// Filters: status and market; a foreign market filter reads not_found.
	w = call(s, "GET", "/v1/orders?status=filled", trading, alice, "")
	decodeInto(t, w, &list)
	if len(list.Data) != 0 {
		t.Fatalf("filled filter: %d rows, want 0", len(list.Data))
	}
	wantErrorCode(t, call(s, "GET", "/v1/orders?market=NO-SUCH", trading, alice, ""),
		http.StatusNotFound, errors.CodeNotFound)
	wantErrorCode(t, call(s, "GET", "/v1/orders?status=pending", trading, alice, ""),
		http.StatusBadRequest, errors.CodeInvalidRequest)

	// Pagination across both accounts with the admin key and no header, per the contract.
	w = call(s, "GET", "/v1/orders?limit=3", key, "", "")
	decodeInto(t, w, &list)
	if len(list.Data) != 3 || list.NextCursor == "" {
		t.Fatalf("admin page 1: %d rows cursor %q", len(list.Data), list.NextCursor)
	}
	var page2 orderListJSON // a fresh struct: Unmarshal would keep the old cursor when omitted
	w = call(s, "GET", "/v1/orders?limit=3&cursor="+list.NextCursor, key, "", "")
	decodeInto(t, w, &page2)
	if len(page2.Data) != 2 || page2.NextCursor != "" {
		t.Fatalf("admin page 2: %d rows cursor %q, want the final 2", len(page2.Data), page2.NextCursor)
	}

	// A trading key must name the account; the account must exist in this tenant.
	wantErrorCode(t, call(s, "GET", "/v1/orders", trading, "", ""),
		http.StatusBadRequest, errors.CodeAccountRequired)
	wantErrorCode(t, call(s, "GET", "/v1/orders", trading, "acc_nobody", ""),
		http.StatusNotFound, errors.CodeNotFound)

	// Role floor: read_only cannot list orders.
	reader := mintKey(t, cell, "ten_a", engine.KeyRoleReadOnly)
	wantErrorCode(t, call(s, "GET", "/v1/orders", reader, alice, ""),
		http.StatusForbidden, errors.CodeInsufficientRole)

	// The tenant boundary: tenant B listing with alice's account id reads not_found.
	keyB := bootstrapTenant(t, cell, "ten_b")
	wantErrorCode(t, call(s, "GET", "/v1/orders", keyB, alice, ""),
		http.StatusNotFound, errors.CodeNotFound)
	_ = bob
}

func TestGetOrderById(t *testing.T) {
	cell, s, key, alice, bob := seededBook(t)

	id := mustPlaceOrder(t, s, key, alice,
		`{ "market": "WILL-IT-RAIN-BA", "side": "buy", "type": "limit", "price": "0.59", "qty": "10" }`)

	var got orderJSON
	w := call(s, "GET", "/v1/orders/"+id, key, "", "")
	if w.Code != http.StatusOK {
		t.Fatalf("get order: %d %s", w.Code, w.Body.String())
	}
	decodeInto(t, w, &got)
	if got.ID != id || got.Status != "open" || got.Price != "0.59" || got.Qty != "10" || got.RemainingQty != "10" {
		t.Fatalf("order %+v", got)
	}

	// A terminal order still answers while the engine retains it: cross bob into alice's bid.
	fillID := mustPlaceOrder(t, s, key, bob,
		`{ "market": "WILL-IT-RAIN-BA", "side": "sell", "type": "limit", "price": "0.61", "qty": "250" }`)
	w = call(s, "GET", "/v1/orders/"+fillID, key, "", "")
	if w.Code != http.StatusOK {
		t.Fatalf("get terminal order: %d %s", w.Code, w.Body.String())
	}
	decodeInto(t, w, &got)
	if got.Status != "filled" || got.FilledQty != "250" || got.RemainingQty != "0" {
		t.Fatalf("terminal order %+v", got)
	}

	// cid: lookup is scoped to an account, so without the header there is nothing to scope by;
	// with one, an unknown id is a plain not_found.
	wantErrorCode(t, call(s, "GET", "/v1/orders/cid:whatever", key, "", ""),
		http.StatusBadRequest, errors.CodeAccountRequired)

	wantErrorCode(t, call(s, "GET", "/v1/orders/ord_nothere", key, "", ""),
		http.StatusNotFound, errors.CodeNotFound)
	keyB := bootstrapTenant(t, cell, "ten_b")
	wantErrorCode(t, call(s, "GET", "/v1/orders/"+id, keyB, "", ""),
		http.StatusNotFound, errors.CodeNotFound)
	reader := mintKey(t, cell, "ten_a", engine.KeyRoleReadOnly)
	wantErrorCode(t, call(s, "GET", "/v1/orders/"+id, reader, "", ""),
		http.StatusForbidden, errors.CodeInsufficientRole)
}

func TestDeleteOrderIsIdempotentAtTheBoundary(t *testing.T) {
	cell, s, key, alice, bob := seededBook(t)

	id := mustPlaceOrder(t, s, key, alice,
		`{ "market": "WILL-IT-RAIN-BA", "side": "buy", "type": "limit", "price": "0.58", "qty": "10" }`)

	var got orderJSON
	w := call(s, "DELETE", "/v1/orders/"+id, key, alice, "")
	if w.Code != http.StatusOK {
		t.Fatalf("cancel: %d %s", w.Code, w.Body.String())
	}
	decodeInto(t, w, &got)
	if got.Status != "cancelled" || got.RemainingQty != "0" {
		t.Fatalf("after cancel: %+v", got)
	}
	first := w.Body.String()

	// The retry: already terminal, still 200, the order unchanged, exactly the contract's words.
	w = call(s, "DELETE", "/v1/orders/"+id, key, alice, "")
	if w.Code != http.StatusOK {
		t.Fatalf("retry cancel: %d %s", w.Code, w.Body.String())
	}
	if w.Body.String() != first {
		t.Fatalf("retry answered a different body:\n%s\nvs\n%s", w.Body.String(), first)
	}

	// Cancelling a filled order is the same benign retry.
	fillID := mustPlaceOrder(t, s, key, bob,
		`{ "market": "WILL-IT-RAIN-BA", "side": "sell", "type": "limit", "price": "0.61", "qty": "250" }`)
	w = call(s, "DELETE", "/v1/orders/"+fillID, key, bob, "")
	if w.Code != http.StatusOK {
		t.Fatalf("cancel filled: %d %s", w.Code, w.Body.String())
	}
	decodeInto(t, w, &got)
	if got.Status != "filled" {
		t.Fatalf("cancelling a filled order rewrote it: %+v", got)
	}

	// not_found, the account scope, the tenant boundary, the role floor.
	wantErrorCode(t, call(s, "DELETE", "/v1/orders/ord_nothere", key, "", ""),
		http.StatusNotFound, errors.CodeNotFound)
	other := mustPlaceOrder(t, s, key, alice,
		`{ "market": "WILL-IT-RAIN-BA", "side": "buy", "type": "limit", "price": "0.57", "qty": "10" }`)
	wantErrorCode(t, call(s, "DELETE", "/v1/orders/"+other, key, bob, ""),
		http.StatusNotFound, errors.CodeNotFound)
	keyB := bootstrapTenant(t, cell, "ten_b")
	wantErrorCode(t, call(s, "DELETE", "/v1/orders/"+other, keyB, "", ""),
		http.StatusNotFound, errors.CodeNotFound)
	reader := mintKey(t, cell, "ten_a", engine.KeyRoleReadOnly)
	wantErrorCode(t, call(s, "DELETE", "/v1/orders/"+other, reader, "", ""),
		http.StatusForbidden, errors.CodeInsufficientRole)
}

func TestPatchMarketLifecycle(t *testing.T) {
	cell, s := cellServer(t)
	key := bootstrapTenant(t, cell, "ten_a")
	mustCreateMarket(t, s, key,
		`{ "symbol": "LIFE-1", "kind": "binary", "tick_size": "0.01", "settlement_currency": "USDC", "status": "draft" }`)

	patch := func(body string) *httptest.ResponseRecorder {
		return call(s, "PATCH", "/v1/markets/LIFE-1", key, "", body)
	}
	wantStatus := func(body, status string) {
		t.Helper()
		w := patch(body)
		if w.Code != http.StatusOK {
			t.Fatalf("patch %s: %d %s", body, w.Code, w.Body.String())
		}
		var m struct {
			Status string `json:"status"`
		}
		decodeInto(t, w, &m)
		if m.Status != status {
			t.Fatalf("patch %s: status %q, want %q", body, m.Status, status)
		}
	}

	// One illegal transition per state. The engine answers invalid_request (400); the contract's
	// status table files illegal transitions under 409 without naming a code, see docs/GAPS.md.
	illegal := func(body string) {
		t.Helper()
		wantErrorCode(t, patch(body), http.StatusBadRequest, errors.CodeInvalidRequest)
	}

	illegal(`{ "status": "closed" }`)          // draft cannot skip to closed
	wantStatus(`{ "status": "open" }`, "open") // draft -> open
	illegal(`{ "status": "draft" }`)           // open cannot fall back to draft
	wantStatus(`{ "status": "halted" }`, "halted")
	illegal(`{ "status": "settled" }`)         // halted cannot declare itself settled
	wantStatus(`{ "status": "open" }`, "open") // halted -> open resumes
	wantStatus(`{ "status": "closed" }`, "closed")
	illegal(`{ "status": "halted" }`) // closed cannot halt

	// A settled market accepts no lifecycle writes: resolution owns those states.
	mustCreateMarket(t, s, key,
		`{ "symbol": "LIFE-2", "kind": "binary", "tick_size": "0.01", "settlement_currency": "USDC" }`)
	if w := call(s, "POST", "/v1/markets/LIFE-2/resolve", key, "", `{ "outcome": "yes" }`); w.Code != http.StatusOK {
		t.Fatalf("resolve: %d %s", w.Code, w.Body.String())
	}
	wantErrorCode(t, call(s, "PATCH", "/v1/markets/LIFE-2", key, "", `{ "status": "open" }`),
		http.StatusBadRequest, errors.CodeInvalidRequest)

	// Mutable fields: fees change and read back; closes_at is refused until Tick exists; unknown
	// fields and unknown statuses are the strict decode's 400.
	w := patch(`{ "taker_fee_bps": 25 }`)
	var m struct {
		TakerFeeBps int32 `json:"taker_fee_bps"`
	}
	decodeInto(t, w, &m)
	if w.Code != http.StatusOK || m.TakerFeeBps != 25 {
		t.Fatalf("fee patch: %d %+v", w.Code, m)
	}
	var detail struct {
		TakerFeeBps int32 `json:"taker_fee_bps"`
	}
	w = call(s, "GET", "/v1/markets/LIFE-1", key, "", "")
	decodeInto(t, w, &detail)
	if detail.TakerFeeBps != 25 {
		t.Fatalf("fee did not persist: %+v", detail)
	}
	// closes_at is mutable now that Tick honours it; the market echoes it back.
	w = patch(`{ "closes_at": "2026-09-01T00:00:00Z" }`)
	var withClose struct {
		ClosesAt string `json:"closes_at"`
	}
	decodeInto(t, w, &withClose)
	if w.Code != http.StatusOK || withClose.ClosesAt != "2026-09-01T00:00:00Z" {
		t.Fatalf("closes_at patch: %d %+v", w.Code, withClose)
	}
	wantErrorCode(t, patch(`{ "closes_at": "not-a-time" }`),
		http.StatusBadRequest, errors.CodeInvalidRequest)
	wantErrorCode(t, patch(`{ "status": "paused" }`),
		http.StatusBadRequest, errors.CodeInvalidRequest)
	wantErrorCode(t, patch(`{ "tick_size": "0.05" }`),
		http.StatusBadRequest, errors.CodeInvalidRequest)

	// not_found, the tenant boundary, the role floor.
	wantErrorCode(t, call(s, "PATCH", "/v1/markets/NO-SUCH", key, "", `{ "status": "halted" }`),
		http.StatusNotFound, errors.CodeNotFound)
	keyB := bootstrapTenant(t, cell, "ten_b")
	wantErrorCode(t, call(s, "PATCH", "/v1/markets/LIFE-1", keyB, "", `{ "status": "halted" }`),
		http.StatusNotFound, errors.CodeNotFound)
	trading := mintKey(t, cell, "ten_a", engine.KeyRoleTrading)
	wantErrorCode(t, call(s, "PATCH", "/v1/markets/LIFE-1", trading, "", `{ "status": "halted" }`),
		http.StatusForbidden, errors.CodeInsufficientRole)
}
