package difftest

import (
	"fmt"
	"testing"

	"github.com/clobberhq/clobber/engine"
	"github.com/clobberhq/clobber/errors"
)

// exchange-core's own order book test corpus, ported.
//
// Source: OrderBookBaseTest.java in github.com/exchange-core/exchange-core, at commit 1177733
// (2022-05-14, Apache 2.0). That file is the shared corpus their two book implementations, the
// naive one and the optimised one, are both held to. It is worth having for the same reason the
// live differential is: it was written by people who never read our specification, so it agrees
// with us only where we are actually right.
//
// It needs no JVM. The scenarios are read out of the Java and stated again here as commands and
// expected books, which also makes each one legible without a Java toolchain to hand.
//
// Of the 36 tests in that file, the ones below are the ones whose semantics we share. The other 21
// are not failures to port: each is a difference between the two products, and each is written
// down in difftest/QUIRKS.md.

// corpusFixture builds exchange-core's starting book, order for order, on a pair market with their
// prices and sizes. A pair market because it is the model both engines share, tick and lot of one
// because their numbers are raw, and no fees because the two fee models differ.
//
// The resulting book, which their fixture asserts before every test:
//
//	asks   81599 x 75 (two orders), 81600 x 100, 200954 x 10, 201000 x 60 (two orders)
//	bids   81593 x 40, 81590 x 21 (two orders), 81200 x 20, 10000 x 13 (two orders), 9136 x 2
type corpusFixture struct {
	state *engine.State
	t     *testing.T
	n     int
}

const (
	corpusMarket = engine.MarketID("mkt_corpus")
	uid1         = engine.AccountID("acc_uid1")
	uid2         = engine.AccountID("acc_uid2")
	corpusQuote  = engine.CurrencyCode("USDC")
	corpusBase   = engine.CurrencyCode("BTC")
)

func newCorpusFixture(t *testing.T) *corpusFixture {
	t.Helper()
	f := &corpusFixture{state: engine.NewState(), t: t}

	// Unmetered. The oracle knows nothing about admission caps, so leaving the engine's defaults on
	// would mean a long enough run diverges for a reason that is not about matching. Caps have
	// their own tests.
	f.must(engine.SetLimits{Limits: engine.Limits{}})
	f.must(engine.CreateMarket{
		Market: corpusMarket, Symbol: "CORPUS-PAIR", MarketKd: engine.MarketKindPair,
		Status: engine.MarketStatusOpen, SettlementCurrency: corpusQuote, BaseCurrency: corpusBase,
		TickSize: 1, LotSize: 1, QtyScale: 0, MinPrice: 1, MaxPrice: 10_000_000,
		MakerFeeBps: 0, TakerFeeBps: 0,
	})
	for _, a := range []engine.AccountID{uid1, uid2} {
		f.must(engine.CreateAccount{Account: a, Reference: string(a)})
		f.must(engine.Credit{Account: a, Currency: corpusQuote, Amount: 100_000_000_000})
		f.must(engine.Credit{Account: a, Currency: corpusBase, Amount: 100_000_000_000})
	}

	// Their setup, in their order. The first two commands place and immediately cancel an order,
	// which is how they check that an emptied book behaves.
	f.place(0, uid2, engine.SideSell, 100_000, 13, engine.TIFGTC)
	f.cancel(0, uid2)

	f.place(1, uid1, engine.SideSell, 81600, 100, engine.TIFGTC)
	f.place(2, uid1, engine.SideSell, 81599, 50, engine.TIFGTC)
	f.place(3, uid1, engine.SideSell, 81599, 25, engine.TIFGTC)
	f.place(8, uid1, engine.SideSell, 201000, 28, engine.TIFGTC)
	f.place(9, uid1, engine.SideSell, 201000, 32, engine.TIFGTC)
	f.place(10, uid1, engine.SideSell, 200954, 10, engine.TIFGTC)

	f.place(4, uid1, engine.SideBuy, 81593, 40, engine.TIFGTC)
	f.place(5, uid1, engine.SideBuy, 81590, 20, engine.TIFGTC)
	f.place(6, uid1, engine.SideBuy, 81590, 1, engine.TIFGTC)
	f.place(7, uid1, engine.SideBuy, 81200, 20, engine.TIFGTC)
	f.place(11, uid1, engine.SideBuy, 10000, 12, engine.TIFGTC)
	f.place(12, uid1, engine.SideBuy, 10000, 1, engine.TIFGTC)
	f.place(13, uid1, engine.SideBuy, 9136, 2, engine.TIFGTC)

	f.expectBook(
		[]engine.Level{{Price: 81593, Size: 40}, {Price: 81590, Size: 21}, {Price: 81200, Size: 20}, {Price: 10000, Size: 13}, {Price: 9136, Size: 2}},
		[]engine.Level{{Price: 81599, Size: 75}, {Price: 81600, Size: 100}, {Price: 200954, Size: 10}, {Price: 201000, Size: 60}},
	)
	return f
}

func (f *corpusFixture) apply(body engine.CommandBody) error {
	f.n++
	_, err := f.state.Apply(engine.Command{
		Tenant: propTenant, ID: engine.CommandID(fmt.Sprintf("req_%d", f.n)),
		IssuedAt: int64(f.n), Body: body,
	})
	return err
}

func (f *corpusFixture) must(body engine.CommandBody) {
	f.t.Helper()
	if err := f.apply(body); err != nil {
		f.t.Fatalf("%T: %v", body, err)
	}
}

func orderID(n int) engine.OrderID { return engine.OrderID(fmt.Sprintf("ord_%d", n)) }

func (f *corpusFixture) place(id int, account engine.AccountID, side engine.Side,
	price engine.Price, qty engine.Qty, tif engine.TimeInForce,
) {
	f.t.Helper()
	f.must(engine.PlaceOrder{
		Order: orderID(id), Account: account, Market: corpusMarket, Side: side,
		OrderTp: engine.OrderTypeLimit, TIF: tif, Price: price, Qty: qty,
	})
}

func (f *corpusFixture) cancel(id int, account engine.AccountID) {
	f.t.Helper()
	f.must(engine.CancelOrder{Order: orderID(id), Account: account})
}

// expectBook asserts the whole book, both sides, exactly as their L2MarketDataHelper does.
func (f *corpusFixture) expectBook(bids, asks []engine.Level) {
	f.t.Helper()
	m, _ := f.state.Market(propTenant, corpusMarket)
	gotBids, gotAsks := m.Book().Depth(0)
	compare := func(side string, got, want []engine.Level) {
		if len(got) != len(want) {
			f.t.Fatalf("%s: %d levels, want %d\n  got  %v\n  want %v", side, len(got), len(want), got, want)
		}
		for i := range want {
			if got[i] != want[i] {
				f.t.Fatalf("%s level %d: %d@%d, want %d@%d",
					side, i, got[i].Size, got[i].Price, want[i].Size, want[i].Price)
			}
		}
	}
	compare("bids", gotBids, bids)
	compare("asks", gotAsks, asks)
}

// expectFills asserts what an order traded, which is their checkEventTrade in aggregate form.
func (f *corpusFixture) expectFills(id int, filled engine.Qty, status engine.OrderStatus) {
	f.t.Helper()
	o, ok := f.state.Order(propTenant, orderID(id))
	if !ok {
		f.t.Fatalf("order %d is gone", id)
	}
	if o.Filled != filled || o.Status != status {
		f.t.Fatalf("order %d filled %d and is %s, want %d and %s", id, o.Filled, o.Status, filled, status)
	}
}

// shouldRemoveBidOrder: cancelling one of two orders on a level leaves the other one there.
func TestCorpusRemoveBidOrder(t *testing.T) {
	f := newCorpusFixture(t)
	f.cancel(5, uid1)
	f.expectBook(
		[]engine.Level{{Price: 81593, Size: 40}, {Price: 81590, Size: 1}, {Price: 81200, Size: 20}, {Price: 10000, Size: 13}, {Price: 9136, Size: 2}},
		[]engine.Level{{Price: 81599, Size: 75}, {Price: 81600, Size: 100}, {Price: 200954, Size: 10}, {Price: 201000, Size: 60}},
	)
}

// shouldRemoveAskOrder: the same on the other side.
func TestCorpusRemoveAskOrder(t *testing.T) {
	f := newCorpusFixture(t)
	f.cancel(2, uid1)
	f.expectBook(
		[]engine.Level{{Price: 81593, Size: 40}, {Price: 81590, Size: 21}, {Price: 81200, Size: 20}, {Price: 10000, Size: 13}, {Price: 9136, Size: 2}},
		[]engine.Level{{Price: 81599, Size: 25}, {Price: 81600, Size: 100}, {Price: 200954, Size: 10}, {Price: 201000, Size: 60}},
	)
}

// shouldRemoveOrderAndEmptyBucket: cancelling both orders on a level removes the level.
func TestCorpusRemoveOrderAndEmptyBucket(t *testing.T) {
	f := newCorpusFixture(t)
	f.cancel(2, uid1)
	f.cancel(3, uid1)
	f.expectBook(
		[]engine.Level{{Price: 81593, Size: 40}, {Price: 81590, Size: 21}, {Price: 81200, Size: 20}, {Price: 10000, Size: 13}, {Price: 9136, Size: 2}},
		[]engine.Level{{Price: 81600, Size: 100}, {Price: 200954, Size: 10}, {Price: 201000, Size: 60}},
	)
}

// shouldReturnErrorWhenDeletingUnknownOrder and shouldReturnErrorWhenDeletingOtherUserOrder.
func TestCorpusCancelRejections(t *testing.T) {
	f := newCorpusFixture(t)

	if err := f.apply(engine.CancelOrder{Order: orderID(5555), Account: uid1}); errors.CodeOf(err) != errors.CodeNotFound {
		t.Errorf("cancelling an unknown order gave %v, want not_found", err)
	}
	// Their engine also refuses another user's order. Ours answers not_found rather than naming
	// it, because saying "that order exists but is not yours" is itself a leak.
	if err := f.apply(engine.CancelOrder{Order: orderID(3), Account: uid2}); errors.CodeOf(err) != errors.CodeNotFound {
		t.Errorf("cancelling another account's order gave %v, want not_found", err)
	}
	f.expectBook(
		[]engine.Level{{Price: 81593, Size: 40}, {Price: 81590, Size: 21}, {Price: 81200, Size: 20}, {Price: 10000, Size: 13}, {Price: 9136, Size: 2}},
		[]engine.Level{{Price: 81599, Size: 75}, {Price: 81600, Size: 100}, {Price: 200954, Size: 10}, {Price: 201000, Size: 60}},
	)
}

// shouldMatchIocOrderPartialBBO: an ioc sell that takes part of the best bid.
func TestCorpusIocPartialBBO(t *testing.T) {
	f := newCorpusFixture(t)
	f.place(123, uid2, engine.SideSell, 1, 10, engine.TIFIOC)
	f.expectFills(123, 10, engine.OrderStatusFilled)
	f.expectBook(
		[]engine.Level{{Price: 81593, Size: 30}, {Price: 81590, Size: 21}, {Price: 81200, Size: 20}, {Price: 10000, Size: 13}, {Price: 9136, Size: 2}},
		[]engine.Level{{Price: 81599, Size: 75}, {Price: 81600, Size: 100}, {Price: 200954, Size: 10}, {Price: 201000, Size: 60}},
	)
}

// shouldMatchIocOrderFullBBO: an ioc sell that takes the whole best bid and no more.
func TestCorpusIocFullBBO(t *testing.T) {
	f := newCorpusFixture(t)
	f.place(123, uid2, engine.SideSell, 1, 40, engine.TIFIOC)
	f.expectFills(123, 40, engine.OrderStatusFilled)
	f.expectBook(
		[]engine.Level{{Price: 81590, Size: 21}, {Price: 81200, Size: 20}, {Price: 10000, Size: 13}, {Price: 9136, Size: 2}},
		[]engine.Level{{Price: 81599, Size: 75}, {Price: 81600, Size: 100}, {Price: 200954, Size: 10}, {Price: 201000, Size: 60}},
	)
}

// shouldMatchIocOrderWithTwoLimitOrdersPartial: an ioc sell that clears one level and dips into
// the next. The order it dips into is the older of the two at that price.
func TestCorpusIocTwoLevelsPartial(t *testing.T) {
	f := newCorpusFixture(t)
	f.place(123, uid2, engine.SideSell, 1, 41, engine.TIFIOC)
	f.expectFills(123, 41, engine.OrderStatusFilled)
	f.expectBook(
		[]engine.Level{{Price: 81590, Size: 20}, {Price: 81200, Size: 20}, {Price: 10000, Size: 13}, {Price: 9136, Size: 2}},
		[]engine.Level{{Price: 81599, Size: 75}, {Price: 81600, Size: 100}, {Price: 200954, Size: 10}, {Price: 201000, Size: 60}},
	)
	// Order 4 is gone, order 5 is the one that was partly filled, order 6 untouched: time
	// priority at a level, which is the property this scenario really pins down.
	if _, ok := f.state.Order(propTenant, orderID(4)); ok {
		o, _ := f.state.Order(propTenant, orderID(4))
		if !o.Status.Terminal() {
			t.Errorf("order 4 should be filled, it is %s", o.Status)
		}
	}
	f.expectFills(5, 1, engine.OrderStatusPartiallyFilled)
	f.expectFills(6, 0, engine.OrderStatusOpen)
}

// shouldMatchIocOrderFullLiquidity: an ioc buy priced at the ceiling sweeps two ask levels.
func TestCorpusIocFullLiquidity(t *testing.T) {
	f := newCorpusFixture(t)
	f.place(123, uid2, engine.SideBuy, 10_000_000, 175, engine.TIFIOC)
	f.expectFills(123, 175, engine.OrderStatusFilled)
	f.expectBook(
		[]engine.Level{{Price: 81593, Size: 40}, {Price: 81590, Size: 21}, {Price: 81200, Size: 20}, {Price: 10000, Size: 13}, {Price: 9136, Size: 2}},
		[]engine.Level{{Price: 200954, Size: 10}, {Price: 201000, Size: 60}},
	)
}

// shouldFullyMatchMarketableGtcOrder: a gtc buy small enough to fill entirely on entry.
func TestCorpusMarketableGtcFullyMatched(t *testing.T) {
	f := newCorpusFixture(t)
	f.place(123, uid2, engine.SideBuy, 81599, 1, engine.TIFGTC)
	f.expectFills(123, 1, engine.OrderStatusFilled)
	f.expectBook(
		[]engine.Level{{Price: 81593, Size: 40}, {Price: 81590, Size: 21}, {Price: 81200, Size: 20}, {Price: 10000, Size: 13}, {Price: 9136, Size: 2}},
		[]engine.Level{{Price: 81599, Size: 74}, {Price: 81600, Size: 100}, {Price: 200954, Size: 10}, {Price: 201000, Size: 60}},
	)
}

// shouldPartiallyMatchMarketableGtcOrderAndPlace: what it cannot fill, it rests.
func TestCorpusMarketableGtcPartiallyMatchedAndPlaced(t *testing.T) {
	f := newCorpusFixture(t)
	f.place(123, uid2, engine.SideBuy, 81599, 77, engine.TIFGTC)
	f.expectFills(123, 75, engine.OrderStatusPartiallyFilled)
	f.expectBook(
		[]engine.Level{{Price: 81599, Size: 2}, {Price: 81593, Size: 40}, {Price: 81590, Size: 21}, {Price: 81200, Size: 20}, {Price: 10000, Size: 13}, {Price: 9136, Size: 2}},
		[]engine.Level{{Price: 81600, Size: 100}, {Price: 200954, Size: 10}, {Price: 201000, Size: 60}},
	)
}

// shouldFullyMatchMarketableGtcOrder2Prices: it sweeps one level and part of the next, and the
// price improvement goes to the taker: 75 at 81599 and 2 at 81600.
func TestCorpusMarketableGtcTwoPrices(t *testing.T) {
	f := newCorpusFixture(t)
	f.place(123, uid2, engine.SideBuy, 81600, 77, engine.TIFGTC)
	f.expectFills(123, 77, engine.OrderStatusFilled)
	f.expectBook(
		[]engine.Level{{Price: 81593, Size: 40}, {Price: 81590, Size: 21}, {Price: 81200, Size: 20}, {Price: 10000, Size: 13}, {Price: 9136, Size: 2}},
		[]engine.Level{{Price: 81600, Size: 98}, {Price: 200954, Size: 10}, {Price: 201000, Size: 60}},
	)
}

// shouldFullyMatchMarketableGtcOrderWithAllLiquidity: a gtc buy that takes every ask there is and
// rests the remainder. Their expected remainder is 755, which is 1000 less the 245 available.
func TestCorpusMarketableGtcTakesAllLiquidity(t *testing.T) {
	f := newCorpusFixture(t)
	f.place(123, uid2, engine.SideBuy, 220000, 1000, engine.TIFGTC)
	f.expectFills(123, 245, engine.OrderStatusPartiallyFilled)
	f.expectBook(
		[]engine.Level{{Price: 220000, Size: 755}, {Price: 81593, Size: 40}, {Price: 81590, Size: 21}, {Price: 81200, Size: 20}, {Price: 10000, Size: 13}, {Price: 9136, Size: 2}},
		nil,
	)
}

// shouldIgnoredDuplicateOrder, with the one difference their corpus records: they ignore a repeated
// order id and we refuse it. Ours is the documented behaviour (409 already_exists), and quietly
// ignoring a duplicate is how a client ends up believing an order exists when it does not.
func TestCorpusDuplicateOrderID(t *testing.T) {
	f := newCorpusFixture(t)
	err := f.apply(engine.PlaceOrder{
		Order: orderID(1), Account: uid1, Market: corpusMarket, Side: engine.SideSell,
		OrderTp: engine.OrderTypeLimit, TIF: engine.TIFGTC, Price: 81600, Qty: 100,
	})
	if errors.CodeOf(err) != errors.CodeAlreadyExists {
		t.Errorf("a repeated order id gave %v, want already_exists", err)
	}
	f.expectBook(
		[]engine.Level{{Price: 81593, Size: 40}, {Price: 81590, Size: 21}, {Price: 81200, Size: 20}, {Price: 10000, Size: 13}, {Price: 9136, Size: 2}},
		[]engine.Level{{Price: 81599, Size: 75}, {Price: 81600, Size: 100}, {Price: 200954, Size: 10}, {Price: 201000, Size: 60}},
	)
}

// multipleCommandsKeepInternalStateTest, in spirit: a long mixed run has to leave the book
// consistent with the orders that are still on it.
func TestCorpusManyCommandsKeepTheBookConsistent(t *testing.T) {
	f := newCorpusFixture(t)
	for i := 0; i < 200; i++ {
		side := engine.SideBuy
		price := engine.Price(81000 + (i*7)%1200)
		if i%2 == 0 {
			side = engine.SideSell
			price = engine.Price(81500 + (i*11)%1500)
		}
		f.place(1000+i, uid2, side, price, engine.Qty(1+i%9), engine.TIFGTC)
		if i%3 == 0 {
			_ = f.apply(engine.CancelOrder{Order: orderID(1000 + i/2), Account: uid2})
		}
	}

	m, _ := f.state.Market(propTenant, corpusMarket)
	bids, asks := m.Book().Depth(0)
	totals := map[engine.Price]engine.Qty{}
	for _, o := range m.Book().Orders() {
		totals[o.Price] += o.Remaining()
	}
	for _, lvl := range append(append([]engine.Level{}, bids...), asks...) {
		if totals[lvl.Price] != lvl.Size {
			t.Fatalf("level %d says %d but the orders on it add to %d", lvl.Price, lvl.Size, totals[lvl.Price])
		}
	}
	if m.Book().Crossed() {
		t.Error("the book is crossed at rest")
	}
}
