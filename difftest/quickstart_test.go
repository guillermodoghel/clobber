package difftest

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/clobberhq/clobber/gateway"
)

// The docs quickstart, run verbatim as the M1 gate demands: the same six calls, the same bodies,
// the same headers, against the same composition clobberd serves (cell + router), with the
// bootstrap key minted through the same path the -bootstrap flag uses. Then the cell is killed
// and reopened from its journal, and the balances must read identically: recovery through the
// real stack.
//
// The arithmetic asserted at the end is the contract's own. Alice pays 152.50 for 250 contracts
// and receives 250.00 at resolution: 1000 - 152.50 + 250.00 = 1097.50. Bob's number follows from
// conservation, which the engine enforces per currency: alice + bob = 2000.00 exactly, so bob
// holds 902.50 (he received the 152.50 premium and escrowed the full 1.00 x 250, of which his own
// stake was the documented 97.50 short collateral).

type qsHarness struct {
	t     *testing.T
	srv   *gateway.Server
	admin string
}

func (h *qsHarness) call(method, path, account, idempotencyKey, body string) *httptest.ResponseRecorder {
	h.t.Helper()
	var r *http.Request
	if body == "" {
		r = httptest.NewRequest(method, path, nil)
	} else {
		r = httptest.NewRequest(method, path, strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
	}
	r.Header.Set("Authorization", "Bearer "+h.admin)
	if account != "" {
		r.Header.Set("Clobber-Account", account)
	}
	if idempotencyKey != "" {
		r.Header.Set("Idempotency-Key", idempotencyKey)
	}
	w := httptest.NewRecorder()
	h.srv.ServeHTTP(w, r)
	return w
}

func (h *qsHarness) decode(w *httptest.ResponseRecorder, wantStatus int, dst any) {
	h.t.Helper()
	if w.Code != wantStatus {
		h.t.Fatalf("status %d, want %d: %s", w.Code, wantStatus, w.Body.String())
	}
	if dst != nil {
		if err := json.Unmarshal(w.Body.Bytes(), dst); err != nil {
			h.t.Fatalf("decoding %q: %v", w.Body.String(), err)
		}
	}
}

type qsBalances struct {
	Account  string `json:"account"`
	Balances []struct {
		Currency  string `json:"currency"`
		Total     string `json:"total"`
		Held      string `json:"held"`
		Available string `json:"available"`
	} `json:"balances"`
}

func (h *qsHarness) balances(account string) qsBalances {
	h.t.Helper()
	var b qsBalances
	h.decode(h.call("GET", "/v1/accounts/"+account+"/balances", "", "", ""), http.StatusOK, &b)
	return b
}

func TestQuickstartVerbatim(t *testing.T) {
	dir := t.TempDir()
	cell, err := gateway.Open(dir)
	if err != nil {
		t.Fatalf("new cell: %v", err)
	}
	admin, err := cell.Bootstrap("ten_quickstart")
	if err != nil {
		t.Fatalf("bootstrap: %v", err)
	}
	srv := gateway.NewServer(cell)
	gateway.RegisterV1(srv, cell)
	h := &qsHarness{t: t, srv: srv, admin: admin}

	// 1. Configure the settlement currency. Sandbox environments start with no currencies at
	// all; the quickstart defines USDC at 2 decimals to keep every published figure readable.
	var currency struct {
		Code      string `json:"code"`
		Scale     int    `json:"scale"`
		CreatedAt string `json:"created_at"`
	}
	h.decode(h.call("POST", "/v1/currencies", "", "", `{ "code": "USDC", "scale": 2 }`),
		http.StatusCreated, &currency)
	if currency.Code != "USDC" || currency.Scale != 2 || currency.CreatedAt == "" {
		t.Fatalf("currency object off contract: %+v", currency)
	}

	// 2. Create a market.
	var market struct {
		ID       string `json:"id"`
		Symbol   string `json:"symbol"`
		Status   string `json:"status"`
		TickSize string `json:"tick_size"`
		LotSize  string `json:"lot_size"`
		MinPrice string `json:"min_price"`
		MaxPrice string `json:"max_price"`
	}
	h.decode(h.call("POST", "/v1/markets", "", "", `{
    "symbol": "WILL-IT-RAIN-BA",
    "kind": "binary",
    "tick_size": "0.01",
    "settlement_currency": "USDC"
  }`), http.StatusCreated, &market)
	if market.Symbol != "WILL-IT-RAIN-BA" || market.Status != "open" ||
		market.TickSize != "0.01" || market.LotSize != "1" ||
		market.MinPrice != "0.00" || market.MaxPrice != "1.00" {
		t.Fatalf("market object off contract: %+v", market)
	}
	if !strings.HasPrefix(market.ID, "mkt_") {
		t.Fatalf("market id %q lacks the documented prefix", market.ID)
	}

	// 3. Create two accounts and fund them.
	var alice, bob struct {
		ID        string `json:"id"`
		Reference string `json:"reference"`
	}
	h.decode(h.call("POST", "/v1/accounts", "", "", `{ "reference": "user_alice" }`),
		http.StatusCreated, &alice)
	if alice.Reference != "user_alice" || !strings.HasPrefix(alice.ID, "acc_") {
		t.Fatalf("alice off contract: %+v", alice)
	}
	h.decode(h.call("POST", "/v1/accounts/"+alice.ID+"/credits", "", "",
		`{ "currency": "USDC", "amount": "1000.00" }`), http.StatusCreated, nil)

	h.decode(h.call("POST", "/v1/accounts", "", "", `{ "reference": "user_bob" }`),
		http.StatusCreated, &bob)
	h.decode(h.call("POST", "/v1/accounts/"+bob.ID+"/credits", "", "",
		`{ "currency": "USDC", "amount": "1000.00" }`), http.StatusCreated, nil)

	// 4. Send a resting bid. The quickstart sends an Idempotency-Key; it must not be refused.
	var bid struct {
		Status       string `json:"status"`
		FilledQty    string `json:"filled_qty"`
		RemainingQty string `json:"remaining_qty"`
		Qty          string `json:"qty"`
		Price        string `json:"price"`
	}
	const bidBody = `{
    "market": "WILL-IT-RAIN-BA",
    "side": "buy",
    "type": "limit",
    "price": "0.61",
    "qty": "250"
  }`
	bidResp := h.call("POST", "/v1/orders", alice.ID, "7f3c1a90-bid-1", bidBody)
	h.decode(bidResp, http.StatusCreated, &bid)
	if bid.Status != "open" || bid.FilledQty != "0" || bid.RemainingQty != "250" ||
		bid.Price != "0.61" || bid.Qty != "250" {
		t.Fatalf("resting bid off contract: %+v", bid)
	}

	// While it rests, the hold is visible: 152.50 of alice's 1000.00.
	if b := h.balances(alice.ID); b.Balances[0].Held != "152.50" || b.Balances[0].Available != "847.50" {
		t.Fatalf("alice's hold while resting: %+v", b)
	}

	// 5. Cross it from the other account: status "filled", one fill at 0.61 x 250.
	var cross struct {
		Status       string `json:"status"`
		FilledQty    string `json:"filled_qty"`
		AvgFillPrice string `json:"avg_fill_price"`
		FeesPaid     string `json:"fees_paid"`
		Fills        []struct {
			Price     string `json:"price"`
			Qty       string `json:"qty"`
			Liquidity string `json:"liquidity"`
		} `json:"fills"`
	}
	h.decode(h.call("POST", "/v1/orders", bob.ID, "", `{
    "market": "WILL-IT-RAIN-BA",
    "side": "sell",
    "type": "limit",
    "price": "0.61",
    "qty": "250"
  }`), http.StatusCreated, &cross)
	if cross.Status != "filled" || cross.FilledQty != "250" || len(cross.Fills) != 1 {
		t.Fatalf("cross off contract: %+v", cross)
	}
	if f := cross.Fills[0]; f.Price != "0.61" || f.Qty != "250" || f.Liquidity != "taker" {
		t.Fatalf("fill off contract: %+v", f)
	}
	if cross.AvgFillPrice != "0.6100" || cross.FeesPaid != "0.00" {
		t.Fatalf("cross pricing: avg %q fees %q", cross.AvgFillPrice, cross.FeesPaid)
	}

	// Retry step 4 verbatim, now that the bid has filled. The contract's idempotency promise is
	// that the stored response comes back, byte for byte, with the replay header and the
	// original status: the resting-ack from entry time, never the order's current state. That
	// last part is the whole point of the promise.
	retried := h.call("POST", "/v1/orders", alice.ID, "7f3c1a90-bid-1", bidBody)
	if retried.Code != http.StatusCreated {
		t.Fatalf("retried bid: status %d, want the original 201: %s", retried.Code, retried.Body.String())
	}
	if retried.Header().Get("Clobber-Idempotent-Replay") != "true" {
		t.Fatal("the retried bid must carry Clobber-Idempotent-Replay: true")
	}
	if retried.Body.String() != bidResp.Body.String() {
		t.Fatalf("the retried bid is not byte-identical to the original ack:\n got %s\nwant %s",
			retried.Body.String(), bidResp.Body.String())
	}

	// 6. Resolve and settle.
	var resolved struct {
		Status string `json:"status"`
	}
	h.decode(h.call("POST", "/v1/markets/WILL-IT-RAIN-BA/resolve", "", "",
		`{ "outcome": "yes" }`), http.StatusOK, &resolved)
	if resolved.Status != "settled" {
		t.Fatalf("market after resolve: %+v", resolved)
	}

	assertFinalBalances := func(h *qsHarness) {
		t.Helper()
		a, b := h.balances(alice.ID), h.balances(bob.ID)
		if len(a.Balances) != 1 || len(b.Balances) != 1 {
			t.Fatalf("balance rows: alice %+v bob %+v", a, b)
		}
		if got := a.Balances[0]; got.Currency != "USDC" || got.Available != "1097.50" ||
			got.Total != "1097.50" || got.Held != "0.00" {
			t.Fatalf("alice's payout off the contract's arithmetic: %+v", got)
		}
		if got := b.Balances[0]; got.Available != "902.50" || got.Held != "0.00" {
			t.Fatalf("bob off conservation: %+v", got)
		}
		// Conservation, in minor units, from the strings the API served: the two finals must sum
		// to exactly the 2000.00 that was credited.
		toCents := func(s string) int64 {
			v, err := gateway.ParseAmount(s, 2, "total")
			if err != nil {
				t.Fatalf("unparseable total %q: %v", s, err)
			}
			return int64(v)
		}
		if sum := toCents(a.Balances[0].Total) + toCents(b.Balances[0].Total); sum != 200000 {
			t.Fatalf("value not conserved: %d minor units, want 200000", sum)
		}
	}
	assertFinalBalances(h)

	// Kill the cell, reopen from the same journal, and read the same numbers through the same
	// stack: the recovery story, end to end. The bootstrap key must keep working, because keys
	// are journaled state and replay rebuilds the view.
	if err := cell.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	reopened, err := gateway.Open(dir)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer reopened.Close()
	srv2 := gateway.NewServer(reopened)
	gateway.RegisterV1(srv2, reopened)
	assertFinalBalances(&qsHarness{t: t, srv: srv2, admin: admin})
}
