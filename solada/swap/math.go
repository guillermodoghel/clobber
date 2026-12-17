package swap

import (
	"errors"
	"math/big"
)

// The arithmetic a swap needs, in integers only. It mirrors the rules the
// engine enforces on the other side of the wire (notional is price times
// quantity over the quantity scale and must be exact; a fee rounds half away
// from zero; a buy holds the notional plus headroom for the worst fee the
// market could charge), because sizing an order without reproducing them is how
// a daemon writes orders the gateway then refuses.
//
// Intermediates go through math/big: these run once per swap, never on a hot
// path, and an int64 product of a price and a quantity is exactly the overflow
// nobody notices until a market with a wide scale shows up.

var (
	// ErrInexact means the value does not land on the currency's minor unit
	// grid. On a market whose tick times lot is exact this cannot happen, and
	// if it does the market should not exist, so it is an error and not a
	// rounding.
	ErrInexact = errors.New("swap: amount does not land on the minor unit grid")
	// ErrRange means a value does not fit in an int64.
	ErrRange = errors.New("swap: amount out of int64 range")
)

var bigTen = big.NewInt(10)

func pow10(n uint8) *big.Int {
	return new(big.Int).Exp(bigTen, big.NewInt(int64(n)), nil)
}

func toInt64(v *big.Int) (int64, error) {
	if !v.IsInt64() {
		return 0, ErrRange
	}
	return v.Int64(), nil
}

// Notional returns what qty minor units of the base cost at this price, in
// settlement currency minor units: price times quantity over ten to the
// quantity scale, exactly.
func Notional(priceMinor, qtyMinor int64, qtyScale uint8) (int64, error) {
	prod := new(big.Int).Mul(big.NewInt(priceMinor), big.NewInt(qtyMinor))
	quo, rem := new(big.Int).QuoRem(prod, pow10(qtyScale), new(big.Int))
	if rem.Sign() != 0 {
		return 0, ErrInexact
	}
	return toInt64(quo)
}

// Fee returns the fee on a notional at a rate in basis points, rounded half
// away from zero, which is the engine's only rounding rule. Negative bps is a
// rebate and yields a negative fee.
func Fee(notionalMinor int64, bps int32) (int64, error) {
	if bps == 0 || notionalMinor == 0 {
		return 0, nil
	}
	n := big.NewInt(notionalMinor)
	b := big.NewInt(int64(bps))
	neg := (n.Sign() < 0) != (b.Sign() < 0)
	prod := new(big.Int).Mul(new(big.Int).Abs(n), new(big.Int).Abs(b))
	prod.Add(prod, big.NewInt(5_000))
	prod.Quo(prod, big.NewInt(10_000))
	if neg {
		prod.Neg(prod)
	}
	return toInt64(prod)
}

// WorstFeeBps is the largest fee a market could charge one side, whichever role
// the order ends up playing. It is what a buy has to reserve on top of its
// notional, and therefore what a budget has to leave room for.
func WorstFeeBps(makerBps, takerBps int32) int32 {
	if makerBps > takerBps {
		return makerBps
	}
	return takerBps
}

// BuyCost is what a buy of qty at price costs its account: the notional plus
// the fee headroom the engine holds alongside it.
func BuyCost(priceMinor, qtyMinor int64, qtyScale uint8, worstFeeBps int32) (int64, error) {
	notional, err := Notional(priceMinor, qtyMinor, qtyScale)
	if err != nil {
		return 0, err
	}
	headroom, err := Fee(notional, worstFeeBps)
	if err != nil {
		return 0, err
	}
	sum := new(big.Int).Add(big.NewInt(notional), big.NewInt(headroom))
	return toInt64(sum)
}

// SizeBuy is the largest quantity on the lot grid whose cost, headroom
// included, a budget covers. It answers zero when the budget will not carry one
// lot, which is a swap too small to execute rather than an error.
func SizeBuy(budgetMinor, priceMinor, lotMinor int64, qtyScale uint8, worstFeeBps int32) (int64, error) {
	if budgetMinor <= 0 || priceMinor <= 0 || lotMinor <= 0 {
		return 0, nil
	}
	// An upper bound on the number of lots: ignore the fee, which only makes
	// an order dearer, and round up so the true answer is inside the range.
	hi := new(big.Int).Mul(big.NewInt(budgetMinor), pow10(qtyScale))
	hi.Quo(hi, big.NewInt(priceMinor))
	hi.Quo(hi, big.NewInt(lotMinor))
	hi.Add(hi, big.NewInt(1))
	if !hi.IsInt64() {
		return 0, ErrRange
	}

	// Cost rises with quantity, so the answer is a binary search away.
	lo, high := int64(0), hi.Int64()
	for lo < high {
		mid := lo + (high-lo+1)/2
		cost, err := BuyCost(priceMinor, mid*lotMinor, qtyScale, worstFeeBps)
		switch {
		case err != nil && !errors.Is(err, ErrRange):
			return 0, err
		case err != nil || cost > budgetMinor:
			high = mid - 1
		default:
			lo = mid
		}
	}
	return lo * lotMinor, nil
}

// SizeSell rounds a quantity down to the lot grid. A pair market's lot grid is
// the base currency's own minor unit grid (the gateway enforces it at market
// creation), so a deposit's minor units and an order's quantity are the same
// numbers here.
func SizeSell(qtyMinor, lotMinor int64) int64 {
	if qtyMinor <= 0 || lotMinor <= 0 {
		return 0
	}
	return qtyMinor - qtyMinor%lotMinor
}

// WorstBuyPrice is the highest price a buy will pay: the best ask widened by
// the slippage allowance, rounded up onto the tick grid and capped at the
// market's ceiling. Rounding up is the safe direction: it can only make the
// order more likely to fill, never more expensive than the quote promised.
func WorstBuyPrice(bestAskMinor, slippageBps int64, tickMinor, maxPriceMinor int64) (int64, error) {
	if bestAskMinor <= 0 || tickMinor <= 0 {
		return 0, nil
	}
	p := new(big.Int).Mul(big.NewInt(bestAskMinor), big.NewInt(10_000+slippageBps))
	p.Quo(p, big.NewInt(10_000))
	p = ceilTo(p, tickMinor)
	if maxPriceMinor > 0 && p.Cmp(big.NewInt(maxPriceMinor)) > 0 {
		p = big.NewInt(maxPriceMinor)
	}
	return toInt64(p)
}

// WorstSellPrice is the lowest price a sell will accept: the best bid narrowed
// by the slippage allowance, rounded down onto the tick grid and floored at the
// market's floor.
func WorstSellPrice(bestBidMinor, slippageBps int64, tickMinor, minPriceMinor int64) (int64, error) {
	if bestBidMinor <= 0 || tickMinor <= 0 {
		return 0, nil
	}
	bps := 10_000 - slippageBps
	if bps < 0 {
		bps = 0
	}
	p := new(big.Int).Mul(big.NewInt(bestBidMinor), big.NewInt(bps))
	p.Quo(p, big.NewInt(10_000))
	p = floorTo(p, tickMinor)
	if p.Cmp(big.NewInt(minPriceMinor)) < 0 {
		p = big.NewInt(minPriceMinor)
	}
	return toInt64(p)
}

func ceilTo(v *big.Int, step int64) *big.Int {
	s := big.NewInt(step)
	quo, rem := new(big.Int).QuoRem(v, s, new(big.Int))
	if rem.Sign() != 0 {
		quo.Add(quo, big.NewInt(1))
	}
	return quo.Mul(quo, s)
}

func floorTo(v *big.Int, step int64) *big.Int {
	s := big.NewInt(step)
	quo := new(big.Int).Quo(v, s)
	return quo.Mul(quo, s)
}

// ToCurrencyMinor converts an amount in a chain's minor units to the Clobber
// currency's minor units. When the chain is finer than the currency the
// division floors and the remainder is dust that stays in the vault, which is
// the safe side of proof of reserves: the demo never credits value it did not
// receive.
func ToCurrencyMinor(chainMinor int64, chainScale, currencyScale uint8) (int64, error) {
	if chainScale == currencyScale {
		return chainMinor, nil
	}
	v := big.NewInt(chainMinor)
	if chainScale > currencyScale {
		return toInt64(v.Quo(v, pow10(chainScale-currencyScale)))
	}
	return toInt64(v.Mul(v, pow10(currencyScale-chainScale)))
}

// ToChainMinor converts a Clobber currency amount to the payout chain's minor
// units. It is exact by construction in the widening direction, and floors in
// the narrowing one, so a payout never pays more than the ledger debited.
func ToChainMinor(currencyMinor int64, currencyScale, chainScale uint8) (int64, error) {
	return ToCurrencyMinor(currencyMinor, currencyScale, chainScale)
}

// ScaleCeil is the same conversion rounding up. A minimum rounds up, always: a
// floor that rounded down would let through exactly the payout the destination
// chain refuses.
func ScaleCeil(v int64, from, to uint8) (int64, error) {
	if from == to {
		return v, nil
	}
	b := big.NewInt(v)
	if from > to {
		div := pow10(from - to)
		quo, rem := new(big.Int).QuoRem(b, div, new(big.Int))
		if rem.Sign() > 0 {
			quo.Add(quo, big.NewInt(1))
		}
		return toInt64(quo)
	}
	return toInt64(b.Mul(b, pow10(to-from)))
}

// Inflate raises a value by a rate in basis points, rounding up. It is how a
// minimum leaves room for the fee, the slippage allowance and a margin on top.
func Inflate(v int64, bps int64) (int64, error) {
	if v <= 0 {
		return v, nil
	}
	if bps < 0 {
		bps = 0
	}
	p := new(big.Int).Mul(big.NewInt(v), big.NewInt(10_000+bps))
	quo, rem := new(big.Int).QuoRem(p, big.NewInt(10_000), new(big.Int))
	if rem.Sign() > 0 {
		quo.Add(quo, big.NewInt(1))
	}
	return toInt64(quo)
}

// CostCeil is what qty base units cost at a price, rounded up: the settlement
// side of a requirement rather than of a fill.
func CostCeil(priceMinor, qtyMinor int64, qtyScale uint8) (int64, error) {
	prod := new(big.Int).Mul(big.NewInt(priceMinor), big.NewInt(qtyMinor))
	quo, rem := new(big.Int).QuoRem(prod, pow10(qtyScale), new(big.Int))
	if rem.Sign() > 0 {
		quo.Add(quo, big.NewInt(1))
	}
	return toInt64(quo)
}

// QtyCeil inverts CostCeil: how many base units it takes to raise a settlement
// amount at a price, rounded up.
func QtyCeil(notionalMinor, priceMinor int64, qtyScale uint8) (int64, error) {
	if priceMinor <= 0 {
		return 0, ErrRange
	}
	prod := new(big.Int).Mul(big.NewInt(notionalMinor), pow10(qtyScale))
	quo, rem := new(big.Int).QuoRem(prod, big.NewInt(priceMinor), new(big.Int))
	if rem.Sign() > 0 {
		quo.Add(quo, big.NewInt(1))
	}
	return toInt64(quo)
}
