package main

// What the bots did, once a window, instead of once an order.
//
// A bot that logs every order it places is a bot nobody reads: at the sandbox's eight requests a
// second that is half a million lines a day, and the two lines that matter (the market went
// quiet, the account went dry) are somewhere inside them. So the individual placements moved to
// debug and this is what stands in their place at info: one line per window naming, per market,
// how many orders went out, how many of them traded, at what rate, and how much was refused.
//
// The window is also the sim's heartbeat, and that is the point. The failure this whole file
// exists for looked like silence: from 2026-08-30 09:07 UTC the bots placed nothing for
// seventeen hours while the service stayed green (see faucet.go). A window that reports "no
// orders placed" says that in one line, once a minute, instead of leaving an operator to notice
// an absence.
//
// The fills counted here are the ones this process caused as the aggressor, because they are the
// ones an ack carries. A resting quote that gets hit later is counted on the taker's side of the
// same trade, and in this sandbox both sides are ours, so a trade is counted once and not twice.

import (
	"context"
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// statsEvery is the window. One line a minute is a heartbeat; one line every five is a thing you
// stop trusting to be current.
const statsEvery = time.Minute

// noOrders is the empty window's tail, and the string run() watches to notice the transition into
// and out of silence.
const noOrders = "no orders placed"

type tally struct {
	orders  int64
	refused int64 // the API said no: insufficient_balance, market_not_open, post only crossing
	failed  int64 // no answer at all: a transport error, a cell that is not listening yet
	fills   int64
	qty     float64 // traded quantity, display only: this is a log line, not a ledger
}

type stats struct {
	every time.Duration

	mu    sync.Mutex
	since time.Time
	by    map[string]*tally
	// ever is false until the first order goes through this instance. Before that there is
	// nothing to be quiet about, so the heartbeat holds its tongue: the corridor's unit runs an
	// animate that never places (the cross maker owns its only market) alongside the cross maker
	// itself, and a permanent "no orders placed" beside a working window is how a heartbeat
	// teaches you to ignore it.
	ever bool
}

func newStats(every time.Duration) *stats {
	if every <= 0 {
		every = statsEvery
	}
	return &stats{every: every, since: time.Now(), by: map[string]*tally{}}
}

// record takes one order's outcome. Called from client.place, which is the single funnel every
// bot's orders go through, so no bot has to remember to count.
func (s *stats) record(market string, ack orderAck, err error) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	t := s.by[market]
	if t == nil {
		t = &tally{}
		s.by[market] = t
	}
	t.orders++
	s.ever = true
	switch {
	case err == nil:
		for _, f := range ack.Fills {
			t.fills++
			if q, perr := strconv.ParseFloat(f.Qty, 64); perr == nil {
				t.qty += q
			}
		}
	case isAPIError(err):
		t.refused++
	default:
		t.failed++
	}
}

// window closes the current window and returns the line for it, empty markets included as the
// heartbeat. Resetting inside the same lock is what keeps two consecutive lines from counting one
// order twice or losing one between them.
// window closes the window and returns its line, or "" when this instance has never seen an
// order at all, which the caller drops.
func (s *stats) window() string {
	s.mu.Lock()
	elapsed := time.Since(s.since)
	by := s.by
	ever := s.ever
	s.by = map[string]*tally{}
	s.since = time.Now()
	s.mu.Unlock()
	if !ever {
		return ""
	}
	return formatWindow(elapsed, by)
}

func formatWindow(elapsed time.Duration, by map[string]*tally) string {
	secs := elapsed.Seconds()
	if secs <= 0 {
		secs = 1
	}
	head := windowHead(elapsed)

	markets := make([]string, 0, len(by))
	for symbol, t := range by {
		if t.orders == 0 {
			continue
		}
		markets = append(markets, symbol)
	}
	if len(markets) == 0 {
		return head + " " + noOrders
	}
	sort.Strings(markets)

	parts := make([]string, 0, len(markets))
	for _, symbol := range markets {
		t := by[symbol]
		part := fmt.Sprintf("%s %d orders, %d fills (%.2f/s), %s qty",
			symbol, t.orders, t.fills, float64(t.fills)/secs, formatQty(t.qty))
		if t.refused > 0 {
			part += fmt.Sprintf(", %d refused", t.refused)
		}
		if t.failed > 0 {
			part += fmt.Sprintf(", %d unanswered", t.failed)
		}
		parts = append(parts, part)
	}
	return head + " " + strings.Join(parts, "; ")
}

// formatQty prints a summed quantity without the float's tail. Adding 0.003 to itself seven
// times reads 0.021000000000000005 in full precision, which is true of the float and useless in a
// log line; six decimals is finer than any lot size on this cell and the sum is display only.
func formatQty(v float64) string {
	return strconv.FormatFloat(math.Round(v*1e6)/1e6, 'f', -1, 64)
}

// windowHead names the window the line covers. Seconds, because the cadence is a minute and
// "60s" is what an operator compares two lines by; sub second only when a run ends early, where
// "0s" would be a lie about the rate printed beside it.
func windowHead(elapsed time.Duration) string {
	if elapsed < time.Second {
		return fmt.Sprintf("%dms:", elapsed.Round(time.Millisecond)/time.Millisecond)
	}
	return fmt.Sprintf("%ds:", elapsed.Round(time.Second)/time.Second)
}

// run reports every window until the context ends, and reports the last partial window on the way
// out so a short run says what it did rather than nothing at all.
//
// The window itself is a debug line since 2026-09-01: one line a minute per unit is 2,880 lines a
// day of a market behaving exactly as asked, which is the shape of log an operator stops reading,
// and the whole point of this file was to not be that. What stays at info is the TRANSITION into
// silence, once, because that is the 2026-08-30 failure (bots alive, nothing placed, seventeen
// hours, service green) and it is news exactly once per outage rather than once per minute.
func (s *stats) run(ctx context.Context, logf func(string, ...any)) {
	t := time.NewTicker(s.every)
	defer t.Stop()
	quiet := false
	report := func() {
		line := s.window()
		if line == "" {
			return
		}
		debugf(logf, "%s", line)
		if wasQuiet := quiet; strings.HasSuffix(line, noOrders) != wasQuiet {
			quiet = !wasQuiet
			if quiet {
				logf("the bots have gone quiet: %s", line)
			} else {
				logf("the bots are placing again: %s", line)
			}
		}
	}
	for {
		select {
		case <-ctx.Done():
			report()
			return
		case <-t.C:
			report()
		}
	}
}

// isAPIError separates "the engine said no", which is information about the market, from "nobody
// answered", which is information about the box.
func isAPIError(err error) bool {
	_, ok := err.(*apiError)
	return ok
}

// accountSummary is the startup line: what one bot account holds and which markets it is on, in
// the order a human reads them. One line per account, printed once the first discovery pass has
// funded and spawned, because before that both halves of the sentence are still empty.
//
// A running sim used to say nothing at all about its own configuration: the first evidence that
// it was alive was an order going through, and the first evidence that it was not was silence.
func accountSummary(role, account string, balances map[string]wireBalance, markets []wireMarket) string {
	currencies := make([]string, 0, len(balances))
	for code := range balances {
		currencies = append(currencies, code)
	}
	sort.Strings(currencies)

	held := make([]string, 0, len(currencies))
	for _, code := range currencies {
		held = append(held, fmt.Sprintf("%s %s", trimZeros(balances[code].Total), code))
	}
	line := fmt.Sprintf("%s %s: %s", role, account, strings.Join(held, " | "))
	if len(held) == 0 {
		line = fmt.Sprintf("%s %s: no balances yet", role, account)
	}

	if len(markets) == 0 {
		// Empty for two different reasons (nothing open, or the only market belongs to the cross
		// maker, which is what the corridor's own unit sees), so the line names neither.
		return line + "; bots: none"
	}
	syms := make([]string, 0, len(markets))
	for _, m := range markets {
		syms = append(syms, fmt.Sprintf("%s (%s)", m.Symbol, m.Kind))
	}
	sort.Strings(syms)
	return line + "; bots: " + strings.Join(syms, ", ")
}
