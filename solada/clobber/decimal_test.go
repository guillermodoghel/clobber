package clobber

import (
	"errors"
	"math"
	"testing"
)

func TestFormatMinor(t *testing.T) {
	cases := []struct {
		v     int64
		scale uint8
		want  string
	}{
		{61, 2, "0.61"},
		{0, 2, "0.00"},
		{100000, 2, "1000.00"},
		{-15250, 2, "-152.50"},
		{1, 8, "0.00000001"},
		{250, 0, "250"},
		{-1, 6, "-0.000001"},
		{math.MaxInt64, 6, "9223372036854.775807"},
	}
	for _, c := range cases {
		if got := FormatMinor(c.v, c.scale); got != c.want {
			t.Errorf("FormatMinor(%d, %d) = %q, want %q", c.v, c.scale, got, c.want)
		}
	}
}

func TestParseMinor(t *testing.T) {
	cases := []struct {
		s     string
		scale uint8
		want  int64
	}{
		{"0.61", 2, 61},
		{"1000.00", 2, 100000},
		{"-152.50", 2, -15250},
		{"1", 2, 100},
		{"250", 0, 250},
		{"0.010000", 2, 1}, // rendered at a finer scale, same value
		{"0.00100000", 8, 100000},
		{"0", 8, 0},
		{"-0.000001", 6, -1},
	}
	for _, c := range cases {
		got, err := ParseMinor(c.s, c.scale)
		if err != nil {
			t.Fatalf("ParseMinor(%q, %d): %v", c.s, c.scale, err)
		}
		if got != c.want {
			t.Errorf("ParseMinor(%q, %d) = %d, want %d", c.s, c.scale, got, c.want)
		}
	}
}

func TestParseMinorRefusesLostValue(t *testing.T) {
	// A string carrying value past the scale is refused rather than truncated:
	// silently dropping a lamport is how a ledger stops balancing.
	for _, s := range []string{"0.615", "", "abc", "1.2.3", "1.", ".5", "1e6", " 1", "0.00000000001"} {
		if _, err := ParseMinor(s, 2); !errors.Is(err, ErrDecimal) {
			t.Errorf("ParseMinor(%q, 2) accepted it, want ErrDecimal, got err %v", s, err)
		}
	}
	if _, err := ParseMinor("92233720368547758079", 0); !errors.Is(err, ErrDecimal) {
		t.Errorf("a magnitude past int64 must not parse, got %v", err)
	}
}

func TestRoundTrip(t *testing.T) {
	for _, scale := range []uint8{0, 2, 6, 8} {
		for _, v := range []int64{0, 1, -1, 999, -100000, 123456789} {
			s := FormatMinor(v, scale)
			back, err := ParseMinor(s, scale)
			if err != nil {
				t.Fatalf("ParseMinor(%q, %d): %v", s, scale, err)
			}
			if back != v {
				t.Errorf("round trip at scale %d: %d became %q became %d", scale, v, s, back)
			}
		}
	}
}

func TestDecimalsIn(t *testing.T) {
	cases := map[string]int{"0.001": 3, "0.00100000": 3, "1": 0, "0.00000001": 8, "10.00": 0}
	for in, want := range cases {
		if got := DecimalsIn(in); got != want {
			t.Errorf("DecimalsIn(%q) = %d, want %d", in, got, want)
		}
	}
}
