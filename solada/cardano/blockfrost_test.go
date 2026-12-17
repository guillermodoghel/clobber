package cardano

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"
	"time"
)

func TestNewClientRequiresProjectID(t *testing.T) {
	if _, err := NewClient(""); err == nil {
		t.Fatal("want an error for an empty project id")
	}
	c, err := NewClient("preprodkey")
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	if c.baseURL != DefaultBaseURL {
		t.Fatalf("baseURL = %q, want %q", c.baseURL, DefaultBaseURL)
	}
}

func TestClientLatestBlock(t *testing.T) {
	f := newFakeBlockfrost(t)
	c, _ := f.client(t)
	f.setTip(1234)

	b, err := c.LatestBlock(context.Background())
	if err != nil {
		t.Fatalf("LatestBlock: %v", err)
	}
	if b.Height != 1234 {
		t.Fatalf("height = %d, want 1234", b.Height)
	}
	if b.Slot != 62000000 || b.Epoch != 200 {
		t.Fatalf("block decoded as %+v", b)
	}
}

func TestClientAddressTransactionsSendsParams(t *testing.T) {
	f := newFakeBlockfrost(t)
	c, _ := f.client(t)

	txs, err := c.AddressTransactions(context.Background(), addrA, AddressTxParams{
		From: "900:0", To: "985", Page: 1, Count: 100, Order: "asc",
	})
	if err != nil {
		t.Fatalf("AddressTransactions: %v", err)
	}
	if len(txs) != 3 {
		t.Fatalf("got %d transactions in [900:0, 985], want 3", len(txs))
	}
	if txs[0].TxHash != txA1B2 || txs[0].BlockHeight != 900 || txs[0].TxIndex != 0 {
		t.Fatalf("first transaction = %+v", txs[0])
	}
	q := f.requests()[0].Query
	want := map[string]string{"from": "900:0", "to": "985", "page": "1", "count": "100", "order": "asc"}
	for k, v := range want {
		if got := q.Get(k); got != v {
			t.Fatalf("query %s = %q, want %q", k, got, v)
		}
	}
}

func TestClientTxUTxOs(t *testing.T) {
	f := newFakeBlockfrost(t)
	c, _ := f.client(t)
	ctx := context.Background()

	body, err := c.TxUTxOs(ctx, txB2C3)
	if err != nil {
		t.Fatalf("TxUTxOs: %v", err)
	}
	if len(body.Outputs) != 4 {
		t.Fatalf("got %d outputs, want 4", len(body.Outputs))
	}
	if body.Outputs[2].OutputIndex == nil || *body.Outputs[2].OutputIndex != 2 {
		t.Fatalf("output 2 index = %v", body.Outputs[2].OutputIndex)
	}
	lovelace, ok := lovelaceOf(body.Outputs[2])
	if !ok || lovelace != 2_500_000 {
		t.Fatalf("lovelace of the token-carrying output = %d, %v", lovelace, ok)
	}

	// The older response shape carries no output_index at all.
	old, err := c.TxUTxOs(ctx, txF607)
	if err != nil {
		t.Fatalf("TxUTxOs: %v", err)
	}
	if old.Outputs[1].OutputIndex != nil {
		t.Fatalf("expected a fixture without output_index, got %v", *old.Outputs[1].OutputIndex)
	}
}

func TestClientAddressLovelace(t *testing.T) {
	var asked string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked = r.URL.Path
		w.Header().Set("Content-Type", "application/json")
		// A native asset rides in the same array and is not ADA.
		fmt.Fprint(w, `{"address":"addr_test1vault","amount":[
			{"unit":"d5e6f7a8b9c0","quantity":"12"},
			{"unit":"lovelace","quantity":"10040000000"}
		],"stake_address":null,"type":"shelley","script":false}`)
	}))
	defer srv.Close()

	c, err := NewClient(testProjectID, WithBaseURL(srv.URL))
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	// ADA is scale 6 and one lovelace is one minor unit, so the number is both.
	got, err := c.AddressLovelace(context.Background(), "addr_test1vault")
	if err != nil {
		t.Fatalf("AddressLovelace: %v", err)
	}
	if got != 10_040_000_000 {
		t.Fatalf("AddressLovelace = %d, want 10040000000", got)
	}
	if asked != "/addresses/addr_test1vault" {
		t.Fatalf("asked %q", asked)
	}
	if _, err := c.AddressLovelace(context.Background(), ""); err == nil {
		t.Fatal("an empty address reached the network")
	}
}

// An address the indexer has never seen holds nothing, which is the truth for a
// vault nobody has funded yet rather than an error to alert on.
func TestClientAddressLovelaceOfAnUnknownAddressIsZero(t *testing.T) {
	f := newFakeBlockfrost(t)
	c, _ := f.client(t)
	got, err := c.AddressLovelace(context.Background(), addrCold)
	if err != nil {
		t.Fatalf("AddressLovelace: %v", err)
	}
	if got != 0 {
		t.Fatalf("AddressLovelace = %d, want 0", got)
	}
}

// 404 is an answer, not a failure: it means the indexer has no record, and
// repeating the request cannot change that.
func TestClientNotFoundIsNotRetried(t *testing.T) {
	f := newFakeBlockfrost(t)
	c, sleeps := f.client(t)

	_, err := c.TxUTxOs(context.Background(), "0000000000000000000000000000000000000000000000000000000000000000")
	if !errors.Is(err, ErrNotFound) {
		t.Fatalf("err = %v, want ErrNotFound", err)
	}
	if n := len(f.requests()); n != 1 {
		t.Fatalf("made %d requests for a 404, want 1", n)
	}
	if len(*sleeps) != 0 {
		t.Fatalf("slept %v on a 404", *sleeps)
	}
}

// A bad key is a permanent answer too.
func TestClientAuthFailureIsNotRetried(t *testing.T) {
	f := newFakeBlockfrost(t)
	c, err := NewClient("wrong-key",
		WithBaseURL(f.srv.URL),
		withSleep(func(context.Context, time.Duration) error {
			t.Fatal("slept on a 403")
			return nil
		}),
	)
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	_, err = c.LatestBlock(context.Background())
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusForbidden {
		t.Fatalf("err = %v, want a 403 APIError", err)
	}
	if n := len(f.requests()); n != 1 {
		t.Fatalf("made %d requests for a 403, want 1", n)
	}
}

// The free tier answers 429 when the budget is spent. Waiting is the only
// correct response, and Retry-After wins over the local schedule.
func TestClientBacksOffOn429(t *testing.T) {
	f := newFakeBlockfrost(t)
	c, sleeps := f.client(t)
	f.injectFailures(
		injected{status: http.StatusTooManyRequests, retryAfter: "2"},
		injected{status: http.StatusTooManyRequests},
	)

	b, err := c.LatestBlock(context.Background())
	if err != nil {
		t.Fatalf("LatestBlock after two 429s: %v", err)
	}
	if b.Height == 0 {
		t.Fatal("no block returned after the retries")
	}
	want := []time.Duration{2 * time.Second, 200 * time.Millisecond}
	if !reflect.DeepEqual(*sleeps, want) {
		t.Fatalf("backoff schedule = %v, want %v", *sleeps, want)
	}
	if n := len(f.requests()); n != 3 {
		t.Fatalf("made %d requests, want 3", n)
	}
}

// A wild Retry-After does not park the poller for an hour.
func TestClientCapsRetryAfter(t *testing.T) {
	f := newFakeBlockfrost(t)
	c, sleeps := f.client(t) // backoff max is 5s in the test client
	f.injectFailures(injected{status: http.StatusTooManyRequests, retryAfter: "3600"})

	if _, err := c.LatestBlock(context.Background()); err != nil {
		t.Fatalf("LatestBlock: %v", err)
	}
	if want := []time.Duration{5 * time.Second}; !reflect.DeepEqual(*sleeps, want) {
		t.Fatalf("backoff = %v, want %v", *sleeps, want)
	}
}

// Backing off is bounded: the client gives up and reports the rate limit
// rather than retrying forever.
func TestClientGivesUpAfterMaxRetries(t *testing.T) {
	f := newFakeBlockfrost(t)
	c, sleeps := f.client(t, WithRetryPolicy(1, 100*time.Millisecond, 5*time.Second))
	for i := 0; i < 5; i++ {
		f.injectFailures(injected{status: http.StatusTooManyRequests})
	}

	_, err := c.LatestBlock(context.Background())
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("err = %v, want a 429 APIError", err)
	}
	if apiErr.Message != "Usage is over limit." {
		t.Fatalf("error message = %q", apiErr.Message)
	}
	if n := len(f.requests()); n != 2 {
		t.Fatalf("made %d requests with maxRetries 1, want 2", n)
	}
	if want := []time.Duration{100 * time.Millisecond}; !reflect.DeepEqual(*sleeps, want) {
		t.Fatalf("backoff = %v, want %v", *sleeps, want)
	}
}

// A 500 is worth repeating; the schedule doubles until the cap.
func TestClientBackoffDoubles(t *testing.T) {
	f := newFakeBlockfrost(t)
	c, sleeps := f.client(t)
	for i := 0; i < 3; i++ {
		f.injectFailures(injected{status: http.StatusBadGateway, body: `{"status_code":502,"error":"Bad Gateway","message":"upstream"}`})
	}

	if _, err := c.LatestBlock(context.Background()); err != nil {
		t.Fatalf("LatestBlock: %v", err)
	}
	want := []time.Duration{100 * time.Millisecond, 200 * time.Millisecond, 400 * time.Millisecond}
	if !reflect.DeepEqual(*sleeps, want) {
		t.Fatalf("backoff schedule = %v, want %v", *sleeps, want)
	}
}

func TestRetryAfterParsing(t *testing.T) {
	cases := map[string]time.Duration{
		"":                              0,
		"0":                             0,
		"-1":                            0,
		"12":                            12 * time.Second,
		" 7 ":                           7 * time.Second,
		"Wed, 21 Oct 2026 07:28:00 GMT": 0,
	}
	for in, want := range cases {
		if got := retryAfter(in); got != want {
			t.Fatalf("retryAfter(%q) = %v, want %v", in, got, want)
		}
	}
}

func TestAPIErrorMessage(t *testing.T) {
	e := parseAPIError(429, []byte(`{"status_code":429,"error":"Too Many Requests","message":"Usage is over limit."}`))
	if !e.Retryable() {
		t.Fatal("429 should be retryable")
	}
	if got, want := e.Error(), "blockfrost: http 429: Usage is over limit."; got != want {
		t.Fatalf("Error() = %q, want %q", got, want)
	}
	// A non-JSON body still produces a usable error.
	plain := parseAPIError(502, []byte("<html>bad gateway</html>"))
	if got, want := plain.Error(), "blockfrost: http 502: Bad Gateway"; got != want {
		t.Fatalf("Error() = %q, want %q", got, want)
	}
	if parseAPIError(400, nil).Retryable() {
		t.Fatal("400 should not be retryable")
	}
}
