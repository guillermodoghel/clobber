package main

import (
	"context"
	"errors"
	"testing"

	"github.com/clobberhq/clobber/solada"
	"github.com/clobberhq/clobber/solada/attest"
	"github.com/clobberhq/clobber/solada/swap"
)

// fakeEscrow implements escrow.Escrow with only Balance wired: everything
// escrowReader touches, and nothing else this test needs.
type fakeEscrow struct {
	balance int64
	err     error
}

func (f *fakeEscrow) Fund(context.Context, int64) (string, error) {
	return "", errors.New("fakeEscrow: Fund not used in this test")
}
func (f *fakeEscrow) Payout(context.Context, attest.Signed) (string, error) {
	return "", errors.New("fakeEscrow: Payout not used in this test")
}
func (f *fakeEscrow) IsRedeemed(context.Context, string) (bool, error) {
	return false, errors.New("fakeEscrow: IsRedeemed not used in this test")
}
func (f *fakeEscrow) Balance(context.Context) (int64, error) {
	return f.balance, f.err
}

// TestEscrowReaderConvertsSolanaLamportsAtTheirOwnScale guards a real bug: the
// Solana escrow client (onchain/solana-escrow/client) returns raw lamports
// (scale 9), not solada.ScaleSOL (3), which is solada's own reduced demo
// scale that only the Solana watcher pre-converts to. Converting at
// set.Scale instead of lamports' own scale once read a 0.428 SOL escrow
// balance as 428,000 SOL, six orders of magnitude high.
func TestEscrowReaderConvertsSolanaLamportsAtTheirOwnScale(t *testing.T) {
	set := swap.ChainSet{
		Chain:      solada.ChainSolana,
		Scale:      solada.ScaleSOL,
		PayoutMode: swap.PayoutModeEscrow,
		Escrow:     &fakeEscrow{balance: 428_000_000}, // lamports: 0.428 SOL
	}
	read := escrowReader(set, solada.ScaleSOL)
	if read == nil {
		t.Fatal("escrowReader returned nil for a wired escrow client")
	}
	got, err := read(context.Background())
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if got != 428 {
		t.Errorf("escrow minor = %d, want 428 (0.428 SOL at scale 3)", got)
	}
}

// TestEscrowReaderConvertsCardanoLovelaceAtItsOwnScale is the case that
// looked correct before the Solana fix and stays correct after it: lovelace
// is exactly solada.ScaleADA, so the conversion is an identity.
func TestEscrowReaderConvertsCardanoLovelaceAtItsOwnScale(t *testing.T) {
	set := swap.ChainSet{
		Chain:      solada.ChainCardano,
		Scale:      solada.ScaleADA,
		PayoutMode: swap.PayoutModeEscrow,
		Escrow:     &fakeEscrow{balance: 197_983_951}, // lovelace
	}
	read := escrowReader(set, solada.ScaleADA)
	if read == nil {
		t.Fatal("escrowReader returned nil for a wired escrow client")
	}
	got, err := read(context.Background())
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if got != 197_983_951 {
		t.Errorf("escrow minor = %d, want 197983951", got)
	}
}

func TestEscrowReaderIsNilOutsideEscrowMode(t *testing.T) {
	set := swap.ChainSet{
		Chain:  solada.ChainSolana,
		Scale:  solada.ScaleSOL,
		Escrow: &fakeEscrow{balance: 1},
		// PayoutMode left at its custodial default.
	}
	if read := escrowReader(set, solada.ScaleSOL); read != nil {
		t.Error("escrowReader must be nil outside escrow payout mode")
	}
}

func TestEscrowReaderIsNilWithoutAnEscrowClient(t *testing.T) {
	set := swap.ChainSet{
		Chain:      solada.ChainSolana,
		Scale:      solada.ScaleSOL,
		PayoutMode: swap.PayoutModeEscrow,
		// Escrow left nil.
	}
	if read := escrowReader(set, solada.ScaleSOL); read != nil {
		t.Error("escrowReader must be nil with no escrow client wired")
	}
}

func TestEscrowReaderPropagatesABalanceReadError(t *testing.T) {
	set := swap.ChainSet{
		Chain:      solada.ChainSolana,
		Scale:      solada.ScaleSOL,
		PayoutMode: swap.PayoutModeEscrow,
		Escrow:     &fakeEscrow{err: errors.New("devnet said no")},
	}
	read := escrowReader(set, solada.ScaleSOL)
	if read == nil {
		t.Fatal("escrowReader returned nil for a wired escrow client")
	}
	if _, err := read(context.Background()); err == nil {
		t.Error("a failed balance read must propagate the error")
	}
}
