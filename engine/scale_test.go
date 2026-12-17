package engine

import (
	stderrors "errors"
	"math"
	"testing"
)

// USDC as the contract's examples present it: two decimals, so "0.61" is Price(61) and "152.50"
// is Amount(15250).
const usdcScale = 2

func TestNotionalMatchesTheContractExamples(t *testing.T) {
	cases := []struct {
		name     string
		price    Price
		qty      Qty
		qtyScale uint8
		want     Amount
	}{
		// Quickstart: Alice pays 152.50 for 250 contracts at 0.61.
		{"quickstart fill", 61, 250, 0, 15250},
		// The partial fill example: 100 at 0.61 then 40 at 0.60, 85.00 in total.
		{"first leg", 61, 100, 0, 6100},
		{"second leg", 60, 40, 0, 2400},
		// A short seller holds (1 - price) x qty: 0.39 x 250 = 97.50.
		{"short collateral", 100 - 61, 250, 0, 9750},
		// Fractional lots: lot size "0.001" gives scale 3, so Qty(500) is half a contract.
		// A market that fine needs a coarse enough tick to stay exact (see GridIsExact): at a
		// tick of 10.00, half a contract at 10.00 is 5.00.
		{"fractional qty", 1000, 500, 3, 500},
		{"zero qty", 61, 0, 0, 0},
		{"negative qty", 61, -250, 0, -15250},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, err := Notional(c.price, c.qty, c.qtyScale)
			if err != nil {
				t.Fatalf("Notional: %v", err)
			}
			if got != c.want {
				t.Errorf("Notional(%d, %d, %d) = %d, want %d", c.price, c.qty, c.qtyScale, got, c.want)
			}
		})
	}
}

func TestNotionalRefusesToRound(t *testing.T) {
	// Price 0.61 on half a contract at scale 1 is 3.05 units of a two decimal currency, which
	// is representable. At scale 2 with qty 5 (0.05 contracts) it is 3.05 as well. The inexact
	// case: price 61 with qty 1 at scale 2 is 0.61 of a minor unit.
	if _, err := Notional(61, 1, 2); !stderrors.Is(err, ErrInexact) {
		t.Errorf("expected ErrInexact for a sub minor unit notional, got %v", err)
	}
}

func TestNotionalOverflow(t *testing.T) {
	if _, err := Notional(math.MaxInt64, math.MaxInt64, 0); !stderrors.Is(err, ErrOverflow) {
		t.Errorf("expected ErrOverflow, got %v", err)
	}
}

func TestFeeMatchesTheContractExamples(t *testing.T) {
	cases := []struct {
		name     string
		notional Amount
		bps      int32
		want     Amount
	}{
		// The contract's partial fill example: taker fee 20 bps.
		// 61.00 x 0.002 = 0.122, which rounds to the published "0.12".
		{"single fill fee", 6100, 20, 12},
		// The same order's total: 85.00 x 0.002 = 0.17 exactly, the published "fees_paid".
		{"order total fee", 8500, 20, 17},
		{"zero bps", 15250, 0, 0},
		{"zero notional", 0, 20, 0},
		// Maker rebate: negative bps pays the maker.
		{"maker rebate", 6100, -20, -12},
		// Rounding is half away from zero, symmetrically. 2.5 minor units each way.
		{"half rounds away from zero", 1250, 20, 3},
		{"half rounds away from zero, rebate", 1250, -20, -3},
		// Just under and just over the half.
		{"below half rounds down", 1249, 20, 2},
		{"above half rounds up", 1251, 20, 3},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, err := Fee(c.notional, c.bps)
			if err != nil {
				t.Fatalf("Fee: %v", err)
			}
			if got != c.want {
				t.Errorf("Fee(%d, %d) = %d, want %d", c.notional, c.bps, got, c.want)
			}
		})
	}
}

func TestFeeOverflow(t *testing.T) {
	if _, err := Fee(math.MaxInt64, math.MaxInt32); !stderrors.Is(err, ErrOverflow) {
		t.Errorf("expected ErrOverflow, got %v", err)
	}
}

func TestGridIsExact(t *testing.T) {
	cases := []struct {
		name     string
		tick     int64
		lot      int64
		qtyScale uint8
		want     bool
	}{
		// The quickstart market: tick "0.01" is 1 minor unit of a two decimal currency, lot
		// "1" is scale 0. Every notional is a whole number of cents.
		{"quickstart market", 1, 1, 0, true},
		// Thousandths of a contract at a one cent tick: 0.01 x 0.001 = 0.00001, not
		// representable in cents, so the market must be rejected.
		{"tick too fine for the lot", 1, 1, 3, false},
		// Same lot granularity, but a tick of 10.00 keeps every notional whole.
		{"coarse tick saves it", 1000, 1, 3, true},
		{"zero tick", 0, 1, 0, false},
		{"zero lot", 1, 0, 0, false},
		{"negative tick", -1, 1, 0, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := GridIsExact(c.tick, c.lot, c.qtyScale); got != c.want {
				t.Errorf("GridIsExact(%d, %d, %d) = %v, want %v", c.tick, c.lot, c.qtyScale, got, c.want)
			}
		})
	}
}

// Whatever GridIsExact accepts, Notional must never refuse as inexact. This is the property the
// whole "no rounding anywhere except fees" claim rests on.
func TestExactGridNeverProducesAnInexactNotional(t *testing.T) {
	for _, scale := range []uint8{0, 1, 2, 3, 4} {
		for tick := int64(1); tick <= 200; tick++ {
			for lot := int64(1); lot <= 50; lot++ {
				if !GridIsExact(tick, lot, scale) {
					continue
				}
				for _, ticks := range []int64{1, 3, 17, 1000} {
					for _, lots := range []int64{1, 2, 9, 500} {
						_, err := Notional(Price(tick*ticks), Qty(lot*lots), scale)
						if err != nil {
							t.Fatalf("scale %d tick %d lot %d: price %d qty %d: %v",
								scale, tick, lot, tick*ticks, lot*lots, err)
						}
					}
				}
			}
		}
	}
}

func TestIsMultiple(t *testing.T) {
	cases := []struct {
		v, step int64
		want    bool
	}{
		{61, 1, true},
		{61, 5, false},
		{250, 25, true},
		{0, 5, true},
		{-10, 5, true},
		{10, 0, false},
		{10, -5, false},
	}
	for _, c := range cases {
		if got := IsMultiple(c.v, c.step); got != c.want {
			t.Errorf("IsMultiple(%d, %d) = %v, want %v", c.v, c.step, got, c.want)
		}
	}
}

func TestAbs64HandlesMinInt64(t *testing.T) {
	if got := abs64(math.MinInt64); got != 1<<63 {
		t.Errorf("abs64(MinInt64) = %d, want %d", got, uint64(1<<63))
	}
}

func TestAssetValidity(t *testing.T) {
	if !Cash("USDC").Valid() {
		t.Error("Cash(USDC) should be valid")
	}
	if !Contract("mkt_1").Valid() {
		t.Error("Contract(mkt_1) should be valid")
	}
	if (Asset{}).Valid() {
		t.Error("the zero asset must never be valid")
	}
	if (Asset{Kind: AssetKindCurrency, Currency: "USDC", Market: "mkt_1"}).Valid() {
		t.Error("an asset that is both currency and contract must be invalid")
	}
	if Cash("USDC").String() != "USDC" || Contract("mkt_1").String() != "contract:mkt_1" {
		t.Error("asset String is used in invariant failure messages and must stay readable")
	}
}
