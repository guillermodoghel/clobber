package gateway

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// callWithHeader is call with one extra header, for the endpoints that judge headers.
func callWithHeader(s *Server, method, path, bearer, account, body, header, value string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("Authorization", "Bearer "+bearer)
	if account != "" {
		r.Header.Set("Clobber-Account", account)
	}
	r.Header.Set(header, value)
	w := httptest.NewRecorder()
	s.ServeHTTP(w, r)
	return w
}

// bulkFixture is a tenant with the quickstart market and two funded accounts.
func bulkFixture(t *testing.T) (*Server, string, map[string]string) {
	t.Helper()
	cell, s := cellServer(t)
	key := bootstrapTenant(t, cell, "t_bulk")
	if w := call(s, "POST", "/v1/markets", key, "", `{
		"symbol": "BULK-MKT", "kind": "binary", "tick_size": "0.01", "lot_size": "1",
		"settlement_currency": "USDC"
	}`); w.Code != http.StatusCreated {
		t.Fatalf("market: %d %s", w.Code, w.Body.String())
	}
	accounts := map[string]string{}
	for _, ref := range []string{"acc_a", "acc_b"} {
		w := call(s, "POST", "/v1/accounts", key, "", fmt.Sprintf(`{ "reference": %q }`, ref))
		if w.Code != http.StatusCreated {
			t.Fatalf("account %s: %d %s", ref, w.Code, w.Body.String())
		}
		var created struct {
			ID string `json:"id"`
		}
		decodeInto(t, w, &created)
		accounts[ref] = created.ID
		if w := call(s, "POST", "/v1/accounts/"+created.ID+"/credits", key, "",
			`{ "currency": "USDC", "amount": "1000.00" }`); w.Code != http.StatusCreated {
			t.Fatalf("credit %s: %d %s", ref, w.Code, w.Body.String())
		}
	}
	return s, key, accounts
}

func TestCancelAllEndpoint(t *testing.T) {
	s, key, acc := bulkFixture(t)
	for i := 0; i < 3; i++ {
		body := fmt.Sprintf(`{ "market": "BULK-MKT", "side": "buy", "type": "limit",
			"price": "0.4%d", "qty": "10" }`, i)
		if w := call(s, "POST", "/v1/orders", key, acc["acc_a"], body); w.Code != http.StatusCreated {
			t.Fatalf("order %d: %d %s", i, w.Code, w.Body.String())
		}
	}
	// Another account's order must survive the sweep.
	if w := call(s, "POST", "/v1/orders", key, acc["acc_b"],
		`{ "market": "BULK-MKT", "side": "buy", "type": "limit", "price": "0.30", "qty": "5" }`); w.Code != http.StatusCreated {
		t.Fatalf("acc_b order: %d %s", w.Code, w.Body.String())
	}

	w := call(s, "POST", "/v1/orders/cancel_all", key, acc["acc_a"], `{}`)
	var resp struct {
		Cancelled []string `json:"cancelled"`
	}
	decodeInto(t, w, &resp)
	if w.Code != http.StatusOK || len(resp.Cancelled) != 3 {
		t.Fatalf("cancel_all: %d %s", w.Code, w.Body.String())
	}

	// Idempotent in effect: nothing left, empty list, still 200.
	w = call(s, "POST", "/v1/orders/cancel_all", key, acc["acc_a"], `{}`)
	decodeInto(t, w, &resp)
	if w.Code != http.StatusOK || len(resp.Cancelled) != 0 {
		t.Fatalf("second cancel_all: %d %s", w.Code, w.Body.String())
	}

	// The other account's book is untouched.
	var list struct {
		Data []struct {
			Status string `json:"status"`
		} `json:"data"`
	}
	w = call(s, "GET", "/v1/orders?status=open", key, acc["acc_b"], "")
	decodeInto(t, w, &list)
	if len(list.Data) != 1 {
		t.Fatalf("acc_b after the sweep: %s", w.Body.String())
	}
}

func TestBatchMirrorsPositionally(t *testing.T) {
	s, key, acc := bulkFixture(t)

	body := `{ "orders": [
		{ "market": "BULK-MKT", "side": "buy", "type": "limit", "price": "0.40", "qty": "10" },
		{ "market": "BULK-MKT", "side": "buy", "type": "limit", "price": "not-a-price", "qty": "10" },
		{ "market": "NOPE-MKT", "side": "buy", "type": "limit", "price": "0.40", "qty": "10" },
		{ "market": "BULK-MKT", "side": "sell", "type": "limit", "price": "0.45", "qty": "5" }
	] }`
	w := call(s, "POST", "/v1/orders/batch", key, acc["acc_a"], body)
	if w.Code != http.StatusOK {
		t.Fatalf("batch: %d %s", w.Code, w.Body.String())
	}
	var resp struct {
		Data []struct {
			ID     string `json:"id"`
			Status string `json:"status"`
			Error  *struct {
				Code  string `json:"code"`
				Param string `json:"param"`
			} `json:"error"`
		} `json:"data"`
	}
	decodeInto(t, w, &resp)
	if len(resp.Data) != 4 {
		t.Fatalf("entries: %s", w.Body.String())
	}
	if resp.Data[0].Error != nil || resp.Data[0].ID == "" {
		t.Fatalf("entry 0: %+v", resp.Data[0])
	}
	if resp.Data[1].Error == nil || resp.Data[1].Error.Param != "price" {
		t.Fatalf("entry 1: %+v", resp.Data[1])
	}
	if resp.Data[2].Error == nil || resp.Data[2].Error.Code != "not_found" {
		t.Fatalf("entry 2: %+v", resp.Data[2])
	}
	// Entry 3 crossed entry 0's bid? No: different sides, 0.45 ask over 0.40 bid does not
	// cross. It rests.
	if resp.Data[3].Error != nil || resp.Data[3].Status != "open" {
		t.Fatalf("entry 3: %+v", resp.Data[3])
	}

	// The batch refuses an idempotency key rather than half-honouring one.
	w2 := callWithHeader(s, "POST", "/v1/orders/batch", key, acc["acc_a"], body, "Idempotency-Key", "k1")
	if w2.Code != http.StatusBadRequest {
		t.Fatalf("batch with idempotency key: %d %s", w2.Code, w2.Body.String())
	}

	// Over the limit: 101 entries.
	var entries []string
	for i := 0; i < 101; i++ {
		entries = append(entries, `{ "market": "BULK-MKT", "side": "buy", "type": "limit", "price": "0.40", "qty": "1" }`)
	}
	w3 := call(s, "POST", "/v1/orders/batch", key, acc["acc_a"],
		`{ "orders": [`+strings.Join(entries, ",")+`] }`)
	if w3.Code != http.StatusBadRequest {
		t.Fatalf("101 entries: %d", w3.Code)
	}
}

func TestGetOrderByClientID(t *testing.T) {
	s, key, acc := bulkFixture(t)
	w := call(s, "POST", "/v1/orders", key, acc["acc_a"], `{
		"market": "BULK-MKT", "side": "buy", "type": "limit", "price": "0.40", "qty": "10",
		"client_order_id": "mine-42"
	}`)
	if w.Code != http.StatusCreated {
		t.Fatalf("order: %d %s", w.Code, w.Body.String())
	}
	var placed struct {
		ID string `json:"id"`
	}
	decodeInto(t, w, &placed)

	w = call(s, "GET", "/v1/orders/cid:mine-42", key, acc["acc_a"], "")
	var got struct {
		ID            string `json:"id"`
		ClientOrderID string `json:"client_order_id"`
	}
	decodeInto(t, w, &got)
	if w.Code != http.StatusOK || got.ID != placed.ID || got.ClientOrderID != "mine-42" {
		t.Fatalf("cid lookup: %d %s", w.Code, w.Body.String())
	}

	// Another account's cid does not resolve: the id is scoped.
	if w := call(s, "GET", "/v1/orders/cid:mine-42", key, acc["acc_b"], ""); w.Code != http.StatusNotFound {
		t.Fatalf("foreign cid: %d %s", w.Code, w.Body.String())
	}
	// And without the account header there is nothing to scope by.
	if w := call(s, "GET", "/v1/orders/cid:mine-42", key, "", ""); w.Code != http.StatusUnauthorized && w.Code != http.StatusBadRequest {
		t.Fatalf("cid without account: %d %s", w.Code, w.Body.String())
	}

	// A duplicate refuses with the catalog's already_exists at the HTTP boundary.
	if w := call(s, "POST", "/v1/orders", key, acc["acc_a"], `{
		"market": "BULK-MKT", "side": "buy", "type": "limit", "price": "0.41", "qty": "10",
		"client_order_id": "mine-42"
	}`); w.Code != http.StatusConflict {
		t.Fatalf("duplicate cid: %d %s", w.Code, w.Body.String())
	}
}

// A draft market edits over PATCH: the grid, the symbol, even the settlement currency (with the
// grid restated), and the response reflects what the engine now holds. Once open, the same
// PATCH is refused with the reason.
func TestPatchEditsADraftMarket(t *testing.T) {
	cell, s := cellServer(t)
	key := bootstrapTenant(t, cell, "t_draft")
	if w := call(s, "POST", "/v1/markets", key, "", `{
		"symbol": "DRAFT-MKT", "kind": "binary", "tick_size": "0.01",
		"settlement_currency": "USDC", "status": "draft"
	}`); w.Code != http.StatusCreated {
		t.Fatalf("draft: %d %s", w.Code, w.Body.String())
	}

	var m struct {
		Symbol   string `json:"symbol"`
		TickSize string `json:"tick_size"`
		Status   string `json:"status"`
	}
	w := call(s, "PATCH", "/v1/markets/DRAFT-MKT", key, "",
		`{ "symbol": "RENAMED-MKT", "tick_size": "0.05" }`)
	decodeInto(t, w, &m)
	if w.Code != http.StatusOK || m.Symbol != "RENAMED-MKT" || m.TickSize != "0.05" {
		t.Fatalf("draft edit: %d %+v %s", w.Code, m, w.Body.String())
	}
	// The old symbol is gone, the new one answers.
	if w := call(s, "GET", "/v1/markets/DRAFT-MKT", key, "", ""); w.Code != http.StatusNotFound {
		t.Fatalf("old symbol: %d", w.Code)
	}
	if w := call(s, "GET", "/v1/markets/RENAMED-MKT", key, "", ""); w.Code != http.StatusOK {
		t.Fatalf("new symbol: %d", w.Code)
	}

	// Changing the settlement currency without restating the grid is refused by name.
	if w := call(s, "POST", "/v1/currencies", key, "", `{ "code": "GEMS", "scale": 0 }`); w.Code != http.StatusCreated {
		t.Fatalf("currency: %d %s", w.Code, w.Body.String())
	}
	w = call(s, "PATCH", "/v1/markets/RENAMED-MKT", key, "", `{ "settlement_currency": "GEMS" }`)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("currency change without the grid: %d %s", w.Code, w.Body.String())
	}
	// With the grid restated it lands, and binary bounds re-derive at the new scale.
	w = call(s, "PATCH", "/v1/markets/RENAMED-MKT", key, "",
		`{ "settlement_currency": "GEMS", "tick_size": "1" }`)
	var edited struct {
		SettlementCurrency string `json:"settlement_currency"`
		MaxPrice           string `json:"max_price"`
	}
	decodeInto(t, w, &edited)
	if w.Code != http.StatusOK || edited.SettlementCurrency != "GEMS" || edited.MaxPrice != "1" {
		t.Fatalf("currency change: %d %s", w.Code, w.Body.String())
	}

	// Open it: the configuration freezes.
	if w := call(s, "PATCH", "/v1/markets/RENAMED-MKT", key, "", `{ "status": "open" }`); w.Code != http.StatusOK {
		t.Fatalf("open: %d %s", w.Code, w.Body.String())
	}
	if w := call(s, "PATCH", "/v1/markets/RENAMED-MKT", key, "", `{ "tick_size": "2" }`); w.Code != http.StatusBadRequest {
		t.Fatalf("config edit on an open market: %d %s", w.Code, w.Body.String())
	}
}

// KNOWN-ISSUES 13: the asset leg of a pair fill moves lot units into base currency minor
// units, so the two grids must be one grid, enforced at the edge on creation and on the draft
// edit alike.
func TestPairMarketLotMustMatchBaseScale(t *testing.T) {
	cell, s := cellServer(t)
	key := bootstrapTenant(t, cell, "t_pair")
	// BTC declared at scale 3, the shape KNOWN-ISSUES 13 itself names as the coherent one:
	// the base currency's minor unit IS the lot grid.
	if w := call(s, "POST", "/v1/currencies", key, "", `{ "code": "BTC", "scale": 3 }`); w.Code != http.StatusCreated {
		t.Fatalf("btc: %d %s", w.Code, w.Body.String())
	}

	// A lot whose decimals disagree with the base currency's scale is refused by name.
	w := call(s, "POST", "/v1/markets", key, "", `{
		"symbol": "BTC-USDC", "kind": "pair", "tick_size": "10.00", "lot_size": "0.0001",
		"settlement_currency": "USDC", "base_currency": "BTC", "max_price": "100000.00"
	}`)
	if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "base currency") {
		t.Fatalf("mismatched lot decimals: %d %s", w.Code, w.Body.String())
	}

	// The matching shape lands: lot 0.001, exactly one BTC minor unit.
	if w := call(s, "POST", "/v1/markets", key, "", `{
		"symbol": "BTC-USDC", "kind": "pair", "tick_size": "10.00", "lot_size": "0.001",
		"settlement_currency": "USDC", "base_currency": "BTC", "max_price": "100000.00", "status": "draft"
	}`); w.Code != http.StatusCreated {
		t.Fatalf("matching lot decimals: %d %s", w.Code, w.Body.String())
	}

	// And the draft edit judges the merged shape the same way.
	if w := call(s, "PATCH", "/v1/markets/BTC-USDC", key, "", `{ "lot_size": "0.01" }`); w.Code != http.StatusBadRequest ||
		!strings.Contains(w.Body.String(), "base currency") {
		t.Fatalf("draft edit to a mismatched lot: %d %s", w.Code, w.Body.String())
	}
}

// TestBatchCancelsAndPlacesInOneRequest is CLO-228's landing test: a market maker moves a ladder
// with one request, cancelling what is up and placing what replaces it, and the answers mirror
// the input positionally with each entry's own shape.
func TestBatchCancelsAndPlacesInOneRequest(t *testing.T) {
	s, key, acc := bulkFixture(t)

	// A ladder to move.
	w := call(s, "POST", "/v1/orders/batch", key, acc["acc_a"], `{ "orders": [
		{ "market": "BULK-MKT", "side": "buy", "type": "limit", "price": "0.40", "qty": "10" },
		{ "market": "BULK-MKT", "side": "buy", "type": "limit", "price": "0.39", "qty": "10" }
	] }`)
	if w.Code != http.StatusOK {
		t.Fatalf("the first ladder: %d %s", w.Code, w.Body.String())
	}
	var placed struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	decodeInto(t, w, &placed)
	if len(placed.Data) != 2 || placed.Data[0].ID == "" {
		t.Fatalf("the first ladder: %s", w.Body.String())
	}

	// The requote: both cancels and both placements, one request.
	body := `{ "orders": [
		{ "op": "cancel", "order_id": "` + placed.Data[0].ID + `" },
		{ "op": "cancel", "order_id": "` + placed.Data[1].ID + `" },
		{ "market": "BULK-MKT", "side": "buy", "type": "limit", "price": "0.41", "qty": "10" },
		{ "op": "place", "market": "BULK-MKT", "side": "buy", "type": "limit", "price": "0.42", "qty": "10" }
	] }`
	w = call(s, "POST", "/v1/orders/batch", key, acc["acc_a"], body)
	if w.Code != http.StatusOK {
		t.Fatalf("the requote: %d %s", w.Code, w.Body.String())
	}
	var resp struct {
		Data []struct {
			ID     string `json:"id"`
			Status string `json:"status"`
			Market string `json:"market"`
			Error  *struct {
				Code  string `json:"code"`
				Param string `json:"param"`
			} `json:"error"`
		} `json:"data"`
	}
	decodeInto(t, w, &resp)
	if len(resp.Data) != 4 {
		t.Fatalf("entries: %s", w.Body.String())
	}
	for i := 0; i < 2; i++ {
		if resp.Data[i].Error != nil || resp.Data[i].Status != "cancelled" {
			t.Fatalf("cancel entry %d: %+v", i, resp.Data[i])
		}
		if resp.Data[i].ID != placed.Data[i].ID {
			t.Fatalf("cancel entry %d names %q, want %q", i, resp.Data[i].ID, placed.Data[i].ID)
		}
		// A cancel answer is not half an order: it carries what it knows and nothing it does not.
		if resp.Data[i].Market != "" {
			t.Fatalf("cancel entry %d carries a market it never read: %+v", i, resp.Data[i])
		}
	}
	// An entry with no "op" is still a placement, which is what every client written before this
	// existed sends, and an explicit "place" means the same thing.
	for i := 2; i < 4; i++ {
		if resp.Data[i].Error != nil || resp.Data[i].Status != "open" || resp.Data[i].Market != "BULK-MKT" {
			t.Fatalf("place entry %d: %+v", i, resp.Data[i])
		}
	}

	// The book is what the requote asked for: the two new bids, and neither old one.
	var list struct {
		Data []struct {
			ID    string `json:"id"`
			Price string `json:"price"`
		} `json:"data"`
	}
	w = call(s, "GET", "/v1/orders?status=open", key, acc["acc_a"], "")
	decodeInto(t, w, &list)
	if len(list.Data) != 2 {
		t.Fatalf("open orders after the requote: %s", w.Body.String())
	}
	for _, o := range list.Data {
		if o.ID == placed.Data[0].ID || o.ID == placed.Data[1].ID {
			t.Fatalf("an order from the first ladder is still resting: %+v", o)
		}
	}
}

// TestBatchCancelOfAFilledOrderIsAnAnswerNotAnError: the case that made the two request requote
// expensive in the first place. A maker requoting against active takers finds some of its own
// orders already gone, and the single cancel endpoint publishes that as a benign 200 with the
// order as it stands. A batch entry says the same thing, and reports the state the order
// actually reached rather than claiming it cancelled one that filled.
func TestBatchCancelOfAFilledOrderIsAnAnswerNotAnError(t *testing.T) {
	s, key, acc := bulkFixture(t)

	w := call(s, "POST", "/v1/orders", key, acc["acc_a"],
		`{ "market": "BULK-MKT", "side": "buy", "type": "limit", "price": "0.40", "qty": "10" }`)
	if w.Code != http.StatusCreated {
		t.Fatalf("the resting bid: %d %s", w.Code, w.Body.String())
	}
	var bid struct {
		ID string `json:"id"`
	}
	decodeInto(t, w, &bid)

	// The other account takes it in full.
	w = call(s, "POST", "/v1/orders", key, acc["acc_b"],
		`{ "market": "BULK-MKT", "side": "sell", "type": "limit", "price": "0.40", "qty": "10" }`)
	if w.Code != http.StatusCreated {
		t.Fatalf("the taker: %d %s", w.Code, w.Body.String())
	}

	w = call(s, "POST", "/v1/orders/batch", key, acc["acc_a"],
		`{ "orders": [ { "op": "cancel", "order_id": "`+bid.ID+`" } ] }`)
	if w.Code != http.StatusOK {
		t.Fatalf("cancelling a filled order: %d %s", w.Code, w.Body.String())
	}
	var resp struct {
		Data []struct {
			ID     string `json:"id"`
			Status string `json:"status"`
			Error  *struct {
				Code string `json:"code"`
			} `json:"error"`
		} `json:"data"`
	}
	decodeInto(t, w, &resp)
	if len(resp.Data) != 1 || resp.Data[0].Error != nil {
		t.Fatalf("a filled order's cancel must not be an error entry: %s", w.Body.String())
	}
	if resp.Data[0].Status != "filled" {
		t.Fatalf("status: got %q, want filled (the state it really reached)", resp.Data[0].Status)
	}
}

// TestBatchEntryShapesAreChecked: the ways an entry can be written wrong, each answered
// positionally so the entries around it still run.
func TestBatchEntryShapesAreChecked(t *testing.T) {
	s, key, acc := bulkFixture(t)

	w := call(s, "POST", "/v1/orders/batch", key, acc["acc_a"], `{ "orders": [
		{ "op": "cancel" },
		{ "op": "amend", "order_id": "ord_x" },
		{ "op": "cancel", "order_id": "ord_nope" },
		{ "order_id": "ord_x", "market": "BULK-MKT", "side": "buy", "type": "limit", "price": "0.40", "qty": "10" },
		{ "market": "BULK-MKT", "side": "buy", "type": "limit", "price": "0.40", "qty": "10" }
	] }`)
	if w.Code != http.StatusOK {
		t.Fatalf("batch: %d %s", w.Code, w.Body.String())
	}
	var resp struct {
		Data []struct {
			ID    string `json:"id"`
			Error *struct {
				Code  string `json:"code"`
				Param string `json:"param"`
			} `json:"error"`
		} `json:"data"`
	}
	decodeInto(t, w, &resp)
	if len(resp.Data) != 5 {
		t.Fatalf("entries: %s", w.Body.String())
	}
	if resp.Data[0].Error == nil || resp.Data[0].Error.Param != "order_id" {
		t.Fatalf("a cancel with no order_id: %+v", resp.Data[0])
	}
	if resp.Data[1].Error == nil || resp.Data[1].Error.Param != "op" {
		t.Fatalf("an op nobody implements: %+v", resp.Data[1])
	}
	if resp.Data[2].Error == nil || resp.Data[2].Error.Code != "not_found" {
		t.Fatalf("a cancel of an order that never existed: %+v", resp.Data[2])
	}
	// A placement naming an order id is a client that thinks this amends. Placing anyway would
	// be the worst answer available, so it refuses.
	if resp.Data[3].Error == nil || resp.Data[3].Error.Param != "order_id" {
		t.Fatalf("a placement carrying an order_id: %+v", resp.Data[3])
	}
	if resp.Data[4].Error != nil || resp.Data[4].ID == "" {
		t.Fatalf("the entry after four bad ones still ran: %+v", resp.Data[4])
	}
}
