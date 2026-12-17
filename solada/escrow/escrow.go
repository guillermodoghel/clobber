// Package escrow is the chain-agnostic Go side of Solada v2 non-custodial
// settlement: the seam soladad and both chain clients share. It pins the
// Escrow interface a vault replacement satisfies (a Solana program in P3, a
// Cardano validator in P4), an off-chain Verify helper a client runs before it
// bothers submitting, and a faithful in-memory Fake that enforces every
// verification rule so soladad's executor v2 can be driven without a chain.
//
// The keystone is the attestation (solada/attest): the bytes the cell signs and
// the escrow verifies. This package never signs. It relays a signed attestation
// to an escrow and, in the Fake, reproduces exactly what the on-chain contract
// must do with it, per docs/solada-v2-build-spec.md.
//
// Where the checks live (the split every implementer must honour):
//
//   - OFF chain, any client can check before submitting: the signature verifies
//     against the escrow's configured cell key, the version and domain are the
//     pinned constants, the attestation's chain is this escrow's chain, and it
//     has not expired against the client's own clock. Verify does exactly this.
//   - ON chain, only the contract can check: the swap_id is not already in the
//     redeemed set, and the atomic mark-redeemed-and-transfer against held
//     funds. IsRedeemed reads that on-chain set; Payout performs the atomic
//     step. Verify deliberately does NOT touch the redeemed set: a client
//     cannot see on-chain state, and the pay-at-most-once guarantee is the
//     contract's, not soladad's.
package escrow

import (
	"context"
	"crypto/ed25519"
	"crypto/subtle"
	"errors"
	"time"

	"github.com/clobberhq/clobber/solada/attest"
)

// Escrow is the non-custodial vault, chain-agnostic. A Solana program and a
// Cardano validator each get a Go client implementing it; the Fake in this
// package implements it in memory. Every method carries a context because the
// real clients do IO. The shapes mirror solada.Executor where it makes sense:
// context first, a txID string plus an error out, and idempotency keyed on the
// attestation's swap_id the way Executor keys on the withdrawal id.
type Escrow interface {
	// Fund adds amountMinor (the CHAIN's minor units: lamports on Solana,
	// lovelace on Cardano) to the escrow's held balance. The sweeper calls it
	// after moving a per-swap deposit into the vault. amountMinor must be
	// positive.
	Fund(ctx context.Context, amountMinor int64) (txID string, err error)

	// Payout submits a signed attestation. The escrow verifies it (signature
	// against its configured cell key, version, domain, chain, expiry),
	// refuses a swap_id already in its redeemed set, refuses an amount over its
	// balance, and on all checks passing atomically marks the swap_id redeemed
	// and transfers amount_minor to the recipient. It is the anti-replay point:
	// a re-submitted attestation for an already-paid swap_id is refused
	// (ErrRedeemed), never paid twice. A client makes the whole thing
	// idempotent by consulting IsRedeemed to recover after a crash rather than
	// blindly resubmitting.
	Payout(ctx context.Context, s attest.Signed) (txID string, err error)

	// IsRedeemed reports whether swap_id is in the escrow's on-chain redeemed
	// set, i.e. whether its payout already happened. It is how a client
	// recovers idempotently: after a crash it asks here instead of resubmitting
	// and risking a second attestation for a swap the escrow already paid.
	IsRedeemed(ctx context.Context, swapID string) (bool, error)

	// Balance is the escrow's held funds, in the chain's minor units.
	Balance(ctx context.Context) (int64, error)
}

// Config is the escrow's identity for verification: which settlement chain it
// is and which cell public key it trusts. Both the off-chain Verify helper and
// the Fake carry one, and a real Go client would carry the same two facts
// (alongside its own RPC wiring) so its pre-submit Verify matches what its
// contract enforces on chain. It is the "initialized with a cell pubkey" of the
// spec's escrow, in Go.
type Config struct {
	// Chain is the settlement chain this escrow lives on. An attestation naming
	// any other chain is refused: it prevents a signature minted for one chain
	// from being replayed to the escrow on the other.
	Chain attest.Chain
	// CellPub is the ed25519 public key of the cell whose signatures this escrow
	// accepts. The escrow verifies against THIS key, not the key carried inside
	// a presented Signed, so an attacker cannot self-sign with their own key.
	CellPub ed25519.PublicKey
}

// Verification failures. They are sentinels so a client can branch on the exact
// reason (errors.Is) before deciding whether to fix the request or give up. The
// signature failure reuses attest.ErrBadSignature, the one attest already
// exports, so a caller has a single error to match for "the bytes do not
// verify".
var (
	// ErrUntrustedKey means the Signed carries a public key that is not the one
	// this escrow was configured to trust. The signature may verify against its
	// own key, but that key is not the cell's, so the on-chain contract (which
	// only knows its configured key) would reject it too.
	ErrUntrustedKey = errors.New("escrow: attestation is not signed by the configured cell key")
	// ErrWrongChain means the attestation names a different settlement chain
	// than this escrow's.
	ErrWrongChain = errors.New("escrow: attestation is for another chain")
	// ErrExpired means now is at or past the attestation's expiry.
	ErrExpired = errors.New("escrow: attestation has expired")
	// ErrRedeemed means the swap_id is already in the redeemed set: it was paid
	// once and will not be paid again. This is the on-chain check, surfaced by
	// the Fake and by a real client that gets the contract's revert.
	ErrRedeemed = errors.New("escrow: swap_id already redeemed")
	// ErrInsufficientBalance means the payout amount exceeds the escrow's held
	// funds.
	ErrInsufficientBalance = errors.New("escrow: payout exceeds escrow balance")
	// ErrBadAmount means an amount that cannot be a transfer: a non-positive
	// Fund, or an attestation amount that does not fit the balance's int64.
	ErrBadAmount = errors.New("escrow: amount is not a positive in-range value")
)

// Verify runs the OFF-chain checks, the ones a client can make against a Signed
// before it spends a chain round-trip submitting it. It checks, in order:
//
//  1. the signature verifies (attest.Verify: signature under the presented key,
//     the pinned version, and a re-encodable set of fields), AND the presented
//     key is cfg.CellPub, the key this escrow trusts. The domain is a baked-in
//     constant of attest.Encode, so a Go attestation cannot carry a wrong
//     domain: a signature made under any other domain simply fails step 1.
//  2. the attestation's chain is cfg.Chain.
//  3. now is before the attestation's expiry (unix seconds, compared as
//     integers exactly as the on-chain check does).
//
// It does NOT check the redeemed set: that is on-chain state a client cannot
// see, and IsRedeemed / Payout are where pay-at-most-once lives. A nil return
// means "the contract would accept this if the swap_id is still unredeemed and
// the balance covers it": everything a client can know without asking the
// chain.
func Verify(cfg Config, s attest.Signed, now time.Time) error {
	if err := verifySig(cfg, s); err != nil {
		return err
	}
	if err := verifyChain(cfg, s); err != nil {
		return err
	}
	return verifyExpiry(s, now)
}

// verifySig is step 1: attest.Verify (signature, version, encoding) plus the
// constant-time check that the presented key is the configured cell key. A
// wrong signature is attest.ErrBadSignature; a right signature under the wrong
// key is ErrUntrustedKey. On chain the two collapse into one "does not verify",
// because the contract ignores the carried key and uses its own; off chain we
// keep them distinct so a client gets the actionable reason.
func verifySig(cfg Config, s attest.Signed) error {
	if err := attest.Verify(s); err != nil {
		return err
	}
	if len(cfg.CellPub) != ed25519.PublicKeySize ||
		subtle.ConstantTimeCompare(cfg.CellPub, s.PubKey) != 1 {
		return ErrUntrustedKey
	}
	return nil
}

// verifyChain is step 2.
func verifyChain(cfg Config, s attest.Signed) error {
	if s.Attestation.Chain != cfg.Chain {
		return ErrWrongChain
	}
	return nil
}

// verifyExpiry is step 3: now < expiry, both unix seconds, compared as integers
// the way the on-chain check must (a validity interval on Cardano, a clock read
// on Solana). Equal is expired: the spec says the escrow must refuse once now
// reaches expiry.
func verifyExpiry(s attest.Signed, now time.Time) error {
	if now.Unix() >= s.Attestation.Expiry {
		return ErrExpired
	}
	return nil
}
