package engine

import (
	stderrors "errors"
	"strings"
	"testing"

	"github.com/clobberhq/clobber/errors"
)

const (
	tenant = TenantID("env_sandbox")
	usdc   = CurrencyCode("USDC")
	alice  = AccountID("acc_alice")
	bob    = AccountID("acc_bob")
	market = MarketID("mkt_rain")
)

// binaryMarket is the collateral source the escrow invariant needs: a binary market on a two
// decimal currency, where one whole contract is worth 1.00, that is 100 minor units.
type binaryMarket struct{}

func (binaryMarket) MarketCollateral(_ TenantID, m MarketID) (CurrencyCode, Amount, uint8, bool) {
	if m != market {
		return "", 0, 0, false
	}
	return usdc, 100, 0, true
}

func mustCheck(t *testing.T, l *Ledger, src CollateralSource) {
	t.Helper()
	if err := CheckInvariants(l, src); err != nil {
		t.Fatalf("invariants broken: %v", err)
	}
}

// The quickstart from the published contract, at the ledger level: Alice pays 152.50 for 250
// contracts at 0.61, the market resolves yes, and she receives 250.00.
//
// One thing the published quickstart leaves out: its step 4 sells without holding any contracts,
// which is a short and must post (1 - 0.61) x 250 = 97.50 of its own. The docs only show one
// account being credited. Both accounts are funded here, and the gap is recorded in
// docs/DECISIONS.md.
func TestQuickstartWalkthrough(t *testing.T) {
	l := NewLedger()
	cash := Cash(usdc)
	contracts := Contract(market)
	escrow := EscrowAccount(market)

	// Fund both accounts with 1000.00.
	if err := l.Credit(tenant, alice, usdc, 100000); err != nil {
		t.Fatalf("credit alice: %v", err)
	}
	if err := l.Credit(tenant, bob, usdc, 100000); err != nil {
		t.Fatalf("credit bob: %v", err)
	}
	mustCheck(t, l, binaryMarket{})

	// The external account mirrors what was funded: value is asserted, never minted.
	if got := l.Balance(tenant, SystemExternal, cash).Total; got != -200000 {
		t.Fatalf("external = %d, want -200000", got)
	}

	// Alice bids 250 at 0.61: she holds 152.50.
	cost, err := Notional(61, 250, 0)
	if err != nil {
		t.Fatalf("notional: %v", err)
	}
	if cost != 15250 {
		t.Fatalf("cost = %d, want 15250 (152.50)", cost)
	}
	if err := l.Hold(tenant, alice, cash, cost); err != nil {
		t.Fatalf("hold alice: %v", err)
	}
	if got := l.Available(tenant, alice, cash); got != 84750 {
		t.Errorf("alice available = %d, want 84750 (847.50)", got)
	}
	if got := l.Balance(tenant, alice, cash).Total; got != 100000 {
		t.Errorf("a hold must not change total: got %d", got)
	}

	// Bob sells 250 at 0.61 without owning contracts, so he holds (1.00 - 0.61) x 250 = 97.50.
	shortCollateral, err := Notional(100-61, 250, 0)
	if err != nil {
		t.Fatalf("notional: %v", err)
	}
	if shortCollateral != 9750 {
		t.Fatalf("short collateral = %d, want 9750 (97.50)", shortCollateral)
	}
	if err := l.Hold(tenant, bob, cash, shortCollateral); err != nil {
		t.Fatalf("hold bob: %v", err)
	}
	mustCheck(t, l, binaryMarket{})

	// They cross. Both holds move into escrow, which now holds exactly 1.00 per contract, and
	// the contracts themselves move from the short to the long.
	if err := l.TransferFromHold(tenant, alice, escrow, cash, cost); err != nil {
		t.Fatalf("alice pays into escrow: %v", err)
	}
	if err := l.TransferFromHold(tenant, bob, escrow, cash, shortCollateral); err != nil {
		t.Fatalf("bob posts collateral: %v", err)
	}
	if err := l.Transfer(tenant, bob, alice, contracts, 250); err != nil {
		t.Fatalf("mint contracts: %v", err)
	}

	if got := l.Balance(tenant, escrow, cash).Total; got != 25000 {
		t.Errorf("escrow = %d, want 25000 (250.00, one dollar per contract)", got)
	}
	if got := l.Balance(tenant, alice, contracts).Total; got != 250 {
		t.Errorf("alice position = %d, want 250", got)
	}
	if got := l.Balance(tenant, bob, contracts).Total; got != -250 {
		t.Errorf("bob position = %d, want -250 (short)", got)
	}
	mustCheck(t, l, binaryMarket{})

	// Resolve yes: every long contract pays 1.00 out of escrow, every short pays nothing, and
	// the contracts are burned by returning them to the account that minted them.
	payout, err := Notional(100, 250, 0)
	if err != nil {
		t.Fatalf("payout: %v", err)
	}
	if err := l.Transfer(tenant, escrow, alice, cash, payout); err != nil {
		t.Fatalf("settle alice: %v", err)
	}
	if err := l.Transfer(tenant, alice, bob, contracts, 250); err != nil {
		t.Fatalf("burn contracts: %v", err)
	}
	mustCheck(t, l, binaryMarket{})

	// Alice paid 152.50 and received 250.00, exactly as the contract's quickstart says.
	if got := l.Balance(tenant, alice, cash).Total; got != 109750 {
		t.Errorf("alice = %d, want 109750 (1097.50 = 1000 - 152.50 + 250)", got)
	}
	if got := l.Balance(tenant, bob, cash).Total; got != 90250 {
		t.Errorf("bob = %d, want 90250 (902.50 = 1000 - 97.50)", got)
	}
	if got := l.Balance(tenant, escrow, cash).Total; got != 0 {
		t.Errorf("escrow after settlement = %d, want 0", got)
	}
	// Every position is closed, so the ledger keeps no entry for them at all.
	if got := l.Balance(tenant, alice, contracts); !got.IsZero() {
		t.Errorf("alice still holds contracts: %+v", got)
	}
	if got := l.Balance(tenant, bob, contracts); !got.IsZero() {
		t.Errorf("bob still holds contracts: %+v", got)
	}
	// No holds survive settlement.
	if got := l.Balance(tenant, alice, cash).Held; got != 0 {
		t.Errorf("alice hold = %d, want 0", got)
	}
}

func TestCreditAndDebit(t *testing.T) {
	l := NewLedger()
	cash := Cash(usdc)

	if err := l.Credit(tenant, alice, usdc, 50000); err != nil {
		t.Fatalf("credit: %v", err)
	}
	if err := l.Credit(tenant, alice, usdc, -20000); err != nil {
		t.Fatalf("debit: %v", err)
	}
	if got := l.Balance(tenant, alice, cash).Total; got != 30000 {
		t.Errorf("balance = %d, want 30000", got)
	}
	if got := l.Balance(tenant, SystemExternal, cash).Total; got != -30000 {
		t.Errorf("external = %d, want -30000", got)
	}
	mustCheck(t, l, nil)

	// Debiting more than the account has is the caller's error, with the documented code.
	err := l.Credit(tenant, alice, usdc, -40000)
	if code := errors.CodeOf(err); code != errors.CodeInsufficientBalance {
		t.Fatalf("over debit gave %v (code %q), want insufficient_balance", err, code)
	}
	if got := l.Balance(tenant, alice, cash).Total; got != 30000 {
		t.Errorf("a rejected debit changed the balance: %d", got)
	}
	if got := l.Balance(tenant, SystemExternal, cash).Total; got != -30000 {
		t.Errorf("a rejected debit changed the external account: %d", got)
	}
	mustCheck(t, l, nil)
}

func TestHoldsProtectAvailableNotTotal(t *testing.T) {
	l := NewLedger()
	cash := Cash(usdc)
	if err := l.Credit(tenant, alice, usdc, 10000); err != nil {
		t.Fatalf("credit: %v", err)
	}

	if err := l.Hold(tenant, alice, cash, 6000); err != nil {
		t.Fatalf("hold: %v", err)
	}
	b := l.Balance(tenant, alice, cash)
	if b.Total != 10000 || b.Held != 6000 || b.Available() != 4000 {
		t.Fatalf("after hold: %+v, want total 10000 held 6000 available 4000", b)
	}

	// A second hold that exceeds available is rejected, and changes nothing.
	err := l.Hold(tenant, alice, cash, 5000)
	if code := errors.CodeOf(err); code != errors.CodeInsufficientBalance {
		t.Fatalf("over hold gave %v (code %q), want insufficient_balance", err, code)
	}
	if got := l.Balance(tenant, alice, cash); got != b {
		t.Errorf("a rejected hold changed the balance: %+v", got)
	}

	// Spending the held value is not possible either: available is what counts.
	if err := l.Transfer(tenant, alice, bob, cash, 5000); errors.CodeOf(err) != errors.CodeInsufficientBalance {
		t.Errorf("transfer against held value gave %v, want insufficient_balance", err)
	}

	if err := l.Release(tenant, alice, cash, 6000); err != nil {
		t.Fatalf("release: %v", err)
	}
	if got := l.Available(tenant, alice, cash); got != 10000 {
		t.Errorf("available after release = %d, want 10000", got)
	}
	mustCheck(t, l, nil)
}

func TestReleaseMoreThanHeldIsAProgrammingError(t *testing.T) {
	l := NewLedger()
	if err := l.Credit(tenant, alice, usdc, 10000); err != nil {
		t.Fatalf("credit: %v", err)
	}
	if err := l.Hold(tenant, alice, Cash(usdc), 1000); err != nil {
		t.Fatalf("hold: %v", err)
	}
	err := l.Release(tenant, alice, Cash(usdc), 1001)
	if !stderrors.Is(err, ErrInvalidOperation) {
		t.Errorf("over release gave %v, want ErrInvalidOperation", err)
	}
	if got := l.Balance(tenant, alice, Cash(usdc)).Held; got != 1000 {
		t.Errorf("a rejected release changed the hold: %d", got)
	}
}

func TestShortPositionsAreAllowedButUnbackedHoldsAreNot(t *testing.T) {
	l := NewLedger()
	contracts := Contract(market)

	// Bob goes short by transferring contracts he does not have: that is what minting is.
	if err := l.Transfer(tenant, bob, alice, contracts, 100); err != nil {
		t.Fatalf("short: %v", err)
	}
	if got := l.Balance(tenant, bob, contracts).Total; got != -100 {
		t.Errorf("bob position = %d, want -100", got)
	}

	// But he cannot put contracts on hold to sell them: he has none to sell.
	err := l.Hold(tenant, bob, contracts, 1)
	if code := errors.CodeOf(err); code != errors.CodeInsufficientBalance {
		t.Errorf("holding contracts while short gave %v (code %q), want insufficient_balance", err, code)
	}

	// Alice, who is long, can.
	if err := l.Hold(tenant, alice, contracts, 100); err != nil {
		t.Fatalf("alice holds her own contracts: %v", err)
	}
	if err := l.Hold(tenant, alice, contracts, 1); errors.CodeOf(err) != errors.CodeInsufficientBalance {
		t.Errorf("holding more contracts than owned gave %v, want insufficient_balance", err)
	}
	mustCheck(t, l, nil)
}

func TestTransferFromHoldConsumesTheHold(t *testing.T) {
	l := NewLedger()
	cash := Cash(usdc)
	if err := l.Credit(tenant, alice, usdc, 10000); err != nil {
		t.Fatalf("credit: %v", err)
	}
	if err := l.Hold(tenant, alice, cash, 4000); err != nil {
		t.Fatalf("hold: %v", err)
	}

	// More than is held cannot be filled: the hold is the promise, and overfilling it would
	// spend value the account never reserved.
	if err := l.TransferFromHold(tenant, alice, bob, cash, 4001); !stderrors.Is(err, ErrInvalidOperation) {
		t.Errorf("overfilling a hold gave %v, want ErrInvalidOperation", err)
	}

	if err := l.TransferFromHold(tenant, alice, bob, cash, 4000); err != nil {
		t.Fatalf("fill: %v", err)
	}
	a := l.Balance(tenant, alice, cash)
	if a.Total != 6000 || a.Held != 0 {
		t.Errorf("alice after fill: %+v, want total 6000 held 0", a)
	}
	if got := l.Balance(tenant, bob, cash).Total; got != 4000 {
		t.Errorf("bob after fill = %d, want 4000", got)
	}
	mustCheck(t, l, nil)
}

func TestFeesAndRebates(t *testing.T) {
	l := NewLedger()
	cash := Cash(usdc)
	if err := l.Credit(tenant, alice, usdc, 10000); err != nil {
		t.Fatalf("credit: %v", err)
	}

	// A taker fee moves value to the tenant's fee account.
	if err := l.ChargeFee(tenant, alice, usdc, 31); err != nil {
		t.Fatalf("charge: %v", err)
	}
	if got := l.Balance(tenant, SystemFees, cash).Total; got != 31 {
		t.Errorf("fees = %d, want 31", got)
	}

	// A maker rebate is a negative fee: the tenant pays the maker, and the fee account is
	// allowed to go negative doing it.
	if err := l.ChargeFee(tenant, bob, usdc, -50); err != nil {
		t.Fatalf("rebate: %v", err)
	}
	if got := l.Balance(tenant, SystemFees, cash).Total; got != -19 {
		t.Errorf("fees after rebate = %d, want -19", got)
	}
	if got := l.Balance(tenant, bob, cash).Total; got != 50 {
		t.Errorf("bob got %d in rebate, want 50", got)
	}
	// A zero fee is a no op, not an error: most fills on a zero fee market charge nothing.
	if err := l.ChargeFee(tenant, alice, usdc, 0); err != nil {
		t.Errorf("zero fee: %v", err)
	}
	mustCheck(t, l, nil)
}

func TestTenantsCannotSeeEachOther(t *testing.T) {
	l := NewLedger()
	other := TenantID("env_other")
	cash := Cash(usdc)

	if err := l.Credit(tenant, alice, usdc, 10000); err != nil {
		t.Fatalf("credit: %v", err)
	}
	// The same account id under another tenant is a different account, holding nothing.
	if got := l.Balance(other, alice, cash); !got.IsZero() {
		t.Fatalf("the same id in another tenant sees a balance: %+v", got)
	}
	// And it cannot spend the first tenant's money.
	if err := l.Transfer(other, alice, bob, cash, 1); errors.CodeOf(err) != errors.CodeInsufficientBalance {
		t.Errorf("cross tenant spend gave %v, want insufficient_balance", err)
	}
	mustCheck(t, l, nil)
}

func TestZeroBalancesLeaveNoTrace(t *testing.T) {
	l := NewLedger()
	if err := l.Credit(tenant, alice, usdc, 500); err != nil {
		t.Fatalf("credit: %v", err)
	}
	if got := l.Len(); got != 2 {
		t.Fatalf("entries = %d, want 2 (alice and external)", got)
	}
	if err := l.Credit(tenant, alice, usdc, -500); err != nil {
		t.Fatalf("debit: %v", err)
	}
	// Both sides returned to zero, so the ledger holds nothing at all. State stays canonical:
	// two ledgers holding the same value are the same ledger, whatever path they took.
	if got := l.Len(); got != 0 {
		t.Errorf("entries = %d, want 0 after everything returned to zero", got)
	}
	mustCheck(t, l, nil)
}

func TestInvalidOperationsAreRefused(t *testing.T) {
	l := NewLedger()
	cash := Cash(usdc)
	cases := []struct {
		name string
		op   func() error
	}{
		{"zero credit", func() error { return l.Credit(tenant, alice, usdc, 0) }},
		{"negative hold", func() error { return l.Hold(tenant, alice, cash, -1) }},
		{"negative release", func() error { return l.Release(tenant, alice, cash, -1) }},
		{"negative transfer", func() error { return l.Transfer(tenant, alice, bob, cash, -1) }},
		{"transfer to self", func() error { return l.Transfer(tenant, alice, alice, cash, 1) }},
		{"zero transfer to self", func() error { return l.Transfer(tenant, alice, alice, cash, 0) }},
		{"empty account", func() error { return l.Credit(tenant, "", usdc, 1) }},
		{"malformed asset", func() error { return l.Hold(tenant, alice, Asset{}, 1) }},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if err := c.op(); !stderrors.Is(err, ErrInvalidOperation) {
				t.Errorf("got %v, want ErrInvalidOperation", err)
			}
		})
	}
	if l.Len() != 0 {
		t.Errorf("refused operations wrote %d entries", l.Len())
	}
}

// A zero amount moves nothing and is not an error. It is what an order at the edge of a market's
// price range produces: a buy at the floor pays no premium, a short sell at the ceiling posts no
// collateral of its own. See docs/KNOWN-ISSUES.md issue 11.
func TestZeroAmountsAreNoOperations(t *testing.T) {
	l := NewLedger()
	cash := Cash(usdc)
	if err := l.Credit(tenant, alice, usdc, 10000); err != nil {
		t.Fatalf("credit: %v", err)
	}
	if err := l.Hold(tenant, alice, cash, 1000); err != nil {
		t.Fatalf("hold: %v", err)
	}
	before := l.Hash()

	cases := []struct {
		name string
		op   func() error
	}{
		{"hold", func() error { return l.Hold(tenant, alice, cash, 0) }},
		{"release", func() error { return l.Release(tenant, alice, cash, 0) }},
		{"transfer", func() error { return l.Transfer(tenant, alice, bob, cash, 0) }},
		{"transfer from hold", func() error { return l.TransferFromHold(tenant, alice, bob, cash, 0) }},
		{"charge fee", func() error { return l.ChargeFee(tenant, alice, usdc, 0) }},
		// Holding zero of an asset the account is short of is still nothing, so it cannot be
		// short of it: the insufficient_balance rule is about value, and no value is asked for.
		{"hold contracts while flat", func() error { return l.Hold(tenant, bob, Contract(market), 0) }},
		// Releasing zero against a hold of zero is not an over release for the same reason.
		{"release nothing held", func() error { return l.Release(tenant, bob, cash, 0) }},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if err := c.op(); err != nil {
				t.Errorf("zero %s gave %v, want no error", c.name, err)
			}
			if after := l.Hash(); after != before {
				t.Errorf("zero %s changed the ledger", c.name)
			}
		})
	}
	// A zero amount is still not a licence to break the other rules.
	if err := l.Hold(tenant, alice, Asset{}, 0); !stderrors.Is(err, ErrInvalidOperation) {
		t.Errorf("zero hold of a malformed asset gave %v, want ErrInvalidOperation", err)
	}
	mustCheck(t, l, nil)
}

// The checker has to actually bite. These cases corrupt the ledger directly, which only a test
// inside the package can do, and assert that the right invariant fires with the right delta.
func TestInvariantCheckerCatchesCorruption(t *testing.T) {
	cash := Cash(usdc)

	t.Run("value created from nothing", func(t *testing.T) {
		l := NewLedger()
		// One sided entry: exactly what a handler that forgets its counterparty produces.
		l.balances[BalanceKey{tenant, alice, cash}] = Balance{Total: 100}

		err := CheckInvariants(l, nil)
		var ve *ViolationError
		if !stderrors.As(err, &ve) {
			t.Fatalf("got %v, want a violation", err)
		}
		if len(ve.Violations) != 1 {
			t.Fatalf("violations = %d, want 1: %v", len(ve.Violations), err)
		}
		v := ve.Violations[0]
		if v.Invariant != InvConservation || v.Tenant != tenant || v.Delta != 100 {
			t.Errorf("violation = %+v, want conservation on %s with delta 100", v, tenant)
		}
	})

	t.Run("negative available", func(t *testing.T) {
		l := NewLedger()
		l.balances[BalanceKey{tenant, alice, cash}] = Balance{Total: 100, Held: 150}
		l.balances[BalanceKey{tenant, SystemExternal, cash}] = Balance{Total: -100}

		err := CheckInvariants(l, nil)
		var ve *ViolationError
		if !stderrors.As(err, &ve) {
			t.Fatalf("got %v, want a violation", err)
		}
		if ve.Violations[0].Invariant != InvAvailableNonNegative || ve.Violations[0].Delta != -50 {
			t.Errorf("violation = %+v, want available_non_negative with delta -50", ve.Violations[0])
		}
	})

	t.Run("escrow does not cover the open interest", func(t *testing.T) {
		l := NewLedger()
		contracts := Contract(market)
		escrow := EscrowAccount(market)
		// 100 contracts open, but escrow holds 50.00 instead of 100.00.
		l.balances[BalanceKey{tenant, alice, contracts}] = Balance{Total: 100}
		l.balances[BalanceKey{tenant, bob, contracts}] = Balance{Total: -100}
		l.balances[BalanceKey{tenant, escrow, cash}] = Balance{Total: 5000}
		l.balances[BalanceKey{tenant, SystemExternal, cash}] = Balance{Total: -5000}

		err := CheckInvariants(l, binaryMarket{})
		var ve *ViolationError
		if !stderrors.As(err, &ve) {
			t.Fatalf("got %v, want a violation", err)
		}
		v := ve.Violations[0]
		if v.Invariant != InvEscrowFullyCollateralised || v.Delta != -5000 {
			t.Errorf("violation = %+v, want escrow_fully_collateralised with delta -5000", v)
		}
		// Same corruption, no collateral source: the shortfall is invisible. This is why the
		// source exists and why the engine passes itself in once markets are real.
		if err := CheckInvariants(l, nil); err != nil {
			t.Errorf("without a collateral source the escrow check must be skipped, got %v", err)
		}
	})

	t.Run("escrow gone negative", func(t *testing.T) {
		l := NewLedger()
		escrow := EscrowAccount(market)
		l.balances[BalanceKey{tenant, escrow, cash}] = Balance{Total: -1}
		l.balances[BalanceKey{tenant, alice, cash}] = Balance{Total: 1}

		err := CheckInvariants(l, nil)
		var ve *ViolationError
		if !stderrors.As(err, &ve) {
			t.Fatalf("got %v, want a violation", err)
		}
		if ve.Violations[0].Invariant != InvEscrowNonNegative {
			t.Errorf("violation = %+v, want escrow_non_negative", ve.Violations[0])
		}
	})

	t.Run("negative hold", func(t *testing.T) {
		l := NewLedger()
		l.balances[BalanceKey{tenant, alice, cash}] = Balance{Total: 100, Held: -1}
		l.balances[BalanceKey{tenant, SystemExternal, cash}] = Balance{Total: -100}

		err := CheckInvariants(l, nil)
		var ve *ViolationError
		if !stderrors.As(err, &ve) {
			t.Fatalf("got %v, want a violation", err)
		}
		if ve.Violations[0].Invariant != InvNonNegativeHold {
			t.Errorf("violation = %+v, want non_negative_hold", ve.Violations[0])
		}
	})
}

// Two runs over the same broken state must report the same thing in the same order, or a failing
// invariant becomes a flaky test and stops being believed.
func TestViolationReportingIsDeterministic(t *testing.T) {
	l := NewLedger()
	cash := Cash(usdc)
	for _, a := range []AccountID{"acc_1", "acc_2", "acc_3", "acc_4", "acc_5"} {
		l.balances[BalanceKey{tenant, a, cash}] = Balance{Total: 10, Held: -1}
	}
	first := CheckInvariants(l, nil).Error()
	for i := 0; i < 20; i++ {
		if got := CheckInvariants(l, nil).Error(); got != first {
			t.Fatalf("run %d reported a different order:\n%s\n%s", i, first, got)
		}
	}
}

// The refusal a person actually reads speaks the currency's decimals, not minor units. The demo
// showed "is short 41137 PLAY" for 411.37 and its user reasonably called it nonsense; with the
// scale registered the message says 411.37. A ledger with no state behind it (scaleOf nil)
// still falls back to raw integers rather than guessing a scale.
func TestInsufficientBalanceSpeaksDecimals(t *testing.T) {
	s := tradingState(t, quickstartMarket())
	mustApply(t, s, cmd(tenant, "req_cur", 9, ConfigureCurrency{Code: usdc, Scale: 2}))

	// Alice holds 1000.00 and bids 6099.39 worth: short 5099.39, and the message says so
	// in decimals.
	_, err := s.Apply(cmd(tenant, "req_over", 10, place(PlaceOrder{
		Order: "ord_over", Account: alice, Side: SideBuy, Price: 61, Qty: 9999,
	})))
	if err == nil {
		t.Fatal("an unaffordable bid was accepted")
	}
	for _, want := range []string{"is short 5099.39 USDC", "total 1000.00", "held 6099.39"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("refusal %q does not say %q", err, want)
		}
	}

	// A bare ledger knows no scales and says the integers it has.
	bare := NewLedger()
	if err := bare.Hold(tenant, alice, Cash(usdc), 5); err == nil ||
		!strings.Contains(err.Error(), "is short 5 USDC") {
		t.Fatalf("bare ledger refusal: %v", err)
	}
}
