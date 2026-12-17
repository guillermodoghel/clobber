package solana

import (
	"bytes"
	"testing"

	solanago "github.com/gagliardetto/solana-go"
)

func TestRecipientBytesDecodesTheBase58Pubkey(t *testing.T) {
	pub := solanago.NewWallet().PublicKey()
	got, err := RecipientBytes(pub.String())
	if err != nil {
		t.Fatalf("RecipientBytes: %v", err)
	}
	if len(got) != 32 {
		t.Fatalf("recipient is %d bytes, want the 32 of a pubkey", len(got))
	}
	if !bytes.Equal(got, pub.Bytes()) {
		t.Errorf("recipient bytes do not round-trip the pubkey")
	}
}

func TestRecipientBytesTrimsAndRefusesGarbage(t *testing.T) {
	pub := solanago.NewWallet().PublicKey()
	got, err := RecipientBytes("  " + pub.String() + "\n")
	if err != nil {
		t.Fatalf("RecipientBytes with surrounding space: %v", err)
	}
	if !bytes.Equal(got, pub.Bytes()) {
		t.Errorf("recipient bytes do not round-trip after trimming")
	}
	if _, err := RecipientBytes("not-a-base58-address!!"); err == nil {
		t.Error("a malformed address must be refused, not truncated to nobody")
	}
	if _, err := RecipientBytes(""); err == nil {
		t.Error("an empty address must be refused")
	}
}
