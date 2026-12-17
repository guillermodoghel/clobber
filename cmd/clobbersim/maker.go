package main

// The market maker: quotes a ladder of L levels per side around a fair value that random-walks
// in ticks, clamped inside the market's range. The piece that makes the book believable is the
// inventory skew: as the maker gets long, its effective fair drops, so its own quotes lean
// against the position and the tape mean-reverts instead of trending forever on a symmetric
// ornament. A requote is two requests whatever the depth (one cancel_all, one batch), so depth is
// free and the ladder is as deep as the plan says.
//
// What it knows about itself it READS, it does not believe. The position comes from
// GET /v1/accounts/{id}/positions through the shared wallet (wallet.go), the ask side's legal
// shape is derived from it (ladder.go), and a refusal is a bounded setback rather than a
// permanent one. The predecessor of this arrangement derived its inventory from polled fills,
// took the first refused sell as proof it was long, and quoted a single ask for the life of the
// process: every binary and scalar market on the demo cell was in that state within seconds of
// every start, which is what the landing's hero was reading.

import (
	"context"
	"errors"
	"fmt"
	"math"
	"math/rand"
	"time"
)

// heartbeatEvery is how often each maker says whether it is quoting. Slow, because it is one info
// line per market forever and the log has to stay readable; fast enough that an hour of silence is
// twelve missing lines and not one. See beat().
const heartbeatEvery = 5 * time.Minute

// consolidationWindow is the CAP on how long one sell refused for balance holds the maker to a
// single ask. It is a cap and not a duration: what normally ends the window is the wallet reading
// again, since the reason to consolidate is not the refusal itself but the wrong belief behind it,
// and a belief that has been repaired is no reason to keep quoting one order. The cap is what
// covers the case where the wallet never answers at all.
//
// Bounded either way, and that is the whole point: the flag this replaces was set once and never
// cleared, so a market that had one bad second quoted one ask until the process was restarted.
const consolidationWindow = 30 * time.Second

// budgetUnbounded is the budget of a maker that has no balance reading yet. Not zero: an unknown
// budget is no constraint at all, and the plan is the one that was asked for, with the engine's
// refusal as the fallback, which is the fallback the demo ran on for a month. An unknown POSITION
// is a different matter and does constrain the plan, because guessing it wrong is refused.
const budgetUnbounded = int64(1) << 62

type maker struct {
	c       *client
	mk      *marketMath
	account string
	levels  int
	requote time.Duration
	// cadence, when set, replaces requote on every cycle: the environment's pace stretches it
	// (pace.go). Nil for a static key, which keeps the flag's cadence.
	cadence func() time.Duration
	rnd     *rand.Rand
	logf    func(string, ...any)
	// ask tells the faucet the bankroll is short. Set by the discovery loop; a no-op in the
	// tests and anywhere else that runs a bot without one.
	ask func()
	// reread tells the wallet its view is wrong. Set beside ask, and the other half of a
	// refusal's recovery: the faucet fixes the money, this fixes the belief.
	reread func()
	// wallet is where the position and the balance come from, read from memory at the top of a
	// cycle. Nil is legal and means "never fresh", which is the shape a unit test drives.
	wallet *wallet

	fair      int64   // in ticks above min_price
	vol       float64 // volatility regime, a slow walk of its own
	volScale  float64 // the operator's multiplier on top of the regime (-vol)
	baseLots  int64
	budgetPct int

	// position is the last KNOWN position in this market, signed lots, and anchor is the first
	// one this maker ever saw. The skew leans on the difference rather than on the level: a
	// binary or a scalar starts flat so the anchor is zero and the two are the same number, but
	// a pair market's position is a base currency balance stocked at the bankroll level, and a
	// maker that read a hundred thousand lots of GEMS as "long" would saturate its skew on the
	// first cycle and never quote a bid again.
	position int64
	anchor   int64
	anchored bool

	resting    []string
	bids, asks int    // levels standing after the last requote, for the heartbeat
	lastMode   string // the ask mode of the last plan, for the heartbeat
	lastQuote  time.Time
	lastBudget int64
	// refusedAt is when a sell was last refused for balance, and consolidateTil the cap on what
	// that costs. See consolidating().
	refusedAt      time.Time
	consolidateTil time.Time
	pauseTil       time.Time
	lastBalanceLog time.Time
	needSweep      bool
	heartbeat      time.Duration

	// fails collapses a run of failed cycles into the first, one line per quiet window, and a
	// recovery. One per maker, so a dead market does not silence a live one.
	fails streak
	// pass is the cycle in flight, so a failure reports the step it happened on rather than
	// arriving as a loose line with nothing around it.
	pass *pass
}

// makerSteps is what one requote is made of.
//
//	1 position  what the account holds, read from the wallet's last pass, no IO
//	2 quote     the fair value walked, skewed against the position, and the ladder planned
//	3 rest      cancel what is up, place the new ladder with one batch
//	4 done      the ladder that is standing now
//
// The whole bracket is at debug: this runs every requote interval per market, and the per order
// account it belongs to is half a million lines a day (see rest). What reaches info is a failure
// that has lasted long enough to be an outage, the line that says it ended, and the heartbeat.
const makerSteps = 4

func (m *maker) routine() *routine {
	return &routine{
		name:   "maker",
		steps:  makerSteps,
		mark:   "📊",
		glyphs: map[string]string{"position": "📐", "quote": "📈", "rest": "📊", "done": "✅"},
		logf:   m.logf,
	}
}

func newMaker(c *client, mk *marketMath, account string, levels int, requote time.Duration, seed int64, logf func(string, ...any)) *maker {
	rnd := rand.New(rand.NewSource(seed))
	total := mk.ticksTotal()
	m := &maker{
		c: c, mk: mk, account: account, levels: levels, requote: requote,
		rnd: rnd, logf: logf, ask: func() {}, reread: func() {},
		// Start somewhere strictly inside the range, biased toward the middle.
		fair:      total/4 + rnd.Int63n(total/2+1),
		vol:       1,
		volScale:  1,
		baseLots:  5,
		budgetPct: defaultBudgetPct,
		heartbeat: heartbeatEvery,
	}
	return m
}

// setVolScale tunes how far the fair value walks, from the operator's -vol flag: the sandbox can
// be made calmer or livelier by restarting the service, without a new binary. Nonsense values are
// ignored rather than allowed to freeze the tape or send it through the walls.
func (m *maker) setVolScale(v float64) {
	if v <= 0 || v > 10 || math.IsNaN(v) {
		return
	}
	m.volScale = v
}

// setBudgetPct is the operator's -quote-budget: what share of the account's available settlement
// balance one market's ladder may hold. Nonsense values keep the default rather than letting a
// typo either strand the bots at one lot or let one market eat the whole bankroll.
func (m *maker) setBudgetPct(pct int) {
	if pct < 1 || pct > 100 {
		return
	}
	m.budgetPct = pct
}

// maxInventory is where the skew saturates: at this many lots away from where this maker started,
// its effective fair has moved a full spread against the position.
func (m *maker) maxInventory() int64 { return m.baseLots * 10 }

func (m *maker) run(ctx context.Context) {
	defer func() {
		// Shutdown leaves a clean book: cancel what we tracked, then sweep for orders whose
		// ack a dying context swallowed (placed server-side, id never learned).
		wctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
		m.cancelAll(wctx)
		m.sweepStragglers(wctx)
	}()
	t := time.NewTimer(m.interval())
	defer t.Stop()
	beat := time.NewTicker(m.heartbeatEvery())
	defer beat.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-beat.C:
			m.beat()
		case <-t.C:
			if !time.Now().Before(m.pauseTil) {
				m.cycle(ctx)
			}
			t.Reset(m.interval())
		}
	}
}

// interval is the wait before the next requote: the flag's cadence, stretched by the pace.
func (m *maker) interval() time.Duration {
	if m.cadence != nil {
		return m.cadence()
	}
	return m.requote
}

func (m *maker) heartbeatEvery() time.Duration {
	if m.heartbeat <= 0 {
		return heartbeatEvery
	}
	return m.heartbeat
}

// beat is the per market heartbeat, readable from outside: clobbersim writes no files, so what an
// operator and a monitor can both see is a line in the journal, which clobberlogs forwards.
//
// It is written from the run loop's own select ON PURPOSE. A cycle that wedges (a request that
// never returns, a bot goroutine that is gone) stops this line too, and the absence of it is the
// signal: the process alive with its trading loop silent, which is the outage CLO-120 describes
// and which nobody noticed for an hour.
//
// Two phrases here are load bearing and must not be reworded without the monitor changing with
// them: "maker heartbeat" is what selects these lines, and "quoting both sides" is what a healthy
// one is counted by. See deploy/newrelic/monitors.json.
func (m *maker) beat() {
	if m.lastQuote.IsZero() {
		m.logf("💓 maker heartbeat: %s not quoting, no requote has completed yet (position %s)",
			m.mk.symbol, m.positionWord())
		return
	}
	shape := "one sided"
	switch {
	case m.bids > 0 && m.asks > 0:
		shape = "quoting both sides"
	case m.bids == 0 && m.asks == 0:
		shape = "not quoting"
	}
	m.logf("💓 maker heartbeat: %s %s, %d bids and %d asks (%s ask side, position %s), last requote %s ago",
		m.mk.symbol, shape, m.bids, m.asks, m.modeWord(), m.positionWord(),
		time.Since(m.lastQuote).Round(time.Second))
}

// sweepStragglers cancels every live order of the maker's account in this market, tracked or
// not: the recovery for a lost ack. Run at shutdown always, and after any cycle that saw a
// transport error on a place. One cancel_all, which is exactly "everything of mine in this
// market" and needs no listing first.
func (m *maker) sweepStragglers(ctx context.Context) {
	if err := m.c.cancelAllIn(ctx, m.account, m.mk.symbol); err != nil && ctx.Err() == nil {
		m.reactTo(err)
	}
	m.resting = m.resting[:0]
}

func (m *maker) cycle(ctx context.Context) {
	m.pass = m.routine().start("requote")
	m.pass.announce("on %s, every %s, %d levels a side", m.mk.symbol, m.requote, m.levels)

	// Step 1 costs no request at all: the wallet's own goroutine keeps the view current and this
	// reads it out of memory. That is what pays for the depth, since it replaces one fills poll
	// per market per requote with one positions read per ACCOUNT (see wallet.go).
	m.pass.at(1, "position")
	view, fresh := m.walletView()
	pos := m.positionIn(view, fresh)
	budget := m.budgetIn(view, fresh)
	if pos.known {
		if !m.anchored {
			m.anchor, m.anchored = pos.lots, true
		}
		m.position = pos.lots
	}

	m.pass.at(2, "quote")
	m.walkFair()

	// Skew: the effective fair leans against the position, up to a full spread at saturation,
	// and it is measured from where this maker started rather than from zero (see the anchor).
	spread := m.spreadTicks()
	half := (spread + 1) / 2
	centre := centreFor(m.fair-m.skewTicks(spread), half, m.levels, m.mk.ticksTotal())

	// The consolidation window: a sell refused for balance holds this market to one ask, which
	// it expresses by planning as if it did not know its position, since that is precisely what
	// the refusal has just told it.
	planned := pos
	if m.consolidating(view, fresh) {
		planned = positionView{}
	}
	plan := planLadder(ladderInput{
		mk: m.mk, centre: centre, half: half, levels: m.levels,
		baseLots: m.baseLots, pos: planned, budget: budget,
	})
	m.lastMode = plan.mode.String()

	m.pass.note("maker %s quoting: fair %s, centre %s, spread %d ticks, %s ask side, position %s",
		m.mk.symbol, m.mk.priceStr(m.fair), m.mk.priceStr(centre), spread, plan.mode,
		m.positionWord())
	if plan.reason != "" {
		// The one line that keeps a shallow book from being a mystery: it is shorter than it
		// was asked to be, and this says which constraint made it so.
		m.pass.note("maker %s ladder shortened: %s", m.mk.symbol, plan.reason)
	}

	m.pass.at(3, "rest")
	if m.needSweep {
		m.needSweep = false
		m.sweepStragglers(ctx)
	} else {
		m.cancelAll(ctx)
	}
	m.restLadder(ctx, plan.orders(m.mk))
	m.pass.doneAt(levelDebug, "maker %s quoted %d orders (%d bids, %d asks), position %s",
		m.mk.symbol, len(m.resting), m.bids, m.asks, m.positionWord())
}

// skewTicks is how far the effective fair leans against the position, saturating at a full spread.
//
// It is measured from the anchor, not from zero, and that distinction is the difference between a
// working pair maker and one that never quotes a bid again. A binary or a scalar account starts
// flat, so its anchor is zero and the skew is simply the position. A pair market's position is a
// base currency balance that the faucet stocks at the bankroll level, so its first reading is a
// hundred thousand lots of GEMS: read as a raw position that saturates the skew on the opening
// cycle and stays there, and the maker would lean a full spread against a position it never took.
func (m *maker) skewTicks(spread int64) int64 {
	if !m.anchored {
		return 0
	}
	skew := (m.position - m.anchor) * spread / m.maxInventory()
	if skew > spread {
		return spread
	}
	if skew < -spread {
		return -spread
	}
	return skew
}

// consolidating reports whether this cycle has to quote the one ask that is legal under every
// position.
//
// A refusal for balance opens the window. What CLOSES it is a wallet view read after the refusal,
// because the thing that was wrong was the belief and not the market: once the position has been
// re-read, planning on it is no longer a guess, and holding the book to one ask past that point
// would be the sticky flag all over again with a nicer name. The cap closes it regardless, so a
// wallet that has stopped answering cannot pin a market to one ask forever either.
func (m *maker) consolidating(v walletView, fresh bool) bool {
	if m.refusedAt.IsZero() || !time.Now().Before(m.consolidateTil) {
		return false
	}
	return !fresh || !v.at.After(m.refusedAt)
}

// walletView is the snapshot the cycle plans on. A maker built without a wallet (the unit tests,
// and any future bot that does not want one) is simply never fresh, which is the consolidated
// path and is legal under every position.
func (m *maker) walletView() (walletView, bool) {
	if m.wallet == nil {
		return walletView{}, false
	}
	return m.wallet.snapshot()
}

// positionIn reads this market's position out of the wallet's view.
//
// Two surfaces, because the contract has two. A binary or a scalar mints contracts, so its
// position is a row of GET /v1/accounts/{id}/positions, and a market the listing omits is a market
// the account is FLAT in, which is an answer and not an absence. A pair market moves the base
// currency itself, never appears in that listing at all, and its position is the base currency
// balance: total, not available, because available is net of what this maker's own resting asks
// already hold, and a maker that read that as its position would believe itself permanently short
// of its own quotes.
func (m *maker) positionIn(v walletView, fresh bool) positionView {
	if !fresh {
		return positionView{}
	}
	if m.mk.kind == "pair" {
		b, ok := v.balances[m.mk.base]
		if !ok {
			return positionView{}
		}
		minor, err := parseDec(b.Total, m.mk.baseScale)
		if err != nil {
			return positionView{}
		}
		lots, err := lotsOfBaseMinor(minor, m.mk.lot, m.mk.qtyScale, m.mk.baseScale)
		if err != nil {
			return positionView{}
		}
		return positionView{lots: lots, known: true}
	}
	raw, listed := v.position(m.mk.symbol)
	if !listed {
		return positionView{lots: 0, known: true}
	}
	lots, err := m.mk.qtyLotsSigned(raw)
	if err != nil {
		return positionView{}
	}
	return positionView{lots: lots, known: true}
}

// budgetIn is what this market's plan may hold: a share of the account's AVAILABLE settlement
// balance. Available and not total, and the two are not interchangeable here. Total counts what
// the maker's own resting quotes are already holding, so a plan budgeted against it would commit
// the same money twice; the pair maker, whose asks are covered and cost no cash at all, would be
// the one to notice, by believing itself able to afford a bid ladder it cannot.
//
// The reading is taken with the PREVIOUS ladder still resting (the cancel comes after it), so it
// understates the budget by roughly what this market already holds. That is the safe direction and
// it is left alone: at the demo's numbers it is nowhere near binding, and the alternative is a plan
// built on money that is only free if a cancel that has not happened yet lands.
//
// No reading yet is not a budget of zero. See budgetUnbounded.
func (m *maker) budgetIn(v walletView, fresh bool) int64 {
	if !fresh {
		if m.lastBudget > 0 {
			return m.lastBudget
		}
		return budgetUnbounded
	}
	b, ok := v.balances[m.mk.settlement]
	if !ok {
		return budgetUnbounded
	}
	avail, err := parseDec(b.Available, m.mk.priceScale)
	if err != nil {
		return budgetUnbounded
	}
	budget := avail / 100 * int64(m.budgetPct)
	m.lastBudget = budget
	return budget
}

// positionWord and modeWord are what the log lines say about a maker that may not know either
// yet. "unknown" is a real state here and reads as one, rather than as a zero somebody has to
// decide how to interpret.
func (m *maker) positionWord() string {
	if !m.anchored {
		return "unknown"
	}
	return fmt.Sprintf("%d lots", m.position)
}

func (m *maker) modeWord() string {
	if m.lastMode == "" {
		return "no"
	}
	return m.lastMode
}

// recovered says the cell is answering again, once, after a streak of failures. Without it a log
// shows a wall of failures and then nothing, which reads the same as a bot that died.
func (m *maker) recovered() {
	if n, since, ok := m.fails.recovered(); ok {
		m.pass.say("✅ maker on %s: the cell is answering again after %d failed calls in %s",
			m.mk.symbol, n, since.Round(time.Second))
	}
}

// spreadTicks scales the quoted spread to the grid: wide enough to be visible, never degenerate.
// A fiftieth of the range was too wide once a market had thousands of ticks (GEMS-PLAY quotes a
// hundred PLAY on a one cent tick): every print alternating between a bid and an ask two percent
// apart is noise that hides the fair value's own movement, which is the thing worth watching.
func (m *maker) spreadTicks() int64 {
	s := m.mk.ticksTotal() / 200
	if s < 2 {
		s = 2
	}
	return s
}

// stepUnit scales one fair value step to the grid. A binary market has a hundred ticks between
// its bounds and a pair market can have ten thousand; one tick is a move in the first and
// invisible in the second.
func (m *maker) stepUnit() int64 {
	u := m.mk.ticksTotal() / 400
	if u < 1 {
		u = 1
	}
	return u
}

// walkFair steps the fair value. Three things separate a market from a metronome, and the chart
// shows all three: the step is scaled to the grid, the volatility itself drifts so the tape has
// quiet stretches and busy ones, and a rare shock jumps several units at once, which is what puts
// a real body on a candle. A weak pull toward the middle of the range keeps a long run from
// parking against a bound, where the walk would flatten out against the clamp.
func (m *maker) walkFair() {
	total := m.mk.ticksTotal()

	// The regime: a slow walk in [0.4, 3], mean-reverting to 1 so neither calm nor chaos lasts.
	m.vol += (m.rnd.Float64()-0.5)*0.2 + (1-m.vol)*0.02
	m.vol = math.Min(3, math.Max(0.4, m.vol))

	unit := float64(m.stepUnit()) * m.volScale
	step := unit * m.rnd.NormFloat64() * m.vol

	// The shock, roughly one requote in five hundred: a jump of several units, capped at a
	// twentieth of the range so it moves the chart without walking off it.
	if m.rnd.Float64() < 0.002 {
		jump := unit * (3 + m.rnd.Float64()*5) * m.vol
		if cap := float64(total) / 20; jump > cap {
			jump = cap
		}
		if m.rnd.Intn(2) == 0 {
			jump = -jump
		}
		step += jump
	}

	// The pull: weak, proportional to the distance from the middle, and the reason a walk this
	// much livelier than the old one still spends its time on screen.
	step += float64(total/2-m.fair) / 400

	m.fair = clamp(m.fair+int64(math.Round(step)), 1, total-1)
}

// restLadder places the whole ladder in one request.
//
// It used to be one request per level, which is what made the demo's books look abandoned: six
// placements plus a cancel, per market, per requote, against a request budget of eight a second
// shared by three markets and their takers. The ladder was rebuilt slower than the takers ate
// it, so the book was empty or one sided most of the time (measured 2026-09-06: two sides in 5
// of 12 samples a minute apart). A requote is two requests now, whatever the depth, which is
// what lets the ladder keep up and what makes deeper ladders free.
//
// The answer is positional: entry i belongs to order i, carrying either an ack or a refusal in
// the same vocabulary a single placement would have used. One reaction per batch, not one per
// entry, because a cell that is refusing refuses every level of the ladder and the operator does
// not need to hear it six times.
func (m *maker) restLadder(ctx context.Context, ladder []orderReq) {
	m.bids, m.asks = 0, 0
	if len(ladder) == 0 {
		return
	}
	entries, err := m.c.batch(ctx, m.account, ladder)
	if err != nil {
		m.pass.note("maker %s ladder of %d refused: %v", m.mk.symbol, len(ladder), err)
		if _, isAPI := err.(*apiError); !isAPI && ctx.Err() == nil {
			// The batch carries no idempotency key and is not retried, so a transport error
			// leaves orders that may or may not be resting: the next cycle sweeps by listing
			// instead of trusting the tracked ids.
			m.needSweep = true
		}
		m.reactTo(err)
		return
	}
	m.recovered()
	m.lastQuote = time.Now()
	var first error
	for i, entry := range entries {
		o := ladder[i]
		if e := entry.err(); e != nil {
			// Every placement, at debug: the per order account of what the bots are doing, which
			// is off by default because at eight requests a second it is half a million lines a
			// day. What stands in its place at info is the window in stats.go.
			m.pass.note("maker %s %s %s x %s refused: %v", m.mk.symbol, o.Side, o.Price, o.Qty, e)
			m.noteRefusal(o.Side, e)
			if first == nil {
				first = e
			}
			continue
		}
		m.pass.note("maker %s %s %s x %s -> %s (%d fills)", m.mk.symbol, o.Side, o.Price, o.Qty,
			entry.Status, len(entry.Fills))
		if entry.Status == "open" || entry.Status == "partially_filled" {
			m.resting = append(m.resting, entry.ID)
			if o.Side == "buy" {
				m.bids++
			} else {
				m.asks++
			}
		}
	}
	if first != nil {
		m.reactTo(first)
	}
}

// noteRefusal is what a refused sell costs now: a bounded consolidation window and an out of band
// wallet read, instead of the permanent flag it used to set.
//
// insufficient_balance on a sell means one of two things, and the maker cannot tell them apart
// from here: the position it planned against moved under it (a fill between the wallet's read and
// this batch), or the short collateral is genuinely not there. Both are answered the same way. One
// order for the whole size is legal under every position there is, so that is what this market
// quotes until the window closes; the wallet is asked to re-read, so the next plan stands on the
// truth rather than on a guess; and then the ladder comes back on its own.
//
// The flag this replaces took the refusal as proof of being long and never revisited it. That is
// why the demo's binary and scalar books showed one ask: not a market with nothing to sell, a bot
// that had stopped asking.
func (m *maker) noteRefusal(side string, err error) {
	if side != "sell" || !isCode(err, "insufficient_balance") {
		return
	}
	now := time.Now()
	first := now.After(m.consolidateTil)
	m.refusedAt, m.consolidateTil = now, now.Add(consolidationWindow)
	m.reread()
	if first {
		m.pass.say("maker on %s: a sell was refused for balance, quoting one ask until the position has been re-read (at most %s)",
			m.mk.symbol, consolidationWindow)
	}
}

// cancelAll clears the maker's quotes with one cancel_all for the market. It used to cancel
// each tracked id: at a dense quote against active takers about 4% of those cancels found
// their order already filled, and every one of them was a journaled order_not_cancellable
// refusal (1,600 an hour on the sandbox, 2026-08-26). cancel_all cancels what is resting and
// says how many, so a quote that got taken in between is not a refusal, and the requote costs
// one command instead of one per quote.
func (m *maker) cancelAll(ctx context.Context) {
	if err := m.c.cancelAllIn(ctx, m.account, m.mk.symbol); err != nil && ctx.Err() == nil {
		m.reactTo(err)
	}
	m.resting = m.resting[:0]
}

// reactTo backs a bot off when the market says no. insufficient_balance never
// pauses the cycle: it is per order (one refused ask must not empty the bid
// side too), it self-heals as fills and cancels move, and a genuinely dry
// bankroll shows up as a throttled log line, not a silent five minute hole in
// the book, which is exactly the failure the first live run produced. It also
// asks the faucet for a pass, unthrottled: the log line is for the operator,
// the ask is what actually refills the account.
func (m *maker) reactTo(err error) {
	switch {
	case isCode(err, "market_not_open"), isCode(err, "conflict"), isCode(err, "not_found"):
		m.pauseTil = time.Now().Add(30 * time.Second)
	case isCode(err, "insufficient_balance"):
		m.ask()
		if time.Since(m.lastBalanceLog) > time.Minute {
			m.lastBalanceLog = time.Now()
			warnf(m.logf, "%s maker on %s refused for balance (throttled): %v",
				m.pass.prefix(), m.mk.symbol, err)
		}
	default:
		if errors.Is(err, context.Canceled) {
			// Shutdown, not the market saying no. Every bot in every market hit this on the way
			// out, so a stop wrote one line per bot about a cancellation the operator asked for.
			return
		}
		// A cell that is down refuses every call of every cycle, on every market. The streak
		// keeps the first (a warning: one refused call is normal and self healing), one line
		// per quiet window after that (an error: still going a minute later is an outage),
		// and the count.
		if rep := m.fails.fail(err.Error()); rep.say {
			m.pass.failAt(rep.level, "maker on %s: %v (failure %d, failing for %s)",
				m.mk.symbol, err, rep.n, rep.since.Round(time.Second))
		}
	}
}

func clamp(v, lo, hi int64) int64 {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}
