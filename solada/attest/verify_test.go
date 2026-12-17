package attest

import (
	"crypto/ed25519"
	"encoding/hex"
	"errors"
	"testing"
)

// seedHex is the fixed ed25519 seed used across the tests and to sign every
// vector. It is TESTNET reference material and deliberately committed: the
// vectors must be reproducible by anyone, so the key is public on purpose. It
// is never a mainnet or production cell key.
const seedHex = "0102030405060708090a0b0c0d0e0f101112131415161718191a1b1c1d1e1f20"

// testKeyPair returns a deterministic KeyPair from the frozen seed.
func testKeyPair(t *testing.T) *KeyPair {
	t.Helper()
	seed, err := hex.DecodeString(seedHex)
	if err != nil {
		t.Fatalf("seed: %v", err)
	}
	kp, err := NewKeyPair(ed25519.NewKeyFromSeed(seed))
	if err != nil {
		t.Fatalf("NewKeyPair: %v", err)
	}
	return kp
}

func TestVerifyAcceptsGoodSignature(t *testing.T) {
	kp := testKeyPair(t)
	s, err := kp.Sign(sampleAttestation())
	if err != nil {
		t.Fatalf("Sign: %v", err)
	}
	if err := Verify(s); err != nil {
		t.Fatalf("Verify rejected a good signature: %v", err)
	}
}

// TestVerifyRejectsFlippedMessage tampers a field so the re-encoded message no
// longer matches what was signed.
func TestVerifyRejectsFlippedMessage(t *testing.T) {
	kp := testKeyPair(t)
	s, err := kp.Sign(sampleAttestation())
	if err != nil {
		t.Fatalf("Sign: %v", err)
	}
	s.Attestation.AmountMinor++ // one unit different: the message changes
	if err := Verify(s); !errors.Is(err, ErrBadSignature) {
		t.Fatalf("want ErrBadSignature on flipped message, got %v", err)
	}
}

func TestVerifyRejectsFlippedSignature(t *testing.T) {
	kp := testKeyPair(t)
	s, err := kp.Sign(sampleAttestation())
	if err != nil {
		t.Fatalf("Sign: %v", err)
	}
	s.Sig[0] ^= 0x01
	if err := Verify(s); !errors.Is(err, ErrBadSignature) {
		t.Fatalf("want ErrBadSignature on flipped signature, got %v", err)
	}
}

func TestVerifyRejectsFlippedPubKey(t *testing.T) {
	kp := testKeyPair(t)
	s, err := kp.Sign(sampleAttestation())
	if err != nil {
		t.Fatalf("Sign: %v", err)
	}
	s.PubKey[0] ^= 0x01
	if err := Verify(s); !errors.Is(err, ErrBadSignature) {
		t.Fatalf("want ErrBadSignature on flipped pubkey, got %v", err)
	}
}

func TestVerifyRejectsWrongSizedKeyOrSig(t *testing.T) {
	kp := testKeyPair(t)
	s, err := kp.Sign(sampleAttestation())
	if err != nil {
		t.Fatalf("Sign: %v", err)
	}

	short := s
	short.PubKey = s.PubKey[:len(s.PubKey)-1]
	if err := Verify(short); !errors.Is(err, ErrBadSignature) {
		t.Fatalf("want ErrBadSignature on short pubkey, got %v", err)
	}

	shortSig := s
	shortSig.Sig = s.Sig[:len(s.Sig)-1]
	if err := Verify(shortSig); !errors.Is(err, ErrBadSignature) {
		t.Fatalf("want ErrBadSignature on short signature, got %v", err)
	}
}

func TestNewKeyPairRejectsWrongSize(t *testing.T) {
	if _, err := NewKeyPair(make([]byte, 10)); err == nil {
		t.Fatal("NewKeyPair should reject a 10-byte key")
	}
}
