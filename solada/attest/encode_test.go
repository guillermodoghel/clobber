package attest

import (
	"bytes"
	"crypto/sha256"
	"strings"
	"testing"
)

// sampleAttestation is a fully populated attestation reused across tests.
func sampleAttestation() Attestation {
	recipient := make([]byte, 32)
	for i := range recipient {
		recipient[i] = byte(i + 1)
	}
	return Attestation{
		CellID:      "sandbox-1",
		Market:      "SOL-ADA",
		SwapID:      "swap-000001",
		Chain:       ChainSolana,
		Recipient:   recipient,
		Currency:    "SOL",
		AmountMinor: 1_000_000_000,
		SettleSeq:   42,
		IssuedAt:    1735689600,
		Expiry:      1735693200,
	}
}

func TestDomainIsHashOfSeed(t *testing.T) {
	want := sha256.Sum256([]byte(DomainSeed))
	if Domain != want {
		t.Fatal("Domain is not SHA-256(DomainSeed)")
	}
}

func TestEncodeDeterministic(t *testing.T) {
	a := sampleAttestation()
	first, err := Encode(a)
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}
	for i := 0; i < 100; i++ {
		got, err := Encode(a)
		if err != nil {
			t.Fatalf("Encode: %v", err)
		}
		if !bytes.Equal(got, first) {
			t.Fatal("Encode is not deterministic")
		}
	}
}

// TestEncodeLayout checks the fixed prefix (version then the 32 domain bytes)
// and the first length-prefixed field land exactly where the format says.
func TestEncodeLayout(t *testing.T) {
	a := sampleAttestation()
	msg, err := Encode(a)
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}
	if msg[0] != Version {
		t.Fatalf("byte 0 = %d, want version %d", msg[0], Version)
	}
	if !bytes.Equal(msg[1:33], Domain[:]) {
		t.Fatal("bytes 1..33 are not the domain")
	}
	// cell_id length prefix at bytes 33..35, big-endian.
	if msg[33] != 0x00 || msg[34] != byte(len(a.CellID)) {
		t.Fatalf("cell_id length prefix = %x %x, want 00 %02x", msg[33], msg[34], len(a.CellID))
	}
}

// TestEncodeMaxVarBoundary pins the hard cap on a var field: exactly maxVar
// bytes encode, one more is an error. This is the boundary the vectors file
// documents but does not ship as a case.
func TestEncodeMaxVarBoundary(t *testing.T) {
	a := sampleAttestation()

	a.CellID = strings.Repeat("a", maxVar)
	if _, err := Encode(a); err != nil {
		t.Fatalf("Encode with %d-byte field should succeed, got %v", maxVar, err)
	}

	a.CellID = strings.Repeat("a", maxVar+1)
	if _, err := Encode(a); err == nil {
		t.Fatalf("Encode with %d-byte field should fail", maxVar+1)
	}
}
