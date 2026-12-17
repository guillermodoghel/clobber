package swap

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/clobberhq/clobber/solada"
	"github.com/clobberhq/clobber/solada/attest"
	"github.com/clobberhq/clobber/solada/escrow"
)

// PayoutMode selects how a chain's payouts leave the daemon: the rungs of the
// custody ladder from docs/solada-noncustodial-plan.md. The default is v0
// custodial, so a corridor that names nothing behaves byte for byte as it did
// before v2.
type PayoutMode string

const (
	// PayoutModeCustodial is v0: the executor signs and sends a raw transfer from
	// the vault key soladad holds. The default, and the only mode before v2.
	PayoutModeCustodial PayoutMode = "custodial"
	// PayoutModeEscrow is v2 non-custodial: soladad requests a cell-signed
	// attestation and submits it to the on-chain escrow, which verifies it and
	// releases the funds. soladad holds no key that can move value on its own; it
	// relays attestations it cannot forge. Needs an Escrow per chain and an
	// AttestationClient wired.
	PayoutModeEscrow PayoutMode = "escrow"
	// PayoutModeMultisig is v1, the middle rung: sign a payout against an M-of-N
	// vault. It is a documented seam, not built in P6: the resolvePayoutMode
	// switch refuses it with a clear message so the rung has its place without the
	// multisig signer existing yet.
	PayoutModeMultisig PayoutMode = "multisig"
)

// resolvePayoutMode returns the effective mode for a chain set, defaulting an
// empty one to custodial, and the error that refuses a mode this build cannot
// serve. It is called once per chain at New, so a misconfiguration fails at
// startup rather than after a deposit is already taken. It is the single
// PayoutMode switch: the multisig rung lives here as a not-implemented stub.
func resolvePayoutMode(chain solada.Chain, set ChainSet) (PayoutMode, error) {
	mode := set.PayoutMode
	if mode == "" {
		mode = PayoutModeCustodial
	}
	switch mode {
	case PayoutModeCustodial:
		return mode, nil
	case PayoutModeEscrow:
		if set.Escrow == nil {
			return "", fmt.Errorf("swap: chain %s is in escrow payout mode but has no escrow client wired", chain)
		}
		return mode, nil
	case PayoutModeMultisig:
		// The middle rung of the ladder: a seam, not a build. v1 multisig signing
		// is future work; until it lands, selecting it is refused so the choice is
		// visible and no funds move through a half-built path.
		return "", fmt.Errorf("swap: chain %s payout mode %q is not implemented: v1 multisig signing is a documented seam, use %q or %q",
			chain, mode, PayoutModeCustodial, PayoutModeEscrow)
	default:
		return "", fmt.Errorf("swap: chain %s has unknown payout mode %q, want %q, %q or %q",
			chain, mode, PayoutModeCustodial, PayoutModeEscrow, PayoutModeMultisig)
	}
}

// AttestationRequest is what soladad asks the cell signer (P5) to attest: the
// facts the escrow will verify a signature over, plus the handful the cell needs
// to CONFIRM the fill behind the payout in its own record before it signs.
//
// The simplified P5 endpoint resolves the fill from the order: Tenant, Order and
// Account scope and identify the execution the cell attests, and are never part
// of the signed bytes. From that fill the cell derives the market and the
// settle_seq itself, so soladad no longer sends either (Market and SettleSeq are
// still carried here for tests and logging; the HTTP wire drops them). The rest
// (SwapID, Chain, Recipient, Currency, AmountMinor, TTL) become the attestation.
// Amounts are in the CHAIN's minor units (lamports, lovelace), the same as the
// escrow expects, not the Clobber currency scale.
type AttestationRequest struct {
	Tenant      string        // the tenant the fill belongs to; scopes the cell's confirmation, never signed
	Order       string        // the Clobber order whose fill this settles; the cell resolves the fill from it
	Account     string        // the Clobber account that filled; narrows the confirmation, never signed
	SwapID      string        // the swap being paid; the escrow's redemption nonce
	Chain       attest.Chain  // the settlement chain wire value the escrow enforces
	Recipient   []byte        // the destination, as the chain natively encodes it
	Currency    string        // the Clobber currency paid, for the audit trail
	AmountMinor uint64        // the payout in the CHAIN's minor units
	Market      string        // advisory: the pair market symbol; the cell derives the signed value from the fill
	SettleSeq   uint64        // advisory: the fill seq; the cell derives the signed value from the fill
	TTL         time.Duration // how long the attestation should stay valid; the signer stamps issued_at and expiry from it
}

// AttestationClient is soladad's view of the P5 cell signer: it asks for a
// signed attestation and gets one back, or an error if the signer will not sign
// (a fill it cannot confirm, an admin auth failure). soladad never holds the
// cell key; it relays what this returns. The package mocks it in tests and ships
// a thin HTTP implementation (NewHTTPAttestationClient) against clobberd's admin
// listener; the orchestrator wires either. The request and response JSON of the
// real client is reconciled with P5 at merge, and lives only in attestclient.go
// so that reconciliation touches one small file.
type AttestationClient interface {
	Attest(ctx context.Context, req AttestationRequest) (attest.Signed, error)
}

// finishPayoutEscrow is the v2 payout: after the debit finishPayout already
// took, it requests a cell-signed attestation and submits it to the chain's
// escrow, which verifies and releases. The debit-first ordering, the global
// payout semaphore, the settle_seq anchor and the Status/unresolved-retry
// discipline of the raw path all stay; the escrow's redeemed set replaces the
// executor's Status as the authoritative "did this already happen" oracle.
func (o *Orchestrator) finishPayoutEscrow(ctx context.Context, sw Swap, set ChainSet) error {
	// 1. Idempotency: the escrow pays at most once per swap_id on chain, so a
	//    resumed daemon asks whether this swap was already redeemed before it
	//    re-attests or resubmits. A crash between escrow.Payout landing and
	//    journaling its txID comes back here and finds the truth on chain.
	done, err := set.Escrow.IsRedeemed(ctx, sw.ID)
	if err != nil {
		return err
	}
	if done {
		return o.escrowRedeemed(sw, set)
	}

	// 2. Retry grace: a previous submit that did not resolve is given room before
	//    another attestation and another chain transaction go out, exactly as the
	//    raw path waits out an unknown send. Status is the escrow's IsRedeemed
	//    above, asked every pass in the meantime.
	if !sw.PayoutSentAt.IsZero() && o.cfg.Now().Sub(sw.PayoutSentAt) < o.cfg.PayoutRetryGrace {
		return nil
	}

	// 3. Journal the attempt before making it: a crash mid-submit must come back
	//    knowing an attestation may already have been redeemed on chain.
	sw.PayoutSentAt = o.cfg.Now()
	sw.PayoutAttempts++
	if err := o.put(sw); err != nil {
		return err
	}

	txID, err := o.payViaEscrow(ctx, sw, set)
	if err != nil {
		switch {
		case errors.Is(err, escrow.ErrRedeemed):
			// Raced or replayed: the escrow says this swap_id is already paid.
			// Same outcome as IsRedeemed being true: recover and finish, never
			// pay twice.
			return o.escrowRedeemed(sw, set)
		case unresolved(err):
			// Not a failure, an unfinished question: the submit may still land.
			// The swap stays in paying and the next pass asks IsRedeemed again.
			o.cfg.Log.Info("escrow payout unresolved, waiting it out",
				"swap", sw.ID, "chain", sw.PayoutChain, "err", err)
			return nil
		case escrowHardFault(err) || permanent(err):
			// A signature that does not verify, an attestation for the wrong
			// chain, an amount the escrow calls impossible, or an admin refusal
			// from the signer: none get better by retrying.
			return o.escrowFault(ctx, sw, err)
		default:
			// Transient: the escrow is not yet funded, the signer is briefly
			// unreachable, or a clock slipped. Surface it and try again next
			// pass, gated by the retry grace.
			return err
		}
	}

	// Success: the escrow verified the attestation and released the funds. Treat
	// the escrow's txID like any payout txID.
	sw.PayoutTxID = txID
	sw.PayoutState = solada.PayoutFinal
	sw.State = StateDone
	return o.put(sw)
}

// payViaEscrow does the three steps the spec pins, all under the global payout
// semaphore so an expensive chain client never runs twice at once: (a) the
// settle_seq anchor is already on the swap, (b) ask the cell signer for a signed
// attestation, (c) submit it to the escrow, which verifies and releases. It
// returns the escrow's txID or the escrow's own error, unwrapped, so the caller
// can branch on ErrRedeemed, the hard faults and unresolved.
func (o *Orchestrator) payViaEscrow(ctx context.Context, sw Swap, set ChainSet) (string, error) {
	select {
	case o.payoutSem <- struct{}{}:
	case <-ctx.Done():
		return "", ctx.Err()
	}
	defer func() { <-o.payoutSem }()

	wireChain, err := attestChain(sw.PayoutChain)
	if err != nil {
		return "", err
	}
	recipient, err := o.recipientBytes(set, sw.ToAddress)
	if err != nil {
		return "", fmt.Errorf("encoding recipient %q for %s: %w", sw.ToAddress, sw.PayoutChain, err)
	}
	// The escrow contract pays in the chain's NATIVE on-chain unit (lamports on
	// Solana, lovelace on Cardano), and the cell signs that amount. PayoutChainMinor
	// is in the corridor's chain-minor units, which mirror the Clobber currency
	// (SOL scale 3, ADA scale 6), so it must be bridged to the native scale first.
	// The custodial executor does this bridge internally; the escrow path signs the
	// amount, so it bridges here.
	onchainAmount, err := escrowOnchainMinor(sw.PayoutChain, sw.PayoutChainMinor, set.Scale)
	if err != nil {
		return "", err
	}
	signed, err := o.cfg.Attestor.Attest(ctx, AttestationRequest{
		Tenant:      o.cfg.Tenant,
		Order:       sw.OrderID,
		Account:     sw.Account,
		SwapID:      sw.ID,
		Chain:       wireChain,
		Recipient:   recipient,
		Currency:    sw.PayoutCurrency,
		AmountMinor: onchainAmount,
		Market:      o.cfg.Market.Symbol,
		SettleSeq:   sw.SettleSeq,
		TTL:         o.cfg.AttestationTTL,
	})
	if err != nil {
		return "", fmt.Errorf("requesting attestation for swap %s: %w", sw.ID, err)
	}
	txID, err := set.Escrow.Payout(ctx, signed)
	if err != nil {
		return "", err
	}
	if o.cfg.Events != nil {
		o.cfg.Events.PayoutSent(sw.PayoutChain)
	}
	return txID, nil
}

// escrowRedeemed finishes a swap the escrow has already paid: the payout
// happened, so the swap is done. It recovers the on-chain txID when the escrow
// client can surface it (the fake and, at integration, the real clients), and
// keeps whatever txID an earlier attempt journaled otherwise.
func (o *Orchestrator) escrowRedeemed(sw Swap, set ChainSet) error {
	if lookup, ok := set.Escrow.(redemptionLookup); ok {
		if r, found := lookup.Redeemed(sw.ID); found && r.TxID != "" {
			sw.PayoutTxID = r.TxID
		}
	}
	sw.PayoutState = solada.PayoutFinal
	sw.State = StateDone
	return o.put(sw)
}

// escrowFault handles an escrow rejection that will not get better by being
// retried. The payout cannot be delivered, so the debit is reversed (the balance
// stays credited and visible, exactly as an on-chain payout failure leaves it)
// and the swap fails with the reason. It surfaces as a fault, never as a silent
// success.
func (o *Orchestrator) escrowFault(ctx context.Context, sw Swap, cause error) error {
	if err := o.reverseDebit(ctx, &sw); err != nil {
		return err
	}
	return o.fail(sw, "escrow refused the payout: "+cause.Error())
}

// reverseDebit puts back the payout debit a swap can no longer deliver, so the
// balance stays credited and visible. It is a no-op on an undebited swap and
// carries a distinct idempotency key so a reversal is never confused with the
// debit and a retry after a crash cannot double-credit.
func (o *Orchestrator) reverseDebit(ctx context.Context, sw *Swap) error {
	if !sw.Debited {
		return nil
	}
	scale := o.scaleOf(sw.PayoutCurrency)
	if _, err := o.cfg.Admin.Credit(ctx, sw.Account, sw.PayoutCurrency, sw.PayoutMinor, scale,
		"solada payout reversal "+sw.WithdrawalID, sw.WithdrawalID+"-reversal"); err != nil {
		return err
	}
	sw.Debited = false
	return nil
}

// escrowHardFault reports whether an escrow rejection is permanent: the
// attestation is structurally wrong or names the wrong chain, so re-requesting
// and resubmitting it would only be refused again. ErrRedeemed (anti-replay) is
// handled before this, and an unresolved-style ambiguity is a retry, not a
// fault, so neither is listed here.
func escrowHardFault(err error) bool {
	return errors.Is(err, attest.ErrBadSignature) ||
		errors.Is(err, escrow.ErrUntrustedKey) ||
		errors.Is(err, escrow.ErrWrongChain) ||
		errors.Is(err, escrow.ErrBadAmount)
}

// attestChain maps a corridor chain onto the attestation's one-byte wire value,
// the constant the escrow compares against its own chain.
func attestChain(c solada.Chain) (attest.Chain, error) {
	switch c {
	case solada.ChainSolana:
		return attest.ChainSolana, nil
	case solada.ChainCardano:
		return attest.ChainCardano, nil
	default:
		return 0, fmt.Errorf("swap: no attestation chain wire value for %s", c)
	}
}

// recipientEncoder is an optional capability a chain's escrow client (or its
// executor) may advertise: turning a payout address string into the raw bytes
// the chain natively encodes it as (a base58-decoded pubkey on Solana, the
// address bytes on Cardano), which is what the attestation's recipient field and
// the on-chain verifier compare. It is the seam the real P3/P4 clients fill at
// integration.
type recipientEncoder interface {
	RecipientBytes(addr string) ([]byte, error)
}

// recipientBytes turns a payout address into the recipient bytes the attestation
// carries. It prefers a chain client that advertises the encoding and otherwise
// falls back to the address's raw UTF-8 bytes, which round-trips cleanly through
// the in-memory fake escrow that P6 tests against; real chain-native decoding is
// the recipientEncoder seam above.
func (o *Orchestrator) recipientBytes(set ChainSet, addr string) ([]byte, error) {
	if enc, ok := set.Escrow.(recipientEncoder); ok {
		return enc.RecipientBytes(addr)
	}
	if enc, ok := set.Executor.(recipientEncoder); ok {
		return enc.RecipientBytes(addr)
	}
	return []byte(addr), nil
}

// redemptionLookup is the optional read that recovers a paid swap's txID after a
// crash: the escrow.Fake exposes it, and a real P3/P4 client can too, by reading
// the redeemed PDA or state token. Without it a recovered payout keeps whatever
// txID an earlier attempt journaled.
type redemptionLookup interface {
	Redeemed(swapID string) (escrow.Redemption, bool)
}

// escrowOnchainMinor bridges a payout from the corridor's chain-minor units
// (set.Scale, mirroring the Clobber currency: SOL scale 3, ADA scale 6) to the
// chain's NATIVE on-chain unit the escrow releases: lamports (scale 9) on
// Solana, lovelace (scale 6) on Cardano. It exists because ChainSet.Scale is
// the currency scale, not the on-chain scale, and the escrow (unlike the
// custodial executor) pays exactly the amount the cell signed.
func escrowOnchainMinor(chain solada.Chain, chainMinor int64, srcScale uint8) (uint64, error) {
	var nativeScale uint8
	switch chain {
	case solada.ChainSolana:
		nativeScale = 9
	case solada.ChainCardano:
		nativeScale = 6
	default:
		return 0, fmt.Errorf("no native on-chain scale for %s", chain)
	}
	v, err := ToChainMinor(chainMinor, srcScale, nativeScale)
	if err != nil {
		return 0, err
	}
	if v <= 0 {
		return 0, fmt.Errorf("payout is below one native minor unit on %s", chain)
	}
	return uint64(v), nil
}
