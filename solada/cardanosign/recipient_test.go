package cardanosign

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"testing"
)

func TestRecipientBytesFromEnterpriseAddress(t *testing.T) {
	pub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	addr, err := EnterpriseAddress(pub, NetworkPreprod)
	if err != nil {
		t.Fatalf("EnterpriseAddress: %v", err)
	}
	got, err := RecipientBytes(addr)
	if err != nil {
		t.Fatalf("RecipientBytes: %v", err)
	}
	if len(got) != 1+keyHashSize {
		t.Fatalf("recipient is %d bytes, want the %d of a CIP-19 enterprise address", len(got), 1+keyHashSize)
	}
	// The sidecar and the validator require the testnet enterprise header 0x60.
	if got[0] != 0x60 {
		t.Errorf("recipient header is 0x%02x, want 0x60 (enterprise, testnet)", got[0])
	}
	hash, err := KeyHash(pub)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got[1:], hash) {
		t.Error("recipient key hash does not match the address's payment key")
	}
}

func TestRecipientBytesDropsTheStakePartOfABaseAddress(t *testing.T) {
	payHash := bytesOfLen(t, keyHashSize, 0x11)
	stakeHash := bytesOfLen(t, keyHashSize, 0x22)
	raw := append([]byte{0x00}, payHash...) // type 0 base, testnet: payment key + stake key
	raw = append(raw, stakeHash...)
	addr, err := bech32Encode("addr_test", raw)
	if err != nil {
		t.Fatalf("bech32Encode base address: %v", err)
	}
	got, err := RecipientBytes(addr)
	if err != nil {
		t.Fatalf("RecipientBytes on a base address: %v", err)
	}
	want := append([]byte{0x60}, payHash...)
	if !bytes.Equal(got, want) {
		t.Errorf("recipient = %x, want the enterprise form %x that keeps only the payment key", got, want)
	}
}

func TestRecipientBytesRefusesAScriptAddress(t *testing.T) {
	scriptHash := bytesOfLen(t, keyHashSize, 0x33)
	raw := append([]byte{0x70}, scriptHash...) // type 7 enterprise script, testnet
	addr, err := bech32Encode("addr_test", raw)
	if err != nil {
		t.Fatalf("bech32Encode script address: %v", err)
	}
	if _, err := RecipientBytes(addr); !errors.Is(err, ErrScriptAddress) {
		t.Errorf("a script payment credential must be refused with ErrScriptAddress, got %v", err)
	}
}

func TestRecipientBytesRefusesMalformedAndRewardAddresses(t *testing.T) {
	if _, err := RecipientBytes("not-a-cardano-address"); err == nil {
		t.Error("a non-bech32 string must be refused")
	}
	// A reward (stake) address, header type 14, has no payment part.
	raw := append([]byte{0xe0}, bytesOfLen(t, keyHashSize, 0x44)...)
	addr, err := bech32Encode("stake_test", raw)
	if err != nil {
		t.Fatalf("bech32Encode reward address: %v", err)
	}
	if _, err := RecipientBytes(addr); err == nil {
		t.Error("a reward address has no payment credential and must be refused")
	}
}

func bytesOfLen(t *testing.T, n int, fill byte) []byte {
	t.Helper()
	b := make([]byte, n)
	for i := range b {
		b[i] = fill
	}
	return b
}
