package escrow

import (
	"context"
	"fmt"
	"math"
	"sync"
	"time"

	"github.com/clobberhq/clobber/solada/attest"
)

// Fake is an in-memory Escrow that enforces every verification rule the spec
// puts on chain, so soladad's executor v2 can be exercised through the whole
// non-custodial payout path without a Solana or Cardano network. It is a
// faithful mirror, not a stub: it verifies the signature against its configured
// cell key, refuses another chain, keeps a redeemed set in a map, refuses an
// expired attestation, and transfers only against a real internal balance. A
// test that passes against the Fake is a test the real contract must also pass.
//
// The zero value is not usable; build one with NewFake.
type Fake struct {
	mu       sync.Mutex
	cfg      Config
	now      func() time.Time
	balance  int64
	nextTx   int
	redeemed map[string]Redemption

	// PayoutCalls counts Payout calls per swap_id, refused ones included, so a
	// test can prove a replay was refused (the count grows) without a second
	// transfer (the balance does not). It mirrors the chain fake's SendCalls.
	PayoutCalls map[string]int
	// FundCalls counts accepted Fund calls.
	FundCalls int
}

// Redemption is what a paid swap_id recorded: the transfer the escrow made when
// it marked the swap redeemed. A client recovering after a crash reads it (via
// Redeemed) to learn the txID of a payout it already made, the way a real
// client would read the redeemed PDA or state token.
type Redemption struct {
	TxID        string
	Recipient   []byte
	AmountMinor uint64
	SettleSeq   uint64
}

// NewFake builds an empty escrow: zero balance, nothing redeemed, trusting
// cfg.CellPub on cfg.Chain, clocked by time.Now. Fund it before a Payout can
// succeed.
func NewFake(cfg Config) *Fake {
	return &Fake{
		cfg:         cfg,
		now:         time.Now,
		redeemed:    map[string]Redemption{},
		PayoutCalls: map[string]int{},
	}
}

// SetNow replaces the clock the expiry check reads, so a test can put an
// attestation on either side of its expiry. A nil argument restores time.Now.
func (f *Fake) SetNow(now func() time.Time) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if now == nil {
		now = time.Now
	}
	f.now = now
}

// Fund adds amountMinor to the held balance and returns a synthetic txID. A
// non-positive amount, or one that would overflow the int64 balance, is
// ErrBadAmount: neither is a deposit a real fund instruction would make.
func (f *Fake) Fund(ctx context.Context, amountMinor int64) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if amountMinor <= 0 {
		return "", fmt.Errorf("%w: fund %d", ErrBadAmount, amountMinor)
	}
	if amountMinor > math.MaxInt64-f.balance {
		return "", fmt.Errorf("%w: fund %d would overflow balance %d", ErrBadAmount, amountMinor, f.balance)
	}
	f.balance += amountMinor
	f.FundCalls++
	f.nextTx++
	return f.txID("fund"), nil
}

// Payout verifies and settles one attestation, in the exact order the spec's
// escrow does it: signature against the configured cell key, then version,
// domain and chain, then the redeemed set, then expiry, then the transfer.
// Every reject leaves the balance and the redeemed set untouched; only the last
// step, taken under the same lock, both marks the swap_id redeemed and moves
// the funds, so the mark and the transfer are atomic. A second call for an
// already-redeemed swap_id is refused with ErrRedeemed and never pays twice.
func (f *Fake) Payout(ctx context.Context, s attest.Signed) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	swapID := s.Attestation.SwapID
	f.PayoutCalls[swapID]++

	// 1. signature under the configured cell key; 2. version, domain, chain.
	if err := verifySig(f.cfg, s); err != nil {
		return "", err
	}
	if err := verifyChain(f.cfg, s); err != nil {
		return "", err
	}
	// 3. redeemed set: the anti-replay, pay-at-most-once check that lives here,
	// not in soladad.
	if _, done := f.redeemed[swapID]; done {
		return "", fmt.Errorf("%w: %s", ErrRedeemed, swapID)
	}
	// 4. expiry, against the escrow's own clock (a real escrow reads chain time).
	if err := verifyExpiry(s, f.now()); err != nil {
		return "", err
	}
	// 5. transfer against held funds. amount_minor is a u64; a value the int64
	// balance cannot hold is, by definition, more than the balance.
	amt := s.Attestation.AmountMinor
	if amt > uint64(f.balance) {
		return "", fmt.Errorf("%w: want %d, have %d", ErrInsufficientBalance, amt, f.balance)
	}

	// Atomic mark-and-transfer: both happen under the one lock, or a reject
	// above meant neither did.
	f.nextTx++
	tx := f.txID("pay")
	f.balance -= int64(amt)
	f.redeemed[swapID] = Redemption{
		TxID:        tx,
		Recipient:   append([]byte(nil), s.Attestation.Recipient...),
		AmountMinor: amt,
		SettleSeq:   s.Attestation.SettleSeq,
	}
	return tx, nil
}

// IsRedeemed reports whether swap_id has been paid.
func (f *Fake) IsRedeemed(ctx context.Context, swapID string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	_, done := f.redeemed[swapID]
	return done, nil
}

// Balance is the held funds.
func (f *Fake) Balance(ctx context.Context) (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.balance, nil
}

// Redeemed returns what a paid swap_id recorded, for assertions and for a
// client that recovers a payout's txID after a crash. Its ok is false for a
// swap_id that has not been paid.
func (f *Fake) Redeemed(swapID string) (Redemption, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	r, ok := f.redeemed[swapID]
	return r, ok
}

// txID mints a deterministic synthetic transaction id. The caller holds the
// lock and has already bumped nextTx.
func (f *Fake) txID(kind string) string {
	return fmt.Sprintf("fake-escrow-%s-%d", kind, f.nextTx)
}

// Compile time proof that the Fake is the interface, not a lookalike.
var _ Escrow = (*Fake)(nil)
