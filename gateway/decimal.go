package gateway

import (
	"math"
	"strconv"
	"strings"

	"github.com/clobberhq/clobber/engine"
	"github.com/clobberhq/clobber/errors"
)

// The decimal boundary. The contract speaks decimal strings ("0.61", never 0.61) and the engine
// speaks scaled int64. The conversion happens here, exactly once, in both directions, with no
// floats anywhere: a float would round precisely the values whose exactness is the product.
//
// Division of labour with the engine: this file rejects only what cannot be represented at the
// scale at all (too many decimals, not a number, overflow), always as invalid_request naming the
// field. Whether a representable price sits on the tick grid or inside the market's bounds is the
// engine's judgement (invalid_tick, price_out_of_bounds), because the engine already makes it and
// making it twice is how the two copies drift.

// The scale each conversion uses is the tenant's own configuration for that currency code,
// resolved from engine state (POST /v1/currencies, journaled as ConfigureCurrency). There is no
// default and no constant: an amount for an unconfigured code is refused at the edge, pre
// journal, with invalid_request naming the field. See scaleIn in endpoints.go for the read side.

// legacyCurrencyScale is the scale for state that predates currency configuration. Every currency
// admitted since the configuration slice resolves from tenant state; a currency found in engine
// state WITHOUT a configuration record can only have been journaled before this slice existed,
// and everything back then was parsed at the constant scale of 2, so 2 is that state's correct
// reading, not a fallback guess.
const legacyCurrencyScale = 2

// ParseAmount converts a currency amount. Negative is allowed: the contract's credits endpoint
// debits with a negative amount.
func ParseAmount(s string, scale uint8, param string) (engine.Amount, error) {
	v, ok := parseScaled(s, scale, true)
	if !ok {
		return 0, decimalErr(s, scale, param)
	}
	return engine.Amount(v), nil
}

// ParsePrice converts a price into minor units of the market's settlement currency. Sign is
// refused here; grid and bounds are the engine's checks.
func ParsePrice(s string, scale uint8, param string) (engine.Price, error) {
	v, ok := parseScaled(s, scale, false)
	if !ok {
		return 0, decimalErr(s, scale, param)
	}
	return engine.Price(v), nil
}

// ParseQty converts a quantity into the market's scaled units. The lot grid is the engine's
// check.
func ParseQty(s string, scale uint8, param string) (engine.Qty, error) {
	v, ok := parseScaled(s, scale, false)
	if !ok {
		return 0, decimalErr(s, scale, param)
	}
	return engine.Qty(v), nil
}

// ParseLot converts a lot size and derives the market's quantity scale from it: the scale is the
// number of decimals the lot size needs, so "1" is scale 0, "0.001" is scale 3, and "2.50"
// needs only one. The pair (lot, scale) satisfies lot = value * 10^scale exactly.
func ParseLot(s string, param string) (engine.Qty, uint8, error) {
	intPart, fracPart, ok := splitDecimal(s, false)
	if !ok {
		return 0, 0, errors.New(errors.CodeInvalidRequest,
			"%s must be a decimal string like \"1\" or \"0.001\"", param).WithParam(param)
	}
	fracPart = strings.TrimRight(fracPart, "0")
	// How fine a scale a market may declare is the engine's rule (it rejects anything past its
	// cap at creation); here the only bound is arithmetic representability: 18 decimals is
	// already past what any int64 lot can carry, and it keeps the uint8 below honest.
	if len(fracPart) > 18 {
		return 0, 0, decimalErr(s, 18, param)
	}
	scale := uint8(len(fracPart))
	v, ok := digitsToScaled(intPart, fracPart, scale, false)
	if !ok {
		return 0, 0, decimalErr(s, scale, param)
	}
	return engine.Qty(v), scale, nil
}

// FormatScaled renders a scaled integer back to the contract's decimal string: exact, canonical,
// always showing the full scale ("0.61" at scale 2 is "0.61", zero is "0.00").
func FormatScaled(v int64, scale uint8) string {
	neg := v < 0
	var mag uint64
	if neg {
		mag = uint64(-(v + 1)) + 1 // negate in the unsigned domain: -MinInt64 overflows int64
	} else {
		mag = uint64(v)
	}
	digits := strconv.FormatUint(mag, 10)
	if int(scale) >= len(digits) {
		digits = strings.Repeat("0", int(scale)-len(digits)+1) + digits
	}
	var b strings.Builder
	if neg {
		b.WriteByte('-')
	}
	cut := len(digits) - int(scale)
	b.WriteString(digits[:cut])
	if scale > 0 {
		b.WriteByte('.')
		b.WriteString(digits[cut:])
	}
	return b.String()
}

// FormatAmount, FormatPrice and FormatQty are FormatScaled with the domain types spelled out, so
// call sites read like what they render.
func FormatAmount(a engine.Amount, scale uint8) string { return FormatScaled(int64(a), scale) }
func FormatPrice(p engine.Price, scale uint8) string   { return FormatScaled(int64(p), scale) }
func FormatQty(q engine.Qty, scale uint8) string       { return FormatScaled(int64(q), scale) }

func decimalErr(s string, scale uint8, param string) error {
	return errors.New(errors.CodeInvalidRequest,
		"%s must be a decimal string with at most %d decimals", param, scale).WithParam(param)
}

// parseScaled converts a decimal string to an integer scaled by 10^scale. Digits beyond the scale
// are accepted only when they are zeros: "0.610" at scale 2 lands exactly, "0.615" does not and
// is refused rather than rounded. Anything else that is not a plain decimal (empty, exponents,
// a bare dot, a second sign) fails, as does a value that overflows int64.
func parseScaled(s string, scale uint8, allowNegative bool) (int64, bool) {
	intPart, fracPart, ok := splitDecimal(s, allowNegative)
	if !ok {
		return 0, false
	}
	neg := strings.HasPrefix(s, "-")
	if len(fracPart) > int(scale) {
		for i := int(scale); i < len(fracPart); i++ {
			if fracPart[i] != '0' {
				return 0, false
			}
		}
		fracPart = fracPart[:scale]
	}
	v, ok := digitsToScaled(intPart, fracPart, scale, neg)
	if !ok {
		return 0, false
	}
	return v, true
}

// splitDecimal validates the shape of a decimal string and returns its digit runs, sign stripped.
// "1." and ".5" are refused: the contract's examples always write both sides of the point.
func splitDecimal(s string, allowNegative bool) (intPart, fracPart string, ok bool) {
	if s == "" {
		return "", "", false
	}
	if s[0] == '-' {
		if !allowNegative {
			return "", "", false
		}
		s = s[1:]
	}
	dot := -1
	for i := 0; i < len(s); i++ {
		switch {
		case s[i] == '.':
			if dot >= 0 {
				return "", "", false
			}
			dot = i
		case s[i] < '0' || s[i] > '9':
			return "", "", false
		}
	}
	if dot < 0 {
		intPart = s
	} else {
		intPart, fracPart = s[:dot], s[dot+1:]
	}
	if intPart == "" || (dot >= 0 && fracPart == "") {
		return "", "", false
	}
	return intPart, fracPart, true
}

// digitsToScaled accumulates intPart followed by fracPart padded to scale, refusing overflow.
// fracPart must already be at most scale digits.
func digitsToScaled(intPart, fracPart string, scale uint8, neg bool) (int64, bool) {
	var v int64
	push := func(d int64) bool {
		if v > (math.MaxInt64-d)/10 {
			return false
		}
		v = v*10 + d
		return true
	}
	for i := 0; i < len(intPart); i++ {
		if !push(int64(intPart[i] - '0')) {
			return 0, false
		}
	}
	for i := 0; i < int(scale); i++ {
		var d int64
		if i < len(fracPart) {
			d = int64(fracPart[i] - '0')
		}
		if !push(d) {
			return 0, false
		}
	}
	if neg {
		return -v, true
	}
	return v, true
}
