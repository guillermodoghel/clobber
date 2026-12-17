package attest

import (
	"bytes"
	"errors"
	"testing"
)

// roundTripCases covers the shapes Decode must reproduce exactly.
func roundTripCases() []Attestation {
	base := sampleAttestation()

	empty := Attestation{Chain: ChainSolana, Recipient: []byte{}, AmountMinor: 1, SettleSeq: 1, IssuedAt: 1, Expiry: 2}

	ada := base
	ada.Chain = ChainCardano
	ada.Currency = "ADA"
	ada.Recipient = make([]byte, 57)
	for i := range ada.Recipient {
		ada.Recipient[i] = byte(i)
	}

	maxInts := base
	maxInts.AmountMinor = 1<<64 - 1
	maxInts.SettleSeq = 1<<64 - 1
	maxInts.IssuedAt = 1<<63 - 1
	maxInts.Expiry = 1<<63 - 1

	neg := base
	neg.IssuedAt = -1
	neg.Expiry = -1

	return []Attestation{base, empty, ada, maxInts, neg}
}

func TestDecodeRoundTrip(t *testing.T) {
	for i, a := range roundTripCases() {
		msg, err := Encode(a)
		if err != nil {
			t.Fatalf("case %d: Encode: %v", i, err)
		}
		got, err := Decode(msg)
		if err != nil {
			t.Fatalf("case %d: Decode: %v", i, err)
		}
		if got.CellID != a.CellID || got.Market != a.Market || got.SwapID != a.SwapID ||
			got.Chain != a.Chain || got.Currency != a.Currency ||
			got.AmountMinor != a.AmountMinor || got.SettleSeq != a.SettleSeq ||
			got.IssuedAt != a.IssuedAt || got.Expiry != a.Expiry ||
			!bytes.Equal(got.Recipient, a.Recipient) {
			t.Fatalf("case %d: fields differ after round trip:\n got %+v\nwant %+v", i, got, a)
		}
		// Byte-level: Encode(Decode(b)) == b.
		re, err := Encode(got)
		if err != nil {
			t.Fatalf("case %d: re-Encode: %v", i, err)
		}
		if !bytes.Equal(re, msg) {
			t.Fatalf("case %d: Encode(Decode(b)) != b", i)
		}
	}
}

func TestDecodeRejectsTrailingBytes(t *testing.T) {
	msg, err := Encode(sampleAttestation())
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}
	msg = append(msg, 0x00) // one byte of slack
	if _, err := Decode(msg); !errors.Is(err, ErrTrailingBytes) {
		t.Fatalf("want ErrTrailingBytes, got %v", err)
	}
}

func TestDecodeRejectsTruncated(t *testing.T) {
	msg, err := Encode(sampleAttestation())
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}
	// Every proper prefix of a valid message is truncated.
	for n := 0; n < len(msg); n++ {
		if _, err := Decode(msg[:n]); !errors.Is(err, ErrTruncated) {
			t.Fatalf("prefix len %d: want ErrTruncated, got %v", n, err)
		}
	}
}

func TestDecodeRejectsOverrunLengthPrefix(t *testing.T) {
	msg, err := Encode(sampleAttestation())
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}
	// Bytes 33..35 are the cell_id length prefix. Claim a huge length while the
	// buffer stays the same size: the prefix now overruns.
	tampered := append([]byte(nil), msg...)
	tampered[33] = 0xff
	tampered[34] = 0xff
	if _, err := Decode(tampered); !errors.Is(err, ErrTruncated) {
		t.Fatalf("want ErrTruncated on overrun prefix, got %v", err)
	}
}

func TestDecodeRejectsWrongVersion(t *testing.T) {
	msg, err := Encode(sampleAttestation())
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}
	tampered := append([]byte(nil), msg...)
	tampered[0] = 2 // not Version
	if _, err := Decode(tampered); !errors.Is(err, ErrBadVersion) {
		t.Fatalf("want ErrBadVersion, got %v", err)
	}
}

func TestDecodeRejectsWrongDomain(t *testing.T) {
	msg, err := Encode(sampleAttestation())
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}
	tampered := append([]byte(nil), msg...)
	tampered[1] ^= 0x01 // flip a bit inside the domain
	if _, err := Decode(tampered); !errors.Is(err, ErrBadDomain) {
		t.Fatalf("want ErrBadDomain, got %v", err)
	}
}

func TestMessageIsEncode(t *testing.T) {
	a := sampleAttestation()
	m1, err := Message(a)
	if err != nil {
		t.Fatalf("Message: %v", err)
	}
	m2, err := Encode(a)
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}
	if !bytes.Equal(m1, m2) {
		t.Fatal("Message and Encode disagree")
	}
}
