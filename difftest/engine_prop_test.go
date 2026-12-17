package difftest

import (
	"fmt"
	"testing"

	"pgregory.net/rapid"

	"github.com/clobberhq/clobber/engine"
	"github.com/clobberhq/clobber/errors"
)

// Property tests over the engine's own command surface. The ledger property tests prove the
// foundation; these prove the thing built on it, driving random but legal command sequences and
// checking the M0 gate's properties after every single command:
//
//   - every ledger invariant, escrow collateralisation included
//   - the book stays sorted and, at rest, uncrossed
//   - terminal order states are immutable
//   - each market's event sequence increases by exactly one, with no gaps and no repeats
//
// Anything a command rejects must leave no trace, which the ledger invariants and the sequence
// check catch together: a burnt sequence number would show up as a gap.

const (
	propTenant   = engine.TenantID("env_prop")
	propCurrency = engine.CurrencyCode("USDC")
	propMarket   = engine.MarketID("mkt_prop")
	// A binary market on a two decimal currency: tick 0.01, lot 1, one contract worth 1.00.
	propContractValue = engine.Price(100)
)

var propAccounts = []engine.AccountID{"acc_1", "acc_2", "acc_3"}

// engineFixture is a state with one open binary market and three funded accounts.
type engineFixture struct {
	state   *engine.State
	seq     map[engine.MarketID]uint64
	orders  []engine.OrderID
	nextCmd int
	// terminal remembers what a terminal order looked like the first time it was seen
	// terminal, so any later change to it is caught.
	terminal map[engine.OrderID]string
	// chain is the balances stream replayed the way a feed client applies frames: every
	// BalanceChanged's triple must extend the previous one for its account and currency by
	// exactly its own deltas, and at any stop point the chain equals the ledger.
	chain map[engine.BalanceKey]engine.Balance
}

func newEngineFixture(t require) *engineFixture {
	f := &engineFixture{
		state:    engine.NewState(),
		seq:      map[engine.MarketID]uint64{},
		terminal: map[engine.OrderID]string{},
		chain:    map[engine.BalanceKey]engine.Balance{},
	}
	// Unmetered, applied straight to the state rather than through apply, which checks the book
	// after every command and there is no market yet. This property test is about matching and
	// conservation; admission caps have their own tests, and leaving the defaults on would mean a
	// long enough run failing for a reason that is not what this test is looking at.
	if _, err := f.state.Apply(engine.Command{Tenant: propTenant, ID: "req_limits", IssuedAt: 1,
		Body: engine.SetLimits{Limits: engine.Limits{}}}); err != nil {
		t.Fatalf("set limits: %v", err)
	}
	f.apply(t, engine.CreateMarket{
		Market: propMarket, Symbol: "PROP-MARKET", MarketKd: engine.MarketKindBinary,
		Status: engine.MarketStatusOpen, SettlementCurrency: propCurrency,
		TickSize: 1, LotSize: 1, QtyScale: 0, MinPrice: 0, MaxPrice: propContractValue,
		MakerFeeBps: -5, TakerFeeBps: 20,
	})
	for _, a := range propAccounts {
		f.apply(t, engine.CreateAccount{Account: a, Reference: string(a)})
		f.apply(t, engine.Credit{Account: a, Currency: propCurrency, Amount: 10_000_000})
	}
	return f
}

// require is the slice of *testing.T and *rapid.T this fixture needs.
type require interface {
	Fatalf(format string, args ...any)
	Helper()
}

// apply runs one command and checks every property that must hold afterwards.
func (f *engineFixture) apply(t require, body engine.CommandBody) error {
	t.Helper()
	f.nextCmd++
	events, err := f.state.Apply(engine.Command{
		Tenant:   propTenant,
		ID:       engine.CommandID(fmt.Sprintf("req_%d", f.nextCmd)),
		IssuedAt: int64(f.nextCmd) * 1_000_000,
		Body:     body,
	})
	if err != nil {
		// Every refusal must be a catalog code. An uncategorised error reaching a caller is a
		// bug even when the refusal itself is correct.
		if errors.CodeOf(err) == "" {
			t.Fatalf("%T was refused with an uncategorised error: %v", body, err)
		}
	}

	f.checkSequences(t, events)
	f.checkBalanceChain(t, events)
	f.checkInvariants(t, body)
	f.checkBook(t)
	f.checkTerminalOrdersFrozen(t)
	return err
}

// checkBalanceChain replays the command's balance events as assignments: each frame's triple
// must equal the previous triple plus its own deltas, per account and currency, and the running
// chain must always agree with the ledger for every key it has seen. This is the property the
// feed's balances channel and the ledger endpoint both stand on.
func (f *engineFixture) checkBalanceChain(t require, events []engine.Event) {
	t.Helper()
	for _, ev := range events {
		b, ok := ev.Body.(engine.BalanceChanged)
		if !ok {
			continue
		}
		if !b.Asset.IsCurrency() {
			t.Fatalf("a contract asset reached the balances stream: %+v", b)
		}
		k := engine.BalanceKey{Tenant: ev.Tenant, Account: b.Account, Asset: b.Asset}
		prev := f.chain[k]
		if prev.Total+b.TotalDelta != b.Total || prev.Held+b.HeldDelta != b.Held {
			t.Fatalf("balance chain broke for %s on %s: prev (%d, %d) + deltas (%d, %d) != frame (%d, %d)",
				b.Account, b.Reason, prev.Total, prev.Held, b.TotalDelta, b.HeldDelta, b.Total, b.Held)
		}
		f.chain[k] = engine.Balance{Total: b.Total, Held: b.Held}
	}
	for k, want := range f.chain {
		if got := f.state.Ledger().Balance(k.Tenant, k.Account, k.Asset); got != want {
			t.Fatalf("the stream says %s holds (%d, %d) of %s, the ledger says (%d, %d)",
				k.Account, want.Total, want.Held, k.Asset, got.Total, got.Held)
		}
	}
}

func (f *engineFixture) checkInvariants(t require, body engine.CommandBody) {
	t.Helper()
	if err := engine.CheckInvariants(f.state.Ledger(), f.state); err != nil {
		t.Fatalf("after %T: %v", body, err)
	}
}

// checkSequences enforces the contract's promise: per market, monotonically increasing, no gaps.
func (f *engineFixture) checkSequences(t require, events []engine.Event) {
	t.Helper()
	for _, e := range events {
		if e.Market == "" {
			continue // tenant scoped events have their own stream
		}
		want := f.seq[e.Market] + 1
		if e.Seq != want {
			t.Fatalf("market %s emitted seq %d, want %d: the feed promises no gaps", e.Market, e.Seq, want)
		}
		f.seq[e.Market] = e.Seq
	}
}

func (f *engineFixture) checkBook(t require) {
	t.Helper()
	m, ok := f.state.Market(propTenant, propMarket)
	if !ok {
		t.Fatalf("the market vanished")
		return
	}
	book := m.Book()

	// At rest the book is never crossed: if it is, matching stopped early and someone is
	// holding an order that should have traded.
	if book.Crossed() {
		bids, asks := book.Depth(1)
		t.Fatalf("book left crossed: best bid %v, best ask %v", bids, asks)
	}

	bids, asks := book.Depth(0)
	for i := 1; i < len(bids); i++ {
		if bids[i].Price >= bids[i-1].Price {
			t.Fatalf("bids out of order at %d: %v", i, bids)
		}
	}
	for i := 1; i < len(asks); i++ {
		if asks[i].Price <= asks[i-1].Price {
			t.Fatalf("asks out of order at %d: %v", i, asks)
		}
	}
	for _, lvl := range append(append([]engine.Level{}, bids...), asks...) {
		if lvl.Size <= 0 {
			t.Fatalf("a resting level has size %d: empty levels must be removed", lvl.Size)
		}
	}

	// Level sizes have to equal what is actually resting there, or a snapshot would lie to
	// every client that builds a book from it.
	total := map[engine.Price]engine.Qty{}
	for _, o := range book.Orders() {
		total[o.Price] += o.Remaining()
		if !o.IsResting() {
			t.Fatalf("order %s is on the book with status %s", o.ID, o.Status)
		}
		// Nothing that must not rest is resting. An ioc or fok order takes what is there and
		// goes; a market order has no price of its own to rest at.
		if o.TIF == engine.TIFIOC || o.TIF == engine.TIFFOK {
			t.Fatalf("order %s rested on the book with time in force %s", o.ID, o.TIF)
		}
		if o.Type == engine.OrderTypeMarket {
			t.Fatalf("market order %s rested on the book", o.ID)
		}
	}
	for _, lvl := range append(append([]engine.Level{}, bids...), asks...) {
		if total[lvl.Price] != lvl.Size {
			t.Fatalf("level %d reports size %d but holds %d", lvl.Price, lvl.Size, total[lvl.Price])
		}
	}
}

// checkTerminalOrdersFrozen enforces that a terminal order never changes again, which is one of
// the properties the M0 gate names.
func (f *engineFixture) checkTerminalOrdersFrozen(t require) {
	t.Helper()
	for _, id := range f.orders {
		o, ok := f.state.Order(propTenant, id)
		if !ok {
			continue
		}
		if !o.Status.Terminal() {
			continue
		}
		snapshot := fmt.Sprintf("%s|%d|%d|%d|%d|%d", o.Status, o.Filled, o.Cancelled,
			o.FeesPaid, o.NotionalFilled, o.Remaining())
		if before, seen := f.terminal[id]; seen && before != snapshot {
			t.Fatalf("terminal order %s changed: %s became %s", id, before, snapshot)
		} else if !seen {
			f.terminal[id] = snapshot
		}
		// A terminal order holds nothing: its collateral went back or was spent.
		if o.HeldCash != 0 || o.HeldPosition != 0 {
			t.Fatalf("terminal order %s still holds cash %d position %d", id, o.HeldCash, o.HeldPosition)
		}
	}
}

func TestPropEngineHoldsTogether(t *testing.T) {
	rapid.Check(t, propEngineBody)
}

// propEngineBody is the property itself, named so that difftest/regression_test.go can re-run it
// under the exact seeds that once found bugs. A property test with a fresh seed goes looking
// somewhere new every time; a pinned seed is what stops a fixed bug from coming back quietly.
func propEngineBody(t *rapid.T) {
	{
		f := newEngineFixture(t)

		t.Repeat(map[string]func(*rapid.T){
			"place": func(t *rapid.T) {
				id := engine.OrderID(fmt.Sprintf("ord_%d", f.nextCmd))
				side := engine.SideBuy
				if rapid.Bool().Draw(t, "sell") {
					side = engine.SideSell
				}
				stp := rapid.SampledFrom([]engine.SelfTradePrevention{
					engine.STPCancelMaker, engine.STPCancelTaker, engine.STPDecrement,
				}).Draw(t, "stp")
				tif := rapid.SampledFrom([]engine.TimeInForce{
					engine.TIFGTC, engine.TIFIOC, engine.TIFFOK, engine.TIFDay,
				}).Draw(t, "tif")

				order := engine.PlaceOrder{
					Order:   id,
					Account: rapid.SampledFrom(propAccounts).Draw(t, "account"),
					Market:  propMarket,
					Side:    side,
					OrderTp: engine.OrderTypeLimit,
					TIF:     tif,
					// A narrow band around the middle so orders actually meet each other.
					Price: engine.Price(rapid.Int64Range(40, 70).Draw(t, "price")),
					Qty:   engine.Qty(rapid.Int64Range(1, 500).Draw(t, "qty")),
					STP:   stp,
				}
				// The modifiers, each with its own refusal rules the engine must judge: an
				// illegal combination refusing with a catalog code is as much the property as
				// a legal one trading.
				if tif == engine.TIFGTC && rapid.IntRange(0, 4).Draw(t, "expiring") == 0 {
					// The fixture clock is nextCmd milliseconds; a short horizon makes some
					// expiries actually arrive inside the run.
					horizon := rapid.Int64Range(1, 60).Draw(t, "horizon")
					order.ExpiresAt = int64(f.nextCmd+1)*1_000_000 + horizon*1_000_000
				}
				if rapid.IntRange(0, 5).Draw(t, "post_only") == 0 {
					order.PostOnly = true
				}
				if rapid.IntRange(0, 5).Draw(t, "reduce_only") == 0 {
					order.ReduceOnly = true
				}
				// A market order carries no price and sweeps whatever is there.
				if rapid.IntRange(0, 3).Draw(t, "market") == 0 {
					order.OrderTp = engine.OrderTypeMarket
					order.Price = 0
					if rapid.Bool().Draw(t, "capped") {
						order.MaxSlippageBps = int32(rapid.Int64Range(1, 500).Draw(t, "bps"))
					}
				}

				f.orders = append(f.orders, id)
				_ = f.apply(t, order)
			},
			"tick": func(t *rapid.T) {
				_ = f.apply(t, engine.Tick{})
			},
			"cancel_all": func(t *rapid.T) {
				body := engine.CancelAll{Account: rapid.SampledFrom(propAccounts).Draw(t, "account")}
				if rapid.Bool().Draw(t, "scoped") {
					body.Market = propMarket
				}
				_ = f.apply(t, body)
			},
			"closes_at": func(t *rapid.T) {
				// Sometimes in the near future, sometimes already due (legal on update: it
				// means close at the next tick), sometimes cleared.
				var closesAt int64
				switch rapid.IntRange(0, 2).Draw(t, "shape") {
				case 0:
					closesAt = int64(f.nextCmd)*1_000_000 + rapid.Int64Range(1, 80).Draw(t, "ahead")*1_000_000
				case 1:
					closesAt = int64(f.nextCmd) * 1_000_000
				}
				_ = f.apply(t, engine.UpdateMarket{Market: propMarket, ClosesAt: &closesAt})
			},
			"cancel": func(t *rapid.T) {
				if len(f.orders) == 0 {
					return
				}
				id := rapid.SampledFrom(f.orders).Draw(t, "order")
				o, ok := f.state.Order(propTenant, id)
				if !ok {
					return
				}
				_ = f.apply(t, engine.CancelOrder{Order: id, Account: o.Account})
			},
			"credit": func(t *rapid.T) {
				_ = f.apply(t, engine.Credit{
					Account:  rapid.SampledFrom(propAccounts).Draw(t, "account"),
					Currency: propCurrency,
					Amount:   engine.Amount(rapid.Int64Range(-5000, 5000).Draw(t, "amount")),
				})
			},
			"halt and resume": func(t *rapid.T) {
				status := engine.MarketStatusHalted
				if rapid.Bool().Draw(t, "resume") {
					status = engine.MarketStatusOpen
				}
				_ = f.apply(t, engine.UpdateMarket{Market: propMarket, Status: &status})
			},
		})

		// Whatever happened, cancelling everything must return every hold: no order can strand
		// collateral behind it.
		status := engine.MarketStatusOpen
		_ = f.apply(t, engine.UpdateMarket{Market: propMarket, Status: &status})
		for _, id := range f.orders {
			o, ok := f.state.Order(propTenant, id)
			if !ok || o.Status.Terminal() {
				continue
			}
			_ = f.apply(t, engine.CancelOrder{Order: id, Account: o.Account})
		}
		for _, a := range propAccounts {
			if held := f.state.Ledger().Balance(propTenant, a, engine.Cash(propCurrency)).Held; held != 0 {
				t.Fatalf("account %s still holds %d after every order was cancelled", a, held)
			}
		}

		// And then it settles. Whatever the outcome, escrow has to drain to exactly zero and
		// every position has to be burned: a market that keeps a single minor unit after
		// settlement is a market whose payouts did not add up.
		outcome := rapid.SampledFrom([]engine.OutcomeKind{
			engine.OutcomeYes, engine.OutcomeNo, engine.OutcomeVoid,
		}).Draw(t, "outcome")
		err := f.apply(t, engine.ResolveMarket{
			Market: propMarket, Outcome: engine.Outcome{Kind: outcome}, CancelResting: true,
		})
		if err != nil {
			// The one refusal settlement is allowed: a void that cannot claw back profit
			// somebody has already spent. It must leave the market open and untouched.
			if errors.CodeOf(err) != errors.CodeInsufficientBalance || outcome != engine.OutcomeVoid {
				t.Fatalf("resolve %s was refused: %v", outcome, err)
			}
			return
		}

		m, _ := f.state.Market(propTenant, propMarket)
		if m.Status != engine.MarketStatusSettled {
			t.Fatalf("market is %s after resolution, want settled", m.Status)
		}
		escrow := f.state.Ledger().Balance(propTenant, m.EscrowAccount(), engine.Cash(propCurrency))
		if escrow.Total != 0 || escrow.Held != 0 {
			t.Fatalf("escrow after settlement = %+v, want empty", escrow)
		}
		for _, a := range propAccounts {
			if pos := f.state.Ledger().Balance(propTenant, a, engine.Contract(propMarket)); !pos.IsZero() {
				t.Fatalf("account %s still holds %+v after settlement", a, pos)
			}
		}
		// A void puts the fee account back where it started too, since it reverses fees.
		if outcome == engine.OutcomeVoid {
			if fees := f.state.Ledger().Balance(propTenant, engine.SystemFees, engine.Cash(propCurrency)).Total; fees != 0 {
				t.Fatalf("fee account = %d after a void, want 0", fees)
			}
		}
	}
}
