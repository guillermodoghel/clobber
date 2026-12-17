package engine

import (
	"testing"

	"github.com/clobberhq/clobber/errors"
)

func TestCancelAllSweepsTheAccount(t *testing.T) {
	s := tradingState(t, quickstartMarket())
	// A second market, so the unscoped sweep proves it crosses markets.
	m2 := quickstartMarket()
	m2.Market, m2.Symbol = "mkt_two", "SECOND-MARKET"
	mustApply(t, s, cmd(tenant, "req_m2", 6, m2))

	mustApply(t, s, cmd(tenant, "req_1", 10, place(PlaceOrder{
		Order: "o1", Account: alice, Side: SideBuy, Price: 40, Qty: 10,
	})))
	mustApply(t, s, cmd(tenant, "req_2", 11, place(PlaceOrder{
		Order: "o2", Account: alice, Side: SideBuy, Price: 41, Qty: 10, Market: "mkt_two",
	})))
	mustApply(t, s, cmd(tenant, "req_3", 12, place(PlaceOrder{
		Order: "o3", Account: bob, Side: SideBuy, Price: 42, Qty: 10,
	})))

	events := mustApply(t, s, cmd(tenant, "req_ca", 13, CancelAll{Account: alice}))
	var cancelled []OrderID
	for _, ev := range events {
		if b, ok := ev.Body.(OrderCancelled); ok {
			cancelled = append(cancelled, b.Order)
		}
	}
	if len(cancelled) != 2 {
		t.Fatalf("cancelled %v, want alice's two orders", cancelled)
	}
	if b := s.Ledger().Balance(tenant, alice, Cash(usdc)); b.Held != 0 {
		t.Fatalf("alice still holds: %+v", b)
	}
	// Bob's order survives.
	if o, _ := s.Order(tenant, "o3"); !o.IsResting() {
		t.Fatalf("bob's order was swept: %+v", o)
	}

	// Nothing left: the kill switch succeeds quietly.
	events = mustApply(t, s, cmd(tenant, "req_ca2", 14, CancelAll{Account: alice}))
	if len(events) != 0 {
		t.Fatalf("an empty cancel_all emitted %v", events)
	}
}

func TestCancelAllScopedToOneMarket(t *testing.T) {
	s := tradingState(t, quickstartMarket())
	m2 := quickstartMarket()
	m2.Market, m2.Symbol = "mkt_two", "SECOND-MARKET"
	mustApply(t, s, cmd(tenant, "req_m2", 6, m2))
	mustApply(t, s, cmd(tenant, "req_1", 10, place(PlaceOrder{
		Order: "o1", Account: alice, Side: SideBuy, Price: 40, Qty: 10,
	})))
	mustApply(t, s, cmd(tenant, "req_2", 11, place(PlaceOrder{
		Order: "o2", Account: alice, Side: SideBuy, Price: 41, Qty: 10, Market: "mkt_two",
	})))

	mustApply(t, s, cmd(tenant, "req_ca", 12, CancelAll{Account: alice, Market: "mkt_two"}))
	if o, _ := s.Order(tenant, "o1"); !o.IsResting() {
		t.Fatal("the scope leaked into the first market")
	}
	if o, _ := s.Order(tenant, "o2"); o.Status != OrderStatusCancelled {
		t.Fatalf("the scoped market survived: %+v", o)
	}

	if _, err := s.Apply(cmd(tenant, "req_bad", 13, CancelAll{Account: alice, Market: "mkt_nope"})); errors.CodeOf(err) != errors.CodeNotFound {
		t.Fatalf("cancel_all on a missing market: %v", err)
	}
	if _, err := s.Apply(cmd(tenant, "req_bad2", 14, CancelAll{Account: "acc_nope"})); errors.CodeOf(err) != errors.CodeNotFound {
		t.Fatalf("cancel_all on a missing account: %v", err)
	}
}

func TestClientOrderIDUniquePerAccount(t *testing.T) {
	s := tradingState(t, quickstartMarket())

	mustApply(t, s, cmd(tenant, "req_1", 10, place(PlaceOrder{
		Order: "o1", Account: alice, Side: SideBuy, Price: 40, Qty: 10, ClientOrderID: "mine-1",
	})))
	// The same id again, same account: refused.
	if _, err := s.Apply(cmd(tenant, "req_2", 11, place(PlaceOrder{
		Order: "o2", Account: alice, Side: SideBuy, Price: 41, Qty: 10, ClientOrderID: "mine-1",
	}))); errors.CodeOf(err) != errors.CodeAlreadyExists {
		t.Fatalf("duplicate client_order_id: %v", err)
	}
	// Another account may use it: uniqueness is per account.
	mustApply(t, s, cmd(tenant, "req_3", 12, place(PlaceOrder{
		Order: "o3", Account: bob, Side: SideBuy, Price: 41, Qty: 10, ClientOrderID: "mine-1",
	})))

	// Lookup answers, and keeps answering after the order goes terminal (it is retained).
	if o, ok := s.OrderByClientID(tenant, alice, "mine-1"); !ok || o.ID != "o1" {
		t.Fatalf("lookup: %+v %v", o, ok)
	}
	mustApply(t, s, cmd(tenant, "req_cxl", 13, CancelOrder{Order: "o1"}))
	if o, ok := s.OrderByClientID(tenant, alice, "mine-1"); !ok || o.Status != OrderStatusCancelled {
		t.Fatalf("lookup after cancel: %+v %v", o, ok)
	}
	// And a terminal retained order still pins its id.
	if _, err := s.Apply(cmd(tenant, "req_4", 14, place(PlaceOrder{
		Order: "o4", Account: alice, Side: SideBuy, Price: 41, Qty: 10, ClientOrderID: "mine-1",
	}))); errors.CodeOf(err) != errors.CodeAlreadyExists {
		t.Fatalf("client_order_id of a retained terminal order: %v", err)
	}
}

func TestClientOrderIndexSurvivesASnapshot(t *testing.T) {
	s := tradingState(t, quickstartMarket())
	mustApply(t, s, cmd(tenant, "req_1", 10, place(PlaceOrder{
		Order: "o1", Account: alice, Side: SideBuy, Price: 40, Qty: 10, ClientOrderID: "mine-1",
	})))

	w := &sliceWriter{}
	if err := s.Snapshot(w, 7); err != nil {
		t.Fatalf("snapshot: %v", err)
	}
	r, _, err := RestoreState(bytesReader(w.b))
	if err != nil {
		t.Fatalf("restore: %v", err)
	}
	if o, ok := r.OrderByClientID(tenant, alice, "mine-1"); !ok || o.ID != "o1" {
		t.Fatalf("restored lookup: %+v %v", o, ok)
	}
	if _, err := r.Apply(cmd(tenant, "req_2", 11, place(PlaceOrder{
		Order: "o2", Account: alice, Side: SideBuy, Price: 41, Qty: 10, ClientOrderID: "mine-1",
	}))); errors.CodeOf(err) != errors.CodeAlreadyExists {
		t.Fatalf("restored uniqueness: %v", err)
	}
}
