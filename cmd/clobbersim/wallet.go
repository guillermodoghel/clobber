package main

// The wallet: what the maker's account actually holds, read once for every market instead of
// believed once per market.
//
// The maker used to derive its inventory from polled fills, one poll per market per requote. That
// number only ever drifts (a page missed on a transport error is never re-read), so a sell refused
// for balance was the only evidence available that the drift had happened, and the maker latched a
// flag on it and quoted a single ask for the life of the process. Every binary and scalar market
// on the demo cell reached that state within seconds of every start, which is why the landing's
// hero read three bids and exactly one ask.
//
// GET /v1/accounts/{id}/positions has been in the contract since M3 (docs/api-contract.md) and is
// served with RequireRole(RoleReadOnly), so the fleet's management key reads it. It answers PER
// ACCOUNT, not per market, and the bots share one maker account across every market of an
// environment, so one call answers for all of them. Three things about that surface the maker has
// to know, all of them contract, none of them guesses:
//
//   - qty is signed. A short position is a negative number, which is the one place this binary
//     reads one (see parseSignedDec).
//   - A flat market is omitted. Absence is an answer, not a failure: it means zero.
//   - Pair markets never appear at all. What a pair moves is the base currency itself, so its
//     position is a balance, which is why this pass reads balances too and why the maker asks for
//     one on a pair market (see maker.positionIn).
//
// The shape is the faucet's, deliberately: an immutable view swapped behind a mutex, a periodic
// pass, a floored out of band ask for the moment something goes wrong, a streak so a cell that is
// away does not write one line per pass, and a staleness horizon. The horizon is the part that
// matters most: a view too old to trust is reported as UNKNOWN rather than acted on, because
// acting on a stale position is how a ladder gets its tail refused, and refusing to know is a
// legal quote (one order) while guessing wrong is not.
//
// The maker reads it from memory at the top of its cycle. No IO in the hot path, and the request
// budget goes DOWN: this replaces three per market fills polls a requote with one per account
// pass every walletEvery. See the table in deploy/sandbox/clobbersim.service.

import (
	"context"
	"sync"
	"time"
)

const (
	// walletEvery is the routine pass. Fast enough that a position is never many fills old at
	// the two second requote, slow enough to cost a fraction of a request a second.
	walletEvery = 3 * time.Second
	// walletFloor is the fastest an ask can force a pass out of band. Every refused sell asks,
	// and three markets refuse in the same second when something is wrong, so the floor is what
	// collapses those into one pass.
	//
	// Two seconds, not one, and the reason is the request budget rather than taste. A pass is two
	// requests; at a one second floor a sustained refusal storm would spend 2/s against the unit's
	// -rate 8, which the whole table in deploy/sandbox/clobbersim.service works out to 8.09/s,
	// over budget. The client's token bucket would absorb it by spacing requests, which delays the
	// requote that ends the storm: the wrong thing to slow down. At two seconds the worst case is
	// 1/s and the total stays at 7.08/s, and the cost is at most one extra requote spent
	// consolidated, since a refusal's window ends on the next pass either way.
	walletFloor = 2 * time.Second
	// walletStale is how many refreshes a view may miss before it stops being an answer. Past
	// this the maker is told it does not know, and quotes the one ask that is legal under every
	// position rather than a ladder built on a number from a minute ago.
	walletStale = 3
)

// walletView is one immutable reading of the account. Never mutated after it is published: the
// maker holds a copy of the struct and reads the maps without a lock, which is only safe because
// a refresh builds new maps and swaps the pointer.
type walletView struct {
	at        time.Time
	positions map[string]string // market symbol -> signed qty, the wire's own decimal string
	balances  map[string]wireBalance
}

// position answers what the positions surface said about one market. The bool is whether the
// market was listed at all; a listed market carries its signed quantity, and an unlisted one is
// flat, which the caller distinguishes from "we do not know" by asking the wallet whether the
// view is fresh at all.
func (v walletView) position(symbol string) (string, bool) {
	raw, ok := v.positions[symbol]
	return raw, ok
}

type wallet struct {
	c       *client
	account string
	logf    func(string, ...any)
	every   time.Duration
	floor   time.Duration
	stale   int

	mu       sync.Mutex
	view     *walletView
	lastPass time.Time
	wake     chan struct{}
	fails    streak
}

func newWallet(c *client, account string, every time.Duration, logf func(string, ...any)) *wallet {
	if every <= 0 {
		every = walletEvery
	}
	return &wallet{
		c: c, account: account, logf: logf,
		every: every, floor: walletFloor, stale: walletStale,
		wake: make(chan struct{}, 1),
	}
}

// routine is the shape a pass reports itself in: two steps, positions then balances, because that
// is the order the maker needs them in and a failure of the first makes the second pointless.
func (w *wallet) routine() *routine {
	return &routine{
		name: "wallet", steps: 2, mark: "💼",
		glyphs: map[string]string{"positions": "📐", "balances": "💰", "done": "✅"},
		logf:   w.logf,
	}
}

// ask requests a pass out of band. A sell the engine just refused is the earliest evidence there
// is that the view the plan was built on is wrong; one pending pass covers every market that
// noticed in the same second.
func (w *wallet) ask() {
	select {
	case w.wake <- struct{}{}:
	default:
	}
}

// snapshot is what the maker reads at the top of its cycle: the current view and whether it is
// fresh enough to plan on. A view that has missed walletStale refreshes is returned with ok
// false, and the maker treats that exactly as it treats never having had one.
func (w *wallet) snapshot() (walletView, bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.view == nil {
		return walletView{}, false
	}
	horizon := time.Duration(w.stale) * w.every
	if time.Since(w.view.at) > horizon {
		return *w.view, false
	}
	return *w.view, true
}

func (w *wallet) run(ctx context.Context) {
	t := time.NewTicker(w.every)
	defer t.Stop()
	// The first pass runs immediately: a maker that starts before the first reading spends its
	// opening cycles consolidated for no reason, and the opening book is the one a visitor who
	// arrives during a deploy sees.
	w.refresh(ctx, "start")
	trigger := "interval"
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			trigger = "interval"
		case <-w.wake:
			trigger = "asked"
			w.mu.Lock()
			since := time.Since(w.lastPass)
			w.mu.Unlock()
			if wait := w.floor - since; wait > 0 {
				select {
				case <-ctx.Done():
					return
				case <-time.After(wait):
				}
			}
		}
		w.refresh(ctx, trigger)
	}
}

// refresh reads positions, then balances, and publishes a new view only if BOTH answered. A half
// read view is worse than an old one: it would report every market flat because the positions call
// failed, and a maker that believes it is flat lays shorts it cannot back. On failure the old view
// stays and ages out into unknown on its own, which is the outcome the maker is built to survive.
func (w *wallet) refresh(ctx context.Context, trigger string) bool {
	u := w.routine().start(trigger)
	u.announce("account %s, every %s, and within %s of a bot being refused; a view older than %s is reported as unknown",
		w.account, w.every, w.floor, time.Duration(w.stale)*w.every)

	u.at(1, "positions")
	rows, err := w.c.positions(ctx, w.account)
	if err != nil {
		w.noteFailure(ctx, u, err)
		return false
	}
	u.at(2, "balances")
	balances, err := w.c.balances(ctx, w.account)
	if err != nil {
		w.noteFailure(ctx, u, err)
		return false
	}
	if n, since, ok := w.fails.recovered(); ok {
		u.say("✅ wallet on %s: the cell is answering again after %d failed reads in %s",
			w.account, n, since.Round(time.Second))
	}

	positions := make(map[string]string, len(rows))
	for _, r := range rows {
		positions[r.Market] = r.Qty
	}
	view := &walletView{at: time.Now(), positions: positions, balances: balances}
	w.mu.Lock()
	w.view, w.lastPass = view, view.at
	w.mu.Unlock()
	u.doneAt(levelDebug, "wallet %s: %d open positions, %d currencies",
		w.account, len(positions), len(balances))
	return true
}

// noteFailure records the pass that did not answer, keeping the last view in place. The streak is
// what stops a cell that is away from writing one line every three seconds forever.
func (w *wallet) noteFailure(ctx context.Context, u *pass, err error) {
	w.mu.Lock()
	w.lastPass = time.Now()
	w.mu.Unlock()
	if ctx.Err() != nil {
		return // shutdown, not the cell saying no
	}
	if rep := w.fails.fail(err.Error()); rep.say {
		u.failAt(rep.level, "wallet on %s: %v (failure %d, failing for %s)",
			w.account, err, rep.n, rep.since.Round(time.Second))
	}
}
