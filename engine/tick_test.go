package engine

import (
	"bytes"
	"io"
	"testing"

	"github.com/clobberhq/clobber/errors"
)

// Time enters as a command: everything here is driven by Tick, and nothing by a clock.

func TestExpiresAtExpiresOnTick(t *testing.T) {
	s := tradingState(t, quickstartMarket())
	cash := Cash(usdc)

	mustApply(t, s, cmd(tenant, "req_bid", 10, place(PlaceOrder{
		Order: "ord_exp", Account: alice, Side: SideBuy, Price: 40, Qty: 100, ExpiresAt: 1000,
	})))
	if s.Ledger().Balance(tenant, alice, cash).Held == 0 {
		t.Fatal("the resting order holds nothing")
	}

	// A tick before the deadline changes nothing and emits nothing.
	events := mustApply(t, s, cmd(tenant, "req_t1", 999, Tick{}))
	if len(events) != 0 {
		t.Fatalf("an early tick emitted %v", events)
	}

	// At the deadline the order expires: the event, the release, the book row all go.
	events = mustApply(t, s, cmd(tenant, "req_t2", 1000, Tick{}))
	var expired *OrderExpired
	for _, ev := range events {
		if b, ok := ev.Body.(OrderExpired); ok {
			expired = &b
		}
	}
	if expired == nil || expired.Order != "ord_exp" || expired.RemainingQty != 100 {
		t.Fatalf("tick events: %+v", events)
	}
	if b := s.Ledger().Balance(tenant, alice, cash); b.Held != 0 {
		t.Fatalf("the hold survived expiry: %+v", b)
	}
	o, ok := s.Order(tenant, "ord_exp")
	if !ok || o.Status != OrderStatusExpired {
		t.Fatalf("order after expiry: %+v", o)
	}
	// The deadline is spent: nothing is due any more.
	if next := s.NextDeadlines(); len(next) != 0 {
		t.Fatalf("deadlines after expiry: %v", next)
	}
}

func TestClosesAtClosesTheMarketAndExpiresDayOrders(t *testing.T) {
	mkt := quickstartMarket()
	mkt.ClosesAt = 5000
	s := tradingState(t, mkt)

	mustApply(t, s, cmd(tenant, "req_day", 10, place(PlaceOrder{
		Order: "ord_day", Account: alice, Side: SideBuy, Price: 40, Qty: 50, TIF: TIFDay,
	})))
	mustApply(t, s, cmd(tenant, "req_gtc", 11, place(PlaceOrder{
		Order: "ord_gtc", Account: alice, Side: SideBuy, Price: 39, Qty: 50,
	})))

	if next := s.NextDeadlines(); next[tenant] != 5000 {
		t.Fatalf("next deadline = %v, want the close at 5000", next)
	}

	events := mustApply(t, s, cmd(tenant, "req_t", 5000, Tick{}))
	var sawClose, sawDayExpired bool
	for _, ev := range events {
		switch b := ev.Body.(type) {
		case MarketUpdated:
			if b.Status == MarketStatusClosed {
				sawClose = true
			}
		case OrderExpired:
			if b.Order == "ord_day" {
				sawDayExpired = true
			} else {
				t.Fatalf("the wrong order expired: %+v", b)
			}
		}
	}
	if !sawClose || !sawDayExpired {
		t.Fatalf("close %v, day expiry %v: %+v", sawClose, sawDayExpired, events)
	}

	m, _ := s.Market(tenant, market)
	if m.Status != MarketStatusClosed {
		t.Fatalf("market status: %s", m.Status)
	}
	// The gtc order survives the close, frozen: the book outlives a close because closed to
	// open is a legal transition.
	if o, _ := s.Order(tenant, "ord_gtc"); !o.IsResting() {
		t.Fatalf("the gtc order did not survive the close: %+v", o)
	}
	// And a closed market accepts no orders.
	_, err := s.Apply(cmd(tenant, "req_late", 5001, place(PlaceOrder{
		Order: "ord_late", Account: alice, Side: SideBuy, Price: 40, Qty: 50,
	})))
	if errors.CodeOf(err) != errors.CodeMarketHalted {
		t.Fatalf("an order into a closed market: %v", err)
	}
}

func TestManualCloseExpiresDayOrdersToo(t *testing.T) {
	s := tradingState(t, quickstartMarket())
	mustApply(t, s, cmd(tenant, "req_day", 10, place(PlaceOrder{
		Order: "ord_day", Account: alice, Side: SideBuy, Price: 40, Qty: 50, TIF: TIFDay,
	})))

	closed := MarketStatusClosed
	events := mustApply(t, s, cmd(tenant, "req_close", 11, UpdateMarket{
		Market: market, Status: &closed,
	}))
	var sawDayExpired bool
	for _, ev := range events {
		if b, ok := ev.Body.(OrderExpired); ok && b.Order == "ord_day" {
			sawDayExpired = true
		}
	}
	if !sawDayExpired {
		t.Fatalf("a manual close left the day order resting: %+v", events)
	}
}

func TestTickIsScopedToItsTenant(t *testing.T) {
	mkt := quickstartMarket()
	mkt.ClosesAt = 5000
	s := tradingState(t, mkt)

	// Another tenant with the same market shape and a later close.
	other := TenantID("t_other")
	mkt2 := quickstartMarket()
	mkt2.ClosesAt = 9000
	mustApply(t, s, cmd(other, "req_m2", 1, mkt2))

	events := mustApply(t, s, cmd(tenant, "req_t", 6000, Tick{}))
	for _, ev := range events {
		if ev.Tenant != tenant {
			t.Fatalf("a tick for %s emitted an event for %s", tenant, ev.Tenant)
		}
	}
	if m, _ := s.Market(other, market); m.Status != MarketStatusOpen {
		t.Fatalf("the other tenant's market moved: %s", m.Status)
	}
	// Both tenants report their own deadlines.
	next := s.NextDeadlines()
	if next[other] != 9000 {
		t.Fatalf("deadlines: %v", next)
	}
}

func TestSnapshotCarriesExpiresAt(t *testing.T) {
	s := tradingState(t, quickstartMarket())
	mustApply(t, s, cmd(tenant, "req_bid", 10, place(PlaceOrder{
		Order: "ord_exp", Account: alice, Side: SideBuy, Price: 40, Qty: 100, ExpiresAt: 7777,
	})))

	var buf []byte
	{
		w := &sliceWriter{}
		if err := s.Snapshot(w, 42); err != nil {
			t.Fatalf("snapshot: %v", err)
		}
		buf = w.b
	}
	r, seq, err := RestoreState(bytesReader(buf))
	if err != nil || seq != 42 {
		t.Fatalf("restore: seq %d, %v", seq, err)
	}
	o, ok := r.Order(tenant, "ord_exp")
	if !ok || o.ExpiresAt != 7777 {
		t.Fatalf("restored order: %+v", o)
	}
	// The restored state ticks identically.
	events := mustApply(t, r, cmd(tenant, "req_t", 7777, Tick{}))
	found := false
	for _, ev := range events {
		if b, ok := ev.Body.(OrderExpired); ok && b.Order == "ord_exp" {
			found = true
		}
	}
	if !found {
		t.Fatalf("the restored order did not expire: %+v", events)
	}
}

type sliceWriter struct{ b []byte }

func (w *sliceWriter) Write(p []byte) (int, error) {
	w.b = append(w.b, p...)
	return len(p), nil
}

func bytesReader(b []byte) io.Reader { return bytes.NewReader(b) }
