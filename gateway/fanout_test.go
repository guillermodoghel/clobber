package gateway

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/clobberhq/clobber/engine"
)

// The fanout's obligations, each with the test that holds it: delivery aliases the reply (no
// copying on the hot path), a blocked subscriber never delays Apply, tenant and account isolation
// hold adversarially, and a subscription primed mid-flood is anchored exactly at snapshot.seq.

const fanTenant = engine.TenantID("ten_fan")

func fanCell(t *testing.T) *Gateway {
	t.Helper()
	cell, err := Open(t.TempDir())
	if err != nil {
		t.Fatalf("new cell: %v", err)
	}
	t.Cleanup(func() { cell.Close() })
	return cell
}

func fanSubmit(t *testing.T, c *Gateway, tenant engine.TenantID, body engine.CommandBody) []engine.Event {
	t.Helper()
	events, err := c.Submit(context.Background(), engine.Command{Tenant: tenant, Body: body})
	if err != nil {
		t.Fatalf("submit %T: %v", body, err)
	}
	return events
}

// fanMarket opens the standard test market for a tenant: binary, tick 1, lot 1, prices 0 to 100.
func fanMarket(t *testing.T, c *Gateway, tenant engine.TenantID, id engine.MarketID, symbol string) {
	t.Helper()
	fanSubmit(t, c, tenant, engine.CreateMarket{
		Market: id, Symbol: symbol, MarketKd: engine.MarketKindBinary,
		Status: engine.MarketStatusOpen, SettlementCurrency: "USDC",
		TickSize: 1, LotSize: 1, QtyScale: 0, MinPrice: 0, MaxPrice: 100,
	})
}

func fanAccount(t *testing.T, c *Gateway, tenant engine.TenantID, acc engine.AccountID) {
	t.Helper()
	fanSubmit(t, c, tenant, engine.CreateAccount{Account: acc, Reference: string(acc)})
	fanSubmit(t, c, tenant, engine.Credit{Account: acc, Currency: "USDC", Amount: 1_000_000})
}

func fanOrder(id string, acc engine.AccountID, mkt engine.MarketID, side engine.Side, price, qty int64) engine.PlaceOrder {
	return engine.PlaceOrder{
		Order: engine.OrderID(id), Account: acc, Market: mkt, Side: side,
		OrderTp: engine.OrderTypeLimit, Price: engine.Price(price), Qty: engine.Qty(qty),
		TIF: engine.TIFGTC,
	}
}

// receive drains one batch with a deadline, so a broken fanout fails the test instead of hanging
// it.
func receive(t *testing.T, s *Sub) []engine.Event {
	t.Helper()
	select {
	case batch, ok := <-s.C:
		if !ok {
			t.Fatalf("subscriber channel closed while a batch was expected (dropped=%v)", s.Dropped())
		}
		return batch
	case <-time.After(5 * time.Second):
		t.Fatal("no batch arrived within 5s")
		return nil
	}
}

// The delivered batch and the submitter's reply are one backing array. This test exists to fail
// if someone "fixes" the aliasing with a defensive copy (the hot path must not copy), and its
// second half proves the aliasing is real by mutating through one alias and observing through
// the other, which is exactly why events are read-only after Apply.
func TestEventBatchesAliasTheReply(t *testing.T) {
	cell := fanCell(t)
	fanMarket(t, cell, fanTenant, "mkt_alias", "ALIAS-MKT")
	fanAccount(t, cell, fanTenant, "acc_alias")

	sub := &Sub{Tenant: fanTenant, Account: "acc_alias", AllMarkets: true, TenantStream: true}
	if err := cell.Subscribe(sub); err != nil {
		t.Fatalf("subscribe: %v", err)
	}

	reply := fanSubmit(t, cell, fanTenant, fanOrder("ord_alias", "acc_alias", "mkt_alias", engine.SideBuy, 50, 10))
	batch := receive(t, sub)
	if len(batch) != len(reply) || len(batch) == 0 {
		t.Fatalf("batch has %d events, reply has %d", len(batch), len(reply))
	}
	if &batch[0] != &reply[0] {
		t.Fatal("the subscriber received a copy: the fanout must hand out the reply's own backing array")
	}
	reply[0].Seq += 1_000_000
	if batch[0].Seq != reply[0].Seq {
		t.Fatal("mutating the reply did not show through the subscriber's batch: aliasing broke")
	}
}

// A subscriber that never reads must cost the engine nothing: submissions keep completing at
// full speed, and the sub is dropped (channel closed, Dropped true) instead of ever blocking
// Apply.
func TestBlockedSubscriberNeverDelaysApply(t *testing.T) {
	cell := fanCell(t)
	fanMarket(t, cell, fanTenant, "mkt_slow", "SLOW-MKT")
	fanAccount(t, cell, fanTenant, "acc_slow")

	sub := &Sub{
		Tenant: fanTenant, Account: "acc_slow", AllMarkets: true,
		C: make(chan []engine.Event, 1), // one batch of headroom, then it blocks
	}
	if err := cell.Subscribe(sub); err != nil {
		t.Fatalf("subscribe: %v", err)
	}

	// 50 commands against a buffer of 1: the drop must happen and nothing may stall. The
	// deadline is generous on purpose; a blocking send would hang until it.
	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := 0; i < 50; i++ {
			fanSubmit(t, cell, fanTenant,
				fanOrder(fmt.Sprintf("ord_slow_%d", i), "acc_slow", "mkt_slow", engine.SideBuy, int64(20+i), 1))
		}
	}()
	select {
	case <-done:
	case <-time.After(30 * time.Second):
		t.Fatal("submissions stalled behind a blocked subscriber")
	}

	// The channel must be closed by now (buffer 1, 50 batches) and marked dropped.
	for {
		if _, ok := <-sub.C; !ok {
			break
		}
	}
	if !sub.Dropped() {
		t.Fatal("a subscriber that overflowed its buffer was not marked dropped")
	}

	// Unsubscribing a dropped sub is a safe no-op.
	if err := cell.Unsubscribe(sub); err != nil {
		t.Fatalf("unsubscribe after drop: %v", err)
	}
}

// The adversarial suite, fanout edition: tenant isolation is structural, account isolation is
// checked per event, and a sub without an account sees no private event at all. Two tenants own
// the same symbol on purpose, the same trap the REST suite sets.
func TestFanoutTenantAndAccountIsolation(t *testing.T) {
	cell := fanCell(t)
	tenA, tenB := engine.TenantID("ten_iso_a"), engine.TenantID("ten_iso_b")
	fanMarket(t, cell, tenA, "mkt_iso_a", "SHARED-SYM")
	fanMarket(t, cell, tenB, "mkt_iso_b", "SHARED-SYM")

	subs := map[string]*Sub{
		"a_public": {Tenant: tenA, AllMarkets: true, TenantStream: true},
		"a_alice":  {Tenant: tenA, Account: "acc_alice", AllMarkets: true, TenantStream: true},
		"a_bob":    {Tenant: tenA, Account: "acc_bob", AllMarkets: true, TenantStream: true},
		"b_eve":    {Tenant: tenB, Account: "acc_eve", AllMarkets: true, TenantStream: true},
	}
	for name, s := range subs {
		if err := cell.Subscribe(s); err != nil {
			t.Fatalf("subscribe %s: %v", name, err)
		}
	}

	// Activity in both tenants: accounts, credits, then a cross between alice and bob in A and
	// a lone order from eve in B.
	fanAccount(t, cell, tenA, "acc_alice")
	fanAccount(t, cell, tenA, "acc_bob")
	fanAccount(t, cell, tenB, "acc_eve")
	fanSubmit(t, cell, tenA, fanOrder("ord_a1", "acc_alice", "mkt_iso_a", engine.SideBuy, 61, 10))
	fanSubmit(t, cell, tenA, fanOrder("ord_a2", "acc_bob", "mkt_iso_a", engine.SideSell, 61, 10))
	fanSubmit(t, cell, tenB, fanOrder("ord_b1", "acc_eve", "mkt_iso_b", engine.SideBuy, 61, 10))

	for name, s := range subs {
		if err := cell.Unsubscribe(s); err != nil {
			t.Fatalf("unsubscribe %s: %v", name, err)
		}
	}

	drain := func(s *Sub) []engine.Event {
		var out []engine.Event
		for batch := range s.C {
			out = append(out, batch...)
		}
		return out
	}

	for name, s := range subs {
		for _, ev := range drain(s) {
			if ev.Tenant != s.Tenant {
				t.Fatalf("%s received an event of tenant %s: %#v", name, ev.Tenant, ev)
			}
			owner, vis := eventVisibility(ev.Body)
			switch vis {
			case visInternal:
				t.Fatalf("%s received an internal event: %#v", name, ev)
			case visPrivate:
				if s.Account == "" {
					t.Fatalf("%s has no account and received a private event: %#v", name, ev)
				}
				if owner != s.Account {
					t.Fatalf("%s received %s's private event: %#v", name, owner, ev)
				}
			}
		}
	}
}

// The private streams are complete as well as isolated: alice's sub sees her whole story (her
// account creation, her credit, her fill) and none of bob's, from the same crossed pair of
// orders.
func TestFanoutPrivateStreamIsCompleteForItsAccount(t *testing.T) {
	cell := fanCell(t)
	fanMarket(t, cell, fanTenant, "mkt_priv", "PRIV-MKT")

	alice := &Sub{Tenant: fanTenant, Account: "acc_alice", AllMarkets: true, TenantStream: true}
	if err := cell.Subscribe(alice); err != nil {
		t.Fatalf("subscribe: %v", err)
	}

	fanAccount(t, cell, fanTenant, "acc_alice")
	fanAccount(t, cell, fanTenant, "acc_bob")
	fanSubmit(t, cell, fanTenant, fanOrder("ord_p1", "acc_alice", "mkt_priv", engine.SideBuy, 61, 10))
	fanSubmit(t, cell, fanTenant, fanOrder("ord_p2", "acc_bob", "mkt_priv", engine.SideSell, 61, 10))

	if err := cell.Unsubscribe(alice); err != nil {
		t.Fatalf("unsubscribe: %v", err)
	}

	saw := map[engine.EventKind]int{}
	for batch := range alice.C {
		for _, ev := range batch {
			if owner, vis := eventVisibility(ev.Body); vis == visPrivate && owner != "acc_alice" {
				t.Fatalf("alice received %s's private event: %#v", owner, ev)
			}
			saw[ev.Kind()]++
		}
	}
	for _, want := range []engine.EventKind{
		engine.EvAccountCreated, // hers, not bob's
		engine.EvBalanceChanged, // her credit and her fill's cash movements
		engine.EvOrderAccepted,  // her bid
		engine.EvFill,           // her side of the cross
		engine.EvTrade,          // public
		engine.EvBookDelta,      // public
	} {
		if saw[want] == 0 {
			t.Errorf("alice's stream is missing %s entirely: %v", want, saw)
		}
	}
	if saw[engine.EvAccountCreated] != 1 {
		t.Errorf("alice saw %d account creations, want exactly her own", saw[engine.EvAccountCreated])
	}
}

// The M2 anchor, proven at the seam: Subscribe registers and primes in one read closure, so the
// first batch a subscriber receives starts at exactly snapshot.seq + 1, however hard concurrent
// writers are hammering the market. Run under -race this is also the proof that the routing
// table needs no mutex.
func TestSubscribeSnapshotAnchorUnderParallelWriters(t *testing.T) {
	cell := fanCell(t)
	fanMarket(t, cell, fanTenant, "mkt_anchor", "ANCHOR-MKT")
	const writers = 4
	for w := 0; w < writers; w++ {
		fanAccount(t, cell, fanTenant, engine.AccountID(fmt.Sprintf("acc_w%d", w)))
	}

	stop := make(chan struct{})
	var wg sync.WaitGroup
	var ordinal atomic.Int64
	for w := 0; w < writers; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			acc := engine.AccountID(fmt.Sprintf("acc_w%d", w))
			for i := 0; ; i++ {
				select {
				case <-stop:
					return
				default:
				}
				side := engine.SideBuy
				if (w+i)%2 == 0 {
					side = engine.SideSell
				}
				n := ordinal.Add(1)
				_, _ = cell.Submit(context.Background(), engine.Command{
					Tenant: fanTenant,
					Body: fanOrder(fmt.Sprintf("ord_w%d_%d", w, n), acc, "mkt_anchor",
						side, int64(40+(w*7+i*13)%21), int64(1+(w+i)%20)),
				})
			}
		}(w)
	}

	// 100 subscribe cycles against the flood. A firehose sub receives batches unfiltered, so
	// the first event of the first batch must be the seq right after the anchored snapshot,
	// which the registration shares a position on the stream with (SubscribeAnchored).
	for round := 0; round < 100; round++ {
		sub := &Sub{Firehose: true, C: make(chan []engine.Event, 4096)}
		anchored, err := cell.SubscribeAnchored(sub, FeedAnchorReq{Tenant: fanTenant, Refs: []string{"mkt_anchor"}})
		if err != nil {
			t.Fatalf("round %d: subscribe: %v", round, err)
		}
		if len(anchored.Markets) != 1 {
			t.Fatalf("round %d: the anchor resolved %d markets, want 1", round, len(anchored.Markets))
		}
		snapSeq := anchored.Markets[0].Seq

		batch := receive(t, sub)
		if got := batch[0].Seq; got != snapSeq+1 {
			t.Fatalf("round %d: snapshot primed at seq %d, first delivered event is seq %d, want %d",
				round, snapSeq, got, snapSeq+1)
		}
		if err := cell.Unsubscribe(sub); err != nil {
			t.Fatalf("round %d: unsubscribe: %v", round, err)
		}
	}

	close(stop)
	wg.Wait()
}

// Market-scoped subscriptions route by market: a sub following market X receives nothing from
// market Y, and the markets list is honoured exactly.
func TestFanoutRoutesByMarket(t *testing.T) {
	cell := fanCell(t)
	fanMarket(t, cell, fanTenant, "mkt_x", "MKT-X")
	fanMarket(t, cell, fanTenant, "mkt_y", "MKT-Y")
	fanAccount(t, cell, fanTenant, "acc_r")

	subX := &Sub{Tenant: fanTenant, Markets: []engine.MarketID{"mkt_x"}}
	if err := cell.Subscribe(subX); err != nil {
		t.Fatalf("subscribe: %v", err)
	}

	fanSubmit(t, cell, fanTenant, fanOrder("ord_x", "acc_r", "mkt_x", engine.SideBuy, 50, 5))
	fanSubmit(t, cell, fanTenant, fanOrder("ord_y", "acc_r", "mkt_y", engine.SideBuy, 50, 5))

	if err := cell.Unsubscribe(subX); err != nil {
		t.Fatalf("unsubscribe: %v", err)
	}
	for batch := range subX.C {
		for _, ev := range batch {
			if ev.Market != "mkt_x" {
				t.Fatalf("a market-scoped sub received market %q: %#v", ev.Market, ev)
			}
		}
	}
}
