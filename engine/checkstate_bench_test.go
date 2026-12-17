package engine

import (
	"fmt"
	"io"
	"testing"
)

// What the production invariant check costs, measured against the thing it stands next to.
//
// The whole design of the snapshot time proof rests on one claim: encoding a snapshot already
// walks the entire state on the engine goroutine, so a second walk there is a fraction of an
// operation the cell already pays for, and it never touches the ack path. That claim is only worth
// anything measured, so this benchmark measures both halves over the same state.
//
// The state is the measured tenant profile from KNOWN-ISSUES 2 (10,000 accounts, 20 markets,
// 5,000 resting orders), because a cost that is only ever measured on a toy is not a cost anyone
// can plan around.

func benchState(tb testing.TB, accounts, markets, ordersPerMarket int) *State {
	tb.Helper()
	s := NewState()
	n := int64(0)
	apply := func(body CommandBody) {
		n++
		if _, err := s.Apply(cmd(tenant, CommandID(fmt.Sprintf("req_%d", n)), n, body)); err != nil {
			tb.Fatalf("%T: %v", body, err)
		}
	}
	for i := 0; i < markets; i++ {
		m := quickstartMarket()
		m.Market = MarketID(fmt.Sprintf("mkt_%04d", i))
		m.Symbol = fmt.Sprintf("BENCH-%04d", i)
		apply(m)
	}
	for i := 0; i < accounts; i++ {
		a := AccountID(fmt.Sprintf("acc_%06d", i))
		apply(CreateAccount{Account: a, Reference: string(a)})
		apply(Credit{Account: a, Currency: usdc, Amount: 1 << 34})
	}
	// Resting orders spread over accounts, markets and price levels: the level count is the cost
	// driver KNOWN-ISSUES 12 names, so a benchmark that piled everything onto one level would
	// flatter the walk.
	for i := 0; i < markets; i++ {
		mkt := MarketID(fmt.Sprintf("mkt_%04d", i))
		for j := 0; j < ordersPerMarket; j++ {
			apply(PlaceOrder{
				Order:   OrderID(fmt.Sprintf("ord_%04d_%06d", i, j)),
				Account: AccountID(fmt.Sprintf("acc_%06d", j%accounts)),
				Market:  mkt, Side: SideBuy, OrderTp: OrderTypeLimit, TIF: TIFGTC,
				Price: Price(1 + j%60), Qty: 1,
			})
		}
	}
	return s
}

func benchProfileState(tb testing.TB) *State { return benchState(tb, 10000, 20, 250) }

func BenchmarkCheckState(b *testing.B) {
	s := benchProfileState(b)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if err := CheckState(s); err != nil {
			b.Fatalf("proof failed on a state the engine built itself: %v", err)
		}
	}
}

// The comparison that justifies the placement: the encode this proof runs beside, over the same
// state, on the same goroutine.
func BenchmarkSnapshotEncode(b *testing.B) {
	s := benchProfileState(b)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if err := s.Snapshot(io.Discard, uint64(i)); err != nil {
			b.Fatalf("encode: %v", err)
		}
	}
}

// The proof must stay correct at size, not just fast: a checker that silently gave up on a big
// state would be worse than none, because the metric would keep reporting clean runs.
func TestCheckStateOnAProfileSizedState(t *testing.T) {
	if testing.Short() {
		t.Skip("builds a 10,000 account state")
	}
	if InvariantChecksEnabled {
		// A debug build proves the whole ledger after every one of the ~45,000 commands this
		// fixture applies, which is quadratic and turns a 40ms test into a ten minute one. The
		// thing under test here is the release path anyway: how the proof behaves at size when
		// it runs once per snapshot instead of once per command.
		t.Skip("the fixture is quadratic under the per command check; this covers the release path")
	}
	s := benchProfileState(t)
	if err := CheckState(s); err != nil {
		t.Fatalf("a profile sized state failed its own proof: %v", err)
	}
	// And it still catches a corruption buried in all of it.
	if err := s.ledger.Credit(tenant, EscrowAccount("mkt_0007"), usdc, -3); err != nil {
		t.Fatalf("staging the corruption: %v", err)
	}
	if err := CheckState(s); err == nil {
		t.Fatalf("a corruption hidden in a large state passed the proof")
	}
}
