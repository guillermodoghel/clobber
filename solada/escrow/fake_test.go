package escrow_test

import (
	"bytes"
	"context"
	"errors"
	"testing"
	"time"

	"github.com/clobberhq/clobber/solada/attest"
	"github.com/clobberhq/clobber/solada/escrow"
)

// fixedFake builds a Solana escrow whose clock is pinned to base, funded with
// balance, trusting kp. It returns the fake, the trusting config and a context.
func fixedFake(t *testing.T, pub []byte, balance int64) (*escrow.Fake, escrow.Config, context.Context) {
	t.Helper()
	cfg := escrow.Config{Chain: attest.ChainSolana, CellPub: pub}
	f := escrow.NewFake(cfg)
	f.SetNow(func() time.Time { return base })
	ctx := context.Background()
	if balance > 0 {
		if _, err := f.Fund(ctx, balance); err != nil {
			t.Fatalf("funding: %v", err)
		}
	}
	return f, cfg, ctx
}

func TestFundAddsToBalance(t *testing.T) {
	pub, _ := mustKey(t)
	f, _, ctx := fixedFake(t, pub, 0)

	if bal, err := f.Balance(ctx); err != nil || bal != 0 {
		t.Fatalf("a fresh escrow has balance %d, %v", bal, err)
	}
	if _, err := f.Fund(ctx, 700); err != nil {
		t.Fatal(err)
	}
	if _, err := f.Fund(ctx, 300); err != nil {
		t.Fatal(err)
	}
	if bal, err := f.Balance(ctx); err != nil || bal != 1_000 {
		t.Fatalf("after two funds the balance is %d, want 1000: %v", bal, err)
	}
	if f.FundCalls != 2 {
		t.Fatalf("FundCalls is %d, want 2", f.FundCalls)
	}
}

func TestFundRejectsANonPositiveAmount(t *testing.T) {
	pub, _ := mustKey(t)
	f, _, ctx := fixedFake(t, pub, 0)
	for _, amt := range []int64{0, -5} {
		if _, err := f.Fund(ctx, amt); !errors.Is(err, escrow.ErrBadAmount) {
			t.Fatalf("Fund(%d) gave %v, want ErrBadAmount", amt, err)
		}
	}
	if bal, _ := f.Balance(ctx); bal != 0 {
		t.Fatalf("a refused fund moved the balance to %d", bal)
	}
}

func TestPayoutAcceptsAValidNeverSeenAttestation(t *testing.T) {
	pub, kp := mustKey(t)
	f, cfg, ctx := fixedFake(t, pub, 1_000)

	a := sample(attest.ChainSolana, "sw_1", 400, base.Unix()+3600)
	s := mustSign(t, kp, a)

	tx, err := f.Payout(ctx, s)
	if err != nil {
		t.Fatalf("a valid attestation was refused: %v", err)
	}
	if tx == "" {
		t.Fatal("a successful payout returned no txID")
	}
	if bal, _ := f.Balance(ctx); bal != 600 {
		t.Fatalf("balance after a 400 payout is %d, want 600", bal)
	}
	redeemed, err := f.IsRedeemed(ctx, "sw_1")
	if err != nil || !redeemed {
		t.Fatalf("the swap is not marked redeemed: %v, %v", redeemed, err)
	}
	rec, ok := f.Redeemed("sw_1")
	if !ok || rec.TxID != tx || rec.AmountMinor != 400 || rec.SettleSeq != a.SettleSeq {
		t.Fatalf("redemption record is %+v", rec)
	}
	if !bytes.Equal(rec.Recipient, a.Recipient) {
		t.Fatalf("redemption recipient is %x, want %x", rec.Recipient, a.Recipient)
	}
	_ = cfg
}

func TestPayoutRejectsABadSignature(t *testing.T) {
	pub, kp := mustKey(t)
	f, _, ctx := fixedFake(t, pub, 1_000)

	s := mustSign(t, kp, sample(attest.ChainSolana, "sw_1", 400, base.Unix()+3600))
	s.Sig[0] ^= 0xFF

	if _, err := f.Payout(ctx, s); !errors.Is(err, attest.ErrBadSignature) {
		t.Fatalf("a tampered signature was accepted: %v", err)
	}
	assertUntouched(t, f, ctx, "sw_1")
}

func TestPayoutRejectsAnUntrustedKey(t *testing.T) {
	pub, _ := mustKey(t)
	_, other := mustKey(t)
	f, _, ctx := fixedFake(t, pub, 1_000)

	// A self-consistent signature, but from a key the escrow does not trust.
	s := mustSign(t, other, sample(attest.ChainSolana, "sw_1", 400, base.Unix()+3600))
	if _, err := f.Payout(ctx, s); !errors.Is(err, escrow.ErrUntrustedKey) {
		t.Fatalf("an attestation signed by another key was accepted: %v", err)
	}
	assertUntouched(t, f, ctx, "sw_1")
}

func TestPayoutRejectsTheWrongChain(t *testing.T) {
	pub, kp := mustKey(t)
	f, _, ctx := fixedFake(t, pub, 1_000)

	// A Cardano attestation submitted to a Solana escrow.
	s := mustSign(t, kp, sample(attest.ChainCardano, "sw_1", 400, base.Unix()+3600))
	if _, err := f.Payout(ctx, s); !errors.Is(err, escrow.ErrWrongChain) {
		t.Fatalf("a wrong-chain attestation was accepted: %v", err)
	}
	assertUntouched(t, f, ctx, "sw_1")
}

func TestPayoutRejectsAnExpiredAttestation(t *testing.T) {
	pub, kp := mustKey(t)
	f, _, ctx := fixedFake(t, pub, 1_000)

	s := mustSign(t, kp, sample(attest.ChainSolana, "sw_1", 400, base.Unix()-1))
	if _, err := f.Payout(ctx, s); !errors.Is(err, escrow.ErrExpired) {
		t.Fatalf("an expired attestation was accepted: %v", err)
	}
	assertUntouched(t, f, ctx, "sw_1")
}

func TestPayoutRejectsAnAmountOverBalance(t *testing.T) {
	pub, kp := mustKey(t)
	f, _, ctx := fixedFake(t, pub, 300)

	s := mustSign(t, kp, sample(attest.ChainSolana, "sw_1", 400, base.Unix()+3600))
	if _, err := f.Payout(ctx, s); !errors.Is(err, escrow.ErrInsufficientBalance) {
		t.Fatalf("a payout over the balance was accepted: %v", err)
	}
	assertUntouched(t, f, ctx, "sw_1")
	if bal, _ := f.Balance(ctx); bal != 300 {
		t.Fatalf("a refused payout moved the balance to %d", bal)
	}
}

// TestPayoutRefusesAReplayAndNeverPaysTwice is the anti-replay heart of the
// fake: the same swap_id pays exactly once, the second submission is refused
// with ErrRedeemed, the balance moves once, and the call is counted twice so a
// caller can prove the refusal happened without a second transfer.
func TestPayoutRefusesAReplayAndNeverPaysTwice(t *testing.T) {
	pub, kp := mustKey(t)
	f, _, ctx := fixedFake(t, pub, 1_000)

	s := mustSign(t, kp, sample(attest.ChainSolana, "sw_1", 400, base.Unix()+3600))

	first, err := f.Payout(ctx, s)
	if err != nil {
		t.Fatalf("first payout: %v", err)
	}
	if _, err := f.Payout(ctx, s); !errors.Is(err, escrow.ErrRedeemed) {
		t.Fatalf("a replay was accepted: %v", err)
	}
	if bal, _ := f.Balance(ctx); bal != 600 {
		t.Fatalf("the replay moved the balance to %d, want 600 (one payout)", bal)
	}
	if n := f.PayoutCalls["sw_1"]; n != 2 {
		t.Fatalf("PayoutCalls is %d, want 2 (one paid, one refused)", n)
	}
	// The first txID is still recoverable, which is how a client that resubmits
	// learns the payout already happened instead of paying again.
	if rec, ok := f.Redeemed("sw_1"); !ok || rec.TxID != first {
		t.Fatalf("the redemption no longer records the first txID %q: %+v", first, rec)
	}
}

// assertUntouched proves a refused payout changed nothing: the swap is not
// redeemed and left no record.
func assertUntouched(t *testing.T, f *escrow.Fake, ctx context.Context, swapID string) {
	t.Helper()
	if redeemed, err := f.IsRedeemed(ctx, swapID); err != nil || redeemed {
		t.Fatalf("a refused payout marked %s redeemed: %v, %v", swapID, redeemed, err)
	}
	if _, ok := f.Redeemed(swapID); ok {
		t.Fatalf("a refused payout left a redemption record for %s", swapID)
	}
}
