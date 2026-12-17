package difftest

import (
	"fmt"
	"math/rand"

	"github.com/clobberhq/clobber/engine"
)

// A generator that produces order flow shaped like a market rather than like a random number
// generator.
//
// This exists because of a specific embarrassment. Both differential harnesses passed happily with
// time priority deliberately inverted in the real engine, and the reason was not the comparison: it
// was that prices drawn uniformly over a wide range almost never put two orders from different
// accounts on the same level, and a book whose levels hold one order each cannot exercise time
// priority at all. The generator was testing a book that could not have the bug.
//
// Real flow is not uniform in any of the ways that matter:
//
//   - It arrives in bursts with quiet in between, so queues build and drain rather than staying
//     shallow.
//   - It clusters at the touch, which is the only place time priority is contested.
//   - Cancels vastly outnumber trades on any real venue, and cancel paths are where book
//     bookkeeping goes wrong.
//   - Occasionally somebody sweeps several levels at once, emptying the book, which is the state
//     transition most likely to strand a hold or leave a stale level behind.
//   - A market maker keeps quoting both sides, so the book refills instead of dying out.
//
// This captures most of what makes real market data valuable for finding bugs, without a gigabyte
// of it. What it does not capture, and what real data still would, is the shape nobody thought to
// generate. That is the argument for the LOBSTER conformance test next door.

// Flow generates a stream of commands with market microstructure. It is deterministic from its
// seed: a failure is always reproducible.
type Flow struct {
	rng      *rand.Rand
	market   engine.MarketID
	accounts []engine.AccountID
	// mid is where the book is centred, and it walks as trades happen.
	mid      int64
	minPrice int64
	maxPrice int64
	// live are the orders believed to be resting, which is what makes cancels realistic: a
	// generator that cancels random ids mostly cancels nothing. owners remembers who placed
	// each one, since a cancel has to come from the account that owns it, and is pruned along
	// with live: keeping it for every order ever generated made this harness leak about sixty
	// bytes per order, which then showed up in the soak test as though the engine were leaking.
	live    []engine.OrderID
	owners  map[engine.OrderID]engine.AccountID
	resting func(engine.OrderID) bool
	next    int
	// burst counts down the orders left in the current burst; zero means quiet.
	burst int
	now   func() int64
}

// FlowConfig is what a flow needs to know about the market it is trading.
type FlowConfig struct {
	Market   engine.MarketID
	Accounts []engine.AccountID
	Mid      int64
	MinPrice int64
	MaxPrice int64
	// Resting answers whether an order is still on the book. Without it the generator cancels
	// orders that already filled, and a run measured here had 97% of its cancels refused: the
	// cancel path, which is where book bookkeeping is most likely to be wrong, was barely
	// exercised at all. A generator that mostly produces rejections is testing the rejection
	// path and calling it coverage.
	Resting func(engine.OrderID) bool
	// Now reports what IssuedAt the consumer will stamp on the next command. With it the flow
	// emits the time-driven surface too: Ticks, expiring orders, post_only quotes, the odd
	// cancel_all. Nil keeps the pre-M3 mix, which is what the perf harness wants to measure.
	Now func() int64
}

func NewFlow(seed int64, cfg FlowConfig) *Flow {
	resting := cfg.Resting
	if resting == nil {
		resting = func(engine.OrderID) bool { return true }
	}
	return &Flow{
		rng:      rand.New(rand.NewSource(seed)),
		owners:   map[engine.OrderID]engine.AccountID{},
		market:   cfg.Market,
		accounts: cfg.Accounts,
		mid:      cfg.Mid,
		minPrice: cfg.MinPrice,
		maxPrice: cfg.MaxPrice,
		resting:  resting,
		now:      cfg.Now,
	}
}

// Next returns the next command in the stream. The mix is roughly what a venue sees: mostly quotes
// near the touch, many cancels, occasional aggression, rare sweeps.
func (f *Flow) Next() engine.CommandBody {
	// Bursts: most of the time the market is quiet, and then it is not. Trading in bursts is
	// what builds queues deep enough for priority to matter.
	if f.burst == 0 && f.rng.Intn(20) == 0 {
		f.burst = 5 + f.rng.Intn(40)
	}
	if f.burst > 0 {
		f.burst--
	}

	roll := f.rng.Intn(100)
	if f.now != nil {
		// The time-driven slice of the mix, only when the consumer told the flow what clock it
		// stamps: a tick that expires whatever came due, and the occasional panic button.
		switch {
		case roll >= 97:
			return engine.Tick{}
		case roll >= 95:
			return engine.CancelAll{Account: f.accounts[f.rng.Intn(len(f.accounts))]}
		}
	}
	switch {
	case roll < 45:
		return f.quote()
	case roll < 80:
		// Cancels outnumber everything else, which is true of any real venue and is where book
		// bookkeeping is most likely to be wrong.
		return f.cancel()
	case roll < 95:
		return f.aggress()
	default:
		return f.sweep()
	}
}

// quote places a passive order near the touch, where the queue is.
func (f *Flow) quote() engine.CommandBody {
	side := engine.SideBuy
	// A tight, skewed distance from the mid: mostly one or two ticks, occasionally further out.
	// This is what puts several orders on the same level.
	distance := int64(1 + f.rng.Intn(3))
	if f.rng.Intn(5) == 0 {
		distance = int64(1 + f.rng.Intn(20))
	}
	price := f.mid - distance
	if f.rng.Intn(2) == 0 {
		side = engine.SideSell
		price = f.mid + distance
	}
	body := f.order(side, f.clamp(price), engine.TIFGTC, engine.OrderTypeLimit)
	if f.now != nil {
		place := body.(engine.PlaceOrder)
		// A slice of the passive flow carries the modifiers: post_only quotes (some of which
		// will be refused at the touch, which is the point), and expiries near enough to
		// actually arrive inside a run.
		switch f.rng.Intn(10) {
		case 0:
			place.PostOnly = true
		case 1:
			place.ExpiresAt = f.now() + int64(1+f.rng.Intn(200))*1_000_000
		}
		return place
	}
	return body
}

// aggress crosses the spread for a small size, the ordinary taker.
func (f *Flow) aggress() engine.CommandBody {
	side := engine.SideBuy
	price := f.mid + int64(1+f.rng.Intn(3))
	if f.rng.Intn(2) == 0 {
		side = engine.SideSell
		price = f.mid - int64(1+f.rng.Intn(3))
	}
	tif := engine.TIFGTC
	if f.rng.Intn(3) == 0 {
		tif = engine.TIFIOC
	}
	return f.order(side, f.clamp(price), tif, engine.OrderTypeLimit)
}

// sweep takes several levels at once, which is the transition most likely to leave the book in a
// state nobody tested: levels emptied, holds released in bulk, the touch jumping.
func (f *Flow) sweep() engine.CommandBody {
	side := engine.SideBuy
	if f.rng.Intn(2) == 0 {
		side = engine.SideSell
	}
	// The mid moves after a sweep, which is what makes the book wander instead of sitting on one
	// price forever.
	if side == engine.SideBuy {
		f.mid += int64(f.rng.Intn(3))
	} else {
		f.mid -= int64(f.rng.Intn(3))
	}
	f.mid = f.clamp(f.mid)

	body := f.order(side, 0, engine.TIFIOC, engine.OrderTypeMarket)
	place := body.(engine.PlaceOrder)
	place.Qty = engine.Qty(50 + f.rng.Intn(200)) // big enough to clear several levels
	return place
}

// cancel picks an order that is probably still resting. Cancelling ids at random would mostly
// cancel nothing and would not exercise the path that matters.
func (f *Flow) cancel() engine.CommandBody {
	// Drop the ones that filled or expired while they sat here, so what is left is genuinely
	// cancellable. Sweeping from the front costs nothing amortised and keeps the list honest.
	for len(f.live) > 0 && !f.resting(f.live[0]) {
		delete(f.owners, f.live[0])
		f.live = f.live[1:]
	}
	if len(f.live) == 0 {
		return f.quote()
	}
	// Prefer the oldest, which is what a market maker pulling stale quotes actually does, but
	// reach into the middle often enough to exercise removal from inside a level.
	i := 0
	if f.rng.Intn(3) > 0 {
		i = f.rng.Intn(len(f.live))
	}
	id := f.live[i]
	f.live = append(f.live[:i], f.live[i+1:]...)
	account := f.accountFor(id)
	delete(f.owners, id)
	if !f.resting(id) {
		return f.quote()
	}
	return engine.CancelOrder{Order: id, Account: account}
}

func (f *Flow) order(side engine.Side, price int64, tif engine.TimeInForce, kind engine.OrderType) engine.CommandBody {
	f.next++
	id := engine.OrderID(fmt.Sprintf("flow_%d", f.next))
	account := f.accounts[f.rng.Intn(len(f.accounts))]
	// Only orders that can rest are worth remembering: the rest are gone before anyone could
	// cancel them, and keeping them is what made this leak.
	if tif == engine.TIFGTC && kind == engine.OrderTypeLimit {
		f.owners[id] = account
		f.live = append(f.live, id)
	}
	// Sizes are small relative to the book so orders queue up behind each other instead of every
	// taker clearing a level in one go. The occasional larger one keeps it from being uniform.
	qty := int64(1 + f.rng.Intn(20))
	if f.rng.Intn(10) == 0 {
		qty = int64(20 + f.rng.Intn(80))
	}
	return engine.PlaceOrder{
		Order: id, Account: account, Market: f.market, Side: side,
		OrderTp: kind, TIF: tif, Price: engine.Price(price), Qty: engine.Qty(qty),
	}
}

func (f *Flow) accountFor(id engine.OrderID) engine.AccountID { return f.owners[id] }

func (f *Flow) clamp(p int64) int64 {
	if p < f.minPrice {
		return f.minPrice
	}
	if p > f.maxPrice {
		return f.maxPrice
	}
	return p
}
