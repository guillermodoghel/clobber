package main

// The cross quoting market maker for the Solada demo corridor (docs/solada-demo-plan.md, work
// package A5), behind -cross-mm and off by default.
//
// It is a different animal from maker.go. That one invents a fair value and walks it, because a
// sandbox market has no outside truth; this one has an outside truth (SOL and ADA both trade
// against USDT on Binance) and its whole job is to carry it into the corridor: reference =
// SOLUSDT / ADAUSDT, quoted either side at a half spread, refreshed slowly.
//
// Three rules shape the loop. The cadence is slow (five seconds is the floor, ten the default):
// the box has a gibibyte of RAM and every order it places lands in the idempotency window. The
// quotes are post_only: a market maker that crosses the book is a taker paying taker fees. And
// when the reference is unavailable the quotes come down rather than sit there aging, because an
// absent maker is honest and a stale quote is not: someone would trade against last hour's price.

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"math/bits"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// crossConfig is the bot's flag surface.
type crossConfig struct {
	on            bool
	market        string
	account       string // account reference, the one -bootstrap-solada stocks
	numer, denom  string // the two reference symbols; the cross is numer divided by denom
	refURL        string // the reference exchange's base URL
	halfSpreadBps int
	size          string // quote size in whole units of the base currency
	refresh       time.Duration
	baseMin       string // inventory band, whole units of the base currency
	baseMax       string
	quoteMin      string // inventory band, whole units of the settlement currency
	quoteMax      string
}

// minRefresh is the floor under -cross-refresh, clamped rather than validated: an operator who
// asks for a one second cadence gets five, not an error at three in the morning.
const minRefresh = 5 * time.Second

func clampRefresh(d time.Duration) time.Duration {
	if d < minRefresh {
		return minRefresh
	}
	return d
}

// refScale is the working scale for reference prices. Binance quotes at most eight decimals, and
// eight is what the corridor's own currencies use at their finest, so nothing rounds on the way
// in.
const refScale = 8

// --- the pure quoting math: no IO, no clock, no floats, all of it unit tested ---

type roundMode int

const (
	roundDown roundMode = iota
	roundUp
	roundNearest
)

// mulDiv computes a*b/div exactly in 128 bits, rounding as asked. Prices multiplied by scale
// factors overflow int64 long before they stop being sensible prices, so the wide multiply is
// not a flourish: SOLUSDT at scale 8 times 10^6 is already 2e16.
func mulDiv(a, b, div int64, mode roundMode) (int64, error) {
	if a < 0 || b < 0 || div <= 0 {
		return 0, fmt.Errorf("mulDiv wants non-negative operands and a positive divisor, got %d, %d, %d", a, b, div)
	}
	hi, lo := bits.Mul64(uint64(a), uint64(b))
	d := uint64(div)
	if hi >= d {
		return 0, fmt.Errorf("%d times %d over %d does not fit", a, b, div)
	}
	q, r := bits.Div64(hi, lo, d)
	switch mode {
	case roundUp:
		if r > 0 {
			q++
		}
	case roundNearest:
		if r*2 >= d {
			q++
		}
	}
	if q > uint64(math.MaxInt64) {
		return 0, fmt.Errorf("%d times %d over %d does not fit", a, b, div)
	}
	return int64(q), nil
}

func pow10i(n int) int64 {
	p := int64(1)
	for i := 0; i < n; i++ {
		p *= 10
	}
	return p
}

// refMid is the mid of one reference book ticker, in units of 10^-refScale. It refuses a book it
// cannot trust: a zero side, a crossed book, or a spread wide enough (one percent) that the mid
// is a guess rather than a price.
func refMid(bid, ask string) (int64, error) {
	b, err := parseDec(bid, refScale)
	if err != nil {
		return 0, fmt.Errorf("bid %q: %w", bid, err)
	}
	a, err := parseDec(ask, refScale)
	if err != nil {
		return 0, fmt.Errorf("ask %q: %w", ask, err)
	}
	if b <= 0 || a <= 0 {
		return 0, fmt.Errorf("the reference book has an empty side (bid %s, ask %s)", bid, ask)
	}
	if a < b {
		return 0, fmt.Errorf("the reference book is crossed (bid %s, ask %s)", bid, ask)
	}
	mid := (a + b) / 2
	if (a-b)*10000 > mid*100 {
		return 0, fmt.Errorf("the reference spread is wider than one percent (bid %s, ask %s)", bid, ask)
	}
	return mid, nil
}

// crossMinor turns the two reference mids into the corridor's price: settlement minor units per
// one whole unit of the base currency. The reference scale cancels, which is why both mids are
// carried at the same one.
func crossMinor(numerMid, denomMid int64, settlementScale int) (int64, error) {
	if numerMid <= 0 || denomMid <= 0 {
		return 0, fmt.Errorf("the cross needs two positive reference mids, got %d and %d", numerMid, denomMid)
	}
	return mulDiv(numerMid, pow10i(settlementScale), denomMid, roundNearest)
}

// spreadQuotes puts a bid and an ask around the cross at the configured half spread, in the same
// settlement minor units. The bid rounds down and the ask rounds up: rounding never eats into
// the spread the operator asked for.
func spreadQuotes(cross int64, halfSpreadBps int) (bid, ask int64, err error) {
	if cross <= 0 {
		return 0, 0, fmt.Errorf("the cross must be positive, got %d", cross)
	}
	if halfSpreadBps < 0 || halfSpreadBps >= 10000 {
		return 0, 0, fmt.Errorf("the half spread must be inside [0, 10000) bps, got %d", halfSpreadBps)
	}
	hs := int64(halfSpreadBps)
	if bid, err = mulDiv(cross, 10000-hs, 10000, roundDown); err != nil {
		return 0, 0, err
	}
	if ask, err = mulDiv(cross, 10000+hs, 10000, roundUp); err != nil {
		return 0, 0, err
	}
	return bid, ask, nil
}

// bidTicks rounds a price in settlement minor units down onto the market's tick grid, askTicks
// rounds up, both answering false for a price the market's bounds cannot express. Refusing beats
// clamping: a price pinned to the ceiling is not the price the reference asked for, and quoting
// a number nobody meant is the stale quote problem wearing a different hat.
func (mk *marketMath) bidTicks(minor int64) (int64, bool) {
	if minor < mk.min || minor > mk.max {
		return 0, false
	}
	return (minor - mk.min) / mk.tick, true
}

func (mk *marketMath) askTicks(minor int64) (int64, bool) {
	if minor < mk.min || minor > mk.max {
		return 0, false
	}
	t := (minor - mk.min + mk.tick - 1) / mk.tick
	if t > mk.ticksTotal() {
		return 0, false
	}
	return t, true
}

// lotsOf turns a size in whole units of the base currency into whole lots, rounding down. A size
// under one lot is an error, not a silent zero: it means the flag and the market disagree.
func (mk *marketMath) lotsOf(size string) (int64, error) {
	v, err := parseDec(size, mk.qtyScale)
	if err != nil {
		return 0, fmt.Errorf("size %q at the market's %d decimals: %w", size, mk.qtyScale, err)
	}
	lots := v / mk.lot
	if lots < 1 {
		return 0, fmt.Errorf("size %s is below one lot (%s) on %s", size, formatDec(mk.lot, mk.qtyScale), mk.symbol)
	}
	return lots, nil
}

// notionalMinor is what a bid of this many lots at this price holds in settlement minor units.
// The market's grid rule (tick x lot lands on the settlement grid) makes it exact; it rounds up
// anyway, because this number is only ever used to ask "can we afford it".
func (mk *marketMath) notionalMinor(priceMinor, lots int64) (int64, error) {
	return mulDiv(priceMinor, lots*mk.lot, pow10i(mk.qtyScale), roundUp)
}

// baseMinorOf converts lots into minor units of the base currency. On today's pair markets the
// two grids are the same by the gateway's own rule, but the conversion is written out rather
// than assumed, so a corridor with a coarser lot than the currency still holds the right amount.
func baseMinorOf(lots, lot int64, qtyScale, baseScale int) (int64, error) {
	units := lots * lot
	switch {
	case baseScale == qtyScale:
		return units, nil
	case baseScale > qtyScale:
		return mulDiv(units, pow10i(baseScale-qtyScale), 1, roundDown)
	default:
		div := pow10i(qtyScale - baseScale)
		if units%div != 0 {
			return 0, fmt.Errorf("a lot of %d at scale %d is not a whole number of minor units at scale %d",
				units, qtyScale, baseScale)
		}
		return units / div, nil
	}
}

// band is the inventory guard, in minor units of each currency. Outside it the bot quotes only
// the side that walks the balance back: short of base it bids (buying base), long of base it
// asks. Out of both, it says nothing, which is the correct thing for a maker with no inventory.
type band struct {
	baseMin, baseMax   int64
	quoteMin, quoteMax int64
}

// sides is the band's verdict for a pair of available balances. A zero maximum means no ceiling.
func (b band) sides(baseAvail, quoteAvail int64) (bid, ask bool) {
	bid, ask = true, true
	if baseAvail < b.baseMin {
		ask = false // too little base to keep selling it; buy some back
	}
	if b.baseMax > 0 && baseAvail > b.baseMax {
		bid = false // too much base; sell it down
	}
	if quoteAvail < b.quoteMin {
		bid = false // too little settlement to keep buying; sell base for some
	}
	if b.quoteMax > 0 && quoteAvail > b.quoteMax {
		ask = false // too much settlement; buy base with it
	}
	return bid, ask
}

// --- the reference feed ---

// refSource hands the loop the two mids it needs. The interface exists so the tests can fail it
// on demand: "the ticker is down" is a behaviour with a test, not a hope.
type refSource interface {
	mids(ctx context.Context) (numer, denom int64, err error)
	name() string
}

// binanceRef reads the public book ticker endpoint. No key, no signature, one small GET per
// symbol per refresh: at the default cadence that is twelve requests a minute against a public
// endpoint whose limit is orders of magnitude above it.
type binanceRef struct {
	base         string
	numer, denom string
	http         *http.Client
}

func newBinanceRef(base, numer, denom string) *binanceRef {
	return &binanceRef{
		base:  strings.TrimRight(base, "/"),
		numer: numer, denom: denom,
		http: &http.Client{Timeout: 5 * time.Second},
	}
}

func (b *binanceRef) name() string { return b.numer + "/" + b.denom }

func (b *binanceRef) mids(ctx context.Context) (int64, int64, error) {
	numer, err := b.fetch(ctx, b.numer)
	if err != nil {
		return 0, 0, err
	}
	denom, err := b.fetch(ctx, b.denom)
	if err != nil {
		return 0, 0, err
	}
	return numer, denom, nil
}

func (b *binanceRef) fetch(ctx context.Context, symbol string) (int64, error) {
	u := b.base + "/api/v3/ticker/bookTicker?symbol=" + url.QueryEscape(symbol)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return 0, err
	}
	resp, err := b.http.Do(req)
	if err != nil {
		return 0, fmt.Errorf("%s: %w", symbol, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return 0, fmt.Errorf("%s: the reference answered %d", symbol, resp.StatusCode)
	}
	var t struct {
		Symbol   string `json:"symbol"`
		BidPrice string `json:"bidPrice"`
		AskPrice string `json:"askPrice"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&t); err != nil {
		return 0, fmt.Errorf("%s: decoding the ticker: %w", symbol, err)
	}
	if t.Symbol != symbol {
		return 0, fmt.Errorf("asked for %s, the reference answered for %s", symbol, t.Symbol)
	}
	mid, err := refMid(t.BidPrice, t.AskPrice)
	if err != nil {
		return 0, fmt.Errorf("%s: %w", symbol, err)
	}
	return mid, nil
}

// --- the loop ---

type crossMaker struct {
	c       *client
	mk      *marketMath
	account string
	ref     refSource
	logf    func(string, ...any)

	halfSpreadBps int
	lots          int64
	baseScale     int
	band          band
	refresh       time.Duration

	quoted       bool // we believe quotes of ours are resting
	pulledFor    string
	lastQuoteLog time.Time

	// fails collapses a run of failed refreshes: the corridor's cell being away is one event,
	// not one line per refresh for as long as it lasts.
	fails streak
	// pass is the refresh in flight, so every line of one cycle carries where in it it came
	// from.
	pass *pass
}

// crossSteps is what one refresh of the corridor's quotes is made of.
//
//	1 reference  the two mids the cross is computed from, and the grid it has to land on
//	2 cancel     our own quotes off the book, before anything measures what is free
//	3 balances   what the account can actually afford to quote either side
//	4 quote      the two post_only orders that go back on
//	5 done       what is standing, at what cross
//
// The bracket is at debug (a refresh every few seconds) and so are the steps. The corridor's own
// quote line stays at info, once a minute, exactly as it was.
const crossSteps = 5

func (x *crossMaker) routine() *routine {
	return &routine{
		name:   "cross-maker",
		steps:  crossSteps,
		mark:   "🔁",
		glyphs: map[string]string{"reference": "🧭", "cancel": "🧹", "balances": "💰", "quote": "🔁", "done": "✅"},
		logf:   x.logf,
	}
}

// note reports one failed call of a refresh, collapsing a repeat: the cell being down refuses
// every call of every cycle, and the news is that it went away, not that it is still away.
func (x *crossMaker) note(err error, format string, args ...any) {
	if rep := x.fails.fail(err.Error()); rep.say {
		x.pass.failAt(rep.level, format+" (failure %d, failing for %s)",
			append(args, rep.n, rep.since.Round(time.Second))...)
	}
}

// ok closes a failure streak, once.
func (x *crossMaker) ok() {
	if n, since, ok := x.fails.recovered(); ok {
		x.pass.say("✅ cross maker on %s: the cell is answering again after %d failed calls in %s",
			x.mk.symbol, n, since.Round(time.Second))
	}
}

func newCrossMaker(c *client, mk *marketMath, account string, ref refSource, cfg crossConfig,
	lots int64, baseScale int, bnd band, logf func(string, ...any)) *crossMaker {
	return &crossMaker{
		c: c, mk: mk, account: account, ref: ref, logf: logf,
		halfSpreadBps: cfg.halfSpreadBps,
		lots:          lots,
		baseScale:     baseScale,
		band:          bnd,
		refresh:       clampRefresh(cfg.refresh),
		// Start as if quotes were resting: a previous process may have died with orders on the
		// book, and the first cycle's cancel_all is how they come off.
		quoted: true,
	}
}

func (x *crossMaker) run(ctx context.Context) {
	defer func() {
		// Leave the book clean, even when the context is already dead.
		wctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
		x.pull(wctx, "shutting down")
	}()
	x.cycle(ctx) // quote at once; the first refresh should not cost a whole interval
	t := time.NewTicker(x.refresh)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			x.cycle(ctx)
		}
	}
}

func (x *crossMaker) cycle(ctx context.Context) {
	x.pass = x.routine().start("refresh")
	x.pass.announce("on %s, every %s, %d bps either side of the %s cross",
		x.mk.symbol, x.refresh, x.halfSpreadBps, x.ref.name())
	x.pass.at(1, "reference")
	numer, denom, err := x.ref.mids(ctx)
	if err != nil {
		if ctx.Err() == nil {
			x.pull(ctx, fmt.Sprintf("the reference is unavailable: %v", err))
		}
		return
	}
	cross, err := crossMinor(numer, denom, x.mk.priceScale)
	if err != nil {
		x.pull(ctx, fmt.Sprintf("the cross does not compute: %v", err))
		return
	}
	bidMinor, askMinor, err := spreadQuotes(cross, x.halfSpreadBps)
	if err != nil {
		x.pull(ctx, fmt.Sprintf("the spread does not apply: %v", err))
		return
	}
	bidT, bidOK := x.mk.bidTicks(bidMinor)
	askT, askOK := x.mk.askTicks(askMinor)
	if !bidOK && !askOK {
		x.pull(ctx, fmt.Sprintf("the cross (%s) is outside the market's price range",
			formatDec(cross, x.mk.priceScale)))
		return
	}
	if bidOK && askOK && bidT >= askT {
		// The grid swallowed the spread: one tick is wider than the half spread asked for.
		x.pull(ctx, fmt.Sprintf("a %d bps half spread is thinner than one tick on %s",
			x.halfSpreadBps, x.mk.symbol))
		return
	}

	// Cancel and replace, in that order, and the cancel comes before the balances read on
	// purpose: a resting quote of ours holds the inventory it would spend, so measuring the band
	// and affordability against a book we are about to clear is how a maker talks itself out of
	// requoting. Cancel first, then look at what is actually free.
	x.pass.at(2, "cancel")
	if err := x.cancelResting(ctx); err != nil {
		if ctx.Err() == nil {
			x.note(err, "cross maker on %s: cancel_all: %v", x.mk.symbol, err)
		}
		return
	}
	x.pass.at(3, "balances")
	balances, err := x.c.balances(ctx, x.account)
	if err != nil {
		if ctx.Err() == nil {
			x.note(err, "cross maker on %s: reading balances: %v", x.mk.symbol, err)
		}
		return // quotes are already off the book; the next cycle tries again
	}
	x.ok()
	baseAvail, err := availableMinor(balances, x.mk.base, x.baseScale)
	if err != nil {
		x.pass.failAt(levelWarn, "cross maker on %s: %v", x.mk.symbol, err)
		return
	}
	quoteAvail, err := availableMinor(balances, x.mk.settlement, x.mk.priceScale)
	if err != nil {
		x.pass.failAt(levelWarn, "cross maker on %s: %v", x.mk.symbol, err)
		return
	}
	wantBid, wantAsk := x.band.sides(baseAvail, quoteAvail)
	wantBid = wantBid && bidOK
	wantAsk = wantAsk && askOK

	// Affordability, the last gate: a bid holds price times size of settlement, an ask holds the
	// base it offers. Asking for what the account cannot back would just collect
	// insufficient_balance every five seconds.
	if wantBid {
		cost, err := x.mk.notionalMinor(x.mk.min+bidT*x.mk.tick, x.lots)
		if err != nil || cost > quoteAvail {
			wantBid = false
		}
	}
	if wantAsk {
		need, err := baseMinorOf(x.lots, x.mk.lot, x.mk.qtyScale, x.baseScale)
		if err != nil || need > baseAvail {
			wantAsk = false
		}
	}
	if !wantBid && !wantAsk {
		x.pull(ctx, fmt.Sprintf("inventory outside its band (%s %s, %s %s)",
			formatDec(baseAvail, x.baseScale), x.mk.base,
			formatDec(quoteAvail, x.mk.priceScale), x.mk.settlement))
		return
	}

	x.pass.at(4, "quote")
	if wantBid {
		x.quote(ctx, "buy", bidT)
	}
	if wantAsk {
		x.quote(ctx, "sell", askT)
	}
	x.pulledFor = ""
	// Once a minute at info, as it was: this is the corridor's proof of life, and one line per
	// refresh would be a hundred an hour saying the same thing.
	line := fmt.Sprintf("cross maker on %s: %s cross %s, bid %s ask %s, size %s",
		x.mk.symbol, x.ref.name(), formatDec(cross, x.mk.priceScale),
		quoteOrDash(x.mk, bidT, wantBid), quoteOrDash(x.mk, askT, wantAsk),
		x.mk.qtyStr(x.lots))
	if time.Since(x.lastQuoteLog) > time.Minute {
		x.lastQuoteLog = time.Now()
		x.pass.done("%s", line)
		return
	}
	x.pass.doneAt(levelDebug, "%s", line)
}

func quoteOrDash(mk *marketMath, ticks int64, quoted bool) string {
	if !quoted {
		return "-"
	}
	return mk.priceStr(ticks)
}

// quote posts one side, post_only so a quote that would cross is refused instead of paying the
// taker fee to hit whatever is sitting there.
func (x *crossMaker) quote(ctx context.Context, side string, ticks int64) {
	x.quoted = true // an ack lost in transit still leaves an order to cancel
	_, err := x.c.place(ctx, x.account, orderReq{
		Market: x.mk.symbol, Side: side, Type: "limit",
		Price: x.mk.priceStr(ticks), Qty: x.mk.qtyStr(x.lots),
		PostOnly: true,
	})
	if err == nil || ctx.Err() != nil {
		return
	}
	switch {
	case isCode(err, "would_take_liquidity"):
		// Someone is resting inside our spread. Skipping this side for one refresh is the whole
		// reaction: next cycle either they are gone or we are still behind the touch.
		x.pass.say("cross maker on %s: the %s would have crossed the book; skipped this refresh",
			x.mk.symbol, side)
	case isCode(err, "insufficient_balance"):
		x.pass.failAt(levelWarn, "cross maker on %s: the %s was refused for balance; the band should have caught this",
			x.mk.symbol, side)
	default:
		x.note(err, "cross maker on %s: placing the %s: %v", x.mk.symbol, side, err)
	}
}

// cancelResting takes our quotes off the book, if we believe any are on it.
func (x *crossMaker) cancelResting(ctx context.Context) error {
	if !x.quoted {
		return nil
	}
	if err := x.c.cancelAllIn(ctx, x.account, x.mk.symbol); err != nil {
		return err
	}
	x.quoted = false
	return nil
}

// pull is going quiet: quotes off the book, and one log line per reason rather than one per
// cycle, because the reference being down for an hour should not be an hour of identical lines.
func (x *crossMaker) pull(ctx context.Context, reason string) {
	if err := x.cancelResting(ctx); err != nil {
		if ctx.Err() == nil {
			x.note(err, "cross maker on %s: cancel_all while pulling quotes: %v", x.mk.symbol, err)
		}
		return
	}
	if reason != "" && reason != x.pulledFor {
		x.pulledFor = reason
		x.pass.say("cross maker on %s: quotes pulled, %s", x.mk.symbol, reason)
	}
}

// availableMinor reads one currency's available balance in minor units. A currency the account
// has never held is simply zero: the ledger has no row until the first credit.
func availableMinor(balances map[string]wireBalance, currency string, scale int) (int64, error) {
	b, ok := balances[currency]
	if !ok {
		return 0, nil
	}
	v, err := parseDec(b.Available, scale)
	if err != nil {
		return 0, fmt.Errorf("the available %s balance %q is not a decimal at scale %d: %w",
			currency, b.Available, scale, err)
	}
	return v, nil
}

// runCrossMaker is the bot's supervisor: it resolves the market, the account and the grid, then
// runs until the context ends, retrying setup on the same thirty second cadence the static
// environment uses (at boot the cell may still be replaying its journal, and the bootstrap may
// not have run yet).
func runCrossMaker(ctx context.Context, cfg config, logf func(string, ...any)) {
	for ctx.Err() == nil {
		if err := crossMakerOnce(ctx, cfg, logf); err != nil && ctx.Err() == nil {
			logf("cross maker: %v (retrying in 30s)", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(30 * time.Second):
		}
	}
}

func crossMakerOnce(ctx context.Context, cfg config, logf func(string, ...any)) error {
	x, err := newCrossMakerFor(ctx, cfg, logf)
	if err != nil {
		return err
	}
	logf("cross maker on %s: quoting %s at %d bps either side every %s, size %s, account %s",
		x.mk.symbol, x.ref.name(), x.halfSpreadBps, x.refresh, x.mk.qtyStr(x.lots), cfg.cross.account)
	// The activity window lives as long as this maker does: a retry builds a new client, so it
	// starts a fresh window rather than inheriting a half counted one.
	wctx, cancel := context.WithCancel(ctx)
	defer cancel()
	go x.c.stats.run(wctx, logf)
	x.run(ctx)
	return ctx.Err()
}

// newCrossMakerFor reads the environment (currencies, market, account) and assembles the bot
// against it. Split out of the supervisor so a test can drive single cycles against a real cell.
func newCrossMakerFor(ctx context.Context, cfg config, logf func(string, ...any)) (*crossMaker, error) {
	cc := cfg.cross
	c := newClient(cfg.baseURL, cfg.key, cfg.rate)
	c.logf = logf
	c.stats = newStats(cfg.stats)

	scales, err := c.currencyScales(ctx)
	if err != nil {
		return nil, fmt.Errorf("reading currencies: %w", err)
	}
	m, found, err := c.market(ctx, cc.market)
	if err != nil {
		return nil, fmt.Errorf("reading market %s: %w", cc.market, err)
	}
	if !found {
		return nil, fmt.Errorf("market %s does not exist yet (run -bootstrap-solada)", cc.market)
	}
	if m.Status != "open" {
		return nil, fmt.Errorf("market %s is %s, not open", cc.market, m.Status)
	}
	mk, err := newMarketMath(m, scales)
	if err != nil {
		return nil, fmt.Errorf("market %s: %w", cc.market, err)
	}
	if mk.base == "" {
		return nil, fmt.Errorf("market %s has no base currency: the cross maker only quotes pair markets", cc.market)
	}
	baseScale, ok := scales[mk.base]
	if !ok {
		return nil, fmt.Errorf("base currency %s is not in /v1/currencies", mk.base)
	}
	account, found, err := c.accountByReference(ctx, cc.account)
	if err != nil {
		return nil, fmt.Errorf("looking up account %s: %w", cc.account, err)
	}
	if !found {
		return nil, fmt.Errorf("account %s does not exist yet (run -bootstrap-solada)", cc.account)
	}
	lots, err := mk.lotsOf(cc.size)
	if err != nil {
		return nil, fmt.Errorf("quote size: %w", err)
	}
	bnd, err := parseBand(cc, baseScale, mk.priceScale)
	if err != nil {
		return nil, err
	}
	return newCrossMaker(c, mk, account, newBinanceRef(cc.refURL, cc.numer, cc.denom),
		cc, lots, baseScale, bnd, logf), nil
}

// parseBand converts the band flags (whole units, as an operator writes them) into the minor
// units the loop compares against.
func parseBand(cc crossConfig, baseScale, quoteScale int) (band, error) {
	var b band
	for _, f := range []struct {
		name string
		raw  string
		dst  *int64
		sc   int
	}{
		{"-cross-base-min", cc.baseMin, &b.baseMin, baseScale},
		{"-cross-base-max", cc.baseMax, &b.baseMax, baseScale},
		{"-cross-quote-min", cc.quoteMin, &b.quoteMin, quoteScale},
		{"-cross-quote-max", cc.quoteMax, &b.quoteMax, quoteScale},
	} {
		if f.raw == "" {
			continue
		}
		v, err := parseDec(f.raw, f.sc)
		if err != nil {
			return band{}, fmt.Errorf("%s %q at scale %d: %w", f.name, f.raw, f.sc, err)
		}
		*f.dst = v
	}
	if b.baseMax > 0 && b.baseMax < b.baseMin {
		return band{}, fmt.Errorf("-cross-base-max is below -cross-base-min")
	}
	if b.quoteMax > 0 && b.quoteMax < b.quoteMin {
		return band{}, fmt.Errorf("-cross-quote-max is below -cross-quote-min")
	}
	return b, nil
}
