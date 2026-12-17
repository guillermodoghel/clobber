package gateway

import (
	"fmt"
	"net/http"
	"testing"

	"github.com/clobberhq/clobber/errors"
)

// The two-tenant adversarial suite, the M1 gate's wording: a request authenticated to tenant A
// must be physically unable to reference tenant B's objects, and every cross-tenant probe reads
// not_found, never 403, because acknowledging existence would leak. endpoints_test.go and
// reads_test.go already probe the plain foreign-id paths (market symbol, account id, order id,
// each answering 404); this file covers the combinations those tests leave open: a foreign
// account on the prober's own market, probes that must leave the target untouched, idempotency
// key scoping, cursors replayed across the boundary, and two tenants owning the same symbol.

const adversarialOrder = `{ "market": "WILL-IT-RAIN-BA", "side": "buy", "type": "limit", "price": "0.61", "qty": "10" }`

// B's key naming its OWN open market with A's account id in the Clobber-Account header. The
// market resolves inside tenant B, so this isolates the account dimension: in
// TestTenantBCannotReachTenantAsObjects the foreign market fails first and the account path is
// never reached.
func TestForeignAccountOnOwnMarketReadsNotFound(t *testing.T) {
	cell, s := cellServer(t)
	keyA := bootstrapTenant(t, cell, "ten_a")
	keyB := bootstrapTenant(t, cell, "ten_b")

	accA := mustCreateAccount(t, s, keyA, "user_alice")
	mustCredit(t, s, keyA, accA)
	mustCreateMarket(t, s, keyB, rainMarket)

	wantErrorCode(t, call(s, "POST", "/v1/orders", keyB, accA, adversarialOrder),
		http.StatusNotFound, errors.CodeNotFound)

	// The balances read under B's key with A's account in the path stays 404 too, and A's
	// balance never moved: no hold, no debit, nothing.
	wantErrorCode(t, call(s, "GET", "/v1/accounts/"+accA+"/balances", keyB, "", ""),
		http.StatusNotFound, errors.CodeNotFound)
	var bal struct {
		Balances []struct {
			Held      string `json:"held"`
			Available string `json:"available"`
		} `json:"balances"`
	}
	w := call(s, "GET", "/v1/accounts/"+accA+"/balances", keyA, "", "")
	if w.Code != http.StatusOK {
		t.Fatalf("A reading its own balances: %d %s", w.Code, w.Body.String())
	}
	decodeInto(t, w, &bal)
	if len(bal.Balances) != 1 || bal.Balances[0].Held != "0.00" || bal.Balances[0].Available != "1000.00" {
		t.Fatalf("B's probe moved A's balance: %+v", bal.Balances)
	}
}

// A foreign order id answers 404 on GET and DELETE (covered elsewhere); what those tests do not
// check is that the DELETE probe left B's order exactly as it was. A cancel that executed before
// the tenant check would 404 AND kill the order.
func TestCrossTenantOrderProbesLeaveTheOrderUntouched(t *testing.T) {
	cell, s := cellServer(t)
	keyA := bootstrapTenant(t, cell, "ten_a")
	keyB := bootstrapTenant(t, cell, "ten_b")

	mustCreateMarket(t, s, keyA, rainMarket)
	accA := mustCreateAccount(t, s, keyA, "user_alice")
	mustCredit(t, s, keyA, accA)
	id := mustPlaceOrder(t, s, keyA, accA, adversarialOrder)

	accB := mustCreateAccount(t, s, keyB, "user_mallory")
	probes := map[string]*struct{ method, account string }{
		"GET bare":            {"GET", ""},
		"DELETE bare":         {"DELETE", ""},
		"DELETE with account": {"DELETE", accB},
		"GET with account":    {"GET", accB},
	}
	for name, p := range probes {
		wantErrorCode(t, call(s, p.method, "/v1/orders/"+id, keyB, p.account, ""),
			http.StatusNotFound, errors.CodeNotFound)
		_ = name
	}

	var got orderJSON
	w := call(s, "GET", "/v1/orders/"+id, keyA, "", "")
	if w.Code != http.StatusOK {
		t.Fatalf("A reading its own order after the probes: %d %s", w.Code, w.Body.String())
	}
	decodeInto(t, w, &got)
	if got.Status != "open" || got.RemainingQty != "10" {
		t.Fatalf("B's probes touched A's order: %+v", got)
	}
}

// Idempotency records live in tenant state, so the same Idempotency-Key string used by two
// tenants with different bodies must be two independent fresh executions: no cross-tenant 409,
// no cross-tenant replay. Then each tenant's retry replays its OWN record.
func TestIdempotencyKeysAreTenantScoped(t *testing.T) {
	cell, s := cellServer(t)
	keyA := bootstrapTenant(t, cell, "ten_a")
	keyB := bootstrapTenant(t, cell, "ten_b")

	setup := func(key, ref string) string {
		mustCreateMarket(t, s, key, rainMarket)
		acc := mustCreateAccount(t, s, key, ref)
		mustCredit(t, s, key, acc)
		return acc
	}
	accA := setup(keyA, "user_a")
	accB := setup(keyB, "user_b")

	const shared = "the-same-idempotency-key"
	bodyA := adversarialOrder
	bodyB := `{ "market": "WILL-IT-RAIN-BA", "side": "buy", "type": "limit", "price": "0.61", "qty": "20" }`

	a1 := callIdem(s, "POST", "/v1/orders", keyA, accA, shared, bodyA)
	if a1.Code != http.StatusCreated || a1.Header().Get("Clobber-Idempotent-Replay") != "" {
		t.Fatalf("A's fresh use: %d replay=%q %s", a1.Code, a1.Header().Get("Clobber-Idempotent-Replay"), a1.Body.String())
	}
	b1 := callIdem(s, "POST", "/v1/orders", keyB, accB, shared, bodyB)
	if b1.Code != http.StatusCreated {
		t.Fatalf("B's fresh use of the same key string with a different body: %d %s "+
			"(a 409 or a replay here means the record crossed the tenant boundary)", b1.Code, b1.Body.String())
	}
	if b1.Header().Get("Clobber-Idempotent-Replay") != "" {
		t.Fatal("B's fresh use was served as a replay of A's record")
	}
	var bOrder orderJSON
	decodeInto(t, b1, &bOrder)
	if bOrder.Qty != "20" || bOrder.Account != accB {
		t.Fatalf("B's execution carries the wrong request: %+v", bOrder)
	}

	// Each tenant's retry replays its own record, byte for byte.
	a2 := callIdem(s, "POST", "/v1/orders", keyA, accA, shared, bodyA)
	if a2.Code != http.StatusCreated || a2.Header().Get("Clobber-Idempotent-Replay") != "true" ||
		a2.Body.String() != a1.Body.String() {
		t.Fatalf("A's replay: %d replay=%q\n got %s\nwant %s",
			a2.Code, a2.Header().Get("Clobber-Idempotent-Replay"), a2.Body.String(), a1.Body.String())
	}
	b2 := callIdem(s, "POST", "/v1/orders", keyB, accB, shared, bodyB)
	if b2.Code != http.StatusCreated || b2.Header().Get("Clobber-Idempotent-Replay") != "true" ||
		b2.Body.String() != b1.Body.String() {
		t.Fatalf("B's replay: %d replay=%q\n got %s\nwant %s",
			b2.Code, b2.Header().Get("Clobber-Idempotent-Replay"), b2.Body.String(), b1.Body.String())
	}
}

// List endpoints under one key return only that tenant's rows even when the other tenant has
// more of everything and its symbols interleave lexicographically, including across cursors; a
// cursor minted under A's key replayed under B's key yields B's view (or nothing), never A's
// page.
func TestListCursorsAreTenantScoped(t *testing.T) {
	cell, s := cellServer(t)
	keyA := bootstrapTenant(t, cell, "ten_a")
	keyB := bootstrapTenant(t, cell, "ten_b")

	mk := func(key, sym string) {
		mustCreateMarket(t, s, key, fmt.Sprintf(
			`{ "symbol": %q, "kind": "binary", "tick_size": "0.01", "settlement_currency": "USDC" }`, sym))
	}
	// Interleaved on purpose: a leaked row would sort inside the other tenant's walk.
	for _, sym := range []string{"MKT-1", "MKT-3", "MKT-5"} {
		mk(keyA, sym)
	}
	for _, sym := range []string{"MKT-2", "MKT-4", "MKT-6", "MKT-7"} {
		mk(keyB, sym)
	}

	// Walk A page by page at limit=1 and keep the first cursor for the replay probe.
	var seen []string
	var firstCursor string
	cursor := ""
	for {
		path := "/v1/markets?limit=1"
		if cursor != "" {
			path += "&cursor=" + cursor
		}
		w := call(s, "GET", path, keyA, "", "")
		if w.Code != http.StatusOK {
			t.Fatalf("A's walk: %d %s", w.Code, w.Body.String())
		}
		var page marketListJSON
		decodeInto(t, w, &page)
		for _, m := range page.Data {
			seen = append(seen, m.Symbol)
		}
		if firstCursor == "" {
			firstCursor = page.NextCursor
		}
		if page.NextCursor == "" {
			break
		}
		cursor = page.NextCursor
	}
	want := []string{"MKT-1", "MKT-3", "MKT-5"}
	if len(seen) != len(want) {
		t.Fatalf("A's walk saw %v, want exactly %v", seen, want)
	}
	for i := range want {
		if seen[i] != want[i] {
			t.Fatalf("A's walk saw %v, want %v: a foreign row leaked into the pages", seen, want)
		}
	}

	// A's cursor under B's key: whatever comes back is B's own view and nothing of A's.
	w := call(s, "GET", "/v1/markets?cursor="+firstCursor, keyB, "", "")
	if w.Code != http.StatusOK {
		t.Fatalf("A's cursor under B's key: %d %s", w.Code, w.Body.String())
	}
	var replayed marketListJSON
	decodeInto(t, w, &replayed)
	for _, m := range replayed.Data {
		for _, sym := range want {
			if m.Symbol == sym {
				t.Fatalf("A's cursor replayed under B's key leaked A's market %s", sym)
			}
		}
	}

	// Orders: A has three, B has none. B's admin key listing across all accounts sees zero
	// rows, and A's order-list cursor replayed under B's key yields nothing of A's.
	accA := mustCreateAccount(t, s, keyA, "user_alice")
	mustCredit(t, s, keyA, accA)
	for _, price := range []string{"0.59", "0.60", "0.61"} {
		mustPlaceOrder(t, s, keyA, accA, fmt.Sprintf(
			`{ "market": "MKT-1", "side": "buy", "type": "limit", "price": %q, "qty": "10" }`, price))
	}
	var list orderListJSON
	w = call(s, "GET", "/v1/orders?limit=2", keyA, "", "")
	decodeInto(t, w, &list)
	if len(list.Data) != 2 || list.NextCursor == "" {
		t.Fatalf("A's order page: %d rows cursor %q, want 2 rows and a cursor", len(list.Data), list.NextCursor)
	}
	orderCursor := list.NextCursor

	var other orderListJSON
	w = call(s, "GET", "/v1/orders", keyB, "", "")
	if w.Code != http.StatusOK {
		t.Fatalf("B listing orders across its own accounts: %d %s", w.Code, w.Body.String())
	}
	decodeInto(t, w, &other)
	if len(other.Data) != 0 {
		t.Fatalf("B's admin listing sees %d of A's orders", len(other.Data))
	}
	w = call(s, "GET", "/v1/orders?cursor="+orderCursor, keyB, "", "")
	if w.Code != http.StatusOK {
		t.Fatalf("A's order cursor under B's key: %d %s", w.Code, w.Body.String())
	}
	var replayedOrders orderListJSON // fresh: Unmarshal keeps stale fields on an omitted key
	decodeInto(t, w, &replayedOrders)
	if len(replayedOrders.Data) != 0 {
		t.Fatalf("A's order cursor under B's key leaked %d rows", len(replayedOrders.Data))
	}
}

// Currencies are tenant state: one tenant's configuration must neither authorise nor block
// another tenant's, and the listing never crosses the boundary.
func TestCurrenciesAreTenantScoped(t *testing.T) {
	cell, s := cellServer(t)
	keyA := bootstrapTenant(t, cell, "ten_a")
	keyB := bootstrapTenant(t, cell, "ten_b")

	// A configures GEMS at scale 0.
	if w := call(s, "POST", "/v1/currencies", keyA, "", `{ "code": "GEMS", "scale": 0 }`); w.Code != http.StatusCreated {
		t.Fatalf("A configuring GEMS: %d %s", w.Code, w.Body.String())
	}

	// B creating a market settled in GEMS is refused: A's configuration authorises nothing for B.
	w := call(s, "POST", "/v1/markets", keyB, "",
		`{ "symbol": "GEM-RAIN", "kind": "binary", "tick_size": "1", "settlement_currency": "GEMS" }`)
	wantErrorCode(t, w, http.StatusBadRequest, errors.CodeInvalidRequest)
	var refusal struct {
		Error struct {
			Param string `json:"param"`
		} `json:"error"`
	}
	decodeInto(t, w, &refusal)
	if refusal.Error.Param != "settlement_currency" {
		t.Fatalf("param %q, want settlement_currency", refusal.Error.Param)
	}

	// B's listing shows only its own currencies: the fixture's USDC, never A's GEMS.
	var list currencyListJSON
	w = call(s, "GET", "/v1/currencies", keyB, "", "")
	if w.Code != http.StatusOK {
		t.Fatalf("B listing: %d %s", w.Code, w.Body.String())
	}
	decodeInto(t, w, &list)
	for _, c := range list.Data {
		if c.Code == "GEMS" {
			t.Fatalf("A's GEMS leaked into B's listing: %+v", list.Data)
		}
	}

	// B configuring its OWN GEMS, at a different scale, succeeds: no cross-tenant 409. Both
	// records coexist, each tenant seeing its own scale.
	if w := call(s, "POST", "/v1/currencies", keyB, "", `{ "code": "GEMS", "scale": 2 }`); w.Code != http.StatusCreated {
		t.Fatalf("B configuring its own GEMS: %d %s "+
			"(a 409 here means the uniqueness check crossed the tenant boundary)", w.Code, w.Body.String())
	}
	scaleOf := func(key string) int {
		var l currencyListJSON
		w := call(s, "GET", "/v1/currencies", key, "", "")
		decodeInto(t, w, &l)
		for _, c := range l.Data {
			if c.Code == "GEMS" && c.Scale != nil {
				return *c.Scale
			}
		}
		t.Fatalf("GEMS missing from a listing that should hold it")
		return -1
	}
	if scaleOf(keyA) != 0 || scaleOf(keyB) != 2 {
		t.Fatalf("the two tenants' GEMS interfered: A sees %d, B sees %d", scaleOf(keyA), scaleOf(keyB))
	}
}

// Two tenants create a market with the SAME symbol. Each key must see only its own through every
// endpoint, orders must never cross the boundary to match, lifecycle writes stay inside their
// tenant, and one tenant's market id does not resolve under the other's key.
func TestSameSymbolInTwoTenantsStaysSeparate(t *testing.T) {
	cell, s := cellServer(t)
	keyA := bootstrapTenant(t, cell, "ten_a")
	keyB := bootstrapTenant(t, cell, "ten_b")

	create := func(key string, takerBps int) string {
		w := call(s, "POST", "/v1/markets", key, "", fmt.Sprintf(
			`{ "symbol": "SHARED-SYM", "kind": "binary", "tick_size": "0.01", "settlement_currency": "USDC", "taker_fee_bps": %d }`,
			takerBps))
		if w.Code != http.StatusCreated {
			t.Fatalf("create SHARED-SYM (taker %d): %d %s", takerBps, w.Code, w.Body.String())
		}
		var resp struct {
			ID string `json:"id"`
		}
		decodeInto(t, w, &resp)
		return resp.ID
	}
	idA := create(keyA, 10)
	idB := create(keyB, 99)

	// The shared symbol resolves to each tenant's own object, told apart by the fee.
	fee := func(key string) int32 {
		w := call(s, "GET", "/v1/markets/SHARED-SYM", key, "", "")
		if w.Code != http.StatusOK {
			t.Fatalf("get SHARED-SYM: %d %s", w.Code, w.Body.String())
		}
		var m struct {
			TakerFeeBps int32 `json:"taker_fee_bps"`
		}
		decodeInto(t, w, &m)
		return m.TakerFeeBps
	}
	if fee(keyA) != 10 || fee(keyB) != 99 {
		t.Fatalf("the shared symbol resolved across the boundary: A sees %d, B sees %d", fee(keyA), fee(keyB))
	}

	// One tenant's market id under the other's key: not_found, both directions.
	wantErrorCode(t, call(s, "GET", "/v1/markets/"+idA, keyB, "", ""),
		http.StatusNotFound, errors.CodeNotFound)
	wantErrorCode(t, call(s, "GET", "/v1/markets/"+idB, keyA, "", ""),
		http.StatusNotFound, errors.CodeNotFound)

	// A rests a bid; B's book through the same symbol stays empty, and B's crossing sell must
	// NOT match A's bid: the books are different books.
	accA := mustCreateAccount(t, s, keyA, "user_alice")
	mustCredit(t, s, keyA, accA)
	aOrder := mustPlaceOrder(t, s, keyA, accA,
		`{ "market": "SHARED-SYM", "side": "buy", "type": "limit", "price": "0.61", "qty": "10" }`)

	var book struct {
		Bids [][2]string `json:"bids"`
		Asks [][2]string `json:"asks"`
	}
	w := call(s, "GET", "/v1/markets/SHARED-SYM/book", keyB, "", "")
	if w.Code != http.StatusOK {
		t.Fatalf("B's book: %d %s", w.Code, w.Body.String())
	}
	decodeInto(t, w, &book)
	if len(book.Bids) != 0 || len(book.Asks) != 0 {
		t.Fatalf("B's book shows A's depth: %+v", book)
	}

	accB := mustCreateAccount(t, s, keyB, "user_mallory")
	mustCredit(t, s, keyB, accB)
	w = call(s, "POST", "/v1/orders", keyB, accB,
		`{ "market": "SHARED-SYM", "side": "sell", "type": "limit", "price": "0.61", "qty": "10" }`)
	if w.Code != http.StatusCreated {
		t.Fatalf("B's short sell on its own SHARED-SYM: %d %s", w.Code, w.Body.String())
	}
	var bOrder orderJSON
	decodeInto(t, w, &bOrder)
	if bOrder.Status != "open" || bOrder.FilledQty != "0" {
		t.Fatalf("B's sell matched across the tenant boundary: %+v", bOrder)
	}

	// B halting its SHARED-SYM leaves A's open.
	w = call(s, "PATCH", "/v1/markets/SHARED-SYM", keyB, "", `{ "status": "halted" }`)
	if w.Code != http.StatusOK {
		t.Fatalf("B halting its market: %d %s", w.Code, w.Body.String())
	}
	var m struct {
		Status string `json:"status"`
	}
	w = call(s, "GET", "/v1/markets/SHARED-SYM", keyA, "", "")
	decodeInto(t, w, &m)
	if m.Status != "open" {
		t.Fatalf("B's halt reached A's market: status %q", m.Status)
	}

	// And A's resting order is still there, untouched by everything above.
	var got orderJSON
	w = call(s, "GET", "/v1/orders/"+aOrder, keyA, "", "")
	if w.Code != http.StatusOK {
		t.Fatalf("A's order after the collisions: %d %s", w.Code, w.Body.String())
	}
	decodeInto(t, w, &got)
	if got.Status != "open" || got.RemainingQty != "10" {
		t.Fatalf("A's order was disturbed: %+v", got)
	}
}
