package engine

import (
	stderrors "errors"
	"math/bits"
	"strconv"
)

// Scaled integers. There are no floats anywhere in this package, and no decimal type either: the
// gateway parses the decimal strings the contract speaks ("0.61") into these once, at the edge,
// and formats them back on the way out.
type (
	// Amount is a quantity of currency in that currency's minor units. A currency's scale (its
	// number of decimals) is configuration: with USDC at scale 2, Amount(15250) is "152.50".
	Amount int64
	// Price is the price of one whole contract, in minor units of the market's settlement
	// currency. With USDC at scale 2, Price(61) is "0.61". A valid price is always a multiple
	// of the market's tick size.
	Price int64
	// Qty is a quantity of contracts, scaled by the market's quantity scale (the number of
	// decimals in its lot size). With lot size "1" the scale is 0 and Qty(250) is "250"; with
	// lot size "0.001" the scale is 3 and Qty(250) is "0.250". A valid quantity is always a
	// multiple of the market's lot size.
	Qty int64
)

// ErrOverflow means a computation did not fit in int64. It is not a client facing error code: the
// gateway maps it to a 500, because a request that can trigger it should have been rejected by a
// bounds check first. If this ever fires in production, the bounds check is the bug.
var ErrOverflow = stderrors.New("engine: integer overflow")

// ErrInexact means an exact computation would have had a remainder. Market creation validates
// that tick size times lot size lands exactly on the settlement currency's minor unit grid, which
// makes every notional exact, so this can only fire if that validation was skipped.
var ErrInexact = stderrors.New("engine: inexact result")

// maxQtyScale caps the quantity scale a market may declare. Ten decimals of contract granularity
// is already absurd, and the cap leaves room for the intermediate scaling that average prices do.
const maxQtyScale = 10

// pow10tab goes to 1e18, the largest power of ten that fits in uint64. Market quantity scales are
// capped well below that; the headroom is for intermediates.
var pow10tab = [...]uint64{
	1, 10, 100, 1e3, 1e4, 1e5, 1e6, 1e7, 1e8, 1e9,
	1e10, 1e11, 1e12, 1e13, 1e14, 1e15, 1e16, 1e17, 1e18,
}

func pow10(scale uint8) uint64 {
	if int(scale) >= len(pow10tab) {
		panic("engine: scale out of range, validation must reject it before here")
	}
	return pow10tab[scale]
}

// MulDivRound returns a times b divided by den, rounded half away from zero, through a 128 bit
// intermediate. It is the one rounding primitive in the engine: fees and average prices both go
// through it, so there is exactly one convention to reason about.
func MulDivRound(a, b Amount, den uint64) (Amount, error) {
	if den == 0 {
		return 0, ErrInvalidOperation
	}
	neg := (a < 0) != (b < 0)
	hi, lo := bits.Mul64(abs64(int64(a)), abs64(int64(b)))

	lo, carry := bits.Add64(lo, den/2, 0)
	hi, carry = bits.Add64(hi, 0, carry)
	if carry != 0 || hi >= den {
		return 0, ErrOverflow
	}
	quo, _ := bits.Div64(hi, lo, den)
	return signed(quo, neg)
}

// Notional returns price times quantity: what qty contracts cost at price, in minor units of the
// settlement currency.
//
// The result is exact by construction. Prices are multiples of tick size and quantities are
// multiples of lot size, and a market is only accepted if tick times lot lands on the currency's
// minor unit grid, so the division below never has a remainder. If it does, the market should
// not exist and we say so rather than rounding silently.
func Notional(p Price, q Qty, qtyScale uint8) (Amount, error) {
	neg := (p < 0) != (q < 0)
	hi, lo := bits.Mul64(abs64(int64(p)), abs64(int64(q)))
	div := pow10(qtyScale)

	if hi >= div {
		return 0, ErrOverflow
	}
	quo, rem := bits.Div64(hi, lo, div)
	if rem != 0 {
		return 0, ErrInexact
	}
	return signed(quo, neg)
}

// Fee returns the fee on a notional at a rate in basis points. Negative bps is a maker rebate and
// yields a negative fee, which is a payment to the maker.
//
// Rounding is half away from zero: 12.5 minor units becomes 13, and a rebate of 12.5 becomes 13
// paid out. Symmetric rounding means the tenant never profits from the rounding rule itself, and
// no fee is quietly rounded to zero for one side but not the other. This is the only place in the
// engine where a value is rounded at all.
func Fee(notional Amount, bps int32) (Amount, error) {
	if bps == 0 || notional == 0 {
		return 0, nil
	}
	const bpsDenom = 10_000
	neg := (notional < 0) != (bps < 0)

	hi, lo := bits.Mul64(abs64(int64(notional)), abs64(int64(bps)))
	// Round half away from zero: add half the denominator before the truncating division.
	lo, carry := bits.Add64(lo, bpsDenom/2, 0)
	hi, carry = bits.Add64(hi, 0, carry)
	if carry != 0 || hi >= bpsDenom {
		return 0, ErrOverflow
	}
	quo, _ := bits.Div64(hi, lo, bpsDenom)
	return signed(quo, neg)
}

// IsMultiple reports whether v sits on a grid of the given step. Used for the tick and lot checks
// the contract promises (invalid_tick, invalid_lot). A step of zero or less is a broken market,
// not a valid grid.
func IsMultiple(v, step int64) bool {
	if step <= 0 {
		return false
	}
	return v%step == 0
}

// GridIsExact reports whether every notional in a market is representable with no rounding, that
// is, whether tickSize times lotSize is a whole number of the settlement currency's minor units.
// Market creation calls this and rejects the market if it is false. Everything downstream then
// gets to assume exactness.
//
// tick is in currency minor units per contract, lot is in scaled quantity units.
func GridIsExact(tick int64, lot int64, qtyScale uint8) bool {
	if tick <= 0 || lot <= 0 {
		return false
	}
	hi, lo := bits.Mul64(uint64(tick), uint64(lot))
	div := pow10(qtyScale)
	if hi >= div {
		// Cannot divide, but this only happens for absurd tick and lot values that other
		// bounds checks reject first.
		return false
	}
	_, rem := bits.Div64(hi, lo, div)
	return rem == 0
}

func abs64(v int64) uint64 {
	if v < 0 {
		// Negating math.MinInt64 overflows int64, so negate in the unsigned domain.
		return uint64(-(v + 1)) + 1
	}
	return uint64(v)
}

// signed converts a magnitude back to a signed Amount, refusing anything that will not fit.
func signed(mag uint64, neg bool) (Amount, error) {
	const maxInt64 = uint64(1<<63 - 1)
	if neg {
		if mag > maxInt64+1 {
			return 0, ErrOverflow
		}
		if mag == maxInt64+1 {
			return Amount(-1 << 63), nil
		}
		return Amount(-int64(mag)), nil
	}
	if mag > maxInt64 {
		return 0, ErrOverflow
	}
	return Amount(mag), nil
}

// FormatScaled renders an integer in scaled units as the decimal string the contract speaks:
// 41137 at scale 2 is "411.37". Pure integer string work, so error messages composed inside the
// engine can say "411.37 PLAY" instead of leaking minor units, without breaking determinism.
func FormatScaled(v int64, scale uint8) string {
	if scale == 0 {
		return strconv.FormatInt(v, 10)
	}
	u := abs64(v)
	p := pow10(scale)
	out := strconv.FormatUint(u/p, 10) + "."
	frac := strconv.FormatUint(u%p, 10)
	for len(frac) < int(scale) {
		frac = "0" + frac
	}
	if v < 0 {
		return "-" + out + frac
	}
	return out + frac
}
