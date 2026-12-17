package engine

import (
	stderrors "errors"
	"strings"
	"testing"
)

// CheckState is the entry point production uses: the whole-state proof the gateway runs before it
// encodes a snapshot. These tests hold it to covering both halves, because a proof that only
// checked the ledger would let the cached order counts, which the admission caps are enforced
// against, drift forever without anyone noticing.

// checkStateFixture is the quickstart market with a fill and a resting remainder: escrow holds
// collateral, both accounts hold positions, and one order is still on the book, so every rule
// CheckState knows has something to walk.
func checkStateFixture(t *testing.T) *State {
	t.Helper()
	s := tradingState(t, quickstartMarket())
	mustApply(t, s, cmd(tenant, "req_bid", 10, place(PlaceOrder{
		Order: "ord_bid", Account: alice, Side: SideBuy, Price: 61, Qty: 250,
	})))
	mustApply(t, s, cmd(tenant, "req_ask", 11, place(PlaceOrder{
		Order: "ord_ask", Account: bob, Side: SideSell, Price: 61, Qty: 100,
	})))
	mustApply(t, s, cmd(tenant, "req_rest", 12, place(PlaceOrder{
		Order: "ord_rest", Account: bob, Side: SideSell, Price: 90, Qty: 50,
	})))
	return s
}

func TestCheckStatePassesOnAHealthyState(t *testing.T) {
	s := checkStateFixture(t)
	if err := CheckState(s); err != nil {
		t.Fatalf("a healthy state failed its own proof: %v", err)
	}
	// And after settlement, where escrow is supposed to end at exactly zero. An empty escrow
	// because everything paid out is not the same as an empty escrow because value went
	// missing, and a sloppy proof would not know the difference.
	mustApply(t, s, cmd(tenant, "req_resolve", 20, resolve(OutcomeYes, 0)))
	if err := CheckState(s); err != nil {
		t.Fatalf("a settled market failed the proof: %v", err)
	}
}

// The ledger half. Escrow short of the open interest is the failure that ends a prediction market
// business, and the proof has to name the tenant, the asset and the delta so the operator can find
// it without a debugger.
func TestCheckStateCatchesAShortEscrow(t *testing.T) {
	s := checkStateFixture(t)
	if err := s.ledger.Credit(tenant, EscrowAccount(market), usdc, -25); err != nil {
		t.Fatalf("staging the corruption: %v", err)
	}
	err := CheckState(s)
	if err == nil {
		t.Fatalf("a short escrow passed the proof")
	}
	var verr *ViolationError
	if !stderrors.As(err, &verr) {
		t.Fatalf("the failure is not a structured violation: %v", err)
	}
	var found bool
	for _, v := range verr.Violations {
		if v.Invariant != InvEscrowFullyCollateralised {
			continue
		}
		found = true
		if v.Tenant != tenant {
			t.Errorf("tenant: got %q, want %q", v.Tenant, tenant)
		}
		if v.Asset != Contract(market) {
			t.Errorf("asset: got %q, want %q", v.Asset, Contract(market))
		}
		if v.Delta != -25 {
			t.Errorf("delta: got %d, want -25", v.Delta)
		}
	}
	if !found {
		t.Errorf("no escrow collateralisation violation in %v", verr.Violations)
	}
}

// The order count half. CheckInvariants alone passes this state: the ledger is untouched and only
// the cached number lies, which is exactly the drift the recount exists to find, and the number a
// tenant would ride past its cap on.
func TestCheckStateCatchesADriftedOrderCount(t *testing.T) {
	s := checkStateFixture(t)
	if err := CheckInvariants(s.ledger, s); err != nil {
		t.Fatalf("the fixture's ledger is already broken: %v", err)
	}
	s.tenants[tenant].openOrders += 3

	err := CheckState(s)
	if err == nil {
		t.Fatalf("a drifted open order count passed the proof")
	}
	if !strings.Contains(err.Error(), "open orders") {
		t.Errorf("the failure does not say what drifted: %v", err)
	}
}

// A book whose cached size disagrees with the levels it holds is the other way the count can lie.
func TestCheckStateCatchesADriftedBookSize(t *testing.T) {
	s := checkStateFixture(t)
	m := s.tenants[tenant].markets[market]
	if m.book.walkLen() == 0 {
		t.Fatalf("the fixture has no resting orders to lie about")
	}
	m.book.asks.count++
	s.tenants[tenant].openOrders++

	err := CheckState(s)
	if err == nil {
		t.Fatalf("a drifted book size passed the proof")
	}
	if !strings.Contains(err.Error(), "resting orders") {
		t.Errorf("the failure does not name the book: %v", err)
	}
}

// CheckState reports, it does not repair, and it says the same thing every time. The gateway logs
// one run's answer and an operator compares it with the next; a proof that mutated what it was
// proving, or that answered differently on a second look, would make both worthless.
func TestCheckStateIsStableAndReadOnly(t *testing.T) {
	s := checkStateFixture(t)
	if err := s.ledger.Credit(tenant, EscrowAccount(market), usdc, -25); err != nil {
		t.Fatalf("staging the corruption: %v", err)
	}
	first := CheckState(s)
	if first == nil {
		t.Fatalf("the corruption was not caught")
	}
	hash := s.ledger.Hash()
	for i := 0; i < 3; i++ {
		again := CheckState(s)
		if again == nil || again.Error() != first.Error() {
			t.Fatalf("run %d disagreed with the first: %v vs %v", i, again, first)
		}
	}
	if s.ledger.Hash() != hash {
		t.Errorf("the proof mutated the ledger it was proving")
	}
}
