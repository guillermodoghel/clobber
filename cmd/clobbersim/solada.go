package main

// The Solada demo corridor's bootstrap (docs/solada-demo-plan.md, work package A5).
//
// -bootstrap-solada creates exactly four things in the configured environment: the two
// currencies, the SOL-ADA pair market, the market maker account(s) and their faucet stock. It
// touches nothing else, and it is idempotent by construction, because the demo tenant resets
// every day at 09:00 UTC and the reset runs this command every time: it asks before it creates,
// tolerates the 409 a racing run would produce, verifies what it found, and tops balances UP TO
// the target instead of crediting the target again (a re-credit would inflate the maker's
// inventory a little more every morning, which is the kind of drift nobody notices for a week).

import (
	"context"
	"fmt"
	"strings"
)

// soladaConfig is the corridor spec, flag configurable, defaulted to the plan's fixed values.
type soladaConfig struct {
	market     string
	base       string
	baseScale  int
	quote      string
	quoteScale int
	tick       string
	lot        string
	minPrice   string
	maxPrice   string
	takerFee   int
	makerFee   int
	accounts   string // comma separated account references, all stocked the same way
	stockBase  string // whole units of base credited to each account
	stockQuote string // whole units of settlement credited to each account
}

// accountRefs splits the -solada-accounts list, dropping blanks so a trailing comma is harmless.
func (sp soladaConfig) accountRefs() []string {
	var out []string
	for _, ref := range strings.Split(sp.accounts, ",") {
		if ref = strings.TrimSpace(ref); ref != "" {
			out = append(out, ref)
		}
	}
	return out
}

func bootstrapSolada(ctx context.Context, cfg config, logf func(string, ...any)) error {
	sp := cfg.solada
	refs := sp.accountRefs()
	if len(refs) == 0 {
		return fmt.Errorf("-solada-accounts is empty: the corridor needs at least one market maker account")
	}
	c := newClient(cfg.baseURL, cfg.key, cfg.rate)
	c.logf = logf

	// The bootstrap is a one shot an operator watches, so the whole bracket is at info. The
	// helpers take a logf and are handed the run's own say, which is what puts the step's glyph
	// and fraction in front of every line they already wrote without touching any of them.
	up := soladaRoutine(logf).start("bootstrap")
	up.announceAt(levelInfo, "%s on %s/%s, %d accounts, %d steps",
		sp.market, sp.base, sp.quote, len(refs), soladaSteps)

	up.at(1, "currencies")
	if err := ensureCurrency(ctx, c, sp.base, sp.baseScale, up.say); err != nil {
		up.fail("the base currency: %v", err)
		return err
	}
	if err := ensureCurrency(ctx, c, sp.quote, sp.quoteScale, up.say); err != nil {
		up.fail("the settlement currency: %v", err)
		return err
	}
	up.at(2, "market")
	if err := ensureMarket(ctx, c, sp, up.say); err != nil {
		up.fail("the market: %v", err)
		return err
	}
	for _, ref := range refs {
		up.at(3, "accounts")
		account, err := ensureAccount(ctx, c, ref, up.say)
		if err != nil {
			up.fail("the account %s: %v", ref, err)
			return err
		}
		balances, err := c.balances(ctx, account)
		if err != nil {
			up.fail("reading balances of %s: %v", ref, err)
			return fmt.Errorf("reading balances of %s: %w", ref, err)
		}
		up.at(4, "stock")
		if err := stock(ctx, c, account, ref, balances, sp.base, sp.baseScale, sp.stockBase, up.say); err != nil {
			up.fail("stocking %s with %s: %v", ref, sp.base, err)
			return err
		}
		if err := stock(ctx, c, account, ref, balances, sp.quote, sp.quoteScale, sp.stockQuote, up.say); err != nil {
			up.fail("stocking %s with %s: %v", ref, sp.quote, err)
			return err
		}
	}
	up.done("solada corridor ready: %s on %s/%s, accounts %s",
		sp.market, sp.base, sp.quote, strings.Join(refs, ", "))
	return nil
}

// soladaSteps is what setting a corridor up is made of. It is the demo reset unit's whole job,
// run by hand often enough that its shape matters:
//
//	1 currencies  both sides of the pair, created or confirmed at the scale the corridor assumes
//	2 market      the pair market on its grid, created or confirmed
//	3 accounts    one per reference in -solada-accounts
//	4 stock       each account brought up to the base and settlement stock
//	5 done        the corridor is ready to quote
const soladaSteps = 5

func soladaRoutine(logf func(string, ...any)) *routine {
	return &routine{
		name:  "solada-bootstrap",
		steps: soladaSteps,
		mark:  "🌉",
		glyphs: map[string]string{
			"currencies": "💱", "market": "🏛️", "accounts": "👛", "stock": "💰", "done": "✅",
		},
		logf: logf,
	}
}

// ensureCurrency configures one currency, or confirms the one already there carries the scale
// the corridor assumes. A scale mismatch is fatal: scale is immutable forever in the engine, so
// the wrong one is a wrong environment, not a fixable state.
func ensureCurrency(ctx context.Context, c *client, code string, scale int, logf func(string, ...any)) error {
	check := func(scales map[string]int) error {
		found, ok := scales[code]
		if !ok {
			return fmt.Errorf("currency %s reported as existing but is not in /v1/currencies", code)
		}
		if found != scale {
			return fmt.Errorf("currency %s exists at scale %d, the corridor needs scale %d: "+
				"scale is immutable, so this environment cannot host the corridor as configured",
				code, found, scale)
		}
		return nil
	}
	verify := func() error {
		scales, err := c.currencyScales(ctx)
		if err != nil {
			return fmt.Errorf("reading currencies: %w", err)
		}
		return check(scales)
	}

	scales, err := c.currencyScales(ctx)
	if err != nil {
		return fmt.Errorf("reading currencies: %w", err)
	}
	if _, ok := scales[code]; ok {
		if err := check(scales); err != nil {
			return err
		}
		logf("currency %s already configured at scale %d", code, scale)
		return nil
	}
	if err := c.createCurrency(ctx, code, scale); err != nil {
		if !isCode(err, "already_exists") {
			return fmt.Errorf("creating currency %s: %w", code, err)
		}
		if err := verify(); err != nil {
			return err
		}
		logf("currency %s was created by another run; scale %d confirmed", code, scale)
		return nil
	}
	logf("currency %s created at scale %d", code, scale)
	return nil
}

// ensureMarket creates the corridor's pair market, or verifies the one already there. The grid
// (kind, currencies, tick, lot, bounds) is immutable once a market exists, so a mismatch is
// fatal; the fee columns are not, so a mismatch there is a warning the operator can act on.
func ensureMarket(ctx context.Context, c *client, sp soladaConfig, logf func(string, ...any)) error {
	existing, found, err := c.market(ctx, sp.market)
	if err != nil {
		return fmt.Errorf("reading market %s: %w", sp.market, err)
	}
	if found {
		if err := verifyMarket(existing, sp, logf); err != nil {
			return err
		}
		logf("market %s already open on the corridor's grid", sp.market)
		return nil
	}

	_, err = c.createMarket(ctx, marketReq{
		Symbol:             sp.market,
		Kind:               "pair",
		BaseCurrency:       sp.base,
		SettlementCurrency: sp.quote,
		TickSize:           sp.tick,
		LotSize:            sp.lot,
		MinPrice:           sp.minPrice,
		MaxPrice:           sp.maxPrice,
		MakerFeeBps:        int32(sp.makerFee),
		TakerFeeBps:        int32(sp.takerFee),
	})
	if err == nil {
		logf("market %s created: pair %s/%s, tick %s, lot %s, fees %d/%d bps",
			sp.market, sp.base, sp.quote, sp.tick, sp.lot, sp.makerFee, sp.takerFee)
		return nil
	}
	if isCode(err, "already_exists") {
		existing, found, gerr := c.market(ctx, sp.market)
		if gerr != nil {
			return fmt.Errorf("reading market %s after a creation race: %w", sp.market, gerr)
		}
		if !found {
			return fmt.Errorf("market %s reported as existing but does not read back", sp.market)
		}
		if err := verifyMarket(existing, sp, logf); err != nil {
			return err
		}
		logf("market %s was created by another run; grid confirmed", sp.market)
		return nil
	}
	return fmt.Errorf("creating market %s: %w%s", sp.market, err, gridHint(err, sp))
}

// gridHint explains the one refusal this bootstrap can meet with the plan's own numbers, so the
// operator reads a fix instead of a bare 400.
//
// Two rules meet on a pair market: the gateway wants lot_size written with exactly the base
// currency's decimals (a fill moves whole minor units of the asset, docs/KNOWN-ISSUES.md 13),
// and the engine wants tick_size times lot_size to land on the settlement currency's grid. The
// corridor's first spec (SOL scale 8, tick "0.01", lot "0.001") satisfied neither: at base scale 8 the
// lot has to be written to eight decimals, and then one tick of notional is 0.0000000001 ADA,
// which no ADA balance can hold. A base scale of 3 makes lot "0.001" the base's own minor unit
// and 0.01 x 0.001 exactly 10 minor ADA, which is why the plan pins SOL at scale 3 (amended
// 2026-08-23) and this hint names the flag for anyone who overrides it back.
func gridHint(err error, sp soladaConfig) string {
	ae, ok := err.(*apiError)
	if !ok || ae.Code != "invalid_request" {
		return ""
	}
	msg := ae.Message
	if !strings.Contains(msg, "lot_size") && !strings.Contains(msg, "tick_size") {
		return ""
	}
	return fmt.Sprintf("\n  the pair grid rules refuse lot_size %q against base %s at scale %d: "+
		"lot_size must carry exactly the base currency's decimals, and tick_size x lot_size must "+
		"land on the settlement currency's grid. Either run with -solada-base-scale %d (then a lot "+
		"is one minor unit of %s), or pick a lot_size and tick_size that satisfy both",
		sp.lot, sp.base, sp.baseScale, decimalsOf(sp.lot), sp.base)
}

// verifyMarket compares a market the environment already holds against the corridor spec. It
// parses both sides onto the same integer grid rather than comparing strings: the API renders
// tick_size at the settlement currency's scale ("0.010000"), and "0.01" is the same tick.
func verifyMarket(m wireMarket, sp soladaConfig, logf func(string, ...any)) error {
	if m.Kind != "pair" {
		return fmt.Errorf("market %s is a %s market, the corridor needs a pair market", sp.market, m.Kind)
	}
	if m.BaseCurrency != sp.base || m.SettlementCurrency != sp.quote {
		return fmt.Errorf("market %s trades %s/%s, the corridor needs %s/%s",
			sp.market, m.BaseCurrency, m.SettlementCurrency, sp.base, sp.quote)
	}
	fields := []struct{ name, want, have string }{
		{"tick_size", sp.tick, m.TickSize},
		{"lot_size", sp.lot, m.LotSize},
		{"max_price", sp.maxPrice, m.MaxPrice},
	}
	if sp.minPrice != "" {
		fields = append(fields, struct{ name, want, have string }{"min_price", sp.minPrice, m.MinPrice})
	}
	for _, f := range fields {
		same, err := sameDecimal(f.want, f.have)
		if err != nil {
			return fmt.Errorf("comparing %s of market %s (%q against %q): %w", f.name, sp.market, f.want, f.have, err)
		}
		if !same {
			return fmt.Errorf("market %s has %s %s, the corridor needs %s: the grid is immutable, "+
				"so this market cannot be reused", sp.market, f.name, f.have, f.want)
		}
	}
	// Fees are the one column an operator can still change (PATCH /v1/markets/{symbol}); say so
	// and carry on, rather than refusing to bootstrap a corridor that works.
	if int(m.MakerFeeBps) != sp.makerFee || int(m.TakerFeeBps) != sp.takerFee {
		logf("market %s carries fees %d/%d bps, the corridor asks for %d/%d: fix them by hand if it matters",
			sp.market, m.MakerFeeBps, m.TakerFeeBps, sp.makerFee, sp.takerFee)
	}
	if m.Status != "open" {
		logf("market %s is %s, not open: the corridor cannot trade until it reopens", sp.market, m.Status)
	}
	return nil
}

// sameDecimal compares two decimal strings by value, not by spelling: the API renders a market's
// tick at the settlement currency's full scale ("0.010000") and the corridor writes it "0.01".
func sameDecimal(a, b string) (bool, error) {
	scale := decimalsOf(a)
	if d := decimalsOf(b); d > scale {
		scale = d
	}
	av, err := parseDec(a, scale)
	if err != nil {
		return false, err
	}
	bv, err := parseDec(b, scale)
	if err != nil {
		return false, err
	}
	return av == bv, nil
}

// ensureAccount finds the market maker account by reference, or mints it.
func ensureAccount(ctx context.Context, c *client, reference string, logf func(string, ...any)) (string, error) {
	id, found, err := c.accountByReference(ctx, reference)
	if err != nil {
		return "", fmt.Errorf("looking up account %s: %w", reference, err)
	}
	if found {
		logf("account %s already exists (%s)", reference, id)
		return id, nil
	}
	id, err = c.createAccount(ctx, reference)
	if err == nil {
		logf("account %s created (%s)", reference, id)
		return id, nil
	}
	if isCode(err, "already_exists") {
		id, found, gerr := c.accountByReference(ctx, reference)
		if gerr != nil {
			return "", fmt.Errorf("looking up account %s after a creation race: %w", reference, gerr)
		}
		if !found {
			return "", fmt.Errorf("account %s reported as existing but does not read back", reference)
		}
		logf("account %s was created by another run (%s)", reference, id)
		return id, nil
	}
	return "", fmt.Errorf("creating account %s: %w", reference, err)
}

// topUpResult says what one faucet pass did to one balance: what was there before, and what was
// credited to reach the target. Credited is empty when the balance was already at or above it.
type topUpResult struct {
	Have     string
	Credited string
}

// topUp credits the difference between a balance and the faucet target, and nothing while the
// balance is at or above target/band. This is what makes running it repeatedly safe: the stock
// is a level to hold, not an amount to add.
//
// band 1 holds the balance at the target exactly, which is what the daily corridor bootstrap
// wants of an account that sat still overnight. The sandbox faucet passes 4, because its
// accounts are trading: at band 1 every pass finds the losing side of every market a few units
// down and credits a trickle, which mints continuously and writes a log line every half minute
// per currency per bot. A band turns that into a refill when an account has actually run down.
// The floor is far above anything the bots can be refused for (a quarter of 100,000 against
// ladders that cost hundreds), so no bot waits inside the band.
//
// The balances are the caller's, read once for every currency it is about to top up.
func topUp(ctx context.Context, c *client, account string, balances map[string]wireBalance,
	currency string, scale int, target string, band int64) (topUpResult, error) {

	want, err := parseDec(target, scale)
	if err != nil {
		return topUpResult{}, fmt.Errorf("the configured %s stock %q is not a decimal at scale %d: %w",
			currency, target, scale, err)
	}
	var have int64
	if b, ok := balances[currency]; ok {
		if have, err = parseDec(b.Total, scale); err != nil {
			return topUpResult{}, fmt.Errorf("balance %q of %s is not a decimal at scale %d: %w",
				b.Total, currency, scale, err)
		}
	}
	if band < 1 {
		band = 1
	}
	res := topUpResult{Have: formatDec(have, scale)}
	if want == 0 || have >= want/band {
		return res, nil
	}
	res.Credited = formatDec(want-have, scale)
	if err := c.credit(ctx, account, currency, res.Credited); err != nil {
		return topUpResult{Have: res.Have}, fmt.Errorf("crediting %s %s to %s: %w",
			res.Credited, currency, account, err)
	}
	return res, nil
}

// stock is the bootstrap's half of a top up: it reports what the faucet did in the words the
// daily reset's log has always used.
func stock(ctx context.Context, c *client, account, reference string, balances map[string]wireBalance,
	currency string, scale int, target string, logf func(string, ...any)) error {

	res, err := topUp(ctx, c, account, balances, currency, scale, target, 1)
	if err != nil {
		return fmt.Errorf("%s: %w", reference, err)
	}
	if res.Credited == "" {
		logf("%s holds %s %s, at or above the %s stock: nothing credited",
			reference, res.Have, currency, target)
		return nil
	}
	logf("%s topped up with %s %s (to the %s stock)", reference, res.Credited, currency, target)
	return nil
}
