package clobber

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

type capture struct {
	method  string
	path    string
	query   string
	headers http.Header
	body    map[string]any
}

// record answers every request with the given status and body, keeping what it
// was sent so a test can assert on the wire shape rather than on this package's
// own idea of it.
func record(t *testing.T, status int, response string, seen *[]capture) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		c := capture{method: r.Method, path: r.URL.Path, query: r.URL.RawQuery, headers: r.Header.Clone()}
		if len(raw) > 0 {
			_ = json.Unmarshal(raw, &c.body)
		}
		*seen = append(*seen, c)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		io.WriteString(w, response)
	}))
}

func TestPlaceOrderWireShape(t *testing.T) {
	var seen []capture
	srv := record(t, 201, `{"id":"ord_1","status":"expired","filled_qty":"0.00100000","fees_paid":"0.012345","avg_fill_price":"12.340000"}`, &seen)
	defer srv.Close()

	c := New(srv.URL, "ck_test_key")
	order, err := c.PlaceOrder(context.Background(), "acc_1", OrderRequest{
		Market: "SOL-ADA", Side: "buy", Type: "limit",
		PriceMinor: 12_340_000, QtyMinor: 100_000, PriceScale: 6, QtyScale: 8,
		TimeInForce: "ioc", ClientOrderID: "swap-sw_1",
	}, "swap-sw_1")
	if err != nil {
		t.Fatalf("PlaceOrder: %v", err)
	}
	if order.ID != "ord_1" || order.FilledQty != "0.00100000" {
		t.Fatalf("decoded order %+v", order)
	}
	got := seen[0]
	if got.method != http.MethodPost || got.path != "/v1/orders" {
		t.Fatalf("sent %s %s", got.method, got.path)
	}
	if h := got.headers.Get("Authorization"); h != "Bearer ck_test_key" {
		t.Errorf("Authorization header %q", h)
	}
	if h := got.headers.Get("Clobber-Account"); h != "acc_1" {
		t.Errorf("Clobber-Account header %q", h)
	}
	if h := got.headers.Get("Idempotency-Key"); h != "swap-sw_1" {
		t.Errorf("Idempotency-Key header %q", h)
	}
	if h := got.headers.Get("Content-Type"); h != "application/json" {
		t.Errorf("Content-Type header %q", h)
	}
	// Decimal strings on the wire, exactly as the contract asks: never a JSON
	// number, never a float.
	if got.body["price"] != "12.340000" {
		t.Errorf("price on the wire %v, want the decimal string 12.340000", got.body["price"])
	}
	if got.body["qty"] != "0.00100000" {
		t.Errorf("qty on the wire %v", got.body["qty"])
	}
	if got.body["time_in_force"] != "ioc" {
		t.Errorf("time_in_force %v", got.body["time_in_force"])
	}
	if _, present := got.body["max_slippage_bps"]; present {
		t.Error("a limit order must not carry max_slippage_bps: the gateway rejects it")
	}
}

func TestPlaceMarketOrderCarriesSlippageAndNoPrice(t *testing.T) {
	var seen []capture
	srv := record(t, 201, `{"id":"ord_2","status":"filled","filled_qty":"1"}`, &seen)
	defer srv.Close()

	c := New(srv.URL, "k")
	if _, err := c.PlaceOrder(context.Background(), "acc_1", OrderRequest{
		Market: "SOL-ADA", Side: "sell", Type: "market",
		QtyMinor: 100_000, QtyScale: 8, MaxSlippageBps: 50,
	}, "swap-sw_2"); err != nil {
		t.Fatalf("PlaceOrder: %v", err)
	}
	body := seen[0].body
	if _, present := body["price"]; present {
		t.Error("a market order must not carry a price")
	}
	if body["max_slippage_bps"] != float64(50) {
		t.Errorf("max_slippage_bps %v", body["max_slippage_bps"])
	}
}

func TestCreditEncodesMinorUnitsBothWays(t *testing.T) {
	var seen []capture
	srv := record(t, 201, `{"account":"acc_1","currency":"ADA","amount":"12.500000",
		"balance":{"currency":"ADA","total":"12.500000","held":"0.000000","available":"12.500000"}}`, &seen)
	defer srv.Close()

	c := New(srv.URL, "k")
	if _, err := c.Credit(context.Background(), "acc_1", "ADA", 12_500_000, 6, "solada deposit tx1", "dep-tx1-0"); err != nil {
		t.Fatalf("Credit: %v", err)
	}
	if _, err := c.Credit(context.Background(), "acc_1", "ADA", -12_500_000, 6, "solada payout wd-1", "wd-1"); err != nil {
		t.Fatalf("Credit (debit): %v", err)
	}
	if seen[0].body["amount"] != "12.500000" {
		t.Errorf("credit amount %v", seen[0].body["amount"])
	}
	if seen[1].body["amount"] != "-12.500000" {
		t.Errorf("debit amount %v, a negative credit is how a withdrawal leaves", seen[1].body["amount"])
	}
	if seen[0].headers.Get("Idempotency-Key") != "dep-tx1-0" {
		t.Errorf("deposit key %q", seen[0].headers.Get("Idempotency-Key"))
	}
	if seen[1].headers.Get("Idempotency-Key") != "wd-1" {
		t.Errorf("withdrawal key %q", seen[1].headers.Get("Idempotency-Key"))
	}
}

func TestErrorDecoding(t *testing.T) {
	var seen []capture
	srv := record(t, 422, `{"error":{"code":"insufficient_balance",
		"message":"Account has 12.40 ADA available, order requires 152.50.",
		"param":"qty","request_id":"req_3Hj7pLm9"}}`, &seen)
	defer srv.Close()

	c := New(srv.URL, "k")
	_, err := c.PlaceOrder(context.Background(), "acc_1", OrderRequest{
		Market: "SOL-ADA", Side: "buy", Type: "limit", PriceMinor: 1, QtyMinor: 1,
	}, "swap-x")
	if err == nil {
		t.Fatal("a 422 must be an error")
	}
	if !IsCode(err, "insufficient_balance") {
		t.Fatalf("code %q, want insufficient_balance", CodeOf(err))
	}
	var apiErr *Error
	if !asError(err, &apiErr) {
		t.Fatal("the error must carry the API envelope")
	}
	if apiErr.Status != 422 || apiErr.Param != "qty" || apiErr.RequestID != "req_3Hj7pLm9" {
		t.Fatalf("decoded %+v", apiErr)
	}
	if !strings.Contains(apiErr.Error(), "insufficient_balance") {
		t.Errorf("the message should name the code: %s", apiErr.Error())
	}
}

func TestRetriesHonourRetryAfterOnlyWhenSafe(t *testing.T) {
	var calls int
	var slept []time.Duration
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if calls < 3 {
			w.Header().Set("Retry-After", "2")
			w.WriteHeader(http.StatusTooManyRequests)
			io.WriteString(w, `{"error":{"code":"rate_limited","message":"slow down"}}`)
			return
		}
		w.WriteHeader(http.StatusOK)
		io.WriteString(w, `{"symbol":"SOL-ADA","seq":1,"bids":[["12.30","1"]],"asks":[["12.34","1"]]}`)
	}))
	defer srv.Close()

	c := New(srv.URL, "k", WithSleep(func(d time.Duration) { slept = append(slept, d) }))
	book, err := c.BookAt(context.Background(), "SOL-ADA", 1)
	if err != nil {
		t.Fatalf("BookAt: %v", err)
	}
	if calls != 3 {
		t.Fatalf("attempts %d, want 3", calls)
	}
	for _, d := range slept {
		if d != 2*time.Second {
			t.Errorf("backoff %s, want the server's Retry-After of 2s", d)
		}
	}
	if bid, _, ok := book.BestBid(); !ok || bid != "12.30" {
		t.Errorf("best bid %q", bid)
	}
	if ask, _, ok := book.BestAsk(); !ok || ask != "12.34" {
		t.Errorf("best ask %q", ask)
	}
}

func TestWriteWithoutIdempotencyKeyIsNotRetried(t *testing.T) {
	var calls int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		w.WriteHeader(http.StatusInternalServerError)
		io.WriteString(w, `{"error":{"code":"internal","message":"our fault"}}`)
	}))
	defer srv.Close()

	c := New(srv.URL, "k", WithSleep(func(time.Duration) {}))
	if _, err := c.CreateAccount(context.Background(), "solada-sw_1", ""); err == nil {
		t.Fatal("a 500 must be an error")
	}
	if calls != 1 {
		t.Fatalf("attempts %d: a write without a key must be sent exactly once", calls)
	}
}

func TestAvailableMinorReadsOneCurrency(t *testing.T) {
	var seen []capture
	srv := record(t, 200, `{"account":"acc_1","balances":[
		{"currency":"ADA","total":"12.500000","held":"0.000000","available":"12.500000"},
		{"currency":"SOL","total":"0.00100000","held":"0.00000000","available":"0.00100000"}]}`, &seen)
	defer srv.Close()

	c := New(srv.URL, "k")
	sol, err := c.AvailableMinor(context.Background(), "acc_1", "SOL", 8)
	if err != nil {
		t.Fatalf("AvailableMinor: %v", err)
	}
	if sol != 100_000 {
		t.Errorf("SOL available %d, want 100000", sol)
	}
	none, err := c.AvailableMinor(context.Background(), "acc_1", "USDC", 2)
	if err != nil || none != 0 {
		t.Errorf("a currency the account does not hold is zero, got %d %v", none, err)
	}
}

func TestAccountByReference(t *testing.T) {
	var seen []capture
	srv := record(t, 200, `{"data":[{"id":"acc_9","reference":"solada-sw_1","created_at":"2026-08-23T00:00:00Z"}]}`, &seen)
	defer srv.Close()

	c := New(srv.URL, "k")
	acct, found, err := c.AccountByReference(context.Background(), "solada-sw_1")
	if err != nil || !found || acct.ID != "acc_9" {
		t.Fatalf("AccountByReference = %+v %v %v", acct, found, err)
	}
	if seen[0].query != "reference=solada-sw_1" {
		t.Errorf("query %q", seen[0].query)
	}
}
