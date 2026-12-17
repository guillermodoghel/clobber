package attest

import (
	"bytes"
	"crypto/ed25519"
	"encoding/hex"
	"encoding/json"
	"flag"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// updateVectors regenerates the frozen oracle file. Run:
//
//	go test ./attest -run TestVectors -update
//
// then commit the result. Normal test runs read the file and recompute every
// message and signature from the fields it stores, so a drift in Encode fails
// loudly against the frozen hex.
var updateVectors = flag.Bool("update", false, "regenerate testdata/vectors.json")

const vectorsPath = "testdata/vectors.json"

// vectorFile is the whole oracle: a header that documents the byte layout for
// implementers in other languages, followed by the cases.
type vectorFile struct {
	Comment        string       `json:"_comment"`
	Layout         []string     `json:"_layout"`
	DomainPreimage string       `json:"domain_preimage"`
	DomainHex      string       `json:"domain_hex"`
	Cases          []vectorCase `json:"cases"`
}

// vectorCase is one attestation with its expected canonical message and
// signature. Every case is self contained: it carries the signing seed and the
// derived public key, so a verifier in any language can reproduce it alone.
//
// Encodings: recipient_hex, pubkey_hex, message_hex, signature_hex and
// domain_hex are lowercase hex. cell_id, market, swap_id and currency are plain
// UTF-8 JSON strings (the wire form is their UTF-8 bytes behind a 2-byte length
// prefix). amount_minor, settle_seq, issued_at and expiry are JSON strings that
// hold decimal integers, quoted so a 64-bit value survives a JSON parser that
// uses floating point numbers. privkey_seed_hex is the 32-byte ed25519 seed.
type vectorCase struct {
	Name         string `json:"name"`
	Note         string `json:"note"`
	Version      uint8  `json:"version"`
	DomainHex    string `json:"domain_hex"`
	CellID       string `json:"cell_id"`
	Market       string `json:"market"`
	SwapID       string `json:"swap_id"`
	Chain        uint8  `json:"chain"`
	RecipientHex string `json:"recipient_hex"`
	Currency     string `json:"currency"`
	AmountMinor  uint64 `json:"amount_minor,string"`
	SettleSeq    uint64 `json:"settle_seq,string"`
	IssuedAt     int64  `json:"issued_at,string"`
	Expiry       int64  `json:"expiry,string"`
	SeedHex      string `json:"privkey_seed_hex"`
	PubKeyHex    string `json:"pubkey_hex"`
	MessageHex   string `json:"message_hex"`
	SignatureHex string `json:"signature_hex"`
}

// caseInput is a generator input: the human fields, before the derived hex.
type caseInput struct {
	name string
	note string
	a    Attestation
}

// generatorInputs are the canonical cases. Generation turns each into a
// vectorCase; verification reads the frozen file and never looks here, so the
// two paths cannot silently agree on a wrong answer.
func generatorInputs() []caseInput {
	// 32 bytes: a Solana pubkey shaped recipient.
	solRecipient := make([]byte, 32)
	for i := range solRecipient {
		solRecipient[i] = byte(i + 1)
	}
	// 57 bytes: a Cardano base address shaped recipient (1 header byte, then a
	// 28 byte payment part and a 28 byte stake part). Illustrative bytes, not a
	// live address.
	adaRecipient := make([]byte, 57)
	for i := range adaRecipient {
		adaRecipient[i] = byte(i)
	}
	// A long var field that exercises both bytes of the 2-byte length prefix
	// (1000 = 0x03e8). The hard cap per var field is 0xffff = 65535 bytes,
	// enforced by Encode and checked in encode_test.go; it is not shipped as a
	// vector so the oracle file stays small enough to embed in on-chain test
	// suites. Implementers must size buffers for up to 65535 bytes per var field.
	longCellID := strings.Repeat("m", 1000)

	const maxU64 = uint64(1<<64 - 1)
	const maxI64 = int64(1<<63 - 1)

	return []caseInput{
		{
			name: "sol_payout_normal",
			note: "a normal Solana payout: 1 SOL in lamports to a 32-byte pubkey recipient",
			a: Attestation{
				CellID:      "sandbox-1",
				Market:      "SOL-ADA",
				SwapID:      "swap-000001",
				Chain:       ChainSolana,
				Recipient:   solRecipient,
				Currency:    "SOL",
				AmountMinor: 1_000_000_000,
				SettleSeq:   42,
				IssuedAt:    1735689600,
				Expiry:      1735693200,
			},
		},
		{
			name: "ada_payout_normal",
			note: "a normal Cardano payout: 2.5 ADA in lovelace to a 57-byte address recipient",
			a: Attestation{
				CellID:      "sandbox-1",
				Market:      "SOL-ADA",
				SwapID:      "swap-000002",
				Chain:       ChainCardano,
				Recipient:   adaRecipient,
				Currency:    "ADA",
				AmountMinor: 2_500_000,
				SettleSeq:   1009,
				IssuedAt:    1735689600,
				Expiry:      1735776000,
			},
		},
		{
			name: "empty_string_fields",
			note: "every var field empty, including the recipient: exercises zero-length 2-byte prefixes",
			a: Attestation{
				CellID:      "",
				Market:      "",
				SwapID:      "",
				Chain:       ChainSolana,
				Recipient:   []byte{},
				Currency:    "",
				AmountMinor: 1,
				SettleSeq:   1,
				IssuedAt:    1,
				Expiry:      2,
			},
		},
		{
			name: "long_var_field",
			note: "a 1000-byte cell_id exercises both bytes of the 2-byte length prefix (0x03e8); the hard cap is 0xffff",
			a: Attestation{
				CellID:      longCellID,
				Market:      "SOL-ADA",
				SwapID:      "swap-000003",
				Chain:       ChainSolana,
				Recipient:   solRecipient,
				Currency:    "SOL",
				AmountMinor: 500_000_000,
				SettleSeq:   7,
				IssuedAt:    1735689600,
				Expiry:      1735693200,
			},
		},
		{
			name: "integers_zero",
			note: "boundary: every integer field at 0",
			a: Attestation{
				CellID:      "z",
				Market:      "Z-Z",
				SwapID:      "s0",
				Chain:       ChainSolana,
				Recipient:   solRecipient,
				Currency:    "Z",
				AmountMinor: 0,
				SettleSeq:   0,
				IssuedAt:    0,
				Expiry:      0,
			},
		},
		{
			name: "integers_max",
			note: "boundary: amount_minor and settle_seq at max u64, issued_at and expiry at max i64",
			a: Attestation{
				CellID:      "sandbox-2",
				Market:      "SOL-ADA",
				SwapID:      "swap-max",
				Chain:       ChainCardano,
				Recipient:   adaRecipient,
				Currency:    "ADA",
				AmountMinor: maxU64,
				SettleSeq:   maxU64,
				IssuedAt:    maxI64,
				Expiry:      maxI64,
			},
		},
		{
			name: "negative_i64_twos_complement",
			note: "issued_at and expiry at -1: documents that i64 fields are two's-complement big-endian (encode as 0xffffffffffffffff)",
			a: Attestation{
				CellID:      "sandbox-1",
				Market:      "SOL-ADA",
				SwapID:      "swap-neg",
				Chain:       ChainSolana,
				Recipient:   solRecipient,
				Currency:    "SOL",
				AmountMinor: 7,
				SettleSeq:   7,
				IssuedAt:    -1,
				Expiry:      -1,
			},
		},
	}
}

// buildVectorFile turns the canonical inputs into the frozen file, computing the
// message, signature and derived key material with this package.
func buildVectorFile(t *testing.T) vectorFile {
	t.Helper()
	seed, err := hex.DecodeString(seedHex)
	if err != nil || len(seed) != ed25519.SeedSize {
		t.Fatalf("bad seedHex: err=%v len=%d", err, len(seed))
	}
	priv := ed25519.NewKeyFromSeed(seed)
	pub := priv.Public().(ed25519.PublicKey)

	vf := vectorFile{
		Comment: "Cross-language oracle for the Solada v2 attestation. The Go reference is " +
			"solada/attest/attest.go; the format is pinned in docs/solada-v2-build-spec.md. " +
			"The Rust (Solana) and Plutus (Cardano) verifiers MUST reproduce message_hex " +
			"byte for byte from the fields and accept signature_hex, and MUST reject a " +
			"flipped bit. Recompute each message from the fields; do not trust these hex " +
			"strings blindly. The signing seed is committed on purpose: these are testnet " +
			"reference vectors, not a secret.",
		Layout: []string{
			"The signed message is the concatenation of these fields, in this order, with no separators or padding:",
			"1. version: 1 byte, value 1.",
			"2. domain: 32 bytes, SHA-256(domain_preimage). Constant. See domain_hex.",
			"3. cell_id: 2-byte big-endian length prefix, then that many UTF-8 bytes.",
			"4. market: 2-byte big-endian length prefix, then that many UTF-8 bytes.",
			"5. swap_id: 2-byte big-endian length prefix, then that many UTF-8 bytes.",
			"6. chain: 1 byte. 1 = solana, 2 = cardano.",
			"7. recipient: 2-byte big-endian length prefix, then that many raw address bytes (recipient_hex).",
			"8. currency: 2-byte big-endian length prefix, then that many UTF-8 bytes.",
			"9. amount_minor: 8 bytes, unsigned big-endian (chain minor units: lamports or lovelace).",
			"10. settle_seq: 8 bytes, unsigned big-endian.",
			"11. issued_at: 8 bytes, signed two's-complement big-endian (unix seconds).",
			"12. expiry: 8 bytes, signed two's-complement big-endian (unix seconds).",
			"Every var field's length prefix is 2 bytes big-endian, so the maximum length of any one var field is 65535 bytes.",
			"The signature is ed25519(seed, message). Verify with the public key in pubkey_hex.",
		},
		DomainPreimage: DomainSeed,
		DomainHex:      hex.EncodeToString(Domain[:]),
	}

	for _, in := range generatorInputs() {
		msg, err := Encode(in.a)
		if err != nil {
			t.Fatalf("case %s: Encode: %v", in.name, err)
		}
		sig := ed25519.Sign(priv, msg)
		vf.Cases = append(vf.Cases, vectorCase{
			Name:         in.name,
			Note:         in.note,
			Version:      Version,
			DomainHex:    hex.EncodeToString(Domain[:]),
			CellID:       in.a.CellID,
			Market:       in.a.Market,
			SwapID:       in.a.SwapID,
			Chain:        uint8(in.a.Chain),
			RecipientHex: hex.EncodeToString(in.a.Recipient),
			Currency:     in.a.Currency,
			AmountMinor:  in.a.AmountMinor,
			SettleSeq:    in.a.SettleSeq,
			IssuedAt:     in.a.IssuedAt,
			Expiry:       in.a.Expiry,
			SeedHex:      seedHex,
			PubKeyHex:    hex.EncodeToString(pub),
			MessageHex:   hex.EncodeToString(msg),
			SignatureHex: hex.EncodeToString(sig),
		})
	}
	return vf
}

func TestVectors(t *testing.T) {
	if *updateVectors {
		vf := buildVectorFile(t)
		out, err := json.MarshalIndent(vf, "", "  ")
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		out = append(out, '\n')
		if err := os.MkdirAll(filepath.Dir(vectorsPath), 0o755); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		if err := os.WriteFile(vectorsPath, out, 0o644); err != nil {
			t.Fatalf("write: %v", err)
		}
		t.Logf("wrote %s (%d cases)", vectorsPath, len(vf.Cases))
	}

	raw, err := os.ReadFile(vectorsPath)
	if err != nil {
		t.Fatalf("read %s (run with -update to generate): %v", vectorsPath, err)
	}
	// Strict: no unknown fields, so a typo in the frozen file is caught.
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	var vf vectorFile
	if err := dec.Decode(&vf); err != nil {
		t.Fatalf("decode %s: %v", vectorsPath, err)
	}

	if vf.DomainPreimage != DomainSeed {
		t.Fatalf("domain_preimage = %q, want %q", vf.DomainPreimage, DomainSeed)
	}
	if vf.DomainHex != hex.EncodeToString(Domain[:]) {
		t.Fatalf("domain_hex = %s, want %s", vf.DomainHex, hex.EncodeToString(Domain[:]))
	}
	if len(vf.Cases) == 0 {
		t.Fatal("no cases in vectors file")
	}

	for _, c := range vf.Cases {
		t.Run(c.Name, func(t *testing.T) {
			// Derive the key material from the frozen seed.
			seed, err := hex.DecodeString(c.SeedHex)
			if err != nil || len(seed) != ed25519.SeedSize {
				t.Fatalf("seed: err=%v len=%d", err, len(seed))
			}
			priv := ed25519.NewKeyFromSeed(seed)
			pub := priv.Public().(ed25519.PublicKey)
			if got := hex.EncodeToString(pub); got != c.PubKeyHex {
				t.Fatalf("pubkey_hex = %s, want %s", c.PubKeyHex, got)
			}

			// Rebuild the attestation from the frozen fields.
			recipient, err := hex.DecodeString(c.RecipientHex)
			if err != nil {
				t.Fatalf("recipient_hex: %v", err)
			}
			if c.Version != Version {
				t.Fatalf("version = %d, want %d", c.Version, Version)
			}
			if c.DomainHex != hex.EncodeToString(Domain[:]) {
				t.Fatalf("case domain_hex = %s, want %s", c.DomainHex, hex.EncodeToString(Domain[:]))
			}
			a := Attestation{
				CellID:      c.CellID,
				Market:      c.Market,
				SwapID:      c.SwapID,
				Chain:       Chain(c.Chain),
				Recipient:   recipient,
				Currency:    c.Currency,
				AmountMinor: c.AmountMinor,
				SettleSeq:   c.SettleSeq,
				IssuedAt:    c.IssuedAt,
				Expiry:      c.Expiry,
			}

			// The message recomputed from the fields must equal the frozen hex.
			// This is the drift alarm: change Encode and this fails.
			msg, err := Encode(a)
			if err != nil {
				t.Fatalf("Encode: %v", err)
			}
			if got := hex.EncodeToString(msg); got != c.MessageHex {
				t.Fatalf("message_hex mismatch\n got %s\nwant %s", got, c.MessageHex)
			}

			// The version and domain must sit where the layout claims.
			if msg[0] != Version {
				t.Fatalf("message byte 0 = %d, want version %d", msg[0], Version)
			}
			if !bytes.Equal(msg[1:1+len(Domain)], Domain[:]) {
				t.Fatal("message bytes 1..33 are not the domain")
			}

			// The signature recomputed over the message must equal the frozen hex.
			sig := ed25519.Sign(priv, msg)
			if got := hex.EncodeToString(sig); got != c.SignatureHex {
				t.Fatalf("signature_hex mismatch\n got %s\nwant %s", got, c.SignatureHex)
			}

			// Verify accepts the reconstructed Signed object.
			if err := Verify(Signed{Attestation: a, PubKey: pub, Sig: sig}); err != nil {
				t.Fatalf("Verify: %v", err)
			}

			// Decode round-trips the frozen message back to the same fields.
			dec, err := Decode(msg)
			if err != nil {
				t.Fatalf("Decode: %v", err)
			}
			re, err := Encode(dec)
			if err != nil {
				t.Fatalf("re-Encode: %v", err)
			}
			if !bytes.Equal(re, msg) {
				t.Fatal("Decode then Encode did not round-trip the message")
			}
			if dec.CellID != a.CellID || dec.Market != a.Market || dec.SwapID != a.SwapID ||
				dec.Chain != a.Chain || dec.Currency != a.Currency ||
				dec.AmountMinor != a.AmountMinor || dec.SettleSeq != a.SettleSeq ||
				dec.IssuedAt != a.IssuedAt || dec.Expiry != a.Expiry ||
				!bytes.Equal(dec.Recipient, a.Recipient) {
				t.Fatal("Decode produced different fields than were encoded")
			}
		})
	}
}
