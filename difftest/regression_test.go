package difftest

import (
	"bytes"
	"flag"
	"fmt"
	"strconv"
	"testing"

	"pgregory.net/rapid"

	"github.com/clobberhq/clobber/difftest/naive"
	"github.com/clobberhq/clobber/engine"
	"github.com/clobberhq/clobber/errors"
)

// Every bug this project has found, frozen so it cannot come back quietly.
//
// CLAUDE.md asks for this from the first line of the testing philosophy: "Every bug found by
// difftest or fuzzing becomes a frozen regression case with its seed." It is worth being pedantic
// about what a seed can and cannot buy, because this file spent a while claiming more than it
// delivered.
//
// A pinned seed is not a reproducer. A rapid seed pins a bitstream, not a test case: the generator
// is what turns bits into commands, so the moment the generator changes, the same bits decode into
// a different sequence and the seed stops producing the failure it was recorded against. That is
// not a remote risk, it is the ordinary course of the project. The generator in naive_prop_test.go
// was widened on 2026-08-02 to keep more orders resting, and every recorded fail file went stale
// the same day. A reproducer that breaks whenever somebody touches the generator breaks exactly
// when it is most needed.
//
// Measured, on the same day, by reintroducing each of the six defects by hand and running the six
// seeds against it: not one of the three engine seeds reproduces the bug it was recorded for. Seed
// 11720103794541487110 was recorded against the fee headroom bug, and with that bug back in place
// all six seeds pass, while the unseeded generator needs about 1,300 checks to find it again. The
// seeds are still worth their half second, because the three recorded against the oracle
// comparison caught four of the six injections, two of them within ten checks. They are worth
// nothing as reproducers.
//
// So every bug below is written out as a scenario: the literal commands, in order, and the
// assertion that states the rule. A written sequence is invariant under generator changes, and it
// is the part that actually freezes the bug.
//
// The seeds are kept, and are now genuinely applied rather than decorative (see withRapidSeed).
// Not as reproducers, but for two reasons. A seeded run of today's generator is a cheap second net
// over the same corner of the space. And the two halves can disagree: a seed failing while its
// scenario passes means the bug has a second shape the scenario does not state, which is worth
// being told about rather than averaged away.
//
// Two of the six are defects in the reference engine in difftest/naive rather than in the real one,
// so their scenarios drive both engines and compare, the way the differential harness does.
//
// The scenario cases for bugs already covered by a unit test next to the code are not duplicated
// here; the list below says where each one lives.

// TestRegressionSeeds re-runs the property generators under the seeds that once found bugs. This is
// the second net, not the frozen case: what it exercises is the generator as it stands today, so
// the corner it visits is only as close to the original as the generator has stayed still. The
// frozen case is the scenario each entry names.
func TestRegressionSeeds(t *testing.T) {
	// Each entry: the seed, what it found, and the scenario that freezes it. The sentence is so
	// that whoever sees this fail in two years knows what they broke; the scenario name is where
	// to look first when they do.
	cases := []struct {
		seed   uint64
		found  string
		frozen string
		run    func(*rapid.T)
	}{
		{
			seed:   11720103794541487110,
			found:  "a fully filled order kept a minor unit of its fee headroom on hold forever",
			frozen: "TestRegressionAFilledOrderGivesUpItsFeeHeadroom",
			run:    propEngineBody,
		},
		{
			seed:   15575629132278963479,
			found:  "a short sell delivered contracts another of the same account's orders had reserved, draining escrow",
			frozen: "TestRegressionAShortCannotDeliverAnotherOrdersContracts",
			run:    propEngineBody,
		},
		{
			seed:   10555793442620925950,
			found:  "the first fix for the above was itself wrong: it compared only the short part of an order, but the covered part also lowers the position when it delivers",
			frozen: "TestRegressionTheStrandingRuleCountsTheWholeOrder",
			run:    propEngineBody,
		},
		{
			seed:   16338657527536487518,
			found:  "the reference engine let a self trade through where the real engine refuses it under cancel_taker",
			frozen: "TestRegressionTheOracleRefusesASelfTradeUnderCancelTaker",
			run:    propNaiveBody,
		},
		{
			seed:   9078366206426917424,
			found:  "the reference engine leaked holds, which is why its holds became a pure function of the resting orders",
			frozen: "TestRegressionTheOracleKeepsNoHoldAfterAFill",
			run:    propNaiveBody,
		},
		{
			seed:   7915485449709792922,
			found:  "a sell's covered quantity is fixed when the order is placed, not recomputed later: buying contracts afterwards does not turn a resting short into a covered sell",
			frozen: "TestRegressionCoverIsDecidedWhenTheSellIsPlaced",
			run:    propNaiveBody,
		},
	}

	for _, c := range cases {
		t.Run(fmt.Sprint(c.seed), func(t *testing.T) {
			t.Logf("this seed found: %s", c.found)
			t.Logf("frozen as: %s", c.frozen)
			defer withRapidSeed(c.seed)()
			rapid.Check(t, c.run)
		})
	}
}

// withRapidSeed pins rapid's PRNG seed for the next check and returns the call that puts the
// previous value back.
//
// rapid reads its seed from the -rapid.seed flag at the moment Check is called, and takes no seed
// argument, so setting the flag is the only way a test can apply a recorded seed from inside the
// process. Before this existed the seed field in the table above was decorative: every case ran a
// hundred fresh random ones. Nothing here runs in parallel, which is what makes writing a global
// flag safe.
func withRapidSeed(seed uint64) func() {
	f := flag.Lookup("rapid.seed")
	if f == nil {
		panic("regression: rapid.seed flag is gone, so recorded seeds are not being applied")
	}
	before := f.Value.String()
	if err := f.Value.Set(strconv.FormatUint(seed, 10)); err != nil {
		panic("regression: setting rapid.seed: " + err.Error())
	}
	return func() { _ = f.Value.Set(before) }
}

// The scenario regressions. These have an exact shape, so they are written out: a named test that
// fails in one line beats a seed that fails in twenty commands.

// A fully filled order kept a minor unit of its fee headroom on hold forever. Found by the engine
// property test under seed 11720103794541487110.
//
// The reservation taken for the whole order and the reservations given back fill by fill cannot
// agree to the last minor unit: the headroom is a rounded fraction of the notional, and the
// rounding of the parts is not the rounding of the sum. A maker is only ever released fill by fill,
// so whatever the slices did not cover stayed locked behind an order that no longer exists.
func TestRegressionAFilledOrderGivesUpItsFeeHeadroom(t *testing.T) {
	// Fees have to be on for there to be any headroom at all: at zero bps there is nothing to
	// round and nothing to strand.
	f := newRegressionFixtureCharging(t, -5, 20)

	// Eight at 0.50 rests. Notional 400, headroom 400 at 20 bps rounds to 1, so 401 on hold.
	f.must(engine.PlaceOrder{
		Order: "maker", Account: "acc_1", Market: propMarket, Side: engine.SideBuy,
		OrderTp: engine.OrderTypeLimit, TIF: engine.TIFGTC, Price: 50, Qty: 8,
	})

	// Two sells of four take it in halves. Each half releases its 200 of notional plus 200 at
	// 20 bps, which rounds to nothing, so the slices give back 400 of the 401 and the last unit
	// comes back only because a finished order gives up everything it still holds.
	for i := 0; i < 2; i++ {
		f.must(engine.PlaceOrder{
			Order:   engine.OrderID(fmt.Sprintf("taker_%d", i)),
			Account: "acc_2", Market: propMarket, Side: engine.SideSell,
			OrderTp: engine.OrderTypeLimit, TIF: engine.TIFGTC, Price: 50, Qty: 4,
		})
	}

	o, _ := f.state.Order(propTenant, "maker")
	if o.Filled != 8 {
		t.Fatalf("the maker filled %d of 8, so the shape of this scenario has changed", o.Filled)
	}
	if o.HeldCash != 0 {
		t.Errorf("a fully filled order still holds %d of cash", o.HeldCash)
	}
	if held := f.state.Ledger().Balance(propTenant, "acc_1", engine.Cash(propCurrency)).Held; held != 0 {
		t.Errorf("account acc_1 still has %d reserved with nothing of its resting", held)
	}
}

// A short sell delivered contracts another of the same account's orders had reserved, draining
// escrow. Found by the engine property test under seed 15575629132278963479.
//
// One account, two sells. The first is covered and reserves the contract it owns. The second is
// short, because the first one has already reserved everything there is, and a short promises to
// deliver a contract the account does not have. Whichever fills first, the position falls by one
// and the other order is left holding a contract that is no longer there: escrow mints collateral
// against a position that two orders each believe is theirs.
//
// The rule the fix states, and this scenario states with it: what a sell may cover is what the
// account owns less what its resting orders have reserved less what it has already promised to
// deliver short.
func TestRegressionAShortCannotDeliverAnotherOrdersContracts(t *testing.T) {
	f := newRegressionFixture(t)

	// acc_3 buys one contract from acc_1, so it owns exactly one.
	f.trade("acc_1", "acc_3", 40, 1)
	if got := f.position("acc_3"); got != 1 {
		t.Fatalf("acc_3 holds %d contracts, want 1", got)
	}

	// A covered sell reserves that one contract.
	f.must(engine.PlaceOrder{
		Order: "covered", Account: "acc_3", Market: propMarket, Side: engine.SideSell,
		OrderTp: engine.OrderTypeLimit, TIF: engine.TIFGTC, Price: 41, Qty: 1,
	})

	// And a second sell, which can only be a short, has to be refused: nothing is left to cover
	// it, and letting it rest means the first one to deliver strands the other.
	_, err := f.state.Apply(engine.Command{
		Tenant: propTenant, ID: "req_short", IssuedAt: 1000,
		Body: engine.PlaceOrder{
			Order: "short", Account: "acc_3", Market: propMarket, Side: engine.SideSell,
			OrderTp: engine.OrderTypeLimit, TIF: engine.TIFGTC, Price: 40, Qty: 1,
		},
	})
	if err == nil {
		t.Fatal("a short was allowed to promise away a contract another resting order had reserved")
	}
	if got := errors.CodeOf(err); got != errors.CodeInsufficientBalance {
		t.Errorf("refused with code %q, want %q", got, errors.CodeInsufficientBalance)
	}

	// And the covered sell still works, which is the other half of the rule: the refusal is about
	// the second order, not about the account.
	f.must(engine.PlaceOrder{
		Order: "buyer", Account: "acc_1", Market: propMarket, Side: engine.SideBuy,
		OrderTp: engine.OrderTypeLimit, TIF: engine.TIFGTC, Price: 41, Qty: 1,
	})
	if got := f.position("acc_3"); got != 0 {
		t.Errorf("acc_3 holds %d contracts after delivering its only one, want 0", got)
	}
	if err := engine.CheckInvariants(f.state.Ledger(), f.state); err != nil {
		t.Errorf("invariants broken: %v", err)
	}
}

// The first fix for the bug above was itself wrong, and the property test rejected it too, under
// seed 10555793442620925950. It compared only the short part of the incoming order against what the
// account had left, but the covered part lowers the position when it delivers just as surely, and
// it releases only its own reservation.
//
// Two contracts owned, one of them reserved by a resting sell, and a new sell for two: one covered,
// one short. Counting only the short part says there is room. Counting the whole order says there
// is not, and the whole order is what will be delivered.
func TestRegressionTheStrandingRuleCountsTheWholeOrder(t *testing.T) {
	f := newRegressionFixture(t)

	// acc_3 buys two contracts.
	f.trade("acc_1", "acc_3", 40, 2)
	if got := f.position("acc_3"); got != 2 {
		t.Fatalf("acc_3 holds %d contracts, want 2", got)
	}

	// A covered sell for one reserves one of them, leaving one free.
	f.must(engine.PlaceOrder{
		Order: "covered", Account: "acc_3", Market: propMarket, Side: engine.SideSell,
		OrderTp: engine.OrderTypeLimit, TIF: engine.TIFGTC, Price: 60, Qty: 1,
	})

	// A sell for two is one covered and one short. The short part alone would fit in the one free
	// contract, which is what the wrong check asked; the order as a whole does not, because both
	// of its units take the position down and only its own reservation comes back with them.
	_, err := f.state.Apply(engine.Command{
		Tenant: propTenant, ID: "req_mixed", IssuedAt: 1000,
		Body: engine.PlaceOrder{
			Order: "mixed", Account: "acc_3", Market: propMarket, Side: engine.SideSell,
			OrderTp: engine.OrderTypeLimit, TIF: engine.TIFGTC, Price: 50, Qty: 2,
		},
	})
	if err == nil {
		t.Fatal("a part covered, part short sell was allowed to strand a resting order's contract")
	}
	if got := errors.CodeOf(err); got != errors.CodeInsufficientBalance {
		t.Errorf("refused with code %q, want %q", got, errors.CodeInsufficientBalance)
	}

	// The way through, which the refusal message names: one order for the whole size. With the
	// covered sell cancelled there is nothing left to strand.
	f.must(engine.CancelOrder{Order: "covered", Account: "acc_3"})
	f.must(engine.PlaceOrder{
		Order: "whole", Account: "acc_3", Market: propMarket, Side: engine.SideSell,
		OrderTp: engine.OrderTypeLimit, TIF: engine.TIFGTC, Price: 50, Qty: 3,
	})
	if err := engine.CheckInvariants(f.state.Ledger(), f.state); err != nil {
		t.Errorf("invariants broken: %v", err)
	}
}

// The reference engine let a self trade through where the real engine refuses it under
// cancel_taker. Found by the differential harness under seed 16338657527536487518.
//
// This one is a defect in difftest/naive, not in the engine, so the scenario has to drive both and
// compare, which is the only way a bug in an oracle is ever visible. cancel_taker rejects the
// incoming order outright when nothing of it has traded yet: the order never happened, and the
// caller gets self_trade_blocked. An oracle that instead recorded it as cancelled disagreed with
// the engine about whether a command was accepted at all, which is the disagreement that makes
// every later comparison meaningless.
func TestRegressionTheOracleRefusesASelfTradeUnderCancelTaker(t *testing.T) {
	b := newBothRegression(t)

	b.must(engine.PlaceOrder{
		Order: "resting", Account: "acc_1", Market: propMarket, Side: engine.SideSell,
		OrderTp: engine.OrderTypeLimit, TIF: engine.TIFGTC, Price: 50, Qty: 10,
	})

	// The same account crosses its own ask, and nothing else is on the book, so nothing of the
	// taker can trade before it meets itself.
	err := b.apply(engine.PlaceOrder{
		Order: "taker", Account: "acc_1", Market: propMarket, Side: engine.SideBuy,
		OrderTp: engine.OrderTypeLimit, TIF: engine.TIFGTC, Price: 50, Qty: 10,
		STP: engine.STPCancelTaker,
	})
	if err == nil {
		t.Fatal("the engine let an account cross its own order under cancel_taker")
	}
	if got := errors.CodeOf(err); got != errors.CodeSelfTradeBlocked {
		t.Errorf("refused with code %q, want %q", got, errors.CodeSelfTradeBlocked)
	}

	// A refused order left no trace in either engine, which is the rest of the rule.
	if _, ok := b.real.Order(propTenant, "taker"); ok {
		t.Error("the engine kept the refused order")
	}
	if _, ok := b.oracle.Order("taker"); ok {
		t.Error("the oracle kept the refused order")
	}
}

// The reference engine leaked holds. Found by the differential harness under seed
// 9078366206426917424, and the reason its holds are now a pure function of the resting orders:
// there is nothing left to leak.
//
// The class is the one an oracle exists to catch, so an oracle that shares it is worse than
// useless. The check that states it is the same one the harness makes at the end of every run,
// written here as three commands: fill an order completely, and neither engine may still have
// anything of it reserved.
//
// One caveat, so that nobody has to rediscover it. This scenario was proven to bite, but not
// against the original code: the leak was found and fixed while the reference engine was being
// written, so it never reached a commit and there is nothing in the history to restore. What it
// was checked against is a leak of the same class, injected by hand: a reservation added to a
// stored map when an order finished and never taken back off. The assertion is about the property,
// not about the mechanism, so it holds either way, but the proof is one step less direct than the
// other five.
func TestRegressionTheOracleKeepsNoHoldAfterAFill(t *testing.T) {
	b := newBothRegression(t)

	b.must(engine.PlaceOrder{
		Order: "maker", Account: "acc_1", Market: propMarket, Side: engine.SideBuy,
		OrderTp: engine.OrderTypeLimit, TIF: engine.TIFGTC, Price: 50, Qty: 10,
	})
	b.heldAgrees("acc_1", engine.Cash(propCurrency), 501) // 500 of notional, 1 of fee headroom

	// acc_2 takes the whole thing, so the maker leaves the book by filling rather than by being
	// cancelled, which is the path where a reservation is easiest to forget.
	b.must(engine.PlaceOrder{
		Order: "taker", Account: "acc_2", Market: propMarket, Side: engine.SideSell,
		OrderTp: engine.OrderTypeLimit, TIF: engine.TIFGTC, Price: 50, Qty: 10,
	})

	for _, a := range propAccounts {
		b.heldAgrees(a, engine.Cash(propCurrency), 0)
		b.heldAgrees(a, engine.Contract(propMarket), 0)
	}
}

// A sell's covered quantity is fixed when the order is placed, not recomputed later. Found by the
// differential harness under seed 7915485449709792922, and the reason difftest/naive carries a
// Covered field at all.
//
// The real engine decides what a sell covers once, when it reserves, and consumes that reservation
// as the order fills. An account that buys contracts afterwards does not retroactively turn its
// resting short into a covered sell. An oracle that recomputed the split from the position as it
// stands would be modelling a different product, and it disagreed with the engine constantly.
//
// Holds are compared here, which the differential harness deliberately does not do while an order
// is partly filled, because the two engines carve a part filled reservation differently on purpose.
// Nothing is partly filled in this scenario, so the comparison is exact and it is the whole point.
func TestRegressionCoverIsDecidedWhenTheSellIsPlaced(t *testing.T) {
	b := newBothRegression(t)

	// acc_1 owns nothing, so this can only be a short: it reserves the rest of the contract
	// value in cash, 0.60 a unit, and reserves no contracts at all.
	b.must(engine.PlaceOrder{
		Order: "short", Account: "acc_1", Market: propMarket, Side: engine.SideSell,
		OrderTp: engine.OrderTypeLimit, TIF: engine.TIFGTC, Price: 60, Qty: 10,
	})
	b.heldAgrees("acc_1", engine.Cash(propCurrency), 400)
	b.heldAgrees("acc_1", engine.Contract(propMarket), 0)

	// Now acc_1 buys ten contracts well below its own ask, so nothing crosses and the short is
	// still resting, untouched, with an account that now owns exactly what it promised to deliver.
	b.must(engine.PlaceOrder{
		Order: "bid", Account: "acc_1", Market: propMarket, Side: engine.SideBuy,
		OrderTp: engine.OrderTypeLimit, TIF: engine.TIFGTC, Price: 40, Qty: 10,
	})
	b.must(engine.PlaceOrder{
		Order: "fill", Account: "acc_2", Market: propMarket, Side: engine.SideSell,
		OrderTp: engine.OrderTypeLimit, TIF: engine.TIFGTC, Price: 40, Qty: 10,
	})
	if got := b.real.Ledger().Balance(propTenant, "acc_1", engine.Contract(propMarket)).Total; got != 10 {
		t.Fatalf("acc_1 holds %d contracts, want 10, so the shape of this scenario has changed", got)
	}

	// The resting sell is still a short. Its cash collateral is still reserved and it still
	// reserves no contracts, in both engines.
	b.heldAgrees("acc_1", engine.Cash(propCurrency), 400)
	b.heldAgrees("acc_1", engine.Contract(propMarket), 0)

	// And the consequence, which is what the harness sees: what the account may cover next.
	// Ten contracts owned against ten promised away leaves nothing to cover with, so a further
	// sell is another short, and both engines have to say so.
	b.must(engine.PlaceOrder{
		Order: "another", Account: "acc_1", Market: propMarket, Side: engine.SideSell,
		OrderTp: engine.OrderTypeLimit, TIF: engine.TIFGTC, Price: 55, Qty: 10,
	})
}

// The collateral rule, found by the ledger property test on its second generated trade. Applying
// the contract's hold rules literally (buyer escrows price, seller escrows one minus price) over
// collateralises escrow whenever a trade closes an existing short.
func TestRegressionClosingAShortDoesNotOverCollateralise(t *testing.T) {
	f := newRegressionFixture(t)

	// Bob goes short 100 to Alice at 0.40, so escrow holds 100.00.
	f.trade("acc_2", "acc_1", 40, 100)
	if got := f.escrow(); got != 10000 {
		t.Fatalf("escrow after minting = %d, want 10000", got)
	}

	// Carol shorts 100 to Bob at 0.50, which closes Bob's short. Open interest is unchanged, so
	// escrow must not move. The naive reading would have taken another 100.00.
	f.trade("acc_3", "acc_2", 50, 100)
	if got := f.escrow(); got != 10000 {
		t.Errorf("escrow = %d after a trade that closed a short, want it unchanged at 10000", got)
	}
	if got := f.position("acc_2"); got != 0 {
		t.Errorf("the account that closed its short still has a position of %d", got)
	}
}

// A market order sent with gtc rested on the book, at the edge of the price range, in front of
// everything. Found by the property test.
func TestRegressionMarketOrderNeverRests(t *testing.T) {
	f := newRegressionFixture(t)

	// No liquidity at all, and the order explicitly asks to rest.
	f.must(engine.PlaceOrder{
		Order: "mkt", Account: "acc_1", Market: propMarket, Side: engine.SideBuy,
		OrderTp: engine.OrderTypeMarket, TIF: engine.TIFGTC, Qty: 10,
	})

	m, _ := f.state.Market(propTenant, propMarket)
	if _, ok := m.Book().BestPrice(engine.SideBuy); ok {
		t.Fatal("a market order rested on the book")
	}
	o, _ := f.state.Order(propTenant, "mkt")
	if o.Status != engine.OrderStatusExpired {
		t.Errorf("status = %s, want expired", o.Status)
	}
}

// Rebuilding a book from a snapshot marked every level as changed, so the first command after a
// restore emitted a book delta describing a book that had not moved. Found by the replay test:
// identical ledger, identical book, and only the market's event sequence one number too high.
func TestRegressionRestoreEmitsNoPhantomDelta(t *testing.T) {
	f := newRegressionFixture(t)
	f.must(engine.PlaceOrder{
		Order: "resting", Account: "acc_1", Market: propMarket, Side: engine.SideBuy,
		OrderTp: engine.OrderTypeLimit, TIF: engine.TIFGTC, Price: 40, Qty: 50,
	})

	var buf bytes.Buffer
	if err := f.state.Snapshot(&buf, 1); err != nil {
		t.Fatalf("snapshot: %v", err)
	}
	restored, _, err := engine.RestoreState(bytes.NewReader(buf.Bytes()))
	if err != nil {
		t.Fatalf("restore: %v", err)
	}

	// A command that changes nothing about the book. Before the fix this produced an extra
	// BookDelta and burned a sequence number.
	events, err := restored.Apply(engine.Command{
		Tenant: propTenant, ID: "after", IssuedAt: 100,
		Body: engine.Credit{Account: "acc_1", Currency: propCurrency, Amount: 1},
	})
	if err != nil {
		t.Fatalf("apply: %v", err)
	}
	for _, e := range events {
		if _, ok := e.Body.(engine.BookDelta); ok {
			t.Fatal("a restored engine emitted a book delta for a book that never changed")
		}
	}
}

// Time priority, which both differential harnesses missed until the generator was narrowed. The
// bug was never in the engine: it was that a book whose levels hold one order each cannot exercise
// priority at all, so the harnesses passed with the engine deliberately broken.
//
// This is the cheapest possible statement of the property, and it belongs here because the lesson
// was about the tests rather than the code.
func TestRegressionTimePriorityIsObservable(t *testing.T) {
	f := newRegressionFixture(t)

	// Two sells at the same price from different accounts, then a buy for exactly one of them.
	f.must(engine.PlaceOrder{
		Order: "first", Account: "acc_1", Market: propMarket, Side: engine.SideSell,
		OrderTp: engine.OrderTypeLimit, TIF: engine.TIFGTC, Price: 50, Qty: 10,
	})
	f.must(engine.PlaceOrder{
		Order: "second", Account: "acc_2", Market: propMarket, Side: engine.SideSell,
		OrderTp: engine.OrderTypeLimit, TIF: engine.TIFGTC, Price: 50, Qty: 10,
	})
	f.must(engine.PlaceOrder{
		Order: "taker", Account: "acc_3", Market: propMarket, Side: engine.SideBuy,
		OrderTp: engine.OrderTypeLimit, TIF: engine.TIFGTC, Price: 50, Qty: 10,
	})

	first, _ := f.state.Order(propTenant, "first")
	second, _ := f.state.Order(propTenant, "second")
	if first.Filled != 10 || second.Filled != 0 {
		t.Errorf("filled first=%d second=%d, want 10 and 0: the older order goes first",
			first.Filled, second.Filled)
	}
}

// A fill that failed halfway returned an ordinary error, which a caller reads as a clean rejection
// while value has already moved. It panics now, and this test states the rule rather than the
// mechanism: an accepted order either did everything or the process stopped.
func TestRegressionNoTornFills(t *testing.T) {
	f := newRegressionFixture(t)

	// A trade that crosses several levels, so there are several chances to fail partway.
	for i, price := range []engine.Price{40, 41, 42} {
		f.must(engine.PlaceOrder{
			Order:   engine.OrderID(fmt.Sprintf("ask_%d", i)),
			Account: "acc_2", Market: propMarket, Side: engine.SideSell,
			OrderTp: engine.OrderTypeLimit, TIF: engine.TIFGTC, Price: price, Qty: 20,
		})
	}
	f.must(engine.PlaceOrder{
		Order: "sweep", Account: "acc_1", Market: propMarket, Side: engine.SideBuy,
		OrderTp: engine.OrderTypeLimit, TIF: engine.TIFGTC, Price: 42, Qty: 60,
	})

	// Every level traded, and the invariants held throughout, which is what the debug build
	// checks after each command.
	o, _ := f.state.Order(propTenant, "sweep")
	if o.Filled != 60 {
		t.Errorf("filled %d of 60, so the sweep stopped partway", o.Filled)
	}
	if err := engine.CheckInvariants(f.state.Ledger(), f.state); err != nil {
		t.Errorf("invariants broken after a multi level sweep: %v", err)
	}
}

// An order too large for the arithmetic was refused with a bare error carrying no catalog code,
// which the gateway can only turn into a 500: our fault, when it was the caller's.
func TestRegressionAbsurdOrdersCarryACode(t *testing.T) {
	f := newRegressionFixture(t)
	_, err := f.state.Apply(engine.Command{
		Tenant: propTenant, ID: "big", IssuedAt: 100,
		Body: engine.PlaceOrder{
			Order: "big", Account: "acc_1", Market: propMarket, Side: engine.SideBuy,
			OrderTp: engine.OrderTypeLimit, TIF: engine.TIFGTC,
			Price: 61, Qty: 1 << 62,
		},
	})
	if err == nil {
		t.Fatal("accepted an order the arithmetic cannot express")
	}
	if errors.CodeOf(err) == "" {
		t.Errorf("refused without a catalog code, so the gateway can only report a 500: %v", err)
	}
}

// regressionFixture is a small binary market with three funded accounts, which is all any of the
// scenarios above need.
type regressionFixture struct {
	state *engine.State
	t     *testing.T
	n     int
}

func newRegressionFixture(t *testing.T) *regressionFixture {
	t.Helper()
	return newRegressionFixtureCharging(t, 0, 0)
}

// newRegressionFixtureCharging is the same market with fees switched on, which the fee headroom
// scenario needs and the collateral ones do not want: at zero bps a buy reserves its notional
// exactly, so there is no rounded headroom to be left behind.
func newRegressionFixtureCharging(t *testing.T, makerBps, takerBps int32) *regressionFixture {
	t.Helper()
	f := &regressionFixture{state: engine.NewState(), t: t}
	f.must(engine.CreateMarket{
		Market: propMarket, Symbol: "REGRESSION-MARKET", MarketKd: engine.MarketKindBinary,
		Status: engine.MarketStatusOpen, SettlementCurrency: propCurrency,
		TickSize: 1, LotSize: 1, QtyScale: 0, MinPrice: 0, MaxPrice: propContractValue,
		MakerFeeBps: makerBps, TakerFeeBps: takerBps,
	})
	for _, a := range propAccounts {
		f.must(engine.CreateAccount{Account: a, Reference: string(a)})
		f.must(engine.Credit{Account: a, Currency: propCurrency, Amount: 10_000_000})
	}
	return f
}

func (f *regressionFixture) must(body engine.CommandBody) {
	f.t.Helper()
	f.n++
	if _, err := f.state.Apply(engine.Command{
		Tenant: propTenant, ID: engine.CommandID(fmt.Sprintf("req_%d", f.n)),
		IssuedAt: int64(f.n), Body: body,
	}); err != nil {
		f.t.Fatalf("%T: %v", body, err)
	}
}

// trade crosses a seller into a buyer at a price, which is the shape every collateral scenario
// needs.
func (f *regressionFixture) trade(seller, buyer engine.AccountID, price engine.Price, qty engine.Qty) {
	f.t.Helper()
	f.n++
	sell := engine.OrderID(fmt.Sprintf("sell_%d", f.n))
	buy := engine.OrderID(fmt.Sprintf("buy_%d", f.n))
	f.must(engine.PlaceOrder{
		Order: sell, Account: seller, Market: propMarket, Side: engine.SideSell,
		OrderTp: engine.OrderTypeLimit, TIF: engine.TIFGTC, Price: price, Qty: qty,
	})
	f.must(engine.PlaceOrder{
		Order: buy, Account: buyer, Market: propMarket, Side: engine.SideBuy,
		OrderTp: engine.OrderTypeLimit, TIF: engine.TIFGTC, Price: price, Qty: qty,
	})
}

func (f *regressionFixture) escrow() engine.Amount {
	return f.state.Ledger().Balance(propTenant,
		engine.EscrowAccount(propMarket), engine.Cash(propCurrency)).Total
}

func (f *regressionFixture) position(a engine.AccountID) engine.Amount {
	return f.state.Ledger().Balance(propTenant, a, engine.Contract(propMarket)).Total
}

// bothRegression drives the real engine and the reference engine in difftest/naive side by side.
// Two of the frozen bugs are defects in the reference rather than in the engine, and a scenario
// that drove only one of them could not see those at all: what went wrong was the disagreement.
//
// It is the differential harness in miniature, with the generator replaced by a written sequence,
// and it deliberately does not repeat what that harness already checks after every command. What it
// compares is what these scenarios are about: whether a command was accepted, what every balance
// says afterwards, and, where nothing is partly filled, what each side has reserved.
type bothRegression struct {
	t      *testing.T
	real   *engine.State
	oracle *naive.Engine
	n      int
}

func newBothRegression(t *testing.T) *bothRegression {
	t.Helper()
	b := &bothRegression{t: t, real: engine.NewState(), oracle: naive.New()}

	// Unmetered, and applied to the engine alone: the oracle has no notion of admission caps, so
	// sending this through the comparison would report a disagreement about a command the oracle
	// does not implement. Caps have their own tests.
	if _, err := b.real.Apply(engine.Command{Tenant: propTenant, ID: "req_limits", IssuedAt: 1,
		Body: engine.SetLimits{Limits: engine.Limits{}}}); err != nil {
		t.Fatalf("set limits: %v", err)
	}
	b.must(engine.CreateMarket{
		Market: propMarket, Symbol: "REGRESSION-MARKET", MarketKd: engine.MarketKindBinary,
		Status: engine.MarketStatusOpen, SettlementCurrency: propCurrency,
		TickSize: 1, LotSize: 1, QtyScale: 0, MinPrice: 0, MaxPrice: propContractValue,
		MakerFeeBps: -5, TakerFeeBps: 20,
	})
	for _, a := range propAccounts {
		b.must(engine.CreateAccount{Account: a, Reference: string(a)})
		b.must(engine.Credit{Account: a, Currency: propCurrency, Amount: 10_000_000})
	}
	return b
}

// apply runs one command through both engines and returns the engine's error, which by the time it
// returns the oracle has agreed with.
func (b *bothRegression) apply(body engine.CommandBody) error {
	b.t.Helper()
	b.n++
	cmd := engine.Command{
		Tenant: propTenant, ID: engine.CommandID(fmt.Sprintf("req_%d", b.n)),
		IssuedAt: int64(b.n) * 1_000_000, Body: body,
	}
	_, realErr := b.real.Apply(cmd)
	oracleErr := b.oracle.Apply(cmd)

	// Acceptance comes first: if one engine takes a command the other refuses, the two states have
	// already parted ways and everything after this is noise.
	if (realErr == nil) != (oracleErr == nil) {
		b.t.Fatalf("%T disagreed on acceptance: engine=%v oracle=%v", body, realErr, oracleErr)
	}

	accounts := append([]engine.AccountID{}, propAccounts...)
	accounts = append(accounts, engine.SystemFees, engine.EscrowAccount(propMarket))
	for _, a := range accounts {
		for _, asset := range []engine.Asset{engine.Cash(propCurrency), engine.Contract(propMarket)} {
			got := b.real.Ledger().Balance(propTenant, a, asset).Total
			want := b.oracle.Balance(a, asset)
			if got != want {
				b.t.Fatalf("after %T: %s holds %d of %s in the engine and %d in the oracle",
					body, a, got, asset, want)
			}
		}
	}
	return realErr
}

func (b *bothRegression) must(body engine.CommandBody) {
	b.t.Helper()
	if err := b.apply(body); err != nil {
		b.t.Fatalf("%T: %v", body, err)
	}
}

// heldAgrees checks that both engines have reserved the same amount, and that it is the amount the
// scenario says it should be. Getting the same wrong answer twice is the failure mode an oracle
// exists to rule out, so the expected number is written down rather than derived from either.
func (b *bothRegression) heldAgrees(a engine.AccountID, asset engine.Asset, want engine.Amount) {
	b.t.Helper()
	real := b.real.Ledger().Balance(propTenant, a, asset).Held
	oracle := b.oracle.Held(a, asset)
	if real != want || oracle != want {
		b.t.Errorf("%s has %d of %s reserved in the engine and %d in the oracle, want %d in both",
			a, real, asset, oracle, want)
	}
}
