package main

// The faucet keeps the bot accounts funded while they run.
//
// The bots were funded once, when discovery first saw a market, and then traded for days. On
// this product cash only moves one way out of a trading account: a buyer's settlement currency
// goes into the market's escrow and stays there until the market resolves, a taker fee leaves
// for the fee account and never comes back, and a pair maker turns cash into inventory. So a
// bankroll credited at startup is a tank, not an income, and the sandbox ran it dry: from
// 2026-08-30 09:07 UTC the demo cell's bots placed nothing at all, and for the next seventeen
// hours the only thing in the service log was insufficient_balance, throttled to a line a minute
// per bot (the maker was down to 202.74 of the 100,000 PLAY it started with). A sandbox whose
// book empties overnight is a broken demo, and it breaks in the quietest way there is: the
// service is green, the process is up, and every market is empty.
//
// So -bankroll becomes a level the faucet holds instead of an amount credited once, exactly like
// the corridor bootstrap's stock: every pass tops each account back UP TO it and credits nothing
// when it is already there, so the environment gains only what the bots actually spent. The
// ticker catches the slow drain before anything is refused; a refused order asks for a pass out
// of band, so recovery from a sudden one is a second rather than the rest of the interval.
//
// The corridor's own account (-cross-account) is not the faucet's business: it is stocked by the
// daily bootstrap, and a second process crediting it would fight that.

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"
)

const (
	// faucetEvery is the routine pass. The drain is measured in hours, so this is about
	// noticing before a bot is refused, not about speed.
	faucetEvery = 30 * time.Second
	// faucetFloor is the fastest an ask can force a pass. Every refused order asks, and a
	// market that has just gone dry refuses on every bot in the same second.
	faucetFloor = 5 * time.Second
	// faucetBand is the deadband: an account is refilled once it falls under a level/faucetBand,
	// not every time it is a few units short of the level. A trading account is ALWAYS a few
	// units short of it. See topUp.
	//
	// Two, not four, since 2026-09-08 (CLO-194). A five deep ladder on the demo's three markets
	// holds about 10,625 PLAY at once, worst case, and the arithmetic for that is written out in
	// deploy/sandbox/clobbersim.service. At a band of four the bottom of the deadband is 25,000
	// of the 100,000 level, and a maker sitting there with its three ladders up has about 14,000
	// available, which the pair market's own bid side (up to 7,457 with its fair near the
	// ceiling) can push into shrinking a level off the ladder for no reason but timing. At two
	// the floor is 50,000 and the same corner leaves about 39,000. It costs nothing: the level
	// is unchanged, so the environment still gains only what the bots actually spent, and a
	// higher band only means the top ups are more frequent and smaller.
	faucetBand = 2
)

type faucet struct {
	c        *client
	accounts []string
	level    string // whole units held per currency, the -bankroll flag
	scales   map[string]int
	logf     func(string, ...any)
	every    time.Duration
	floor    time.Duration

	mu         sync.Mutex
	currencies []string // discovery's union, in the order the markets arrived
	seen       map[string]bool
	lastPass   time.Time
	productive bool // the last pass credited something, so the asks are about funding
	wake       chan struct{}
	// lastTop is when each account+currency was last credited, which is the only thing that
	// turns a recurring "topped up" line into a number: the amount credited divided by the
	// time since the previous one IS the bots' burn rate, and it is the reason this line
	// repeats at all. Without it a reader sees the same sentence every so often and has no way
	// to tell a healthy demo from a runaway.
	lastTop map[string]time.Time
}

func newFaucet(c *client, accounts []string, level string, scales map[string]int, logf func(string, ...any)) *faucet {
	return &faucet{
		c: c, accounts: accounts, level: level, scales: scales, logf: logf,
		every: faucetEvery, floor: faucetFloor,
		seen:    map[string]bool{},
		lastTop: map[string]time.Time{},
		wake:    make(chan struct{}, 1),
	}
}

// watch records the currencies one discovered market needs, and answers whether any of them are
// new. That answer is the discovery loop's cue to fund before it spawns: a bot that starts broke
// spends its first minute being refused, which is the failure this whole file is about.
func (f *faucet) watch(currencies []string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	added := false
	for _, cur := range currencies {
		if f.seen[cur] {
			continue
		}
		f.seen[cur] = true
		f.currencies = append(f.currencies, cur)
		added = true
	}
	return added
}

// ask requests a pass out of band. A bot refused for balance is the earliest and cheapest signal
// there is that the tank is dry; one pending pass covers every bot that noticed at once.
func (f *faucet) ask() {
	select {
	case f.wake <- struct{}{}:
	default:
	}
}

// routine is the shape a pass reports itself in: one step per account, because a pass is one
// balances read and at most one credit per account, in order. See routine.go.
func (f *faucet) routine() *routine {
	return &routine{
		name: "faucet", steps: len(f.accounts), mark: "⛽",
		glyphs: map[string]string{"account": "⛽"},
		logf:   f.logf,
	}
}

func (f *faucet) run(ctx context.Context) {
	t := time.NewTicker(f.every)
	defer t.Stop()
	// The three things that start a pass, named. "interval" is the routine one, "asked" is a
	// bot that was just refused for balance (the fast path, floored at faucetFloor so a market
	// going dry on every bot at once still costs one pass), and "discovery", from the loop that
	// spawns bots, funds a currency nobody has traded before.
	trigger := "interval"
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			trigger = "interval"
		case <-f.wake:
			trigger = "asked"
			// An ask that follows a pass which credited nothing is not about funding.
			// insufficient_balance covers more than a dry bankroll: a short sale that
			// would leave held contracts unbacked carries the same code, and no amount
			// of currency fixes it, so a maker in that state would otherwise have the
			// faucet reading balances every few seconds for as long as it ran. Those
			// asks go back to the ticker; a pass that DID credit keeps the fast path,
			// because the account it just refilled is the one still draining.
			at, productive := f.passState()
			since := time.Since(at)
			if !productive && since < f.every {
				continue
			}
			if wait := f.floor - since; wait > 0 {
				select {
				case <-ctx.Done():
					return
				case <-time.After(wait):
				}
			}
		}
		f.refillOn(ctx, trigger)
	}
}

// lastPass2 reports when the last pass ran and whether it credited anything.
func (f *faucet) passState() (time.Time, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.lastPass, f.productive
}

// refill is the discovery path: the loop that spawns bots calls it when a market brings a
// currency nobody has traded before, so the bots never open with a minute of refusals.
func (f *faucet) refill(ctx context.Context) bool { return f.refillOn(ctx, "discovery") }

// refillOn tops every bot account back up to the level: one balances read per account, and a
// credit only for what is actually short. It answers whether it credited anything, which is what
// tells run() that the asks it is getting are about funding at all. trigger is what woke this
// pass, and it lands on every line the pass writes.
func (f *faucet) refillOn(ctx context.Context, trigger string) bool {
	f.mu.Lock()
	currencies := append([]string(nil), f.currencies...)
	f.mu.Unlock()
	if len(currencies) == 0 {
		return false
	}
	// Every 30 seconds, so debug: 2,880 announce lines a day at info would bury the handful of
	// lines that matter. It is where the rule is written down for whoever turns the level up,
	// and the rule is the answer to "why did this credit now": the account had fallen under a
	// quarter of the level, not merely under it.
	u := f.routine().start(trigger)
	u.announce("every %s, and within %s of a bot being refused for balance; each account is refilled to %s once it falls under a quarter of that, over %s",
		f.every, f.floor, f.level, strings.Join(currencies, ", "))
	credited := false
	defer func() {
		f.mu.Lock()
		f.lastPass, f.productive = time.Now(), credited
		f.mu.Unlock()
	}()
	for i, account := range f.accounts {
		u.at(i+1, "account")
		balances, err := f.c.balances(ctx, account)
		if err != nil {
			if ctx.Err() == nil {
				u.fail("faucet: reading balances of %s: %v", account, err)
			}
			return credited
		}
		// One line per account per pass, not one per currency. A pass over three currencies used
		// to write three lines that differed in one word, which is the shape of log an operator
		// stops reading, and stopping reading it is how the sandbox ran dry unnoticed for
		// seventeen hours.
		topped := make([]string, 0, len(currencies))
		for _, currency := range currencies {
			scale, ok := f.scales[currency]
			if !ok {
				continue // a currency the environment never reported cannot be sized
			}
			res, err := topUp(ctx, f.c, account, balances, currency, scale, f.level, faucetBand)
			if err != nil {
				if ctx.Err() == nil {
					u.fail("faucet: %v", err)
				}
				continue
			}
			if res.Credited == "" {
				u.note("faucet: %s holds %s %s, inside the band of %s", account, res.Have, currency, f.level)
				continue
			}
			credited = true
			topped = append(topped, fmt.Sprintf("%s +%s from %s%s",
				currency, res.Credited, res.Have, f.since(account, currency)))
		}
		if len(topped) > 0 {
			u.say("faucet: %s topped up: %s (level %s)", account, strings.Join(topped, ", "), f.level)
		}
	}
	return credited
}

// since is the clause that answers the question a repeating line has to answer on its own: why
// is this here again. A top up only happens once an account has fallen under a quarter of the
// level, so the amount credited is what the bots burned, and the time since the previous top up
// of the same account and currency is how long they took to burn it. Amount over interval is a
// drain rate, which is the difference between a sentence an operator learns to scroll past and a
// number they can act on: the same line every eight minutes and the same line every eight hours
// mean opposite things, and until now they were the same line.
//
// Empty for the first top up of a run, which has nothing to measure from. It records this one on
// the way out, so the next line has an interval of its own.
func (f *faucet) since(account, currency string) string {
	key := account + "|" + currency
	now := time.Now()
	f.mu.Lock()
	prev, ok := f.lastTop[key]
	f.lastTop[key] = now
	f.mu.Unlock()
	if !ok {
		return ""
	}
	return fmt.Sprintf(" in %s", now.Sub(prev).Round(time.Second))
}
