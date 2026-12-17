package main

// Exact decimal handling for the wire's strings. The sim works internally in ticks and lots
// (small integers); this file converts between those and the decimal strings the API speaks,
// with integer arithmetic only, so the sim never places an off-grid price by rounding.

import (
	"fmt"
	"strings"
)

// marketMath holds one market's grid: everything a bot needs to turn tick and lot counts into
// wire strings and back.
type marketMath struct {
	symbol     string
	kind       string
	priceScale int   // decimals of a price string, the settlement currency's scale
	qtyScale   int   // decimals of a qty string, from lot_size
	baseScale  int   // decimals of a base currency amount; zero when there is no base currency
	tick       int64 // tick_size in price units of 10^-priceScale
	lot        int64 // lot_size in qty units of 10^-qtyScale
	min, max   int64 // price bounds in price units
	settlement string
	base       string
	// The fees a bid has to reserve headroom for, straight off the market. The engine holds a
	// buyer the worst of the two, because a buyer pays cash and receives contracts, so a fee
	// charged at fill has nothing else to come out of (engine/matching.go, reserve).
	makerFeeBps int32
	takerFeeBps int32
}

func newMarketMath(m wireMarket, scales map[string]int) (*marketMath, error) {
	ps, ok := scales[m.SettlementCurrency]
	if !ok {
		return nil, fmt.Errorf("settlement currency %s is not in /v1/currencies", m.SettlementCurrency)
	}
	qs := decimalsOf(m.LotSize)
	mk := &marketMath{
		symbol: m.Symbol, kind: m.Kind,
		priceScale: ps, qtyScale: qs, baseScale: scales[m.BaseCurrency],
		settlement: m.SettlementCurrency, base: m.BaseCurrency,
		makerFeeBps: m.MakerFeeBps, takerFeeBps: m.TakerFeeBps,
	}
	var err error
	if mk.tick, err = parseDec(m.TickSize, ps); err != nil {
		return nil, fmt.Errorf("tick_size: %w", err)
	}
	if mk.lot, err = parseDec(m.LotSize, qs); err != nil {
		return nil, fmt.Errorf("lot_size: %w", err)
	}
	if mk.min, err = parseDec(m.MinPrice, ps); err != nil {
		return nil, fmt.Errorf("min_price: %w", err)
	}
	if mk.max, err = parseDec(m.MaxPrice, ps); err != nil {
		return nil, fmt.Errorf("max_price: %w", err)
	}
	if mk.tick <= 0 || mk.lot <= 0 || mk.max <= mk.min {
		return nil, fmt.Errorf("degenerate grid: tick %s lot %s range %s..%s",
			m.TickSize, m.LotSize, m.MinPrice, m.MaxPrice)
	}
	return mk, nil
}

// currencies lists what a bot must hold to trade this market.
func (mk *marketMath) currencies() []string {
	if mk.base != "" {
		return []string{mk.settlement, mk.base}
	}
	return []string{mk.settlement}
}

// ticksTotal is the number of price steps in the market's range.
func (mk *marketMath) ticksTotal() int64 {
	return (mk.max - mk.min) / mk.tick
}

// priceStr renders a price given in ticks above min_price.
func (mk *marketMath) priceStr(ticks int64) string {
	return formatDec(mk.min+ticks*mk.tick, mk.priceScale)
}

// qtyStr renders a quantity given in lots.
func (mk *marketMath) qtyStr(lots int64) string {
	return formatDec(lots*mk.lot, mk.qtyScale)
}

// priceTicks parses a wire price back into ticks above min_price. Prices from the book are on
// the grid by the engine's own rule, so a remainder is a bug worth surfacing.
func (mk *marketMath) priceTicks(s string) (int64, error) {
	v, err := parseDec(s, mk.priceScale)
	if err != nil {
		return 0, err
	}
	d := v - mk.min
	if d%mk.tick != 0 {
		return 0, fmt.Errorf("price %s is off the grid (tick %s)", s, formatDec(mk.tick, mk.priceScale))
	}
	return d / mk.tick, nil
}

// qtyLots parses a wire quantity back into lots.
func (mk *marketMath) qtyLots(s string) (int64, error) {
	v, err := parseDec(s, mk.qtyScale)
	if err != nil {
		return 0, err
	}
	if v%mk.lot != 0 {
		return 0, fmt.Errorf("qty %s is off the lot grid", s)
	}
	return v / mk.lot, nil
}

// qtyLotsSigned parses a wire quantity that may be negative into signed lots. The positions
// surface is the one place this binary reads a negative number: qty is negative when the account
// is short, and a short position is the whole reason the ladder has three modes.
func (mk *marketMath) qtyLotsSigned(s string) (int64, error) {
	v, err := parseSignedDec(s, mk.qtyScale)
	if err != nil {
		return 0, err
	}
	if v%mk.lot != 0 {
		return 0, fmt.Errorf("qty %s is off the lot grid", s)
	}
	return v / mk.lot, nil
}

// lotsOfBaseMinor is the inverse of baseMinorOf: how many whole lots a base currency balance
// covers, rounding down. It is what stands in for a position on a pair market, where the thing
// that moves is the base currency itself and the positions surface reports nothing at all.
func lotsOfBaseMinor(minor, lot int64, qtyScale, baseScale int) (int64, error) {
	if minor < 0 || lot <= 0 {
		return 0, fmt.Errorf("a base balance of %d in lots of %d is not a position", minor, lot)
	}
	var (
		units int64
		err   error
	)
	switch {
	case baseScale == qtyScale:
		units = minor
	case baseScale > qtyScale:
		units, err = mulDiv(minor, 1, pow10i(baseScale-qtyScale), roundDown)
	default:
		units, err = mulDiv(minor, pow10i(qtyScale-baseScale), 1, roundDown)
	}
	if err != nil {
		return 0, err
	}
	return units / lot, nil
}

// decimalsOf counts digits after the point, trailing zeros included: the scale the string was
// written at.
func decimalsOf(s string) int {
	if i := strings.IndexByte(s, '.'); i >= 0 {
		return len(s) - i - 1
	}
	return 0
}

// parseDec parses a non-negative decimal string into units of 10^-scale, exactly: more decimals
// than scale is an error, never a rounding.
func parseDec(s string, scale int) (int64, error) {
	whole, frac := s, ""
	if i := strings.IndexByte(s, '.'); i >= 0 {
		whole, frac = s[:i], s[i+1:]
	}
	if whole == "" && frac == "" {
		return 0, fmt.Errorf("empty decimal")
	}
	if len(frac) > scale {
		return 0, fmt.Errorf("%q has more than %d decimals", s, scale)
	}
	v := int64(0)
	for _, part := range []string{whole, frac} {
		for _, ch := range []byte(part) {
			if ch < '0' || ch > '9' {
				return 0, fmt.Errorf("%q is not a decimal", s)
			}
			v = v*10 + int64(ch-'0')
		}
	}
	for i := len(frac); i < scale; i++ {
		v *= 10
	}
	return v, nil
}

// parseSignedDec is parseDec for the one surface that reports negative numbers. parseDec itself
// stays strict on purpose: a negative price, quantity or balance anywhere else is a bug worth an
// error rather than a value worth carrying.
func parseSignedDec(s string, scale int) (int64, error) {
	if rest, neg := strings.CutPrefix(s, "-"); neg {
		v, err := parseDec(rest, scale)
		if err != nil {
			return 0, err
		}
		return -v, nil
	}
	return parseDec(s, scale)
}

// formatDec renders units of 10^-scale as the API's decimal string.
func formatDec(v int64, scale int) string {
	neg := v < 0
	if neg {
		v = -v
	}
	pow := int64(1)
	for i := 0; i < scale; i++ {
		pow *= 10
	}
	s := fmt.Sprintf("%d", v/pow)
	if scale > 0 {
		s += fmt.Sprintf(".%0*d", scale, v%pow)
	}
	if neg {
		s = "-" + s
	}
	return s
}
