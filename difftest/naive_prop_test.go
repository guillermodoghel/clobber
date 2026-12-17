package difftest

import (
	"fmt"
	"testing"

	"pgregory.net/rapid"

	"github.com/clobberhq/clobber/difftest/naive"
	"github.com/clobberhq/clobber/engine"
)

// The real engine against the reference one, command by command.
//
// The property tests elsewhere in this package check the properties their author thought to write
// down. This one checks something else: that a second implementation, written to be obviously
// correct rather than fast, agrees. Where the real engine keeps incremental state (price levels
// with running sizes, a dirty set, short obligations, net cash, hold slices), the reference
// recomputes from scratch, so a disagreement points at exactly the kind of bug incremental state
// produces.
//
// What is compared after every command: whether the command was accepted at all, the book
// aggregated by price level, every balance that matters (cash, positions, escrow, fees), and the
// status and filled quantity of every order.
//
// What is deliberately not compared: how a reservation is carved up while an order is partly
// filled. The two engines carve it differently on purpose, one in slices with fee headroom and the
// other by recomputation, and the only thing that has to be true about holds is checked
// separately: at the end, when nothing is resting, both must hold nothing at all.

const naiveMarket = engine.MarketID("mkt_pair")

// bothEngines drives the two implementations together and checks they agree.
type bothEngines struct {
	real   *engine.State
	oracle *naive.Engine
	orders []engine.OrderID
	// live is the subset believed to still be on the book, which is what makes a cancel land on
	// something. It is pruned rather than trusted: an order can leave the book by filling.
	live []engine.OrderID
	n    int
	// recording gates generator instrumentation to the generated phase: the setup and the tail
	// are fixed commands, and counting them would flatter every average. See genstats_test.go.
	recording bool
}

func newBothEngines(t *rapid.T) *bothEngines {
	b := &bothEngines{real: engine.NewState(), oracle: naive.New()}

	// Unmetered, applied to the engine alone. The oracle has no notion of admission caps, so
	// sending it through the comparison would report a disagreement about a command the oracle
	// does not implement, and leaving the defaults on would mean a long enough run diverging
	// because the engine refused an order at its cap and the oracle did not. Caps have their own
	// tests; this one is about matching.
	if _, err := b.real.Apply(engine.Command{Tenant: propTenant, ID: "req_limits", IssuedAt: 1,
		Body: engine.SetLimits{Limits: engine.Limits{}}}); err != nil {
		t.Fatalf("set limits: %v", err)
	}

	b.apply(t, engine.CreateMarket{
		Market: propMarket, Symbol: "PROP-MARKET", MarketKd: engine.MarketKindBinary,
		Status: engine.MarketStatusOpen, SettlementCurrency: propCurrency,
		TickSize: 1, LotSize: 1, QtyScale: 0, MinPrice: 0, MaxPrice: propContractValue,
		MakerFeeBps: -5, TakerFeeBps: 20,
	})
	// A pair market too: it has no escrow and forbids shorts, so it exercises a different half
	// of both implementations.
	b.apply(t, engine.CreateMarket{
		Market: naiveMarket, Symbol: "PAIR-MARKET", MarketKd: engine.MarketKindPair,
		Status: engine.MarketStatusOpen, SettlementCurrency: propCurrency, BaseCurrency: "BTC",
		TickSize: 1, LotSize: 1, QtyScale: 0, MinPrice: 1, MaxPrice: 10_000,
		MakerFeeBps: 0, TakerFeeBps: 10,
	})
	for _, a := range propAccounts {
		b.apply(t, engine.CreateAccount{Account: a, Reference: string(a)})
		b.apply(t, engine.Credit{Account: a, Currency: propCurrency, Amount: 10_000_000})
		b.apply(t, engine.Credit{Account: a, Currency: "BTC", Amount: 5_000})
	}
	return b
}

// apply runs one command through both engines and compares everything afterwards. It returns the
// engine's error, which by the time it returns the oracle has agreed with.
func (b *bothEngines) apply(t *rapid.T, body engine.CommandBody) error {
	t.Helper()
	b.n++
	cmd := engine.Command{
		Tenant: propTenant, ID: engine.CommandID(fmt.Sprintf("req_%d", b.n)),
		IssuedAt: int64(b.n) * 1_000_000, Body: body,
	}

	_, realErr := b.real.Apply(cmd)
	oracleErr := b.oracle.Apply(cmd)

	// Agreeing on acceptance comes first: if one engine takes a command the other refuses, the
	// two states have already parted ways and everything after this is noise.
	if (realErr == nil) != (oracleErr == nil) {
		t.Fatalf("%T disagreed on acceptance: engine=%v oracle=%v", body, realErr, oracleErr)
	}
	b.compare(t, body)

	if g := stats(); g != nil && b.recording {
		for _, id := range []engine.MarketID{propMarket, naiveMarket} {
			if m, ok := b.real.Market(propTenant, id); ok {
				g.book(id, m.Book())
			}
		}
	}
	return realErr
}

// venue is a market and the price the generator centres it on. Quotes go on their own side of the
// mid and takers cross it, so both markets reuse the same four ticks and levels stack.
type venue struct {
	market engine.MarketID
	mid    int64
}

func drawVenue(t *rapid.T) venue {
	// The pair market has no escrow and forbids shorts, so it exercises a different half of both
	// implementations; the binary one is where collateral lives. Both, evenly.
	if rapid.Bool().Draw(t, "pair") {
		return venue{naiveMarket, 1000}
	}
	return venue{propMarket, 50}
}

// place draws the rest of an order and sends it. Everything that varies by intent (which side of
// the mid, which time in force, limit or market) is decided by the caller; what is left is the same
// for every order.
func (b *bothEngines) place(t *rapid.T, market engine.MarketID, side engine.Side, price engine.Price,
	kind engine.OrderType, tif engine.TimeInForce) {
	t.Helper()
	id := engine.OrderID(fmt.Sprintf("ord_%d", b.n))
	order := engine.PlaceOrder{
		Order:   id,
		Account: rapid.SampledFrom(propAccounts).Draw(t, "account"),
		Market:  market,
		Side:    side,
		OrderTp: kind,
		TIF:     tif,
		STP: rapid.SampledFrom([]engine.SelfTradePrevention{
			engine.STPCancelMaker, engine.STPCancelTaker, engine.STPDecrement,
		}).Draw(t, "stp"),
		Price: price,
		// Small sizes relative to the book, so orders rest and queue up behind each other
		// instead of every taker sweeping the level clean. A level consumed to the last lot
		// fills every order in it whatever the order, and shows nothing.
		Qty: engine.Qty(rapid.Int64Range(1, 40).Draw(t, "qty")),
	}
	b.orders = append(b.orders, id)
	if kind == engine.OrderTypeLimit && tif == engine.TIFGTC {
		b.live = append(b.live, id)
	}
	b.observePlace(t, order)
}

// pruneLive drops the orders that filled or were cancelled while they sat in the list, so what is
// left is genuinely cancellable.
func (b *bothEngines) pruneLive() {
	kept := b.live[:0]
	for _, id := range b.live {
		if o, ok := b.real.Order(propTenant, id); ok && o.IsResting() {
			kept = append(kept, id)
		}
	}
	b.live = kept
}

func (b *bothEngines) forget(id engine.OrderID) {
	for i, live := range b.live {
		if live == id {
			b.live = append(b.live[:i], b.live[i+1:]...)
			return
		}
	}
}

// observePlace applies a placement and records what became of it, which is the measurement the
// generator's power turns on: how often a generated order ends up resting where a later order can
// collide with it.
func (b *bothEngines) observePlace(t *rapid.T, order engine.PlaceOrder) {
	t.Helper()
	g := stats()
	if g == nil {
		b.apply(t, order)
		return
	}
	halted := false
	if m, ok := b.real.Market(propTenant, order.Market); ok {
		halted = m.Status != engine.MarketStatusOpen
	}
	g.place(order, halted)
	err := b.apply(t, order)
	o, ok := b.real.Order(propTenant, order.Order)
	g.placed(order, err == nil, ok && o.IsResting())
}

func (b *bothEngines) compare(t *rapid.T, body engine.CommandBody) {
	t.Helper()

	for _, id := range []engine.MarketID{propMarket, naiveMarket} {
		m, ok := b.real.Market(propTenant, id)
		if !ok {
			continue
		}
		realBids, realAsks := m.Book().Depth(0)
		oracleBids, oracleAsks := b.oracle.Depth(id)
		compareLevels(t, body, id, "bids", realBids, oracleBids)
		compareLevels(t, body, id, "asks", realAsks, oracleAsks)

		if got, want := m.Status, b.oracle.MarketStatus(id); got != want {
			t.Fatalf("after %T: market %s is %s in the engine and %s in the oracle", body, id, got, want)
		}
	}

	// Balances that carry meaning: what the users hold, what escrow holds, what fees collected.
	assets := []engine.Asset{
		engine.Cash(propCurrency), engine.Cash("BTC"),
		engine.Contract(propMarket),
	}
	accounts := append([]engine.AccountID{}, propAccounts...)
	accounts = append(accounts, engine.SystemFees,
		engine.EscrowAccount(propMarket), engine.EscrowAccount(naiveMarket))

	for _, a := range accounts {
		for _, asset := range assets {
			got := b.real.Ledger().Balance(propTenant, a, asset).Total
			want := b.oracle.Balance(a, asset)
			if got != want {
				t.Fatalf("after %T: %s holds %d of %s in the engine and %d in the oracle",
					body, a, got, asset, want)
			}
		}
	}

	for _, id := range b.orders {
		real, ok := b.real.Order(propTenant, id)
		oracle, exists := b.oracle.Order(id)
		if ok != exists {
			t.Fatalf("after %T: order %s exists in one engine and not the other", body, id)
		}
		if !ok {
			continue
		}
		if real.Status != oracle.Status || real.Filled != oracle.Filled {
			t.Fatalf("after %T: order %s is %s filled %d in the engine, %s filled %d in the oracle",
				body, id, real.Status, real.Filled, oracle.Status, oracle.Filled)
		}
	}
}

func compareLevels(t *rapid.T, body engine.CommandBody, id engine.MarketID, side string, real, oracle []engine.Level) {
	t.Helper()
	if len(real) != len(oracle) {
		t.Fatalf("after %T: market %s has %d %s levels in the engine and %d in the oracle:\n  engine %v\n  oracle %v",
			body, id, len(real), side, len(oracle), real, oracle)
	}
	for i := range real {
		if real[i] != oracle[i] {
			t.Fatalf("after %T: market %s %s level %d is %+v in the engine and %+v in the oracle",
				body, id, side, i, real[i], oracle[i])
		}
	}
}

func TestPropEngineAgreesWithTheOracle(t *testing.T) {
	rapid.Check(t, propNaiveBody)
}

// propNaiveBody is the comparison itself, named so the regression file can re-run it under the
// seeds that once found bugs.
func propNaiveBody(t *rapid.T) {
	{
		b := newBothEngines(t)
		b.recording = true
		defer stats().flush()

		// The action mix is shaped by a measurement rather than by taste.
		//
		// This test can only see a bug in intra-level ordering when a level holds two orders
		// from different accounts and a taker then consumes that level strictly partially, so
		// its power goes as n^2 / W_eff: n resting orders per side, W_eff = 1 / sum(p_i^2) the
		// effective width of the price distribution. W_eff is not a lever, because rapid's
		// Int64Range is nowhere near uniform and its effective width saturates around 40 however
		// wide the nominal band, so widening past about a hundred ticks buys nothing at all. n
		// is the lever, and n was 0.11 to 0.18 orders per side: the book was empty almost all of
		// the time, and the generator was faithfully checking a book that could not have the bug.
		//
		// Measured (2026-08-02) by injecting the inversion into Book.Best, newest first instead
		// of oldest, over 100 runs of 100 checks with an unmutated control arm at every step:
		//
		//	                                       before    after
		//	resting orders per side, pair           0.183    0.723
		//	resting orders per side, binary         0.109    0.633
		//	actions leaving something resting        4.4%    23.9%
		//	cancels accepted, of those sent          9.8%    66.2%
		//	runs detecting within 100 checks           76      100
		//	per check detection probability        0.0154   0.1238
		//	median checks to first failure             30        6
		//	false positives, control arm            0/100    0/100
		//
		// Three changes, in the order of what they bought. Order entry is 40% of the stream
		// against 20% cancels, where it was 25% against 25% and two thirds of the placements
		// could not rest at all. Quotes are passive and priced one or two ticks off a fixed mid,
		// so they rest and stack instead of crossing on arrival. Halts resume three times in
		// four, because a fair coin left the binary market shut half the time and refused 21% of
		// its placements. What the mix must not lose it did not lose: market orders and ioc/fok
		// are within 10% of their old share of the stream, and cancels still get refused.
		//
		// The n^2 law does not survive the change intact, which is worth knowing. n rose 4.65
		// times, which predicts 17 times the power once the pair market's slightly wider W_eff
		// is accounted for; the measured gain is 8.1 times. Fitting the exponent over three
		// configurations gives 1.83 while the book is nearly empty and 0.99 once it is not.
		// Detection needs a taker to arrive at a contested level while it is still contested,
		// and adding makers lengthens queues without adding takers, so the second half of the
		// conjunction gives back part of what the first half won.
		t.Repeat(map[string]func(*rapid.T){
			// Quotes and takes are separate actions rather than one "place" that decides
			// which it is, because rapid draws actions uniformly from the map: splitting
			// them is how the mix is set. Two of the five actions place an order, so 40% of
			// the stream is order entry against 20% cancels, which is what lets the book
			// accumulate instead of sitting empty.
			"quote": func(t *rapid.T) {
				stats().action()
				v := drawVenue(t)
				side := engine.SideBuy
				if rapid.Bool().Draw(t, "sell") {
					side = engine.SideSell
				}
				// Passive: a buy below the mid, a sell above it, one or two ticks out. Both
				// halves of the reason are load bearing. Passive means the order rests
				// instead of trading on arrival, which is the only way a level ever holds
				// two orders. One or two ticks means it rests on one of two prices per
				// side, which is what makes those two orders land on the same one.
				distance := rapid.Int64Range(1, 2).Draw(t, "distance")
				price := v.mid - distance
				if side == engine.SideSell {
					price = v.mid + distance
				}
				tif := engine.TIFGTC
				// One quote in ten is impatient, which is the other half of ioc and fok:
				// the path where nothing matches and the order goes straight to cancelled.
				if rapid.IntRange(0, 9).Draw(t, "impatient") == 0 {
					tif = rapid.SampledFrom([]engine.TimeInForce{
						engine.TIFIOC, engine.TIFFOK,
					}).Draw(t, "tif")
				}
				b.place(t, v.market, side, engine.Price(price), engine.OrderTypeLimit, tif)

				// Half the quotes are two sided, which is what a market maker does and what
				// keeps the book refilling faster than takers and cancels empty it. The
				// resting population is the whole lever on this test's power, and this is
				// the cheapest place to buy it: one more command, no new price.
				if rapid.Bool().Draw(t, "two sided") {
					d := rapid.Int64Range(1, 2).Draw(t, "mirror distance")
					other, mirror := engine.SideSell, v.mid+d
					if side == engine.SideSell {
						other, mirror = engine.SideBuy, v.mid-d
					}
					b.place(t, v.market, other, engine.Price(mirror), engine.OrderTypeLimit, engine.TIFGTC)
				}
			},
			"take": func(t *rapid.T) {
				stats().action()
				v := drawVenue(t)
				side := engine.SideBuy
				if rapid.Bool().Draw(t, "sell") {
					side = engine.SideSell
				}
				// Aggressive: priced through the mid, so it consumes whatever is quoted on
				// the other side. Takers are not optional coverage. Detection of an
				// intra-level ordering bug needs a level to be consumed strictly partially,
				// so a book that only ever grows is as blind as a book that stays empty.
				distance := rapid.Int64Range(1, 2).Draw(t, "distance")
				price := v.mid + distance
				if side == engine.SideSell {
					price = v.mid - distance
				}
				tif := rapid.SampledFrom([]engine.TimeInForce{
					engine.TIFGTC, engine.TIFIOC, engine.TIFFOK,
				}).Draw(t, "tif")
				kind := engine.OrderTypeLimit
				if rapid.IntRange(0, 2).Draw(t, "market order") == 0 {
					kind, price = engine.OrderTypeMarket, 0
				}
				b.place(t, v.market, side, engine.Price(price), kind, tif)
			},
			"cancel": func(t *rapid.T) {
				stats().action()
				// Cancel something that is actually on the book, most of the time. The
				// recorded lesson is that an early flow generator cancelled orders that had
				// already filled and had 97% of its cancels refused: a generator that
				// mostly produces rejections is testing the rejection path and calling it
				// coverage. The refusals are still worth some of the stream, which is what
				// the one in five is for, so both the accepted and the refused cancel paths
				// run.
				b.pruneLive()
				stale := rapid.IntRange(0, 4).Draw(t, "stale") == 0
				pool := b.live
				if stale || len(pool) == 0 {
					pool = b.orders
				}
				if len(pool) == 0 {
					stats().cancel(false, false, false)
					return
				}
				i := rapid.IntRange(0, len(pool)-1).Draw(t, "order")
				id := pool[i]
				o, ok := b.real.Order(propTenant, id)
				if !ok {
					stats().cancel(false, false, false)
					return
				}
				resting := o.IsResting()
				if resting {
					b.forget(id)
				}
				err := b.apply(t, engine.CancelOrder{Order: id, Account: o.Account})
				stats().cancel(true, resting, err == nil)
			},
			"credit": func(t *rapid.T) {
				stats().action()
				b.apply(t, engine.Credit{
					Account:  rapid.SampledFrom(propAccounts).Draw(t, "account"),
					Currency: propCurrency,
					Amount:   engine.Amount(rapid.Int64Range(-5_000, 5_000).Draw(t, "amount")),
				})
			},
			"halt and resume": func(t *rapid.T) {
				stats().action()
				// Weighted towards resuming. A halted market takes no orders, so a fair coin
				// here leaves the binary market shut half the time and its book that much
				// emptier: 23% of placements were being refused for it. One in four keeps
				// the halted state, and the rejection path through it, well inside the
				// stream while letting the book live.
				status := engine.MarketStatusOpen
				if rapid.IntRange(0, 3).Draw(t, "halt") == 0 {
					status = engine.MarketStatusHalted
				}
				b.apply(t, engine.UpdateMarket{Market: propMarket, Status: &status})
			},
		})

		// Cancel everything, then settle. Both engines have to end holding nothing and with an
		// empty escrow, which is where the hold accounting finally has to agree exactly.
		b.recording = false
		open := engine.MarketStatusOpen
		b.apply(t, engine.UpdateMarket{Market: propMarket, Status: &open})
		for _, id := range b.orders {
			o, ok := b.real.Order(propTenant, id)
			if !ok || o.Status.Terminal() {
				continue
			}
			b.apply(t, engine.CancelOrder{Order: id, Account: o.Account})
		}

		for _, a := range propAccounts {
			for _, asset := range []engine.Asset{engine.Cash(propCurrency), engine.Cash("BTC"), engine.Contract(propMarket)} {
				realHeld := b.real.Ledger().Balance(propTenant, a, asset).Held
				oracleHeld := b.oracle.Held(a, asset)
				if realHeld != 0 || oracleHeld != 0 {
					t.Fatalf("with nothing resting, %s still holds %d of %s in the engine and %d in the oracle",
						a, realHeld, asset, oracleHeld)
				}
			}
		}

		b.apply(t, engine.ResolveMarket{
			Market: propMarket,
			Outcome: engine.Outcome{Kind: rapid.SampledFrom([]engine.OutcomeKind{
				engine.OutcomeYes, engine.OutcomeNo, engine.OutcomeVoid,
			}).Draw(t, "outcome")},
			CancelResting: true,
		})
	}
}
