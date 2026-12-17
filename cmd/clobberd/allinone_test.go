package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net"
	"net/http"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/clobberhq/clobber/feed/feedclient"
)

// aioCall sends one REST call through the router at addr and decodes the response into dst
// (nil to skip). It fails the test on anything but wantStatus, printing the body so a contract
// mismatch is legible without a debugger.
func aioCall(t *testing.T, addr, method, path, key, account, idempotencyKey, body string, wantStatus int, dst any) {
	t.Helper()
	var reader *bytes.Reader
	if body != "" {
		reader = bytes.NewReader([]byte(body))
	} else {
		reader = bytes.NewReader(nil)
	}
	req, err := http.NewRequest(method, "http://"+addr+path, reader)
	if err != nil {
		t.Fatalf("building request: %v", err)
	}
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Authorization", "Bearer "+key)
	if account != "" {
		req.Header.Set("Clobber-Account", account)
	}
	if idempotencyKey != "" {
		req.Header.Set("Idempotency-Key", idempotencyKey)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	defer resp.Body.Close()
	var respBody bytes.Buffer
	respBody.ReadFrom(resp.Body)
	if resp.StatusCode != wantStatus {
		t.Fatalf("%s %s: status %d, want %d: %s", method, path, resp.StatusCode, wantStatus, respBody.String())
	}
	if dst != nil {
		if err := json.Unmarshal(respBody.Bytes(), dst); err != nil {
			t.Fatalf("%s %s: decoding %q: %v", method, path, respBody.String(), err)
		}
	}
}

// TestAllInOneServesQuickstart runs clobberd -all-in-one on ephemeral loopback ports with a
// bootstrap tenant, then drives the docs quickstart's six calls (the same bodies as
// difftest/quickstart_test.go) through the router's public address with the printed key, and
// finally opens a WebSocket through the router and confirms a book snapshot arrives. This is the
// card's gate: control plane, cell and router, one process, one flag, the same contract.
func TestAllInOneServesQuickstart(t *testing.T) {
	var stdout syncBuffer
	ready := make(chan net.Addr, 1)
	cfg := config{
		listen:     "127.0.0.1:0",
		journalDir: t.TempDir(),
		bootstrap:  "ten_aio_quickstart",
		stdout:     &stdout,
		stderr:     &syncBuffer{},
		onReady:    func(public, admin net.Addr) { ready <- public },
	}
	done := make(chan error, 1)
	go func() { done <- runAllInOne(cfg) }()

	var addr net.Addr
	select {
	case addr = <-ready:
	case err := <-done:
		t.Fatalf("runAllInOne exited before serving: %v", err)
	case <-time.After(25 * time.Second):
		t.Fatal("runAllInOne never became ready")
	}

	// The bootstrap key is the last line: the control plane address and the two audience tokens
	// are printed before it, each on its own "all-in-one:" line.
	lines := strings.Split(strings.TrimSpace(stdout.String()), "\n")
	key := strings.TrimSpace(lines[len(lines)-1])
	if !strings.Contains(stdout.String(), "all-in-one: cp-token-dashboard ") {
		t.Fatalf("stdout lacks the dashboard token line: %q", stdout.String())
	}
	if !strings.HasPrefix(key, "ck_") {
		t.Fatalf("printed bootstrap key %q lacks the documented prefix", key)
	}

	// 1. Configure the settlement currency.
	var currency struct {
		Code  string `json:"code"`
		Scale int    `json:"scale"`
	}
	aioCall(t, addr.String(), "POST", "/v1/currencies", key, "", "", `{ "code": "USDC", "scale": 2 }`,
		http.StatusCreated, &currency)
	if currency.Code != "USDC" || currency.Scale != 2 {
		t.Fatalf("currency object off contract: %+v", currency)
	}

	// 2. Create a market.
	var market struct {
		Symbol string `json:"symbol"`
		Status string `json:"status"`
	}
	aioCall(t, addr.String(), "POST", "/v1/markets", key, "", "", `{
    "symbol": "WILL-IT-RAIN-BA",
    "kind": "binary",
    "tick_size": "0.01",
    "settlement_currency": "USDC"
  }`, http.StatusCreated, &market)
	if market.Symbol != "WILL-IT-RAIN-BA" || market.Status != "open" {
		t.Fatalf("market object off contract: %+v", market)
	}

	// 3. Create two accounts and fund them.
	var alice, bob struct {
		ID string `json:"id"`
	}
	aioCall(t, addr.String(), "POST", "/v1/accounts", key, "", "", `{ "reference": "user_alice" }`,
		http.StatusCreated, &alice)
	aioCall(t, addr.String(), "POST", "/v1/accounts/"+alice.ID+"/credits", key, "", "",
		`{ "currency": "USDC", "amount": "1000.00" }`, http.StatusCreated, nil)
	aioCall(t, addr.String(), "POST", "/v1/accounts", key, "", "", `{ "reference": "user_bob" }`,
		http.StatusCreated, &bob)
	aioCall(t, addr.String(), "POST", "/v1/accounts/"+bob.ID+"/credits", key, "", "",
		`{ "currency": "USDC", "amount": "1000.00" }`, http.StatusCreated, nil)

	// 4. Send a resting bid with an idempotency key.
	var bid struct {
		Status       string `json:"status"`
		FilledQty    string `json:"filled_qty"`
		RemainingQty string `json:"remaining_qty"`
	}
	const bidBody = `{
    "market": "WILL-IT-RAIN-BA",
    "side": "buy",
    "type": "limit",
    "price": "0.61",
    "qty": "250"
  }`
	aioCall(t, addr.String(), "POST", "/v1/orders", key, alice.ID, "7f3c1a90-bid-1", bidBody,
		http.StatusCreated, &bid)
	if bid.Status != "open" || bid.FilledQty != "0" || bid.RemainingQty != "250" {
		t.Fatalf("resting bid off contract: %+v", bid)
	}

	// 5. Cross it from the other account.
	var cross struct {
		Status    string `json:"status"`
		FilledQty string `json:"filled_qty"`
	}
	aioCall(t, addr.String(), "POST", "/v1/orders", key, bob.ID, "", `{
    "market": "WILL-IT-RAIN-BA",
    "side": "sell",
    "type": "limit",
    "price": "0.61",
    "qty": "250"
  }`, http.StatusCreated, &cross)
	if cross.Status != "filled" || cross.FilledQty != "250" {
		t.Fatalf("cross off contract: %+v", cross)
	}

	// 6. Resolve and settle.
	var resolved struct {
		Status string `json:"status"`
	}
	aioCall(t, addr.String(), "POST", "/v1/markets/WILL-IT-RAIN-BA/resolve", key, "", "",
		`{ "outcome": "yes" }`, http.StatusOK, &resolved)
	if resolved.Status != "settled" {
		t.Fatalf("market after resolve: %+v", resolved)
	}

	var aliceBalances struct {
		Balances []struct {
			Available string `json:"available"`
		} `json:"balances"`
	}
	aioCall(t, addr.String(), "GET", "/v1/accounts/"+alice.ID+"/balances", key, "", "", "",
		http.StatusOK, &aliceBalances)
	if len(aliceBalances.Balances) != 1 || aliceBalances.Balances[0].Available != "1097.50" {
		t.Fatalf("alice's payout off the contract's arithmetic: %+v", aliceBalances)
	}

	// Open a WebSocket through the router, subscribe to the book, and confirm a snapshot
	// arrives: the feed proxies through the same router-fed listener as REST.
	wsCtx, wsCancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer wsCancel()
	fc, err := feedclient.Dial(wsCtx, feedclient.Config{
		FeedURL: "ws://" + addr.String() + "/v1/feed",
		Key:     key,
	})
	if err != nil {
		t.Fatalf("dial the feed through the router: %v", err)
	}
	defer fc.Close()
	runErr := make(chan error, 1)
	go func() { runErr <- fc.Run(wsCtx) }()
	ack, err := fc.Subscribe(wsCtx, []string{"book"}, []string{"WILL-IT-RAIN-BA"})
	if err != nil {
		t.Fatalf("subscribe: %v", err)
	}
	select {
	case <-ack:
	case err := <-runErr:
		t.Fatalf("feed connection died waiting for the subscribe ack: %v", err)
	case <-time.After(10 * time.Second):
		t.Fatal("no subscribed ack through the router")
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, ok := fc.BookOf("WILL-IT-RAIN-BA"); ok {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("no book snapshot arrived through the router")
		}
		time.Sleep(20 * time.Millisecond)
	}

	syscall.Kill(syscall.Getpid(), syscall.SIGTERM)
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("runAllInOne: %v", err)
		}
	case <-time.After(25 * time.Second):
		t.Fatal("runAllInOne did not drain within its own budget")
	}
}
