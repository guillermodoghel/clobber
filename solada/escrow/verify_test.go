package escrow_test

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"testing"
	"time"

	"github.com/clobberhq/clobber/solada/attest"
	"github.com/clobberhq/clobber/solada/escrow"
)

// base is a fixed wall clock the tests measure expiry against, so nothing here
// depends on the real time of day.
var base = time.Unix(1_000_000, 0)

// mustKey makes an ed25519 key pair and returns the public key plus the attest
// signer over its private half.
func mustKey(t *testing.T) (ed25519.PublicKey, *attest.KeyPair) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	kp, err := attest.NewKeyPair(priv)
	if err != nil {
		t.Fatal(err)
	}
	return pub, kp
}

// sample is a well-formed attestation on chain, paying amount, expiring at
// expiry. The tests vary only the fields they are about.
func sample(chain attest.Chain, swapID string, amount uint64, expiry int64) attest.Attestation {
	return attest.Attestation{
		CellID:      "sandbox-1",
		Market:      "SOL-ADA",
		SwapID:      swapID,
		Chain:       chain,
		Recipient:   []byte{0x01, 0x02, 0x03, 0x04},
		Currency:    "SOL",
		AmountMinor: amount,
		SettleSeq:   42,
		IssuedAt:    base.Unix(),
		Expiry:      expiry,
	}
}

func mustSign(t *testing.T, kp *attest.KeyPair, a attest.Attestation) attest.Signed {
	t.Helper()
	s, err := kp.Sign(a)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestVerifyAcceptsAWellFormedAttestation(t *testing.T) {
	pub, kp := mustKey(t)
	cfg := escrow.Config{Chain: attest.ChainSolana, CellPub: pub}
	s := mustSign(t, kp, sample(attest.ChainSolana, "sw_1", 100, base.Unix()+3600))
	if err := escrow.Verify(cfg, s, base); err != nil {
		t.Fatalf("a well formed attestation was refused: %v", err)
	}
}

func TestVerifyRejectsATamperedSignature(t *testing.T) {
	pub, kp := mustKey(t)
	cfg := escrow.Config{Chain: attest.ChainSolana, CellPub: pub}
	s := mustSign(t, kp, sample(attest.ChainSolana, "sw_1", 100, base.Unix()+3600))
	s.Sig[0] ^= 0xFF
	if err := escrow.Verify(cfg, s, base); err != attest.ErrBadSignature {
		t.Fatalf("a flipped signature bit verified: %v", err)
	}
}

func TestVerifyRejectsAnUntrustedKey(t *testing.T) {
	pub, _ := mustKey(t)
	_, other := mustKey(t)
	cfg := escrow.Config{Chain: attest.ChainSolana, CellPub: pub}
	// Signed by another key: self-consistent, but not the key the escrow trusts.
	s := mustSign(t, other, sample(attest.ChainSolana, "sw_1", 100, base.Unix()+3600))
	if err := escrow.Verify(cfg, s, base); err != escrow.ErrUntrustedKey {
		t.Fatalf("an attestation signed by another key was accepted: %v", err)
	}
}

func TestVerifyRejectsTheWrongChain(t *testing.T) {
	pub, kp := mustKey(t)
	cfg := escrow.Config{Chain: attest.ChainSolana, CellPub: pub}
	s := mustSign(t, kp, sample(attest.ChainCardano, "sw_1", 100, base.Unix()+3600))
	if err := escrow.Verify(cfg, s, base); err != escrow.ErrWrongChain {
		t.Fatalf("a Cardano attestation was accepted by a Solana escrow: %v", err)
	}
}

func TestVerifyRejectsAnExpiredAttestation(t *testing.T) {
	pub, kp := mustKey(t)
	cfg := escrow.Config{Chain: attest.ChainSolana, CellPub: pub}

	// now strictly before expiry passes.
	live := mustSign(t, kp, sample(attest.ChainSolana, "sw_live", 100, base.Unix()+1))
	if err := escrow.Verify(cfg, live, base); err != nil {
		t.Fatalf("an unexpired attestation was refused: %v", err)
	}
	// now == expiry is expired: the spec refuses once now reaches expiry.
	atExpiry := mustSign(t, kp, sample(attest.ChainSolana, "sw_edge", 100, base.Unix()))
	if err := escrow.Verify(cfg, atExpiry, base); err != escrow.ErrExpired {
		t.Fatalf("now == expiry should be expired, got: %v", err)
	}
	// now past expiry is expired.
	dead := mustSign(t, kp, sample(attest.ChainSolana, "sw_dead", 100, base.Unix()-1))
	if err := escrow.Verify(cfg, dead, base); err != escrow.ErrExpired {
		t.Fatalf("an expired attestation was accepted: %v", err)
	}
}

// TestVerifyIgnoresTheRedeemedSet pins the split: Verify is off-chain only, so
// it cannot and must not consider whether a swap_id was already paid. That
// check belongs to the contract (the Fake and the real escrows), reached
// through Payout and IsRedeemed. Verify on the same bytes stays a clean accept.
func TestVerifyIgnoresTheRedeemedSet(t *testing.T) {
	pub, kp := mustKey(t)
	cfg := escrow.Config{Chain: attest.ChainSolana, CellPub: pub}
	s := mustSign(t, kp, sample(attest.ChainSolana, "sw_1", 100, base.Unix()+3600))

	f := escrow.NewFake(cfg)
	f.SetNow(func() time.Time { return base })
	ctx := context.Background()
	if _, err := f.Fund(ctx, 1_000); err != nil {
		t.Fatal(err)
	}
	if _, err := f.Payout(ctx, s); err != nil {
		t.Fatalf("first payout: %v", err)
	}
	// The contract now refuses a replay, but the off-chain Verify still passes:
	// it never looked at the redeemed set.
	if err := escrow.Verify(cfg, s, base); err != nil {
		t.Fatalf("Verify must not consult the redeemed set, got: %v", err)
	}
	if _, err := f.Payout(ctx, s); !errors.Is(err, escrow.ErrRedeemed) {
		t.Fatalf("the contract must refuse a replay: %v", err)
	}
}
