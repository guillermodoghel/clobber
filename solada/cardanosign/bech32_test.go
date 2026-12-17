package cardanosign

import (
	"bytes"
	"encoding/hex"
	"strings"
	"testing"
)

// The valid vectors are BIP-173's, verbatim, minus the ones that only exist to
// exercise the 90 character cap. CIP-5 drops that cap for Cardano (base
// addresses are 108 characters), so this implementation does too and those two
// vectors would no longer be "invalid" here. Everything else is unchanged,
// which is the point: dropping the cap must not move anything else.
//
// Source: https://github.com/bitcoin/bips/blob/master/bip-0173.mediawiki
var bip173Valid = []struct {
	encoded string
	hrp     string
}{
	{"A12UEL5L", "a"},
	{"a12uel5l", "a"},
	{"an83characterlonghumanreadablepartthatcontainsthenumber1andtheexcludedcharactersbio1tt5tgs", "an83characterlonghumanreadablepartthatcontainsthenumber1andtheexcludedcharactersbio"},
	{"abcdef1qpzry9x8gf2tvdw0s3jn54khce6mua7lmqqqxw", "abcdef"},
	{"split1checkupstagehandshakeupstreamerranterredcaperred2y9e3w", "split"},
	{"?1ezyfcl", "?"},
}

func TestBech32DecodeBIP173Valid(t *testing.T) {
	for _, tc := range bip173Valid {
		hrp, data, err := bech32DecodeRaw(tc.encoded)
		if err != nil {
			t.Errorf("bech32DecodeRaw(%q): %v", tc.encoded, err)
			continue
		}
		if hrp != tc.hrp {
			t.Errorf("bech32DecodeRaw(%q) hrp = %q, want %q", tc.encoded, hrp, tc.hrp)
		}
		reencoded, err := bech32EncodeRaw(hrp, data)
		if err != nil {
			t.Errorf("bech32EncodeRaw(%q): %v", hrp, err)
			continue
		}
		if !strings.EqualFold(reencoded, tc.encoded) {
			t.Errorf("re-encode of %q = %q", tc.encoded, reencoded)
		}
	}
}

func TestBech32DecodeBIP173Invalid(t *testing.T) {
	invalid := []struct {
		encoded string
		why     string
	}{
		{"\x201nwldj5", "hrp character out of range"},
		{"\x7f1axkwrx", "hrp character out of range"},
		{"pzry9x0s0muk", "no separator"},
		{"1pzry9x0s0muk", "empty hrp"},
		{"x1b4n0q5v", "invalid data character"},
		{"li1dgmt3", "checksum too short"},
		{"A1G7SGD8", "checksum mismatch"},
		{"10a06t8", "empty hrp"},
		{"1qzzfhee", "empty hrp"},
		{"a12UEL5L", "mixed case"},
	}
	for _, tc := range invalid {
		if _, _, err := bech32DecodeRaw(tc.encoded); err == nil {
			t.Errorf("bech32DecodeRaw(%q) succeeded, want failure (%s)", tc.encoded, tc.why)
		}
	}
}

// Cardano needs strings well past BIP-173's 90 character cap, so make sure a
// base-address-sized payload survives a round trip.
func TestBech32RoundTripPastBIP173LengthCap(t *testing.T) {
	// One header byte plus two 28 byte credentials: a CIP-19 base address.
	payload := make([]byte, 1+28+28)
	for i := range payload {
		payload[i] = byte(i * 7)
	}
	encoded, err := bech32Encode("addr_test", payload)
	if err != nil {
		t.Fatalf("bech32Encode: %v", err)
	}
	if len(encoded) <= 90 {
		t.Fatalf("test is not exercising the cap: encoded length %d", len(encoded))
	}
	hrp, got, err := bech32Decode(encoded)
	if err != nil {
		t.Fatalf("bech32Decode(%q): %v", encoded, err)
	}
	if hrp != "addr_test" {
		t.Errorf("hrp = %q, want addr_test", hrp)
	}
	if !bytes.Equal(got, payload) {
		t.Errorf("round trip payload = %x, want %x", got, payload)
	}
}

func TestBech32EncodeRejectsBadInput(t *testing.T) {
	if _, err := bech32EncodeRaw("", nil); err == nil {
		t.Error("empty hrp should fail")
	}
	if _, err := bech32EncodeRaw("Addr_test", nil); err == nil {
		t.Error("mixed case hrp should fail")
	}
	if _, err := bech32EncodeRaw("addr", []byte{32}); err == nil {
		t.Error("data value above 31 should fail")
	}
}

func TestConvertBitsRejectsIllegalPadding(t *testing.T) {
	// A 5 bit group with non zero padding bits cannot come from real bytes.
	if _, err := convertBits([]byte{1}, 5, 8, false); err == nil {
		t.Error("convertBits should reject non zero padding")
	}
}

func TestBech32DecodePrivateKeyVector(t *testing.T) {
	// Cross check of the ed25519_sk encoding against CML. Same seed as the
	// address vector below; see address_test.go for the derivation script.
	const want = "ed25519_sk1qypqxpq9qcrsszg2pvxq6rs0zqg3yyc5z5tpwxqergd3c8g7rusqgpkqf6"
	seed, err := hex.DecodeString("0102030405060708090a0b0c0d0e0f101112131415161718191a1b1c1d1e1f20")
	if err != nil {
		t.Fatal(err)
	}
	got, err := EncodePrivateKey(seed)
	if err != nil {
		t.Fatalf("EncodePrivateKey: %v", err)
	}
	if got != want {
		t.Errorf("EncodePrivateKey = %q, want %q", got, want)
	}
	priv, err := DecodePrivateKey(got + "\n")
	if err != nil {
		t.Fatalf("DecodePrivateKey: %v", err)
	}
	if !bytes.Equal(priv.Seed(), seed) {
		t.Errorf("round trip seed = %x, want %x", priv.Seed(), seed)
	}
}
