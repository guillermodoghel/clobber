package engine

import (
	"fmt"
	"sort"
	"strings"
)

// The invariant checker is the ledger's own proof that it is still correct.
//
// CLAUDE.md requires it to run after every command in debug builds and after every snapshot in
// production. It is not a test helper: a violation means value was created or destroyed, and the
// only safe response in a system that holds other people's money is to stop, not to carry on and
// write more entries on top of a broken state.
//
// A violation names the tenant, the asset and the delta, because an invariant that fails without
// saying where is worth nothing at three in the morning.

// assetKey groups balances by what must balance: one asset inside one tenant.
type assetKey struct {
	Tenant TenantID
	Asset  Asset
}

// Invariant identifies which rule broke.
type Invariant string

const (
	// InvConservation: the sum of every balance of one asset inside one tenant is zero. Value
	// is only ever moved, never minted, and the system accounts are the counterparties that
	// make this exact rather than approximate.
	InvConservation Invariant = "conservation"
	// InvNonNegativeHold: a hold is never negative.
	InvNonNegativeHold Invariant = "non_negative_hold"
	// InvAvailableNonNegative: a user account's cash available never goes below zero. This is
	// the promise behind insufficient_balance.
	InvAvailableNonNegative Invariant = "available_non_negative"
	// InvHoldBackedByPosition: an account can only hold contracts it actually owns. A short
	// position is fine; holding contracts against a short is not.
	InvHoldBackedByPosition Invariant = "hold_backed_by_position"
	// InvEscrowNonNegative: a market's escrow account never goes negative. Escrow paying out
	// more than it took in is the failure mode that ends a prediction market business.
	InvEscrowNonNegative Invariant = "escrow_non_negative"
	// InvEscrowFullyCollateralised: escrow holds exactly the full collateral value of the open
	// interest, no more and no less. Checked only when the caller can supply market
	// parameters.
	InvEscrowFullyCollateralised Invariant = "escrow_fully_collateralised"
)

// Violation is one broken invariant, with enough context to find it.
type Violation struct {
	Invariant Invariant
	Tenant    TenantID
	Account   AccountID
	Asset     Asset
	// Delta is what is wrong: the non zero sum for conservation, the negative available for a
	// balance rule, the escrow shortfall or surplus.
	Delta Amount
	Note  string
}

func (v Violation) String() string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s violated: tenant=%s asset=%s delta=%d", v.Invariant, v.Tenant, v.Asset, v.Delta)
	if v.Account != "" {
		fmt.Fprintf(&b, " account=%s", v.Account)
	}
	if v.Note != "" {
		fmt.Fprintf(&b, " (%s)", v.Note)
	}
	return b.String()
}

// ViolationError is what the checker returns: every violation it found, in a stable order, so two
// runs over the same broken state report the same thing.
type ViolationError struct {
	Violations []Violation
}

func (e *ViolationError) Error() string {
	parts := make([]string, len(e.Violations))
	for i, v := range e.Violations {
		parts[i] = v.String()
	}
	return "engine: ledger invariant violated: " + strings.Join(parts, "; ")
}

// CollateralSource supplies the market parameters the escrow invariant needs. The ledger does not
// know what a market is, and should not: it holds balances. The engine state passes itself in
// once markets exist.
//
// A nil source skips the escrow collateralisation check, which is what happens in the slice that
// has a ledger but no markets yet.
type CollateralSource interface {
	// MarketCollateral returns the settlement currency of a market, the full collateral value
	// of one whole contract in that currency's minor units (1.00 for a binary market), and the
	// market's quantity scale. ok is false for an unknown market.
	MarketCollateral(t TenantID, m MarketID) (currency CurrencyCode, perContract Amount, qtyScale uint8, ok bool)
}

// CheckInvariants verifies the whole ledger. It allocates and walks every balance, so it belongs
// after a command in debug builds and after a snapshot in production, not on the hot path of a
// release build.
func CheckInvariants(l *Ledger, src CollateralSource) error {
	var violations []Violation

	// Per tenant and asset: the conserved sum, and the open short interest per market, which is
	// what escrow must cover.
	sums := make(map[assetKey]Amount)
	shortOI := make(map[assetKey]Amount)
	// Escrow balances are collected whether or not the market still has open interest. An
	// escrow that holds value after everything settled is exactly as wrong as one that is short
	// while positions are open, and only looking at markets with open interest would miss it.
	escrows := make(map[assetKey]Amount)

	for _, k := range l.Keys() {
		b := l.balances[k]
		sums[assetKey{k.Tenant, k.Asset}] += b.Total

		if b.Held < 0 {
			violations = append(violations, Violation{
				Invariant: InvNonNegativeHold, Tenant: k.Tenant, Account: k.Account,
				Asset: k.Asset, Delta: b.Held,
			})
		}

		switch {
		case k.Account.IsSystem():
			if market, ok := escrowMarket(k.Account); ok && k.Asset.IsCurrency() {
				if b.Total < 0 {
					violations = append(violations, Violation{
						Invariant: InvEscrowNonNegative, Tenant: k.Tenant, Account: k.Account,
						Asset: k.Asset, Delta: b.Total,
					})
				}
				escrows[assetKey{k.Tenant, Contract(market)}] = b.Total
			}
		case k.Asset.IsCurrency():
			if b.Available() < 0 {
				violations = append(violations, Violation{
					Invariant: InvAvailableNonNegative, Tenant: k.Tenant, Account: k.Account,
					Asset: k.Asset, Delta: b.Available(),
					Note: fmt.Sprintf("total=%d held=%d", b.Total, b.Held),
				})
			}
		default:
			// Contract asset held by a user account.
			if b.Total < 0 {
				shortOI[assetKey{k.Tenant, k.Asset}] += -b.Total
			}
			if b.Held > 0 && b.Held > b.Total {
				violations = append(violations, Violation{
					Invariant: InvHoldBackedByPosition, Tenant: k.Tenant, Account: k.Account,
					Asset: k.Asset, Delta: b.Held - b.Total,
					Note: fmt.Sprintf("total=%d held=%d", b.Total, b.Held),
				})
			}
		}
	}

	for k, sum := range sums {
		if sum != 0 {
			violations = append(violations, Violation{
				Invariant: InvConservation, Tenant: k.Tenant, Asset: k.Asset, Delta: sum,
			})
		}
	}

	if src != nil {
		violations = append(violations, checkEscrow(l, src, shortOI, escrows)...)
	}

	if len(violations) == 0 {
		return nil
	}
	sortViolations(violations)
	return &ViolationError{Violations: violations}
}

// checkEscrow verifies full collateralisation: for every market with open interest, the escrow
// account holds exactly one whole contract's worth of settlement currency per open contract.
//
// The docs' hold rules add up to this. A long buyer pays price, the short seller pays one minus
// price, and the two together put exactly 1.00 into escrow per contract minted. Settlement then
// pays winners 1.00 and losers nothing, and escrow ends at zero.
func checkEscrow(l *Ledger, src CollateralSource, shortOI, escrows map[assetKey]Amount) []Violation {
	// Every market that has either open interest or something sitting in escrow. Both directions
	// matter: escrow short of the open interest means the winners cannot all be paid, escrow
	// above it means value is stranded where nobody can reach it.
	markets := make(map[assetKey]struct{}, len(shortOI)+len(escrows))
	for k := range shortOI {
		markets[k] = struct{}{}
	}
	for k := range escrows {
		markets[k] = struct{}{}
	}

	var violations []Violation
	for k := range markets {
		oi := shortOI[k]
		currency, perContract, qtyScale, ok := src.MarketCollateral(k.Tenant, k.Asset.Market)
		if !ok {
			violations = append(violations, Violation{
				Invariant: InvEscrowFullyCollateralised, Tenant: k.Tenant, Asset: k.Asset,
				Note: "positions exist in a market the engine does not know",
			})
			continue
		}
		want, err := Notional(Price(perContract), Qty(oi), qtyScale)
		if err != nil {
			violations = append(violations, Violation{
				Invariant: InvEscrowFullyCollateralised, Tenant: k.Tenant, Asset: k.Asset,
				Note: "open interest collateral is not representable: " + err.Error(),
			})
			continue
		}
		escrow := EscrowAccount(k.Asset.Market)
		got := l.Balance(k.Tenant, escrow, Cash(currency)).Total
		if got != want {
			violations = append(violations, Violation{
				Invariant: InvEscrowFullyCollateralised, Tenant: k.Tenant, Account: escrow,
				Asset: k.Asset, Delta: got - want,
				Note: fmt.Sprintf("escrow=%d expected=%d for open interest %d", got, want, oi),
			})
		}
	}
	return violations
}

// escrowMarket recovers the market an escrow account belongs to, which is how a stranded balance
// can be checked against a market that no longer has any open interest.
func escrowMarket(a AccountID) (MarketID, bool) {
	const prefix = systemPrefix + "escrow:"
	if !strings.HasPrefix(string(a), prefix) {
		return "", false
	}
	return MarketID(strings.TrimPrefix(string(a), prefix)), true
}

func sortViolations(v []Violation) {
	sort.Slice(v, func(i, j int) bool {
		a, b := v[i], v[j]
		if a.Invariant != b.Invariant {
			return a.Invariant < b.Invariant
		}
		if a.Tenant != b.Tenant {
			return a.Tenant < b.Tenant
		}
		if a.Account != b.Account {
			return a.Account < b.Account
		}
		return a.Asset.String() < b.Asset.String()
	})
}

// CheckState runs every whole-state proof this engine knows how to make: the ledger's own
// invariants, with the state itself as the collateral source so the escrow rule is live, and the
// cached open order counts against a full recount of the books.
//
// It is the entry point production uses. The per command check inside Apply is a debug build
// affair (checks_debug.go); this one runs where a pass over the whole state is already the cost of
// the operation, which today means immediately before a snapshot is encoded. That placement is
// what makes CLAUDE.md's "in production after every snapshot" literally true, and it is why the
// function stays pure: no IO, no clock, no logging, no state mutation. It returns the error and
// the caller decides what a broken ledger means, because deciding is not the engine's job.
//
// Both halves are O(state), and both are needed. The ledger check proves value was conserved; the
// order count check proves the two cached numbers the admission caps are enforced against still
// match the books they claim to describe.
func CheckState(s *State) error {
	if err := CheckInvariants(s.ledger, s); err != nil {
		return err
	}
	return s.checkOrderCounts()
}
