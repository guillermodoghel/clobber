package difftest

import (
	stderrors "errors"
	"testing"

	"pgregory.net/rapid"

	"github.com/clobberhq/clobber/engine"
	"github.com/clobberhq/clobber/errors"
)

// Property tests for the ledger. Unit tests prove the cases we thought of; these look for the
// ones we did not.
//
// Two properties matter enough to generate thousands of sequences for:
//
//  1. Whatever anyone does to the ledger, value is conserved and no user account ends up spending
//     money it does not have.
//  2. A rejected operation changes nothing at all. Half applied operations are the way a ledger
//     rots quietly, and the journal has no way to express one.
//
// Failing seeds are frozen as regression cases at the bottom of this file, per CLAUDE.md.

var (
	tenants    = []engine.TenantID{"env_a", "env_b"}
	accounts   = []engine.AccountID{"acc_1", "acc_2", "acc_3"}
	currencies = []engine.CurrencyCode{"USDC", "POINTS"}
	markets    = []engine.MarketID{"mkt_rain", "mkt_election"}
)

func assets() []engine.Asset {
	out := make([]engine.Asset, 0, len(currencies)+len(markets))
	for _, c := range currencies {
		out = append(out, engine.Cash(c))
	}
	for _, m := range markets {
		out = append(out, engine.Contract(m))
	}
	return out
}

// TestPropLedgerHoldsTogether throws random sequences of ledger operations at a fresh ledger and
// checks every invariant after every single one, plus the rule that a refused operation leaves
// the state byte identical.
func TestPropLedgerHoldsTogether(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		l := engine.NewLedger()

		// op runs one operation and enforces the two properties around it.
		op := func(t *rapid.T, name string, f func() error) {
			before := l.Hash()
			err := f()
			if err != nil {
				if after := l.Hash(); after != before {
					t.Fatalf("%s was refused (%v) but changed the ledger", name, err)
				}
				// A refusal is either the caller's fault, with a documented code, or a
				// programming error. Anything else means an error escaped uncategorised.
				if code := errors.CodeOf(err); code == "" && !stderrors.Is(err, engine.ErrInvalidOperation) {
					t.Fatalf("%s failed with an uncategorised error: %v", name, err)
				}
			}
			if verr := engine.CheckInvariants(l, nil); verr != nil {
				t.Fatalf("after %s (err=%v): %v", name, err, verr)
			}
		}

		drawTenant := func(t *rapid.T) engine.TenantID {
			return rapid.SampledFrom(tenants).Draw(t, "tenant")
		}
		drawAccount := func(t *rapid.T, label string) engine.AccountID {
			return rapid.SampledFrom(accounts).Draw(t, label)
		}
		drawAsset := func(t *rapid.T) engine.Asset {
			return rapid.SampledFrom(assets()).Draw(t, "asset")
		}
		// Amounts stay far away from the int64 ceiling: overflow is a separate concern with
		// its own tests, and letting it in here would drown the interesting failures.
		drawAmount := func(t *rapid.T) engine.Amount {
			return engine.Amount(rapid.Int64Range(1, 1_000_000).Draw(t, "amount"))
		}

		t.Repeat(map[string]func(*rapid.T){
			"credit": func(t *rapid.T) {
				tn, a := drawTenant(t), drawAccount(t, "account")
				c := rapid.SampledFrom(currencies).Draw(t, "currency")
				amt := engine.Amount(rapid.Int64Range(-1_000_000, 1_000_000).Draw(t, "amount"))
				if amt == 0 {
					amt = 1
				}
				op(t, "credit", func() error { return l.Credit(tn, a, c, amt) })
			},
			"hold": func(t *rapid.T) {
				tn, a, as, amt := drawTenant(t), drawAccount(t, "account"), drawAsset(t), drawAmount(t)
				op(t, "hold", func() error { return l.Hold(tn, a, as, amt) })
			},
			"release": func(t *rapid.T) {
				tn, a, as, amt := drawTenant(t), drawAccount(t, "account"), drawAsset(t), drawAmount(t)
				op(t, "release", func() error { return l.Release(tn, a, as, amt) })
			},
			"transfer": func(t *rapid.T) {
				tn := drawTenant(t)
				from, to := drawAccount(t, "from"), drawAccount(t, "to")
				as, amt := drawAsset(t), drawAmount(t)
				op(t, "transfer", func() error { return l.Transfer(tn, from, to, as, amt) })
			},
			"transfer_from_hold": func(t *rapid.T) {
				tn := drawTenant(t)
				from, to := drawAccount(t, "from"), drawAccount(t, "to")
				as, amt := drawAsset(t), drawAmount(t)
				op(t, "transfer_from_hold", func() error {
					return l.TransferFromHold(tn, from, to, as, amt)
				})
			},
			"charge_fee": func(t *rapid.T) {
				tn, a := drawTenant(t), drawAccount(t, "account")
				c := rapid.SampledFrom(currencies).Draw(t, "currency")
				amt := engine.Amount(rapid.Int64Range(-10_000, 10_000).Draw(t, "fee"))
				op(t, "charge_fee", func() error { return l.ChargeFee(tn, a, c, amt) })
			},
			"": func(t *rapid.T) {
				// Runs after every action: conservation per tenant and asset, stated
				// independently of the checker so a bug in the checker cannot hide a bug in
				// the ledger.
				for _, tn := range tenants {
					for _, as := range assets() {
						var sum engine.Amount
						for _, k := range l.Keys() {
							if k.Tenant == tn && k.Asset == as {
								sum += l.Balance(k.Tenant, k.Account, k.Asset).Total
							}
						}
						if sum != 0 {
							t.Fatalf("tenant %s asset %s sums to %d, want 0", tn, as, sum)
						}
					}
				}
			},
		})
	})
}

// TestPropFullCollateralisation generates random trading in a binary market and asserts that
// escrow always holds exactly 1.00 per open contract, and that settlement drains it to exactly
// zero. If escrow can ever be short, the business pays winners out of its own pocket, so this is
// the property the whole binary market model rests on.
//
// The collateral rule this exercises is the general form of the contract's hold rules: after
// every trade, each side's escrow contribution is brought to full collateral on its short
// exposure, that is max(0, -position) x 1.00. The published rules ("a buyer holds price x qty, a
// short seller holds (1 - price) x qty") are that same rule for two accounts trading from flat.
// Applying the published form literally to a trade that closes a short over collateralises escrow
// (this property test found exactly that), so the matching engine must implement the general form.
func TestPropFullCollateralisation(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		const (
			tn       = engine.TenantID("env_a")
			usdc     = engine.CurrencyCode("USDC")
			market   = engine.MarketID("mkt_rain")
			funding  = engine.Amount(100_000_000) // 1,000,000.00 each: never the binding constraint
			oneUnit  = engine.Amount(100)         // one whole contract settles at 1.00 on a two decimal currency
			qtyScale = uint8(0)
		)
		var (
			cash      = engine.Cash(usdc)
			contracts = engine.Contract(market)
			escrow    = engine.EscrowAccount(market)
			src       = collateral{market: market, currency: usdc, perContract: oneUnit, qtyScale: qtyScale}
		)

		l := engine.NewLedger()
		for _, a := range accounts {
			if err := l.Credit(tn, a, usdc, funding); err != nil {
				t.Fatalf("funding %s: %v", a, err)
			}
		}

		check := func(where string) {
			t.Helper()
			if err := engine.CheckInvariants(l, src); err != nil {
				t.Fatalf("%s: %v", where, err)
			}
		}
		check("after funding")

		// collateralFor is the escrow an account must have posted given its position: full
		// collateral on the short side, nothing on the long side (a long already paid).
		collateralFor := func(position engine.Amount) engine.Amount {
			if position >= 0 {
				return 0
			}
			want, err := engine.Notional(engine.Price(oneUnit), engine.Qty(-position), qtyScale)
			if err != nil {
				t.Fatalf("collateral: %v", err)
			}
			return want
		}

		t.Repeat(map[string]func(*rapid.T){
			"trade": func(t *rapid.T) {
				buyer := rapid.SampledFrom(accounts).Draw(t, "buyer")
				seller := rapid.SampledFrom(accounts).Draw(t, "seller")
				if buyer == seller {
					return // self trade prevention is the book's job, not the ledger's
				}
				price := engine.Price(rapid.Int64Range(1, 99).Draw(t, "price"))
				qty := engine.Amount(rapid.Int64Range(1, 1000).Draw(t, "qty"))

				cost, err := engine.Notional(price, engine.Qty(qty), qtyScale)
				if err != nil {
					t.Fatalf("notional: %v", err)
				}

				buyerPos := l.Balance(tn, buyer, contracts).Total
				sellerPos := l.Balance(tn, seller, contracts).Total
				buyerDelta := collateralFor(buyerPos+qty) - collateralFor(buyerPos)
				sellerDelta := collateralFor(sellerPos-qty) - collateralFor(sellerPos)

				// Skip trades neither side could fund. In the engine this is the
				// insufficient_balance rejection at order entry; here it just means the
				// generated trade is not one that could happen.
				if l.Available(tn, buyer, cash)+refunded(buyerDelta) < cost+posted(buyerDelta) {
					return
				}
				if l.Available(tn, seller, cash)+cost+refunded(sellerDelta) < posted(sellerDelta) {
					return
				}

				// Refunds first, so an account closing a short can use the collateral coming
				// back to pay for the very trade that closes it.
				if buyerDelta < 0 {
					if err := l.Transfer(tn, escrow, buyer, cash, -buyerDelta); err != nil {
						t.Fatalf("refund buyer collateral: %v", err)
					}
				}
				if sellerDelta < 0 {
					if err := l.Transfer(tn, escrow, seller, cash, -sellerDelta); err != nil {
						t.Fatalf("refund seller collateral: %v", err)
					}
				}
				// The cash leg: the buyer always pays the seller price x qty.
				if err := l.Transfer(tn, buyer, seller, cash, cost); err != nil {
					t.Fatalf("cash leg: %v", err)
				}
				// The contracts leg. The seller may go negative: that is a mint.
				if err := l.Transfer(tn, seller, buyer, contracts, qty); err != nil {
					t.Fatalf("contracts leg: %v", err)
				}
				// Then whoever increased their short posts the difference.
				if buyerDelta > 0 {
					if err := l.Transfer(tn, buyer, escrow, cash, buyerDelta); err != nil {
						t.Fatalf("buyer posts collateral: %v", err)
					}
				}
				if sellerDelta > 0 {
					if err := l.Transfer(tn, seller, escrow, cash, sellerDelta); err != nil {
						t.Fatalf("seller posts collateral: %v", err)
					}
				}
				check("after trade")
			},
			"": func(t *rapid.T) {
				// Escrow always equals 1.00 per open contract. CheckInvariants proves this
				// too; restating it here means a bug in the checker cannot hide one here.
				var openInterest engine.Amount
				for _, k := range l.Keys() {
					if k.Asset == contracts {
						if b := l.Balance(k.Tenant, k.Account, k.Asset).Total; b > 0 {
							openInterest += b
						}
					}
				}
				want, err := engine.Notional(engine.Price(oneUnit), engine.Qty(openInterest), qtyScale)
				if err != nil {
					t.Fatalf("collateral: %v", err)
				}
				if got := l.Balance(tn, escrow, cash).Total; got != want {
					t.Fatalf("escrow = %d, open interest %d needs %d", got, openInterest, want)
				}
			},
		})

		// Settle the market at yes: every long is paid 1.00 out of escrow, every short pays
		// nothing, and the contracts are burned by returning them to the shorts.
		settle(t, l, tn, cash, contracts, escrow, oneUnit, qtyScale)

		if got := l.Balance(tn, escrow, cash).Total; got != 0 {
			t.Fatalf("escrow after settlement = %d, want exactly 0", got)
		}
		check("after settlement")

		// A binary market is zero sum: whatever changed hands, the accounts together still hold
		// exactly what was funded.
		var total engine.Amount
		for _, a := range accounts {
			total += l.Balance(tn, a, cash).Total
		}
		if want := funding * engine.Amount(len(accounts)); total != want {
			t.Fatalf("accounts hold %d in total, want %d", total, want)
		}
	})
}

// posted and refunded split a signed collateral delta into the part an account has to put into
// escrow and the part escrow gives back to it.
func posted(delta engine.Amount) engine.Amount {
	if delta > 0 {
		return delta
	}
	return 0
}

func refunded(delta engine.Amount) engine.Amount {
	if delta < 0 {
		return -delta
	}
	return 0
}

// settle pays out a binary market resolved yes and burns every position.
func settle(t *rapid.T, l *engine.Ledger, tn engine.TenantID,
	cash, contracts engine.Asset, escrow engine.AccountID, oneUnit engine.Amount, qtyScale uint8,
) {
	t.Helper()

	type position struct {
		account engine.AccountID
		qty     engine.Amount
	}
	var longs, shorts []position
	for _, k := range l.Keys() {
		if k.Asset != contracts || k.Account.IsSystem() {
			continue
		}
		b := l.Balance(k.Tenant, k.Account, k.Asset)
		// Any hold left on a position is released first: resolution cancels resting orders,
		// exactly as the contract describes.
		if b.Held > 0 {
			if err := l.Release(tn, k.Account, contracts, b.Held); err != nil {
				t.Fatalf("release position hold: %v", err)
			}
		}
		switch {
		case b.Total > 0:
			longs = append(longs, position{k.Account, b.Total})
		case b.Total < 0:
			shorts = append(shorts, position{k.Account, -b.Total})
		}
	}

	for _, p := range longs {
		payout, err := engine.Notional(engine.Price(oneUnit), engine.Qty(p.qty), qtyScale)
		if err != nil {
			t.Fatalf("payout: %v", err)
		}
		if err := l.Transfer(tn, escrow, p.account, cash, payout); err != nil {
			t.Fatalf("pay winner: %v", err)
		}
	}

	// Burn: contracts flow back from the longs to the shorts until both sides are flat.
	li, si := 0, 0
	for li < len(longs) && si < len(shorts) {
		n := min(longs[li].qty, shorts[si].qty)
		if err := l.Transfer(tn, longs[li].account, shorts[si].account, contracts, n); err != nil {
			t.Fatalf("burn: %v", err)
		}
		longs[li].qty -= n
		shorts[si].qty -= n
		if longs[li].qty == 0 {
			li++
		}
		if shorts[si].qty == 0 {
			si++
		}
	}
}

// collateral is the market parameter source the escrow invariant needs.
type collateral struct {
	market      engine.MarketID
	currency    engine.CurrencyCode
	perContract engine.Amount
	qtyScale    uint8
}

func (c collateral) MarketCollateral(_ engine.TenantID, m engine.MarketID) (engine.CurrencyCode, engine.Amount, uint8, bool) {
	if m != c.market {
		return "", 0, 0, false
	}
	return c.currency, c.perContract, c.qtyScale, true
}

// Frozen regression cases. Every bug found by a property test comes back here with its seed, so
// it can never return unnoticed. Empty until the first one.
//
//	func TestRegressionNNNN(t *testing.T) { rapid.Check(t, ...) with -rapid.seed=NNNN }
