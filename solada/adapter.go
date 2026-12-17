// Package solada is the first-party reference tenant: native SOL/ADA swaps on
// testnets, driven through one Clobber pair market. It is a pure API client of
// clobberd: nothing in here may import core packages, read the journal, or
// depend on anything a real customer could not.
//
// This file is the adapter contract the chain packages implement. It is
// canonical per docs/solada-demo-plan.md: implementations extend it with their
// own types and constructors; they do not change it.
package solada

import "context"

// Chain names the two edges of the corridor.
type Chain string

const (
	// ChainSolana is Solana devnet in the demo deployment.
	ChainSolana Chain = "solana"
	// ChainCardano is Cardano preprod in the demo deployment.
	ChainCardano Chain = "cardano"
)

// Minor-unit scales, matching the demo tenant's configured currencies.
// SOL is scale 3: lamports are 1e-9, and while the contract caps scale at 8,
// the pair grid rule (a pair's lot_size carries exactly the base currency's
// decimals, KNOWN-ISSUES 13) leaves no sane tick for SOL-ADA above scale 3
// with tick 0.01; clobbersim's TestBootstrapExplainsThePairGridRefusal is the
// canary that flags when that core rule relaxes. The watcher floor-divides
// lamports by 1e6 and the dust stays in the vault, on the safe side of proof
// of reserves. ADA is scale 6: lovelace exactly.
const (
	ScaleSOL = 3
	ScaleADA = 6
)

// Deposit is one transfer into a per-swap deposit address that has already
// satisfied the chain's finality policy. TxID plus OutIndex is the identity
// the caller dedupes on and derives the Clobber Idempotency-Key from.
type Deposit struct {
	Chain       Chain
	Address     string
	TxID        string
	OutIndex    int
	AmountMinor int64
}

// Cursor is an opaque chain position owned by the watcher. The caller
// persists it and hands it back; the watcher never stores it.
type Cursor []byte

// Watcher tails one chain for finalized deposits into the given addresses.
// Poll returns deposits found past cur along with the next cursor. It must
// only return deposits that satisfy the chain's finality policy, and calling
// it again with the same cursor must be safe: the caller dedupes by identity.
type Watcher interface {
	Poll(ctx context.Context, cur Cursor, addrs []string) ([]Deposit, Cursor, error)
}

// Payout is one withdrawal to a user address. WithdrawalID is the idempotency
// identity end to end: an executor must never pay the same WithdrawalID twice.
type Payout struct {
	Chain        Chain
	WithdrawalID string
	ToAddress    string
	AmountMinor  int64
}

// PayoutState is where a payout stands on its chain.
type PayoutState string

const (
	PayoutUnknown PayoutState = "unknown"
	PayoutPending PayoutState = "pending"
	PayoutFinal   PayoutState = "final"
	PayoutFailed  PayoutState = "failed"
)

// PayoutStatus resolves a previously attempted payout.
type PayoutStatus struct {
	State PayoutState
	TxID  string
}

// Executor sends payouts. Send must be idempotent per WithdrawalID: called
// again after a crash it either confirms the earlier attempt or performs
// exactly one send. Status recovers where a payout stands, from local state
// or from the chain itself.
type Executor interface {
	Send(ctx context.Context, p Payout) (txID string, err error)
	Status(ctx context.Context, withdrawalID string) (PayoutStatus, error)
}

// AddressSource mints fresh per-swap deposit addresses on its chain. The
// swapID ties the address to the swap for audit; the implementation owns the
// keys behind the addresses it mints.
type AddressSource interface {
	NewDepositAddress(ctx context.Context, swapID string) (string, error)
}
