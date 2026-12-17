package engine

import (
	stderrors "errors"
	"testing"

	"github.com/clobberhq/clobber/errors"
)

// Terminal order states are immutable. The M0 gate names it as a property, and the way it is kept
// true is that Status has exactly one writer, setStatus, which refuses to move an order that has
// already finished. These tests exercise the guard directly and then through the command surface,
// because the guarantee is worth nothing if some path can still reach the field.

func TestTerminalOrdersCannotChangeStatus(t *testing.T) {
	terminal := []OrderStatus{
		OrderStatusFilled, OrderStatusCancelled, OrderStatusRejected, OrderStatusExpired,
	}
	targets := []OrderStatus{
		OrderStatusOpen, OrderStatusPartiallyFilled, OrderStatusFilled,
		OrderStatusCancelled, OrderStatusRejected, OrderStatusExpired,
	}

	for _, from := range terminal {
		for _, to := range targets {
			o := &Order{ID: "ord_1", Qty: 10, Filled: 10, Status: from}
			if o.setStatus(to) {
				t.Errorf("setStatus moved a %s order to %s", from, to)
			}
			if o.terminate(to) {
				t.Errorf("terminate moved a %s order to %s", from, to)
			}
			if o.Status != from {
				t.Fatalf("order is %s after being told to become %s, want %s", o.Status, to, from)
			}
		}

		// Filling is the transition that used to write Status without asking, so it gets its own
		// check: it must refuse, and it must refuse before it moves any counter.
		o := &Order{ID: "ord_1", Qty: 10, Filled: 10, Status: from}
		if _, err := o.fill(1, 50, 0); !stderrors.Is(err, ErrInvalidOperation) {
			t.Errorf("filling a %s order gave %v, want ErrInvalidOperation", from, err)
		}
		if o.Status != from || o.Filled != 10 || o.NotionalFilled != 0 {
			t.Errorf("a refused fill changed a %s order: %+v", from, o)
		}
	}

	// The guard is only about terminal orders: a live one still moves.
	live := &Order{ID: "ord_2", Qty: 10, Status: OrderStatusOpen}
	if !live.setStatus(OrderStatusPartiallyFilled) || live.Status != OrderStatusPartiallyFilled {
		t.Errorf("a resting order refused a legal transition: %s", live.Status)
	}
	if !live.terminate(OrderStatusCancelled) || live.Status != OrderStatusCancelled {
		t.Errorf("a resting order refused to be cancelled: %s", live.Status)
	}
}

// The same property through the only surface a customer has: commands. A filled order and a
// cancelled one both stay exactly where they are, whatever is thrown at them afterwards.
func TestTerminalOrdersAreImmutableThroughCommands(t *testing.T) {
	s := tradingState(t, quickstartMarket(0, 20))

	// ord_filled fills completely; ord_cancelled rests and is cancelled by hand.
	mustApply(t, s, cmd(tenant, "req_bid", 10, place(PlaceOrder{
		Order: "ord_filled", Account: alice, Side: SideBuy, Price: 61, Qty: 100,
	})))
	mustApply(t, s, cmd(tenant, "req_ask", 11, place(PlaceOrder{
		Order: "ord_hit", Account: bob, Side: SideSell, Price: 61, Qty: 100,
	})))
	mustApply(t, s, cmd(tenant, "req_bid2", 12, place(PlaceOrder{
		Order: "ord_cancelled", Account: alice, Side: SideBuy, Price: 10, Qty: 50,
	})))
	mustApply(t, s, cmd(tenant, "req_cancel", 13, CancelOrder{Order: "ord_cancelled", Account: alice}))

	want := map[OrderID]OrderStatus{
		"ord_filled":    OrderStatusFilled,
		"ord_cancelled": OrderStatusCancelled,
	}
	assert := func(where string) {
		t.Helper()
		for id, status := range want {
			o, ok := s.Order(tenant, id)
			if !ok {
				t.Fatalf("%s: order %s vanished", where, id)
			}
			if o.Status != status {
				t.Errorf("%s: order %s is %s, want %s", where, id, o.Status, status)
			}
		}
	}
	assert("after trading")

	// Cancelling a terminal order is refused with the documented code and changes nothing.
	for id := range want {
		_, err := s.Apply(cmd(tenant, "req_recancel", 14, CancelOrder{Order: id, Account: alice}))
		if got := errors.CodeOf(err); got != errors.CodeOrderNotCancellable {
			t.Errorf("cancelling %s gave %v (code %q), want order_not_cancellable", id, err, got)
		}
	}
	assert("after a second cancel")

	// More trading at the same price cannot reach them either: they are off the book, and the
	// engine has no other way in.
	mustApply(t, s, cmd(tenant, "req_bid3", 15, place(PlaceOrder{
		Order: "ord_more", Account: alice, Side: SideBuy, Price: 61, Qty: 100,
	})))
	mustApply(t, s, cmd(tenant, "req_ask3", 16, place(PlaceOrder{
		Order: "ord_hit3", Account: bob, Side: SideSell, Price: 61, Qty: 100,
	})))
	assert("after more trading")

	// And resolution, which sweeps every resting order into cancelled, leaves them alone.
	mustApply(t, s, cmd(tenant, "req_resolve", 17, resolve(OutcomeYes, 0)))
	assert("after resolution")
}
