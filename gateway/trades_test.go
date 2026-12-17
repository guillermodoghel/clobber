package gateway

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/clobberhq/clobber/engine"
)

// The trades meter is what the invoice reads, so its two ways of being wrong are both ways of
// charging a customer for something that did not happen: counting fills (two per match) instead
// of trades, and counting the events an idempotent replay hands back a second time. Each has a
// test below, at the unit level and again through a real cell.

const tradesTenant = engine.TenantID("ten_trades")

// tradesOf reads the counter out of the rendered exposition rather than out of the map, because
// the exposition is what the control plane scrapes: a counter that never renders is a counter
// that never reaches an invoice.
func tradesOf(t *testing.T, m *Metrics, tenant engine.TenantID) uint64 {
	t.Helper()
	var buf strings.Builder
	m.Render(&buf)
	want := fmt.Sprintf("clobber_trades_total{tenant=%q} ", string(tenant))
	for _, line := range strings.Split(buf.String(), "\n") {
		if strings.HasPrefix(line, want) {
			var n uint64
			if _, err := fmt.Sscanf(strings.TrimPrefix(line, want), "%d", &n); err != nil {
				t.Fatalf("unreadable counter line %q: %v", line, err)
			}
			return n
		}
	}
	return 0
}

// One match is one trade, and the engine mints one Trade and two Fills for it. Counting fills
// would double every invoice, so the counter must ignore them.
func TestTradesCounterCountsMatchesNotFills(t *testing.T) {
	m := newMetrics()
	match := []engine.Event{
		{Tenant: tradesTenant, Body: engine.Trade{Trade: "trd_1", Price: 61, Qty: 10}},
		{Tenant: tradesTenant, Body: engine.Fill{Fill: "fil_1", Trade: "trd_1"}},
		{Tenant: tradesTenant, Body: engine.Fill{Fill: "fil_2", Trade: "trd_1"}},
	}
	m.observeAck(tradesTenant, engine.CmdPlaceOrder, time.Millisecond, nil, match)

	if got := tradesOf(t, m, tradesTenant); got != 1 {
		t.Fatalf("one match with its two fills counted %d, want 1", got)
	}

	// A command that trades nothing must leave the counter alone, and must not invent a series
	// for a tenant that has never traded.
	m.observeAck(tradesTenant, engine.CmdCancelOrder, time.Millisecond, nil, []engine.Event{
		{Tenant: tradesTenant, Body: engine.OrderCancelled{Order: "ord_1"}},
	})
	if got := tradesOf(t, m, tradesTenant); got != 1 {
		t.Fatalf("a cancel moved the trade counter to %d, want 1", got)
	}

	// The rendered counter carries the tenant and nothing else. A market label here would
	// multiply the series by traffic instead of by a closed set, which is the cardinality rule
	// clobber_engine_seconds_total already lives under.
	var buf strings.Builder
	m.Render(&buf)
	for _, line := range strings.Split(buf.String(), "\n") {
		if strings.HasPrefix(line, "clobber_trades_total") && strings.Contains(line, "market=") {
			t.Fatalf("clobber_trades_total carries a market label: %q", line)
		}
	}
}

// A refused command emits no trades, and, more sharply, an idempotent replay is answered WITH the
// stored events of the original occurrence (engine.ErrIdemReplay). Counting those would bill a
// client's retry twice, which is why the counter is gated on a nil error.
func TestTradesCounterIgnoresRefusalsAndReplays(t *testing.T) {
	m := newMetrics()
	match := []engine.Event{
		{Tenant: tradesTenant, Body: engine.Trade{Trade: "trd_1", Price: 61, Qty: 10}},
		{Tenant: tradesTenant, Body: engine.Fill{Fill: "fil_1", Trade: "trd_1"}},
		{Tenant: tradesTenant, Body: engine.Fill{Fill: "fil_2", Trade: "trd_1"}},
	}
	m.observeAck(tradesTenant, engine.CmdPlaceOrder, time.Millisecond, nil, match)
	m.observeAck(tradesTenant, engine.CmdPlaceOrder, time.Millisecond, engine.ErrIdemReplay, match)
	m.observeAck(tradesTenant, engine.CmdPlaceOrder, time.Millisecond, engine.ErrIdemReplayCold, match)

	if got := tradesOf(t, m, tradesTenant); got != 1 {
		t.Fatalf("two replays of one match counted %d, want 1", got)
	}
}

// The same two rules again, this time through a real cell: the wiring in Submit is what actually
// produces the number, and a unit test of Metrics alone would pass with the call site missing.
func TestTradesCounterThroughTheCell(t *testing.T) {
	cell := fanCell(t)
	fanMarket(t, cell, tradesTenant, "mkt_trades", "TRADES-MKT")
	fanAccount(t, cell, tradesTenant, "acc_maker")
	fanAccount(t, cell, tradesTenant, "acc_taker")

	// Nothing has crossed yet: creating markets and accounts and funding them is not a trade,
	// and a plan that charged for those would charge for onboarding.
	if got := tradesOf(t, cell.Metrics(), tradesTenant); got != 0 {
		t.Fatalf("setup alone counted %d trades, want 0", got)
	}

	// One cross, one trade.
	fanSubmit(t, cell, tradesTenant, fanOrder("ord_m1", "acc_maker", "mkt_trades", engine.SideSell, 50, 10))
	fanSubmit(t, cell, tradesTenant, fanOrder("ord_t1", "acc_taker", "mkt_trades", engine.SideBuy, 50, 10))
	if got := tradesOf(t, cell.Metrics(), tradesTenant); got != 1 {
		t.Fatalf("one cross counted %d trades, want 1", got)
	}

	// One command that sweeps three resting orders is three trades: the meter counts matches,
	// not commands, which is the whole reason commands could not be the meter.
	for i, price := range []int64{60, 61, 62} {
		fanSubmit(t, cell, tradesTenant,
			fanOrder(fmt.Sprintf("ord_m%d", i+2), "acc_maker", "mkt_trades", engine.SideSell, price, 5))
	}
	sweep := fanSubmit(t, cell, tradesTenant,
		fanOrder("ord_t2", "acc_taker", "mkt_trades", engine.SideBuy, 62, 15))
	var minted int
	for _, ev := range sweep {
		if ev.Kind() == engine.EvTrade {
			minted++
		}
	}
	if minted != 3 {
		t.Fatalf("the sweep minted %d Trade events, want 3 (the test's own premise)", minted)
	}
	if got := tradesOf(t, cell.Metrics(), tradesTenant); got != 4 {
		t.Fatalf("after a cross and a three level sweep the counter reads %d, want 4", got)
	}

	// The retry: same idempotency key, same request hash. The engine answers it with the stored
	// events of the original, trade included, and the counter must not move. This is the
	// regression that would silently overbill every customer that retries on a timeout.
	fanSubmit(t, cell, tradesTenant, fanOrder("ord_m5", "acc_maker", "mkt_trades", engine.SideSell, 70, 4))
	taker := engine.Command{
		Tenant:      tradesTenant,
		IdemKey:     "key_taker_retry",
		RequestHash: [32]byte{7},
		Body:        fanOrder("ord_t3", "acc_taker", "mkt_trades", engine.SideBuy, 70, 4),
	}
	if _, err := cell.Submit(context.Background(), taker); err != nil {
		t.Fatalf("the first submit of the keyed order failed: %v", err)
	}
	if got := tradesOf(t, cell.Metrics(), tradesTenant); got != 5 {
		t.Fatalf("the keyed cross left the counter at %d, want 5", got)
	}

	replayed, err := cell.Submit(context.Background(), taker)
	if err == nil {
		t.Fatal("the repeat of an idempotency key was applied a second time, not replayed")
	}
	var sawTrade bool
	for _, ev := range replayed {
		if ev.Kind() == engine.EvTrade {
			sawTrade = true
		}
	}
	if !sawTrade {
		t.Fatalf("the replay answered without the stored trade (%v), so this test is not exercising what it claims", err)
	}
	if got := tradesOf(t, cell.Metrics(), tradesTenant); got != 5 {
		t.Fatalf("the replay billed again: counter reads %d, want 5", got)
	}
}
