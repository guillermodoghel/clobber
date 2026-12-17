package main

// Flow mode (CLO-286): simulated traders acting against a book the environment already has.
//
// The default mode puts a maker and a taker on every open market: the maker quotes a ladder
// around a random walk, the faucet stocks every currency a market needs, and the taker crosses.
// That is right for an empty sandbox and wrong for an environment that brings its own liquidity:
// the random walk quotes prices the customer's venue would never quote, the faucet mints the
// base currency of a pair market out of nothing (inventory that only the venue should hold), and
// a maker per market costs a request a second each, which at a few hundred markets is two orders
// of magnitude past the fleet's budget of 8 requests a second per environment.
//
// Flow mode keeps the fleet's plumbing (the targets listing, the pace, the faucet, the stats
// window) and replaces the bots with a CROWD: N trader accounts and one scheduler for the whole
// environment. The pace is an environment budget, actions per second across every market (the
// panel shows it per minute), drawn as one Poisson process; each arrival picks a trader and a
// market and does one thing:
//
//   - cross the best ask (a marketable IOC buy), the bread and butter;
//   - rest a bid some per cent below the best ask;
//   - if it holds inventory in that market, rest a sell priced off the last trade the crowd saw
//     or what it paid, whichever is higher, plus a random markup, clamped to max_price; or,
//     rarely, hit the best bid with it;
//   - cancel one of its own orders that has gone stale.
//
// Traders never sell what they do not hold, and with mint_base off (the flow default) nobody
// credits them a pair market's base currency: whatever they hold they bought. Resale is not a
// feature of the code, it falls out of the above: one trader buys, rests a sell above what it
// paid, and another trader crosses it. That needs different accounts, because self-trade
// prevention cancels a cross between two orders of one account, which is why it is a crowd.
//
// The market an arrival picks is uniform over the open markets, except that a trader holding
// inventory goes back to one of its own markets flowHolderBias of the time, which is what gives
// a bought item a real chance to be offered again at a few hundred markets. Uniform and not
// weighted by activity because activity would cost a read per market to learn; the discovery
// listing does not carry it.
//
// The request budget, per environment: an action is a book read and one order (2), a stale
// cancel is 1, a trader re-reads its balances (and positions, when the environment has any
// contract markets) at most once per flowViewTTL and only when it is picked, discovery is one
// listing page per 200 markets per -discover, and the faucet reads each trader's balances once
// per flowFaucetEvery. Nothing runs per market, so an idle environment costs its discovery and
// its faucet and nothing else, whatever its size. The table is in deploy/sandbox/clobbersim.service.

import (
	"context"
	"errors"
	"fmt"
	"math/rand"
	"sort"
	"sync"
	"time"
)

const (
	modeMakerTaker = "maker_taker"
	modeFlow       = "flow"

	// defaultFlowTraders is the crowd when neither the target nor -flow-traders says otherwise.
	// Five and not more: a reader of the crowd's fills (GET /v1/fills needs Clobber-Account)
	// pays one request per trader, so the crowd stays small unless an environment asks.
	defaultFlowTraders = 5
	minFlowTraders     = 2 // one trader cannot resell to anyone but itself
	maxFlowTraders     = 32

	// defaultFlowMaxLots is the largest order a trader places when neither the target
	// (max_lots) nor -flow-max-lots says otherwise: one lot, so every crowd order is the
	// smallest unit the market trades (one ticket, one table), and a resale is one unit too.
	defaultFlowMaxLots = 1
	maxFlowMaxLots     = 100

	// flowHolderBias is how often a trader holding inventory acts on one of its own markets
	// rather than a uniform pick.
	flowHolderBias = 0.4
	// flowMaxResting is how many resting orders one trader keeps; a trader at the cap that wants
	// to rest another cancels its oldest instead.
	flowMaxResting = 3
	// flowViewTTL is how old a trader's balances may be before the next action it takes reads
	// them again. Its own fills move the view in between; a passive fill is learned here.
	flowViewTTL = time.Minute
	// flowFaucetEvery is the faucet's routine pass in flow mode, slower than the default because
	// it reads every trader's balances and the crowd spends slowly; a refused buy still asks for
	// a pass out of band.
	flowFaucetEvery = 5 * time.Minute
)

// simSpec is how one environment is animated: what its targets entry (or the flags, for the
// static key) asked for, resolved against the defaults. Comparable, so the fleet can tell that a
// running environment's settings changed and restart its bots.
type simSpec struct {
	mode     string
	traders  int   // flow mode only; zero in maker_taker so it never restarts one
	maxLots  int64 // flow mode only: the largest order a trader places, in lots
	mintBase bool  // whether the faucet stocks a pair market's base currency
}

// flowDefaults is what a flow targets entry falls back on: the -flow-traders and -flow-max-lots
// flags. Zero fields mean the built in defaults.
type flowDefaults struct {
	traders int
	maxLots int
}

// specFor resolves one environment's settings. An absent mode is today's maker_taker, and
// mint_base follows the mode unless it is given: minted inventory is what maker_taker always
// did, and it is exactly what an environment that brings its own liquidity does not want.
func specFor(mode string, traders, maxLots int, mint *bool, def flowDefaults) (simSpec, error) {
	switch mode {
	case "", modeMakerTaker:
		mode = modeMakerTaker
	case modeFlow:
	default:
		return simSpec{}, fmt.Errorf("unknown simulation mode %q (want %s or %s)", mode, modeMakerTaker, modeFlow)
	}
	s := simSpec{mode: mode, mintBase: mode == modeMakerTaker}
	if mint != nil {
		s.mintBase = *mint
	}
	if mode == modeFlow {
		if traders <= 0 {
			traders = def.traders
		}
		if traders <= 0 {
			traders = defaultFlowTraders
		}
		s.traders = max(minFlowTraders, min(maxFlowTraders, traders))
		if maxLots <= 0 {
			maxLots = def.maxLots
		}
		if maxLots <= 0 {
			maxLots = defaultFlowMaxLots
		}
		s.maxLots = int64(min(maxFlowMaxLots, maxLots))
	}
	return s, nil
}

func (s simSpec) String() string {
	if s.mode == modeFlow {
		return fmt.Sprintf("flow, %d traders, up to %d lots an order, mint_base %t", s.traders, s.maxLots, s.mintBase)
	}
	return fmt.Sprintf("maker_taker, mint_base %t", s.mintBase)
}

// fundedCurrencies is what the faucet holds for one market. Without minting, a pair market's
// base currency is left out: the bots get the money to buy it and nothing else.
func fundedCurrencies(mk *marketMath, mintBase bool) []string {
	if !mintBase && mk.kind == "pair" {
		return []string{mk.settlement}
	}
	return mk.currencies()
}

// flowBook is the top of one market's book, in ticks above min_price.
type flowBook struct {
	bid, ask       int64
	hasBid, hasAsk bool
}

// flowAction is what one arrival decided to do in one market.
type flowAction struct {
	kind  string // "buy_ioc", "sell_ioc", "rest_bid", "rest_sell" or "" for nothing
	ticks int64
	lots  int64
}

func (a flowAction) side() string {
	if a.kind == "buy_ioc" || a.kind == "rest_bid" {
		return "buy"
	}
	return "sell"
}

func (a flowAction) resting() bool { return a.kind == "rest_bid" || a.kind == "rest_sell" }

// decideFlow is one trader's choice in one market, pure so the tests can hold it to its rules:
// it never sells more than held, a resting sell is priced at or above max(basis, last) and never
// past max_price, a resting bid sits under the best ask, and no order is larger than maxLots.
// basis and last are ticks, or -1 when unknown.
func decideFlow(rnd *rand.Rand, mk *marketMath, b flowBook, held, basis, last, maxLots int64) flowAction {
	a := decideFlowSize(rnd, mk, b, held, basis, last)
	if a.kind != "" {
		a.lots = max(1, min(a.lots, maxLots))
	}
	return a
}

// decideFlowSize is the choice before the size cap; the draws it makes do not depend on the cap,
// so a crowd at one lot and a crowd at five walk the same sequence of decisions.
func decideFlowSize(rnd *rand.Rand, mk *marketMath, b flowBook, held, basis, last int64) flowAction {
	r := rnd.Float64()
	if held > 0 {
		switch {
		case r < 0.40:
			if a, ok := restSell(rnd, mk, b, held, basis, last); ok {
				return a
			}
		case r < 0.50 && b.hasBid:
			return flowAction{kind: "sell_ioc", ticks: b.bid, lots: 1 + rnd.Int63n(min(held, 3))}
		}
		r = rnd.Float64()
	}
	if b.hasAsk && r < 0.70 {
		lots := 1 + rnd.Int63n(3)
		if rnd.Float64() < 0.08 {
			lots *= 2 + rnd.Int63n(3)
		}
		return flowAction{kind: "buy_ioc", ticks: b.ask, lots: lots}
	}
	anchor := int64(-1)
	switch {
	case b.hasAsk:
		anchor = b.ask
	case last >= 0:
		anchor = last
	case basis >= 0:
		anchor = basis
	case b.hasBid:
		anchor = b.bid
	}
	if anchor < 0 {
		return flowAction{} // an empty book and no history: nothing to price a bid off
	}
	ticks := anchor - markupTicks(mk, anchor, 200+rnd.Int63n(1800))
	if ticks < 0 {
		return flowAction{}
	}
	return flowAction{kind: "rest_bid", ticks: ticks, lots: 1 + rnd.Int63n(2)}
}

// restSell prices a passive sell: the higher of what the trader paid and the last trade the
// crowd saw, plus a 3 to 30 per cent markup, kept above the best bid so it rests, and clamped to
// max_price. With neither a basis nor a last trade it falls back to the book.
func restSell(rnd *rand.Rand, mk *marketMath, b flowBook, held, basis, last int64) (flowAction, bool) {
	ref := max(basis, last)
	if ref < 0 {
		switch {
		case b.hasAsk:
			ref = b.ask
		case b.hasBid:
			ref = b.bid
		default:
			return flowAction{}, false
		}
	}
	ticks := ref + markupTicks(mk, ref, 300+rnd.Int63n(2700))
	if b.hasBid && ticks <= b.bid {
		ticks = b.bid + 1
	}
	ticks = min(ticks, mk.ticksTotal())
	return flowAction{kind: "rest_sell", ticks: ticks, lots: 1 + rnd.Int63n(held)}, true
}

// markupTicks is bps of the PRICE at ticks (not of the distance from min_price), in whole ticks,
// never less than one.
func markupTicks(mk *marketMath, ticks, bps int64) int64 {
	price := mk.min + ticks*mk.tick
	return max(1, price*bps/10000/mk.tick)
}

// pickMarket is the uniform pick with the holder's bias.
func pickMarket(rnd *rand.Rand, markets, holding []*marketMath) *marketMath {
	if len(holding) > 0 && rnd.Float64() < flowHolderBias {
		return holding[rnd.Intn(len(holding))]
	}
	if len(markets) == 0 {
		return nil
	}
	return markets[rnd.Intn(len(markets))]
}

// staleAfter is how long a trader's resting order lives before the trader may cancel it: forty
// expected arrivals of the whole environment, inside two minutes and six hours, so a slow
// environment leaves offers up long enough for somebody to meet them.
func staleAfter(rate float64) time.Duration {
	d := 2 * time.Minute
	if rate > 0 {
		d = time.Duration(40 / rate * float64(time.Second))
	}
	return max(2*time.Minute, min(6*time.Hour, d))
}

type restingOrder struct {
	id, market, side string
	ticks, lots      int64
	at               time.Time
}

// trader is one account of the crowd and what it believes it holds.
type trader struct {
	account   string
	viewAt    time.Time // zero forces a read on the next action
	balances  map[string]wireBalance
	positions map[string]string
	adj       map[string]int64 // lots gained (+) or committed (-) since the view, per market
	basis     map[string]int64 // ticks paid on the latest buy, per market
	resting   []restingOrder
}

func newTrader(account string) *trader {
	return &trader{account: account, adj: map[string]int64{}, basis: map[string]int64{}}
}

// heldLots is what the trader may sell in one market. A pair market's is the available base
// currency, which a resting sell has already moved to held; a contract market's is the long
// position less what its own resting sells already offer.
func (t *trader) heldLots(mk *marketMath) int64 {
	var have int64
	if mk.kind == "pair" {
		if b, ok := t.balances[mk.base]; ok {
			if minor, err := parseDec(b.Available, mk.baseScale); err == nil {
				have, _ = lotsOfBaseMinor(minor, mk.lot, mk.qtyScale, mk.baseScale)
			}
		}
	} else {
		if raw, ok := t.positions[mk.symbol]; ok {
			if lots, err := mk.qtyLotsSigned(raw); err == nil && lots > 0 {
				have = lots
			}
		}
		for _, o := range t.resting {
			if o.market == mk.symbol && o.side == "sell" {
				have -= o.lots
			}
		}
	}
	return max(0, have+t.adj[mk.symbol])
}

func (t *trader) basisOf(symbol string) int64 {
	if v, ok := t.basis[symbol]; ok {
		return v
	}
	return -1
}

// oldest returns the index of the trader's oldest resting order, or -1.
func (t *trader) oldest() int {
	idx := -1
	for i, o := range t.resting {
		if idx < 0 || o.at.Before(t.resting[idx].at) {
			idx = i
		}
	}
	return idx
}

// flowEnv is one environment in flow mode.
type flowEnv struct {
	c       *client
	cfg     config
	spec    simSpec
	pace    *pace
	rnd     *rand.Rand
	logf    func(string, ...any)
	scales  map[string]int
	fund    *faucet
	traders []*trader

	markets      []*marketMath
	bySymbol     map[string]*marketMath
	hasContracts bool             // a binary or scalar market is open, so views read positions
	last         map[string]int64 // symbol -> the last trade price the crowd took part in, ticks
	pausedTil    map[string]time.Time

	fails          streak
	lastBalanceLog time.Time
}

// animateFlow is animate for flow mode: the same five setup steps, a crowd instead of a bot
// pair per market, and one scheduler.
func animateFlow(ctx context.Context, cfg config, spec simSpec, key string, p *pace, logf func(string, ...any)) error {
	c := newClient(cfg.baseURL, key, cfg.rate)
	c.logf = logf
	c.stats = newStats(cfg.stats)
	if p == nil {
		p = newPace(cfg.flowRate)
	}

	up := animateRoutine(logf).start("start")
	up.announceAt(levelInfo, "animating %s in flow mode (%s): %d steps before the first action", cfg.baseURL, spec, animateSteps)
	scales, err := c.currencyScales(ctx)
	if err != nil {
		return up.at(1, "currencies").failure("reading currencies: %w", err)
	}
	up.at(1, "currencies")
	up.say("currencies read: %d configured", len(scales))

	f := &flowEnv{
		c: c, cfg: cfg, spec: spec, pace: p, logf: logf, scales: scales,
		rnd:       rand.New(rand.NewSource(botSeed(cfg.seed, "flow", c.idemRun))),
		bySymbol:  map[string]*marketMath{},
		last:      map[string]int64{},
		pausedTil: map[string]time.Time{},
	}
	accounts := make([]string, 0, spec.traders)
	for i := 0; i < spec.traders; i++ {
		acc, err := c.createAccount(ctx, fmt.Sprintf("clobbersim-trader-%s-%d", c.idemRun, i+1))
		if err != nil {
			return up.at(2, "accounts").failure("creating trader %d: %w", i+1, err)
		}
		accounts = append(accounts, acc)
		f.traders = append(f.traders, newTrader(acc))
	}
	up.at(2, "accounts")
	up.say("accounts ready: %d traders", len(accounts))

	var wg sync.WaitGroup
	defer wg.Wait()
	f.fund = newFaucet(c, accounts, cfg.bankroll, scales, logf)
	f.fund.every = flowFaucetEvery
	wg.Add(1)
	go func() { defer wg.Done(); f.fund.run(ctx) }()
	up.at(3, "faucet")
	if spec.mintBase {
		up.say("faucet on, holding every trader at %s of each currency its markets use", cfg.bankroll)
	} else {
		up.say("faucet on, holding every trader at %s of settlement currencies only: no pair base is minted", cfg.bankroll)
	}
	wg.Add(1)
	go func() { defer wg.Done(); c.stats.run(ctx, logf) }()
	up.at(4, "stats")
	up.say("the activity window is on, one line every %s", cfg.stats)

	up.at(5, "discovery")
	f.discover(ctx)
	up.done("flow on %d markets: %.4g actions a second across the environment", len(f.markets), p.rate())

	disc := time.NewTicker(cfg.discover)
	defer disc.Stop()
	defer f.shutdown(ctx)
	for {
		wait, due := nextWait(f.rnd, f.pace.rate())
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-disc.C:
			f.discover(ctx)
		case <-time.After(wait):
			if due {
				f.act(ctx)
			}
		}
	}
}

// discover refreshes the open market list: one listing page per 200 markets, whatever happens in
// them. A market the cross maker owns is left alone here as in the default mode.
func (f *flowEnv) discover(ctx context.Context) {
	markets, err := f.c.openMarkets(ctx)
	if err != nil {
		if ctx.Err() == nil {
			warnf(f.logf, "flow discovery: %v (keeping the %d markets already known)", err, len(f.markets))
		}
		return
	}
	next := make([]*marketMath, 0, len(markets))
	bySymbol := make(map[string]*marketMath, len(markets))
	contracts := false
	newCurrency := false
	for _, m := range markets {
		if f.cfg.cross.on && m.Symbol == f.cfg.cross.market {
			continue
		}
		mk, ok := f.bySymbol[m.Symbol]
		if !ok {
			var err error
			if mk, err = newMarketMath(m, f.scales); err != nil {
				debugf(f.logf, "flow: skipping %s: %v", m.Symbol, err)
				continue
			}
		}
		if f.fund.watch(fundedCurrencies(mk, f.spec.mintBase)) {
			newCurrency = true
		}
		contracts = contracts || mk.kind != "pair"
		next = append(next, mk)
		bySymbol[mk.symbol] = mk
	}
	sort.Slice(next, func(i, j int) bool { return next[i].symbol < next[j].symbol })
	if len(next) != len(f.markets) {
		f.logf("🔭 flow: %d open markets (was %d)", len(next), len(f.markets))
	}
	f.markets, f.bySymbol, f.hasContracts = next, bySymbol, contracts
	if newCurrency {
		f.fund.refill(ctx)
	}
}

// act is one arrival.
func (f *flowEnv) act(ctx context.Context) {
	if len(f.markets) == 0 || len(f.traders) == 0 {
		return
	}
	t := f.traders[f.rnd.Intn(len(f.traders))]
	if t.viewAt.IsZero() || time.Since(t.viewAt) > flowViewTTL {
		if err := f.refresh(ctx, t); err != nil {
			f.reactTo(t, nil, "", err)
			return
		}
	}
	// A stale order is cancelled half the time it is noticed, which keeps a trader's offers up
	// for a while past the horizon rather than exactly to it.
	if i := t.oldest(); i >= 0 && time.Since(t.resting[i].at) > staleAfter(f.pace.rate()) && f.rnd.Float64() < 0.5 {
		f.cancelResting(ctx, t, i)
		return
	}
	var holding []*marketMath
	for _, mk := range f.markets {
		if t.heldLots(mk) > 0 {
			holding = append(holding, mk)
		}
	}
	mk := pickMarket(f.rnd, f.markets, holding)
	if mk == nil || time.Now().Before(f.pausedTil[mk.symbol]) {
		return
	}
	wb, err := f.c.book(ctx, mk.symbol, 1)
	if err != nil {
		f.reactTo(t, mk, "", err)
		return
	}
	b, err := topOf(mk, wb)
	if err != nil {
		debugf(f.logf, "flow: book of %s: %v", mk.symbol, err)
		return
	}
	lastTicks, ok := f.last[mk.symbol]
	if !ok {
		lastTicks = -1
	}
	a := decideFlow(f.rnd, mk, b, t.heldLots(mk), t.basisOf(mk.symbol), lastTicks, f.spec.maxLots)
	if a.kind == "" {
		return
	}
	if a.resting() && len(t.resting) >= flowMaxResting {
		f.cancelResting(ctx, t, t.oldest())
		return
	}
	req := orderReq{Market: mk.symbol, Side: a.side(), Type: "limit", Price: mk.priceStr(a.ticks), Qty: mk.qtyStr(a.lots)}
	if !a.resting() {
		req.TimeInForce = "ioc"
	}
	ack, err := f.c.place(ctx, t.account, req)
	if err != nil {
		f.reactTo(t, mk, a.side(), err)
		return
	}
	if n, since, ok := f.fails.recovered(); ok {
		f.logf("✅ flow: the cell is answering again after %d failed actions in %s", n, since.Round(time.Second))
	}
	f.noteFills(t, mk, a.side(), ack)
	if a.resting() && (ack.Status == "open" || ack.Status == "partially_filled") {
		t.resting = append(t.resting, restingOrder{
			id: ack.ID, market: mk.symbol, side: a.side(), ticks: a.ticks, lots: a.lots, at: time.Now(),
		})
		if a.side() == "sell" && mk.kind == "pair" {
			// The base behind a resting sell is held now, not available; the view learns that
			// on its next read, and until then this keeps the trader from offering it twice.
			t.adj[mk.symbol] -= a.lots
		}
	}
	debugf(f.logf, "flow: %s %s %s %s x %s -> %s (%d fills)",
		t.account, a.kind, mk.symbol, req.Price, req.Qty, ack.Status, len(ack.Fills))
}

// topOf reads the book's first level on each side into ticks.
func topOf(mk *marketMath, wb wireBook) (flowBook, error) {
	var b flowBook
	var err error
	if len(wb.Bids) > 0 {
		if b.bid, err = mk.priceTicks(wb.Bids[0][0]); err != nil {
			return b, err
		}
		b.hasBid = true
	}
	if len(wb.Asks) > 0 {
		if b.ask, err = mk.priceTicks(wb.Asks[0][0]); err != nil {
			return b, err
		}
		b.hasAsk = true
	}
	return b, nil
}

// noteFills moves the trader's view by its own fills: a buy adds lots and sets the basis, a sell
// takes them away, and either is the latest trade price the crowd knows in that market.
func (f *flowEnv) noteFills(t *trader, mk *marketMath, side string, ack orderAck) {
	for _, fill := range ack.Fills {
		lots, err := mk.qtyLots(fill.Qty)
		if err != nil {
			continue
		}
		ticks, err := mk.priceTicks(fill.Price)
		if err != nil {
			continue
		}
		f.last[mk.symbol] = ticks
		if side == "buy" {
			t.adj[mk.symbol] += lots
			t.basis[mk.symbol] = ticks
		} else {
			t.adj[mk.symbol] -= lots
		}
	}
}

// refresh reads the trader's balances, and its positions when the environment has contract
// markets (a pair market's inventory is a balance).
func (f *flowEnv) refresh(ctx context.Context, t *trader) error {
	balances, err := f.c.balances(ctx, t.account)
	if err != nil {
		return err
	}
	positions := map[string]string{}
	if f.hasContracts {
		rows, err := f.c.positions(ctx, t.account)
		if err != nil {
			return err
		}
		for _, r := range rows {
			positions[r.Market] = r.Qty
		}
	}
	t.balances, t.positions, t.viewAt = balances, positions, time.Now()
	clear(t.adj)
	return nil
}

// cancelResting cancels one of the trader's orders. The cancel answers with the order as it
// ended, so a bid that filled while it rested becomes the trader's basis in that market.
func (f *flowEnv) cancelResting(ctx context.Context, t *trader, i int) {
	if i < 0 || i >= len(t.resting) {
		return
	}
	o := t.resting[i]
	t.resting = append(t.resting[:i], t.resting[i+1:]...)
	t.viewAt = time.Time{} // whatever filled or was released, the next action reads it
	got, err := f.c.cancelOrder(ctx, t.account, o.id)
	if err != nil {
		if !isCode(err, "not_found") && ctx.Err() == nil {
			debugf(f.logf, "flow: cancelling %s: %v", o.id, err)
		}
		return
	}
	if o.side == "buy" && got.FilledQty != "" && got.FilledQty != "0" {
		if mk, ok := f.bySymbol[o.market]; ok {
			if lots, err := mk.qtyLots(got.FilledQty); err == nil && lots > 0 {
				t.basis[o.market] = o.ticks
				f.last[o.market] = o.ticks
			}
		}
	}
}

// reactTo is the flow's answer to a refusal, per market where it has one: a market that stopped
// taking orders is skipped until discovery confirms it, a refused buy asks the faucet, a refused
// sell means the view is wrong and the next action reads it again.
func (f *flowEnv) reactTo(t *trader, mk *marketMath, side string, err error) {
	switch {
	case errors.Is(err, context.Canceled):
		return
	case mk != nil && (isCode(err, "market_not_open") || isCode(err, "not_found") || isCode(err, "conflict")):
		f.pausedTil[mk.symbol] = time.Now().Add(f.cfg.discover)
	case isCode(err, "insufficient_balance"):
		if side == "sell" {
			t.viewAt = time.Time{}
			return
		}
		f.fund.ask()
		if time.Since(f.lastBalanceLog) > time.Minute {
			f.lastBalanceLog = time.Now()
			f.logf("flow: a trader was refused for balance (throttled): %v", err)
		}
	default:
		if rep := f.fails.fail(err.Error()); rep.say {
			atf(f.logf, rep.level, "❌ flow: %v (failure %d, failing for %s)", err, rep.n, rep.since.Round(time.Second))
		}
	}
}

// shutdown leaves the book as the environment had it: every trader's resting orders cancelled,
// tracked or not, one request per trader.
func (f *flowEnv) shutdown(ctx context.Context) {
	wctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	for _, t := range f.traders {
		if err := f.c.cancelAllFor(wctx, t.account); err != nil {
			debugf(f.logf, "flow: cancelling %s on the way out: %v", t.account, err)
		}
		t.resting = nil
	}
}
