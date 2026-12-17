package gateway

import (
	"testing"

	"github.com/clobberhq/clobber/engine"
	"github.com/clobberhq/clobber/errors"
)

func TestParseAmountExactness(t *testing.T) {
	cases := []struct {
		in    string
		scale uint8
		want  int64
		ok    bool
	}{
		{"0.61", 2, 61, true},
		{"1000.00", 2, 100000, true},
		{"1000", 2, 100000, true},
		{"0.610", 2, 61, true}, // trailing zeros beyond the scale land exactly
		{"0.615", 2, 0, false}, // a third significant decimal cannot be represented
		{"-152.50", 2, -15250, true},
		{"0", 2, 0, true},
		{"0.00", 2, 0, true},
		{"250", 0, 250, true},
		{"250.0", 0, 250, true},
		{"250.5", 0, 0, false},
		{"", 2, 0, false},
		{".", 2, 0, false},
		{".5", 2, 0, false},
		{"1.", 2, 0, false},
		{"1e2", 2, 0, false},
		{"1,5", 2, 0, false},
		{"1.2.3", 2, 0, false},
		{"--1", 2, 0, false},
		{"92233720368547758.07", 2, 9223372036854775807, true}, // exactly MaxInt64
		{"92233720368547758.08", 2, 0, false},                  // one minor unit past it
	}
	for _, c := range cases {
		got, err := ParseAmount(c.in, c.scale, "amount")
		if c.ok != (err == nil) {
			t.Errorf("ParseAmount(%q, %d): err = %v, want ok=%v", c.in, c.scale, err, c.ok)
			continue
		}
		if err != nil {
			if errors.CodeOf(err) != errors.CodeInvalidRequest {
				t.Errorf("ParseAmount(%q): code %v, want invalid_request", c.in, errors.CodeOf(err))
			}
			continue
		}
		if int64(got) != c.want {
			t.Errorf("ParseAmount(%q, %d) = %d, want %d", c.in, c.scale, got, c.want)
		}
	}
}

func TestParsePriceAndQtyRefuseSign(t *testing.T) {
	if _, err := ParsePrice("-0.61", 2, "price"); err == nil {
		t.Error("a negative price parsed")
	}
	if _, err := ParseQty("-250", 0, "qty"); err == nil {
		t.Error("a negative qty parsed")
	}
	if _, err := ParseAmount("-250.00", 2, "amount"); err != nil {
		t.Errorf("a negative amount must parse (debits): %v", err)
	}
}

func TestParseErrorsNameTheField(t *testing.T) {
	_, err := ParsePrice("0.615", 2, "price")
	var e *errors.Error
	if !stdAs(err, &e) || e.Param != "price" {
		t.Fatalf("error does not carry the param: %v", err)
	}
}

func TestParseLotDerivesTheQuantityScale(t *testing.T) {
	cases := []struct {
		in    string
		lot   engine.Qty
		scale uint8
		ok    bool
	}{
		{"1", 1, 0, true},
		{"0.001", 1, 3, true},
		{"2.50", 25, 1, true}, // trailing zero does not widen the scale
		{"10", 10, 0, true},
		{"0.10", 1, 1, true},
		{"0", 0, 0, true}, // representable; the engine refuses a zero lot
		{"", 0, 0, false},
		{"-1", 0, 0, false},
		{"1.", 0, 0, false},
	}
	for _, c := range cases {
		lot, scale, err := ParseLot(c.in, "lot_size")
		if c.ok != (err == nil) {
			t.Errorf("ParseLot(%q): err = %v, want ok=%v", c.in, err, c.ok)
			continue
		}
		if err == nil && (lot != c.lot || scale != c.scale) {
			t.Errorf("ParseLot(%q) = (%d, %d), want (%d, %d)", c.in, lot, scale, c.lot, c.scale)
		}
	}
}

func TestFormatScaledIsCanonical(t *testing.T) {
	cases := []struct {
		v     int64
		scale uint8
		want  string
	}{
		{61, 2, "0.61"},
		{100000, 2, "1000.00"},
		{0, 2, "0.00"},
		{0, 0, "0"},
		{250, 0, "250"},
		{-15250, 2, "-152.50"},
		{-1, 2, "-0.01"},
		{6100, 4, "0.6100"},
		{5, 2, "0.05"},
		{9223372036854775807, 2, "92233720368547758.07"},
		{-9223372036854775808, 2, "-92233720368547758.08"},
	}
	for _, c := range cases {
		if got := FormatScaled(c.v, c.scale); got != c.want {
			t.Errorf("FormatScaled(%d, %d) = %q, want %q", c.v, c.scale, got, c.want)
		}
	}
}

// Parse and format are inverses on canonical strings: what the gateway renders, it can read back
// to the same integer, which is what keeps the two directions from drifting apart.
func TestParseFormatRoundTrip(t *testing.T) {
	for _, v := range []int64{0, 1, -1, 61, -15250, 100000, 999999999999} {
		for _, scale := range []uint8{0, 2, 4} {
			s := FormatScaled(v, scale)
			got, err := ParseAmount(s, scale, "x")
			if err != nil || int64(got) != v {
				t.Errorf("round trip %d at scale %d via %q: got %d, err %v", v, scale, s, got, err)
			}
		}
	}
}
