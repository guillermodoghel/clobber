package gateway

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/clobberhq/clobber/engine"
	"github.com/clobberhq/clobber/errors"
)

// The circuit breaker: a market wedged against its open order cap at speed gets halted with a
// halt_reason, through the ordinary command path, and the operator's resume is a plain PATCH.
func TestCircuitBreakerHaltsARunawayMarket(t *testing.T) {
	cell, s := cellServer(t)
	key := bootstrapTenant(t, cell, "t_breaker")

	// Tiny caps, so the flood is cheap to produce.
	if _, err := cell.Submit(context.Background(), engine.Command{
		Tenant: "t_breaker",
		Body: engine.SetLimits{Limits: engine.Limits{
			MaxMarkets: 5, MaxAccounts: 5, MaxOpenOrders: 3, MaxOpenOrdersPerMarket: 3,
		}},
	}); err != nil {
		t.Fatalf("limits: %v", err)
	}
	if w := call(s, "POST", "/v1/markets", key, "", `{
		"symbol": "RUNAWAY-MKT", "kind": "binary", "tick_size": "0.01", "settlement_currency": "USDC"
	}`); w.Code != http.StatusCreated {
		t.Fatalf("market: %d %s", w.Code, w.Body.String())
	}
	var acct struct {
		ID string `json:"id"`
	}
	w := call(s, "POST", "/v1/accounts", key, "", `{ "reference": "bot" }`)
	decodeInto(t, w, &acct)
	call(s, "POST", "/v1/accounts/"+acct.ID+"/credits", key, "", `{ "currency": "USDC", "amount": "1000.00" }`)

	// Fill the cap, then flood past it: every refusal past the third is limit_exceeded.
	order := `{ "market": "RUNAWAY-MKT", "side": "buy", "type": "limit", "price": "0.40", "qty": "1" }`
	for i := 0; i < 3; i++ {
		if w := call(s, "POST", "/v1/orders", key, acct.ID, order); w.Code != http.StatusCreated {
			t.Fatalf("cap fill %d: %d %s", i, w.Code, w.Body.String())
		}
	}
	for i := 0; i < breakerThreshold+5; i++ {
		call(s, "POST", "/v1/orders", key, acct.ID, order)
	}

	// The halt lands asynchronously (the breaker submits from its own goroutine).
	deadline := time.Now().Add(5 * time.Second)
	var m struct {
		Status     string `json:"status"`
		HaltReason string `json:"halt_reason"`
	}
	for {
		w = call(s, "GET", "/v1/markets/RUNAWAY-MKT", key, "", "")
		decodeInto(t, w, &m)
		if m.Status == "halted" || time.Now().After(deadline) {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if m.Status != "halted" || m.HaltReason == "" {
		t.Fatalf("the runaway market was not halted: %+v", m)
	}

	// The operator's resume is the ordinary transition, and it clears the reason.
	w = call(s, "PATCH", "/v1/markets/RUNAWAY-MKT", key, "", `{ "status": "open" }`)
	if w.Code != http.StatusOK {
		t.Fatalf("resume: %d %s", w.Code, w.Body.String())
	}
	// A fresh struct: halt_reason is omitempty, and Unmarshal leaves absent fields alone, so
	// reusing the halted decode would show a ghost.
	var resumed struct {
		Status     string `json:"status"`
		HaltReason string `json:"halt_reason"`
	}
	w = call(s, "GET", "/v1/markets/RUNAWAY-MKT", key, "", "")
	decodeInto(t, w, &resumed)
	if resumed.Status != "open" || resumed.HaltReason != "" {
		t.Fatalf("after resume: %+v", resumed)
	}
}

// TestBreakerTriggersOnlyOnALimitRefusal pins what noteRefusal keys on, which is the hinge of
// trap 2 on CLO-207: the breaker exists only because a plan HAS an open order ceiling. Every
// paid plan carries one now, and this is the assertion that a later refactor of the error, or of
// which command bodies are watched, cannot silently unhook the halt from the cap.
func TestBreakerTriggersOnlyOnALimitRefusal(t *testing.T) {
	place := engine.Command{Tenant: "t_b", Body: engine.PlaceOrder{Order: "o1", Market: "mkt"}}
	limitErr := errors.New(errors.CodeLimitExceeded, "this environment is at its limit of %d %s", 3, "open orders")

	// A limit refusal on a PlaceOrder counts, and the hundredth inside the window trips.
	c := &Gateway{breaker: newBreaker()}
	k := breakerKey{place.Tenant, "mkt"}
	now := time.Now()
	for i := 1; i < breakerThreshold; i++ {
		if c.breaker.observe(k, now) {
			t.Fatalf("tripped early, at %d of %d", i, breakerThreshold)
		}
	}
	if !c.breaker.observe(k, now) {
		t.Fatalf("did not trip at the threshold of %d", breakerThreshold)
	}

	// Nothing else counts. A different error code on the same command, or a limit refusal on a
	// command that is not an order, must leave the counter alone: noteRefusal returns before
	// observe. Driven through noteRefusal itself so the classification is the one in production.
	quiet := &Gateway{breaker: newBreaker()}
	for i := 0; i < breakerThreshold*2; i++ {
		quiet.noteRefusal(place, errors.New(errors.CodeInvalidRequest, "not a limit"))
		quiet.noteRefusal(engine.Command{Tenant: "t_b", Body: engine.CreateMarket{Market: "mkt"}}, limitErr)
	}
	quiet.breaker.mu.Lock()
	tripped := len(quiet.breaker.tripped)
	quiet.breaker.mu.Unlock()
	if tripped != 0 {
		t.Fatalf("the breaker tripped on something that is not an order hitting its cap: %d markets halted", tripped)
	}
}
