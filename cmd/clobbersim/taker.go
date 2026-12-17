package main

// The taker: Poisson arrivals crossing the spread, mostly marketable IOC limits with the odd
// market order and the odd two-level sweep. Its side bias drifts slowly, so the last price walks
// somewhere instead of oscillating around a fixed point.

import (
	"context"
	"errors"
	"math/rand"
	"time"
)

type taker struct {
	c       *client
	mk      *marketMath
	account string
	rate    float64 // arrivals per second, unless pace says otherwise
	pace    *pace   // the environment's pace from its dashboard panel, nil for a static key
	rnd     *rand.Rand
	logf    func(string, ...any)
	ask     func() // tells the faucet the bankroll is short; see maker.ask

	bias           float64 // probability the next arrival buys
	pauseTil       time.Time
	lastBalanceLog time.Time

	// fails collapses a run of failed arrivals into the first, one line per quiet window, and
	// a recovery. One per taker, so a dead market does not silence a live one.
	fails streak
	// run is the arrival in flight, so reactTo can report a failure at the step it happened
	// on rather than as a loose line.
	pass *pass
}

// takerSteps is what one arrival is made of.
//
//	1 book   the two levels it needs to cross
//	2 order  the market, sweep or marketable IOC it sends
//	3 done   what came back
//
// The whole bracket is at debug, arrivals included: the info level carries the window
// (stats.go), never the arrivals inside it. What reaches info here is a failure that has been
// going long enough to be an outage, and the line that says it ended.
const takerSteps = 3

func (t *taker) routine() *routine {
	return &routine{
		name:   "taker",
		steps:  takerSteps,
		mark:   "🎯",
		glyphs: map[string]string{"book": "📖", "order": "🎯", "done": "✅"},
		logf:   t.logf,
	}
}

func newTaker(c *client, mk *marketMath, account string, rate float64, seed int64, logf func(string, ...any)) *taker {
	return &taker{
		c: c, mk: mk, account: account, rate: rate,
		rnd: rand.New(rand.NewSource(seed)), logf: logf, ask: func() {},
		bias: 0.5,
	}
}

func (t *taker) currentRate() float64 {
	if t.pace != nil {
		return t.pace.rate()
	}
	return t.rate
}

func (t *taker) run(ctx context.Context) {
	for {
		wait, due := nextWait(t.rnd, t.currentRate())
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
			if !due || time.Now().Before(t.pauseTil) {
				continue
			}
			t.arrive(ctx)
		}
	}
}

func (t *taker) arrive(ctx context.Context) {
	t.pass = t.routine().start("arrival")
	t.pass.announce("on %s, Poisson at %.4g/s", t.mk.symbol, t.currentRate())
	// The bias drifts a little each arrival and mean-reverts weakly toward balance.
	t.bias += (t.rnd.Float64()-0.5)*0.06 + (0.5-t.bias)*0.02
	if t.bias < 0.2 {
		t.bias = 0.2
	}
	if t.bias > 0.8 {
		t.bias = 0.8
	}
	side := "sell"
	if t.rnd.Float64() < t.bias {
		side = "buy"
	}

	book, err := t.c.book(ctx, t.mk.symbol, 2)
	if err != nil {
		t.pass.at(1, "book")
		t.reactTo(err)
		return
	}
	t.pass.at(1, "book")
	t.recovered()
	opposite := book.Asks
	if side == "sell" {
		opposite = book.Bids
	}
	if len(opposite) == 0 {
		return // nothing to cross; the maker will be back
	}

	// Size: mostly small, occasionally an order of magnitude larger. The heavy tail is what makes
	// some arrivals eat two or three levels while most take the touch and leave, so the tape has
	// prints of different weight instead of one size repeated.
	lots := int64(t.rnd.Intn(3) + 1)
	if t.rnd.Float64() < 0.08 {
		lots *= int64(4 + t.rnd.Intn(9))
	}
	roll := t.rnd.Float64()
	var ack orderAck
	kind := "ioc"
	switch {
	case roll < 0.10:
		// A market order: the docs' own example of "just take what is there".
		kind = "market"
		ack, err = t.c.place(ctx, t.account, orderReq{
			Market: t.mk.symbol, Side: side, Type: "market", Qty: t.mk.qtyStr(lots),
		})
	case roll < 0.25 && len(opposite) > 1:
		// A two-level sweep: price through the second level, size past the first.
		kind = "sweep"
		l0, perr := t.mk.qtyLots(opposite[0][1])
		if perr != nil {
			return
		}
		ticks, perr := t.mk.priceTicks(opposite[1][0])
		if perr != nil {
			return
		}
		ack, err = t.c.place(ctx, t.account, orderReq{
			Market: t.mk.symbol, Side: side, Type: "limit",
			Price: t.mk.priceStr(ticks), Qty: t.mk.qtyStr(l0 + lots),
			TimeInForce: "ioc",
		})
	default:
		// The bread and butter: a marketable IOC limit at the touch.
		ticks, perr := t.mk.priceTicks(opposite[0][0])
		if perr != nil {
			return
		}
		ack, err = t.c.place(ctx, t.account, orderReq{
			Market: t.mk.symbol, Side: side, Type: "limit",
			Price: t.mk.priceStr(ticks), Qty: t.mk.qtyStr(lots),
			TimeInForce: "ioc",
		})
	}
	t.pass.at(2, "order")
	if err != nil {
		// Per arrival, at debug, for the same reason the maker's placements are: the info level
		// carries the window (stats.go), not the arrivals inside it.
		t.pass.note("taker %s %s %s refused: %v", t.mk.symbol, side, kind, err)
		t.reactTo(err)
		return
	}
	t.recovered()
	t.pass.doneAt(levelDebug, "taker %s %s %s -> %s (%d fills)",
		t.mk.symbol, side, kind, ack.Status, len(ack.Fills))
}

// recovered says the cell is answering again, once, after a streak of failures. It is the line
// that closes an outage, and without it a log shows a wall of failures and then nothing, which
// reads the same as a bot that died.
func (t *taker) recovered() {
	if n, since, ok := t.fails.recovered(); ok {
		t.pass.say("✅ taker on %s: the cell is answering again after %d failed arrivals in %s",
			t.mk.symbol, n, since.Round(time.Second))
	}
}

func (t *taker) reactTo(err error) {
	switch {
	case isCode(err, "market_not_open"), isCode(err, "conflict"), isCode(err, "not_found"):
		t.pauseTil = time.Now().Add(30 * time.Second)
	case isCode(err, "insufficient_balance"):
		// Per arrival, self-healing, logged at most once a minute, and the
		// faucet hears about every one of them (see maker.reactTo).
		t.ask()
		if time.Since(t.lastBalanceLog) > time.Minute {
			t.lastBalanceLog = time.Now()
			t.logf("taker on %s refused for balance (throttled): %v", t.mk.symbol, err)
		}
	default:
		if errors.Is(err, context.Canceled) {
			return // shutdown, not the market saying no; see maker.reactTo
		}
		// A cell that is down refuses every arrival, twice a second, forever. The streak keeps
		// the first (a warning: one refused arrival is normal), one line per quiet window after
		// that (an error: a failure still going a minute later is an outage), and the count.
		if rep := t.fails.fail(err.Error()); rep.say {
			t.pass.failAt(rep.level, "taker on %s: %v (failure %d, failing for %s)",
				t.mk.symbol, err, rep.n, rep.since.Round(time.Second))
		}
	}
}
