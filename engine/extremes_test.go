package engine

import (
	stderrors "errors"
	"math"
	"testing"

	"github.com/clobberhq/clobber/errors"
)

// The edges of the number line.
//
// The property tests say, in a comment, that they keep amounts far away from the int64 ceiling so
// that overflow does not drown the interesting failures. That was the right call for them and it
// leaves a hole: the overflow paths are barely exercised anywhere. This file is that hole.
//
// What matters is not that huge numbers are rejected. It is that they are rejected the same way
// everything else is: with a code from the catalog, so a caller sees a 4xx explaining what they did
// wrong rather than a 500 that reads as our fault.

func TestNotionalAtTheCeiling(t *testing.T) {
	cases := []struct {
		name     string
		price    Price
		qty      Qty
		qtyScale uint8
		want     Amount
		wantErr  error
	}{
		{"the largest product that still fits", math.MaxInt64, 1, 0, math.MaxInt64, nil},
		{"one past it", math.MaxInt64, 2, 0, 0, ErrOverflow},
		{"both at the ceiling", math.MaxInt64, math.MaxInt64, 0, 0, ErrOverflow},
		// Scaling divides, so a product that overflows an int64 can still land inside the range,
		// but only when it divides exactly. Two to the seventy over ten to the tenth does not,
		// and refusing to round is the whole promise of this function.
		{"huge product, inexact after scaling", 1 << 40, 1 << 30, 10, 0, ErrInexact},
		// The same shape, chosen to divide exactly: ten to the twentieth over ten to the tenth.
		{"huge product, saved by the scale", 1e10, 1e10, 10, 1e10, nil},
		{"the floor of the number line", math.MinInt64, 1, 0, math.MinInt64, nil},
		{"negative times negative", math.MinInt64, -1, 0, 0, ErrOverflow},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, err := Notional(c.price, c.qty, c.qtyScale)
			if !stderrors.Is(err, c.wantErr) {
				t.Fatalf("error = %v, want %v", err, c.wantErr)
			}
			if err == nil && got != c.want {
				t.Errorf("= %d, want %d", got, c.want)
			}
		})
	}
}

func TestFeeAtTheCeiling(t *testing.T) {
	const maxInt64 = Amount(math.MaxInt64)

	// The largest fee the market rules allow, on the largest notional there is: still inside the
	// range, because a fee of 100% is the notional itself.
	got, err := Fee(maxInt64, maxFeeBps)
	if err != nil {
		t.Fatalf("a full fee on the largest notional: %v", err)
	}
	if got != maxInt64 {
		t.Errorf("= %d, want %d", got, maxInt64)
	}
	// And the same as a rebate.
	if got, err := Fee(maxInt64, -maxFeeBps); err != nil || got != -maxInt64 {
		t.Errorf("full rebate = %d (%v), want %d", got, err, -maxInt64)
	}
	// Beyond what a market may configure, the arithmetic still has to say so rather than wrap.
	if _, err := Fee(maxInt64, math.MaxInt32); !stderrors.Is(err, ErrOverflow) {
		t.Errorf("an absurd rate gave %v, want ErrOverflow", err)
	}
	// The floor of the number line negated is the classic overflow, and it must not wrap.
	if _, err := Fee(Amount(math.MinInt64), -maxFeeBps); !stderrors.Is(err, ErrOverflow) {
		t.Errorf("MinInt64 with a full rebate gave %v, want ErrOverflow", err)
	}
}

func TestMulDivRoundEdges(t *testing.T) {
	if _, err := MulDivRound(1, 1, 0); !stderrors.Is(err, ErrInvalidOperation) {
		t.Errorf("dividing by zero gave %v, want ErrInvalidOperation", err)
	}
	// Rounding is half away from zero in both directions, at the smallest scale there is.
	for _, c := range []struct {
		a, b Amount
		den  uint64
		want Amount
	}{
		{1, 1, 2, 1},   // 0.5 rounds away from zero
		{-1, 1, 2, -1}, // and symmetrically
		{3, 1, 2, 2},   // 1.5
		{-3, 1, 2, -2},
		{1, 1, 3, 0}, // 0.333 rounds down
	} {
		got, err := MulDivRound(c.a, c.b, c.den)
		if err != nil {
			t.Fatalf("MulDivRound(%d, %d, %d): %v", c.a, c.b, c.den, err)
		}
		if got != c.want {
			t.Errorf("MulDivRound(%d, %d, %d) = %d, want %d", c.a, c.b, c.den, got, c.want)
		}
	}
	// A product that overflows the 128 bit intermediate's usable range has to be refused.
	if _, err := MulDivRound(math.MaxInt64, math.MaxInt64, 1); !stderrors.Is(err, ErrOverflow) {
		t.Errorf("got %v, want ErrOverflow", err)
	}
}

// Whatever GridIsExact accepts, however extreme, must produce exact notionals. This is the same
// property the slice 1 test checks, pushed to the edges of what a market may declare.
func TestExtremeGridsStayExact(t *testing.T) {
	for _, scale := range []uint8{0, 5, maxQtyScale} {
		for _, tick := range []int64{1, 7, 1 << 20, 1 << 40} {
			for _, lot := range []int64{1, 3, 1 << 20} {
				if !GridIsExact(tick, lot, scale) {
					continue
				}
				for _, mult := range []int64{1, 2, 1 << 20} {
					price := Price(tick * mult)
					qty := Qty(lot * mult)
					if price/Price(mult) != Price(tick) || qty/Qty(mult) != Qty(lot) {
						continue // the multiplication itself overflowed, not a market we accept
					}
					_, err := Notional(price, qty, scale)
					if err != nil && !stderrors.Is(err, ErrOverflow) {
						t.Fatalf("scale %d tick %d lot %d: price %d qty %d gave %v, "+
							"and an accepted grid must never be inexact",
							scale, tick, lot, price, qty, err)
					}
				}
			}
		}
	}
}

// The one that matters for a customer: an order so large that the arithmetic cannot express it has
// to be refused with a code from the catalog, not with a bare error that the gateway can only turn
// into a 500. A 500 says "our fault"; this is the caller's.
func TestAbsurdOrdersAreRefusedWithACode(t *testing.T) {
	s := tradingState(t, quickstartMarket(0, 20))

	cases := []struct {
		name string
		body PlaceOrder
	}{
		{"quantity at the ceiling", place(PlaceOrder{
			Order: "o1", Account: alice, Side: SideBuy, Price: 61, Qty: math.MaxInt64,
		})},
		{"quantity large enough to overflow the notional", place(PlaceOrder{
			Order: "o2", Account: alice, Side: SideBuy, Price: 61, Qty: math.MaxInt64 / 60,
		})},
		{"a sell at the ceiling", place(PlaceOrder{
			Order: "o3", Account: alice, Side: SideSell, Price: 61, Qty: math.MaxInt64,
		})},
		{"negative quantity", place(PlaceOrder{
			Order: "o4", Account: alice, Side: SideBuy, Price: 61, Qty: math.MinInt64,
		})},
		{"negative price", place(PlaceOrder{
			Order: "o5", Account: alice, Side: SideBuy, Price: math.MinInt64, Qty: 1,
		})},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, err := s.Apply(cmd(tenant, "req_x", 10, c.body))
			if err == nil {
				t.Fatal("accepted an order the arithmetic cannot express")
			}
			if code := errors.CodeOf(err); code == "" {
				t.Errorf("refused with an uncategorised error, which the gateway can only "+
					"report as a 500: %v", err)
			}
		})
	}

	// A market whose ceiling is the ceiling of int64 is extreme but not absurd: one lot at that
	// price is representable, so the market is allowed to exist and it is the order that has to be
	// refused. With a code, like everything else.
	t.Run("an order too large for an extreme market", func(t *testing.T) {
		extreme := quickstartMarket()
		extreme.Market, extreme.Symbol = "mkt_extreme", "EXTREME-MARKET"
		extreme.MinPrice, extreme.MaxPrice = 0, math.MaxInt64
		mustApply(t, s, cmd(tenant, "req_m", 20, extreme))

		_, err := s.Apply(cmd(tenant, "req_o", 21, PlaceOrder{
			Order: "big", Account: alice, Market: "mkt_extreme", Side: SideBuy,
			OrderTp: OrderTypeLimit, TIF: TIFGTC, Price: math.MaxInt64, Qty: 2,
		}))
		if code := errors.CodeOf(err); code == "" {
			t.Errorf("refused with an uncategorised error: %v", err)
		}
	})

	// And nothing was left behind by any of them.
	if got := s.Ledger().Balance(tenant, alice, Cash(usdc)).Held; got != 0 {
		t.Errorf("a refused order left %d on hold", got)
	}
	m, _ := s.Market(tenant, market)
	if m.Book().Len() != 0 {
		t.Errorf("a refused order left %d orders on the book", m.Book().Len())
	}
}

// A market whose own parameters would overflow on the first trade must not be created. Rejecting at
// creation is the only place where the answer can still be cheap.
func TestAbsurdMarketsAreRefused(t *testing.T) {
	base := quickstartMarket()
	cases := []struct {
		name   string
		mutate func(*CreateMarket)
	}{
		{"tick at the ceiling", func(m *CreateMarket) { m.TickSize = math.MaxInt64 }},
		{"lot at the ceiling", func(m *CreateMarket) { m.LotSize = math.MaxInt64 }},
		{"negative tick", func(m *CreateMarket) { m.TickSize = math.MinInt64 }},
		{"scale past the cap", func(m *CreateMarket) { m.QtyScale = 255 }},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			body := base
			c.mutate(&body)
			s := NewState()
			_, err := s.Apply(cmd(tenant, "req_x", 1, body))
			if err == nil {
				t.Fatal("created a market whose arithmetic cannot work")
			}
			if code := errors.CodeOf(err); code == "" {
				t.Errorf("refused with an uncategorised error: %v", err)
			}
		})
	}
}
