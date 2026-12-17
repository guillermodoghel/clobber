package engine

import (
	"crypto/sha256"
	"encoding/binary"
	stderrors "errors"
	"fmt"
	"sort"
	"strconv"

	"github.com/clobberhq/clobber/errors"
)

// The ledger is double entry and lives inside engine state. Every movement of value has two
// sides, and the sum of every balance in a tenant, in any one asset, is always exactly zero. The
// contract promises customers that "the invariant holds at write time, not after a nightly job";
// this file is where that is made literally true.
//
// Money the customer's users hold is one side of the entry. The other side is always one of the
// system accounts:
//
//   - sys:external is the funding rails. It runs negative by design: its balance is the mirror
//     image of everything the tenant has asserted exists outside Clobber.
//   - sys:escrow:<market> holds the full collateral behind minted contracts.
//   - sys:fees collects what the tenant charges its users.
//
// Positions are assets too, so a short position is simply a negative contract balance whose
// counterparty is the long. That is why one conservation rule covers money and contracts alike.

// ErrInvalidOperation is a programming error, not a user error: a negative amount, a malformed
// asset, an attempt to move value to the same account. These must be impossible from the API
// surface, so if one escapes, the caller is the bug.
var ErrInvalidOperation = stderrors.New("engine: invalid ledger operation")

// Zero is not one of those errors. Moving, holding or releasing nothing is the identity: it is
// what the arithmetic of a legal order at the edge of a market's price range produces, and there
// is nothing wrong with it. A buy at the market's floor pays no premium, and a short sell at its
// ceiling posts no collateral of its own, because the premium it receives already is the whole
// contract. Every primitive below therefore treats a zero amount as a no operation, which is what
// ChargeFee has always done for a fee that rounds to nothing.
//
// The alternative, letting the primitives refuse zero and guarding at each call site, was measured
// against this one in docs/KNOWN-ISSUES.md issue 11: the reserve, the per fill release, the full
// release and the cash leg of a fill would each need their own guard, and every future handler one
// more. One rule in one place cannot be forgotten. A negative amount is still refused everywhere:
// that one is a sign flip, and it has no legitimate reading.

// Balance is what one account holds in one asset.
//
// Available is derived, never stored: a stored available field is a field that can drift out of
// step with total and held, and this is the one place in the system where drift is unacceptable.
type Balance struct {
	// Total is everything the account owns, including what is on hold. It may be negative only
	// for a contract asset (a short position) or for a system account.
	Total Amount
	// Held is collateral locked behind resting orders. Never negative.
	Held Amount
}

// Available is what the account can still spend. The contract tells callers to check this, not
// total, and insufficient_balance is defined against it.
func (b Balance) Available() Amount { return b.Total - b.Held }

// IsZero reports an empty balance. The ledger stores no entry for one, which keeps state
// canonical: two ledgers that hold the same value hash the same, whatever order they got there.
func (b Balance) IsZero() bool { return b.Total == 0 && b.Held == 0 }

// BalanceKey is the ledger's key. Tenant comes first, always: it is what makes cross tenant
// access a structural impossibility rather than a check someone can forget.
type BalanceKey struct {
	Tenant  TenantID
	Account AccountID
	Asset   Asset
}

// Ledger holds every balance of every tenant.
//
// It is a plain map because the engine is single threaded: no locks, no atomics, no concurrent
// access, ever. Iteration order is undefined, so nothing here may let iteration order reach the
// outside: the checker only sums (order independent) and sorts before reporting.
type Ledger struct {
	balances map[BalanceKey]Balance

	// scaleOf resolves the display scale of an asset for error messages: the currency's
	// configured scale for cash, the market's quantity scale for contracts. Wired by the
	// State that owns this ledger; nil (a bare test ledger) falls back to raw integers.
	// Presentation only: no balance math ever goes through it.
	scaleOf func(TenantID, Asset) (uint8, bool)
}

// NewLedger returns an empty ledger.
func NewLedger() *Ledger {
	return &Ledger{balances: make(map[BalanceKey]Balance)}
}

// Balance returns what an account holds. A missing entry is a zero balance, not an error: an
// account that never received anything simply holds nothing.
func (l *Ledger) Balance(t TenantID, a AccountID, asset Asset) Balance {
	return l.balances[BalanceKey{t, a, asset}]
}

// Available is shorthand for the spendable part of a balance.
func (l *Ledger) Available(t TenantID, a AccountID, asset Asset) Amount {
	return l.Balance(t, a, asset).Available()
}

// Credit moves value between an account and the external counterparty: positive credits the
// account, negative debits it. This is the seam with the customer's funding rails, and the
// contract is explicit that it asserts value rather than moving money.
func (l *Ledger) Credit(t TenantID, a AccountID, c CurrencyCode, amount Amount) error {
	if amount == 0 {
		return fmt.Errorf("%w: credit of zero", ErrInvalidOperation)
	}
	asset := Cash(c)
	if err := l.checkAccount(a, asset); err != nil {
		return err
	}
	if amount > 0 {
		return l.move(t, SystemExternal, a, asset, amount)
	}
	return l.move(t, a, SystemExternal, asset, -amount)
}

// Hold locks collateral behind a resting order: available falls, total does not. The contract
// describes exactly this.
func (l *Ledger) Hold(t TenantID, a AccountID, asset Asset, amount Amount) error {
	if err := l.checkNonNegative(amount); err != nil {
		return err
	}
	if err := l.checkAccount(a, asset); err != nil {
		return err
	}
	if amount == 0 {
		return nil
	}
	b := l.Balance(t, a, asset)
	b.Held += amount
	if err := l.validate(t, b, asset, a); err != nil {
		return err
	}
	l.set(BalanceKey{t, a, asset}, b)
	return nil
}

// Release returns held collateral to available, on cancel or on the unfilled remainder.
func (l *Ledger) Release(t TenantID, a AccountID, asset Asset, amount Amount) error {
	if err := l.checkNonNegative(amount); err != nil {
		return err
	}
	if amount == 0 {
		return nil
	}
	b := l.Balance(t, a, asset)
	if b.Held < amount {
		return fmt.Errorf("%w: releasing %d of %s but only %d is held by %s",
			ErrInvalidOperation, amount, asset, b.Held, a)
	}
	b.Held -= amount
	l.set(BalanceKey{t, a, asset}, b)
	return nil
}

// Transfer moves value between two accounts of the same tenant, out of the sender's available
// balance.
func (l *Ledger) Transfer(t TenantID, from, to AccountID, asset Asset, amount Amount) error {
	if err := l.checkNonNegative(amount); err != nil {
		return err
	}
	if err := l.checkAccount(from, asset); err != nil {
		return err
	}
	if err := l.checkAccount(to, asset); err != nil {
		return err
	}
	return l.move(t, from, to, asset, amount)
}

// TransferFromHold moves value the sender had already locked. A fill does this: the hold placed
// when the order rested becomes the transfer when it executes, with no window in which the value
// is spendable by anyone.
func (l *Ledger) TransferFromHold(t TenantID, from, to AccountID, asset Asset, amount Amount) error {
	if err := l.checkNonNegative(amount); err != nil {
		return err
	}
	if err := l.checkAccount(from, asset); err != nil {
		return err
	}
	if err := l.checkAccount(to, asset); err != nil {
		return err
	}
	if from == to {
		return fmt.Errorf("%w: transfer from %s to itself", ErrInvalidOperation, from)
	}
	if amount == 0 {
		return nil
	}

	src := l.Balance(t, from, asset)
	if src.Held < amount {
		return fmt.Errorf("%w: filling %d of %s against a hold of %d on %s",
			ErrInvalidOperation, amount, asset, src.Held, from)
	}
	dst := l.Balance(t, to, asset)

	src.Held -= amount
	src.Total -= amount
	dst.Total += amount
	if err := l.validate(t, src, asset, from); err != nil {
		return err
	}
	if err := l.validate(t, dst, asset, to); err != nil {
		return err
	}

	l.set(BalanceKey{t, from, asset}, src)
	l.set(BalanceKey{t, to, asset}, dst)
	return nil
}

// ChargeFee moves a fee from an account to the tenant's fee account. A negative amount is a maker
// rebate: the tenant pays the account, and the fee account is allowed to go negative, because a
// tenant that pays out more rebates than it collects is subsidising its makers on purpose.
func (l *Ledger) ChargeFee(t TenantID, a AccountID, c CurrencyCode, amount Amount) error {
	if amount == 0 {
		return nil
	}
	asset := Cash(c)
	if err := l.checkAccount(a, asset); err != nil {
		return err
	}
	if amount > 0 {
		return l.move(t, a, SystemFees, asset, amount)
	}
	return l.move(t, SystemFees, a, asset, -amount)
}

// move is the single mutating primitive: everything above funnels through it. It validates both
// sides before writing either, so a rejected operation leaves the ledger untouched.
func (l *Ledger) move(t TenantID, from, to AccountID, asset Asset, amount Amount) error {
	if from == to {
		return fmt.Errorf("%w: transfer from %s to itself", ErrInvalidOperation, from)
	}
	if amount == 0 {
		return nil
	}
	src := l.Balance(t, from, asset)
	dst := l.Balance(t, to, asset)

	src.Total -= amount
	dst.Total += amount

	if err := l.validate(t, src, asset, from); err != nil {
		return err
	}
	if err := l.validate(t, dst, asset, to); err != nil {
		return err
	}

	l.set(BalanceKey{t, from, asset}, src)
	l.set(BalanceKey{t, to, asset}, dst)
	return nil
}

// set writes a balance, dropping entries that went back to zero so the map stays canonical.
func (l *Ledger) set(k BalanceKey, b Balance) {
	if b.IsZero() {
		delete(l.balances, k)
		return
	}
	l.balances[k] = b
}

func (l *Ledger) checkNonNegative(amount Amount) error {
	if amount < 0 {
		return fmt.Errorf("%w: amount %d is negative", ErrInvalidOperation, amount)
	}
	return nil
}

func (l *Ledger) checkAccount(a AccountID, asset Asset) error {
	if a == "" {
		return fmt.Errorf("%w: empty account id", ErrInvalidOperation)
	}
	if !asset.Valid() {
		return fmt.Errorf("%w: malformed asset %s", ErrInvalidOperation, asset)
	}
	return nil
}

// validate applies the rules that decide whether a balance is allowed to exist.
//
// The asymmetry between money and contracts is the whole point: a user's cash can never go
// negative, but a user's position can, because a negative position is a short and it is
// collateralised in cash held by the market's escrow account.
func (l *Ledger) validate(t TenantID, b Balance, asset Asset, a AccountID) error {
	if b.Held < 0 {
		return fmt.Errorf("%w: negative hold %d on %s for %s", ErrInvalidOperation, b.Held, asset, a)
	}
	if a.IsSystem() {
		// System accounts are the counterparties that make conservation exact. External is
		// negative whenever a tenant has funded anyone; escrow and fees are constrained by
		// the invariant checker, not here.
		return nil
	}
	if asset.IsCurrency() {
		if b.Available() < 0 {
			return errors.New(errors.CodeInsufficientBalance,
				"account %s is short %s %s: total %s, held %s",
				a, l.amount(t, asset, -b.Available()), asset,
				l.amount(t, asset, b.Total), l.amount(t, asset, b.Held)).WithParam("qty")
		}
		return nil
	}
	// Contract asset: a short is fine, holding contracts you do not have is not.
	if b.Held > max(0, b.Total) {
		return errors.New(errors.CodeInsufficientBalance,
			"account %s holds %s of %s but would need %s on hold",
			a, l.amount(t, asset, b.Total), asset,
			l.amount(t, asset, b.Held)).WithParam("qty")
	}
	return nil
}

// amount renders a balance figure for an error message: a decimal at the asset's scale when the
// ledger knows it, the raw integer otherwise. Messages are the one place people read these
// numbers, and people read "411.37 PLAY", not centavos.
func (l *Ledger) amount(t TenantID, asset Asset, v Amount) string {
	if l.scaleOf != nil {
		if scale, ok := l.scaleOf(t, asset); ok {
			return FormatScaled(int64(v), scale)
		}
	}
	return strconv.FormatInt(int64(v), 10)
}

// Keys returns every balance key in a stable order. Snapshots, state hashing and invariant
// reporting all need determinism that a Go map cannot give them, so they go through here.
func (l *Ledger) Keys() []BalanceKey {
	keys := make([]BalanceKey, 0, len(l.balances))
	for k := range l.balances {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		a, b := keys[i], keys[j]
		if a.Tenant != b.Tenant {
			return a.Tenant < b.Tenant
		}
		if a.Account != b.Account {
			return a.Account < b.Account
		}
		if a.Asset.Kind != b.Asset.Kind {
			return a.Asset.Kind < b.Asset.Kind
		}
		if a.Asset.Currency != b.Asset.Currency {
			return a.Asset.Currency < b.Asset.Currency
		}
		return a.Asset.Market < b.Asset.Market
	})
	return keys
}

// Hash is a fingerprint of the entire ledger: same balances, same hash, always.
//
// This is the comparison the M0 determinism gate rests on. Two engines fed the same command log
// must produce the same hash, a snapshot restored from disk must hash like the state it came
// from, and a tenant migrated between cells must hash identically on both sides before the
// routing flip. Nothing here may depend on map iteration order, which is why it walks Keys().
func (l *Ledger) Hash() [sha256.Size]byte {
	h := sha256.New()
	var buf [8]byte
	write := func(s string) {
		binary.BigEndian.PutUint64(buf[:], uint64(len(s)))
		h.Write(buf[:])
		h.Write([]byte(s))
	}
	writeInt := func(v int64) {
		binary.BigEndian.PutUint64(buf[:], uint64(v))
		h.Write(buf[:])
	}
	for _, k := range l.Keys() {
		b := l.balances[k]
		write(string(k.Tenant))
		write(string(k.Account))
		writeInt(int64(k.Asset.Kind))
		write(string(k.Asset.Currency))
		write(string(k.Asset.Market))
		writeInt(int64(b.Total))
		writeInt(int64(b.Held))
	}
	return [sha256.Size]byte(h.Sum(nil))
}

// Len is the number of non zero balances. Memory per tenant is a billing input (see the caps in
// CLAUDE.md M5.3), so it is worth being able to count cheaply.
func (l *Ledger) Len() int { return len(l.balances) }
