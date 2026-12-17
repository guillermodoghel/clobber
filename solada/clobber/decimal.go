// Package clobber is a thin REST client for the Clobber API, written the way a
// customer would write one: bearer auth, the Clobber-Account header, idempotency
// keys, decimal strings on the wire and int64 minor units everywhere behind it.
//
// There is no floating point in this package, by rule: every conversion between
// a decimal string and minor units is exact integer work, and a value that will
// not fit is an error rather than a rounded number.
package clobber

import (
	"errors"
	"strconv"
	"strings"
)

// ErrDecimal is returned for a decimal string this package refuses: bad shape,
// more decimals than the scale can hold without losing value, or a magnitude
// past int64.
var ErrDecimal = errors.New("clobber: not a decimal string this scale can carry")

// FormatMinor renders v minor units at the given scale as the contract's decimal
// string: exact, canonical, and always carrying the full scale, so 61 at scale 2
// is "0.61" and 0 at scale 2 is "0.00".
func FormatMinor(v int64, scale uint8) string {
	neg := v < 0
	var mag uint64
	if neg {
		// Negate in the unsigned domain: -MinInt64 does not fit in an int64.
		mag = uint64(-(v + 1)) + 1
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

// ParseMinor converts a decimal string to minor units at the given scale.
// Fewer decimals than the scale is fine ("1" at scale 2 is 100); more decimals
// are accepted only when the extra digits are zeros, so a string rendered at a
// finer scale reads back exactly and a string carrying real value past the scale
// is refused rather than truncated.
func ParseMinor(s string, scale uint8) (int64, error) {
	if s == "" {
		return 0, ErrDecimal
	}
	neg := false
	if s[0] == '-' {
		neg, s = true, s[1:]
	}
	intPart, fracPart, hasDot := strings.Cut(s, ".")
	if intPart == "" || (hasDot && fracPart == "") {
		return 0, ErrDecimal
	}
	if !allDigits(intPart) || !allDigits(fracPart) {
		return 0, ErrDecimal
	}
	if len(fracPart) > int(scale) {
		extra := fracPart[scale:]
		if strings.Trim(extra, "0") != "" {
			return 0, ErrDecimal
		}
		fracPart = fracPart[:scale]
	}
	digits := strings.TrimLeft(intPart+fracPart+strings.Repeat("0", int(scale)-len(fracPart)), "0")
	if digits == "" {
		return 0, nil
	}
	v, err := strconv.ParseUint(digits, 10, 63)
	if err != nil {
		return 0, ErrDecimal
	}
	out := int64(v)
	if neg {
		out = -out
	}
	return out, nil
}

func allDigits(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

// DecimalsIn counts the decimals a decimal string carries, trailing zeros
// trimmed, which is how the gateway derives a market's quantity scale from its
// lot size. It answers 0 for an integer string.
func DecimalsIn(s string) int {
	_, frac, ok := strings.Cut(s, ".")
	if !ok {
		return 0
	}
	return len(strings.TrimRight(frac, "0"))
}
