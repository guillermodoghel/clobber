package swap

import (
	"errors"
	"testing"
)

func TestNotionalIsExactOrAnError(t *testing.T) {
	// 12.34 ADA (scale 6) times 1.0000 SOL (scale 4) is 12.34 ADA.
	got, err := Notional(12_340_000, 10_000, 4)
	if err != nil || got != 12_340_000 {
		t.Fatalf("Notional = %d, %v", got, err)
	}
	// Off the grid the answer would need a fraction of a minor unit, and a
	// rounded fill is worse than a refused one.
	if _, err := Notional(1, 1, 8); !errors.Is(err, ErrInexact) {
		t.Fatalf("want ErrInexact, got %v", err)
	}
}

func TestFeeRoundsHalfAwayFromZero(t *testing.T) {
	cases := []struct {
		notional int64
		bps      int32
		want     int64
	}{
		{10_000, 20, 20},
		{6_250, 20, 13},   // 12.5 rounds to 13
		{-6_250, 20, -13}, // and symmetrically the other way
		{10_000, -5, -5},  // a rebate is a negative fee
		{0, 20, 0},
		{10_000, 0, 0},
	}
	for _, c := range cases {
		got, err := Fee(c.notional, c.bps)
		if err != nil {
			t.Fatalf("Fee(%d, %d): %v", c.notional, c.bps, err)
		}
		if got != c.want {
			t.Errorf("Fee(%d, %d) = %d, want %d", c.notional, c.bps, got, c.want)
		}
	}
}

func TestSizeBuyFitsTheBudgetIncludingFeeHeadroom(t *testing.T) {
	const (
		budget   = 100_000_000 // 100 ADA
		price    = 12_410_000  // 12.41 ADA per SOL
		lot      = 1           // 0.0001 SOL at scale 4
		qtyScale = 4
		worstFee = 20
	)
	qty, err := SizeBuy(budget, price, lot, qtyScale, worstFee)
	if err != nil {
		t.Fatalf("SizeBuy: %v", err)
	}
	if qty <= 0 || qty%lot != 0 {
		t.Fatalf("qty %d is not a positive multiple of the lot", qty)
	}
	cost, err := BuyCost(price, qty, qtyScale, worstFee)
	if err != nil {
		t.Fatalf("BuyCost: %v", err)
	}
	if cost > budget {
		t.Fatalf("cost %d is over the budget %d: the engine would answer insufficient_balance", cost, budget)
	}
	// And it is the largest such quantity: one more lot must not fit.
	over, err := BuyCost(price, qty+lot, qtyScale, worstFee)
	if err == nil && over <= budget {
		t.Fatalf("one more lot costs %d and still fits in %d, the sizing left money on the table", over, budget)
	}
}

func TestSizeBuyAnswersZeroWhenTheBudgetIsTooSmall(t *testing.T) {
	qty, err := SizeBuy(10, 12_410_000, 10_000, 4, 20)
	if err != nil {
		t.Fatalf("SizeBuy: %v", err)
	}
	if qty != 0 {
		t.Fatalf("qty %d, want 0: a deposit under one lot is a swap that cannot execute", qty)
	}
}

func TestSizeSellRoundsToTheLot(t *testing.T) {
	if got := SizeSell(12_345, 100); got != 12_300 {
		t.Errorf("SizeSell = %d, want 12300", got)
	}
	if got := SizeSell(50, 100); got != 0 {
		t.Errorf("SizeSell = %d, want 0", got)
	}
}

func TestWorstPricesRoundToTheSafeSideOfTheTick(t *testing.T) {
	// A buy widens up and lands on the grid; 12.34 plus 50 bps is 12.4017,
	// which rounds up to the next tick.
	got, err := WorstBuyPrice(12_340_000, 50, 10_000, 10_000_000_000)
	if err != nil {
		t.Fatalf("WorstBuyPrice: %v", err)
	}
	if got != 12_410_000 {
		t.Errorf("WorstBuyPrice = %d, want 12410000", got)
	}
	if got%10_000 != 0 {
		t.Errorf("price %d is off the tick grid", got)
	}
	// A sell narrows down: 12.30 minus 50 bps is 12.2385, down to 12.23.
	got, err = WorstSellPrice(12_300_000, 50, 10_000, 0)
	if err != nil {
		t.Fatalf("WorstSellPrice: %v", err)
	}
	if got != 12_230_000 {
		t.Errorf("WorstSellPrice = %d, want 12230000", got)
	}
	// The ceiling and the floor still bind.
	if got, _ := WorstBuyPrice(12_340_000, 50, 10_000, 12_350_000); got != 12_350_000 {
		t.Errorf("the market ceiling must cap the limit, got %d", got)
	}
	if got, _ := WorstSellPrice(12_300_000, 10_000, 10_000, 1_000_000); got != 1_000_000 {
		t.Errorf("the market floor must cap the limit, got %d", got)
	}
}

func TestScaleConversionsFloorInAndCeilForMinimums(t *testing.T) {
	// Lamports at scale 8 into a currency at scale 4: the dust stays behind.
	got, err := ToCurrencyMinor(123_456_789, 8, 4)
	if err != nil || got != 12_345 {
		t.Fatalf("ToCurrencyMinor = %d, %v, want 12345", got, err)
	}
	// Widening is exact.
	got, err = ToChainMinor(12_345, 4, 8)
	if err != nil || got != 123_450_000 {
		t.Fatalf("ToChainMinor = %d, %v", got, err)
	}
	// A minimum rounds the other way, up, or it lets through the payout the
	// chain refuses.
	got, err = ScaleCeil(123_456_789, 8, 4)
	if err != nil || got != 12_346 {
		t.Fatalf("ScaleCeil = %d, %v, want 12346", got, err)
	}
}

func TestInflateRoundsUp(t *testing.T) {
	got, err := Inflate(1_000, 1_070)
	if err != nil || got != 1_107 {
		t.Fatalf("Inflate = %d, %v, want 1107", got, err)
	}
	if got, _ := Inflate(1, 1); got != 2 {
		t.Errorf("Inflate(1, 1) = %d, want 2: a minimum never rounds down", got)
	}
}

func TestCostAndQtyCeilAreInverses(t *testing.T) {
	cost, err := CostCeil(12_340_000, 100, 4)
	if err != nil || cost != 123_400 {
		t.Fatalf("CostCeil = %d, %v", cost, err)
	}
	qty, err := QtyCeil(123_400, 12_340_000, 4)
	if err != nil || qty != 100 {
		t.Fatalf("QtyCeil = %d, %v", qty, err)
	}
}
