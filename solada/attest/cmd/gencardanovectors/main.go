// Command gencardanovectors regenerates the frozen ed25519 vectors embedded in
// onchain/cardano-escrow/lib/solada/attestation.ak. Aiken validators have no
// file IO, so that module cannot load solada/attest/testdata/vectors.json the
// way the Rust and TypeScript tests do; instead this command recomputes the
// same bytes from the canonical Go encoder (solada/attest.Encode) and
// ed25519.Sign, using the fixed demo attestation the Aiken module's sample()
// and sample_solana() already hardcode, and the same demo seed
// solada/attest/testdata/vectors.json uses. Run it, then commit the result,
// whenever sample()'s fields or the wire format change; a stale attestation.ak
// then fails attestation.test.ak's message_matches_frozen_vector loudly.
//
// Usage: go run ./attest/cmd/gencardanovectors (from the solada/ module root)
package main

import (
	"crypto/ed25519"
	"encoding/hex"
	"fmt"
	"os"
	"strings"

	"github.com/clobberhq/clobber/solada/attest"
)

// seedHex is the fixed cross-language demo seed, shared with
// solada/attest/testdata/vectors.json and solada/attest/vectors_test.go: these
// are testnet reference vectors, not a secret.
const seedHex = "0102030405060708090a0b0c0d0e0f101112131415161718191a1b1c1d1e1f20"

// sample mirrors attestation.ak's sample(): the fixed demo attestation those
// constants encode. Keep the two in sync by hand; this command only
// regenerates the derived bytes, not the input fields.
func sample() attest.Attestation {
	recipient, err := hex.DecodeString("600c6d5d405d2e9a2122624963ea3ffeeb6570b31a790db08d6e3cd38d")
	if err != nil {
		panic(err)
	}
	return attest.Attestation{
		CellID:      "sandbox-1",
		Market:      "SOL-ADA",
		SwapID:      "swap-0001",
		Chain:       attest.ChainCardano,
		Recipient:   recipient,
		Currency:    "ADA",
		AmountMinor: 2_500_000,
		SettleSeq:   4242,
		IssuedAt:    1_724_000_000,
		Expiry:      1_724_003_600,
	}
}

const attestationAkPath = "../onchain/cardano-escrow/lib/solada/attestation.ak"

func main() {
	seed, err := hex.DecodeString(seedHex)
	if err != nil || len(seed) != ed25519.SeedSize {
		panic(fmt.Sprintf("bad seedHex: err=%v len=%d", err, len(seed)))
	}
	priv := ed25519.NewKeyFromSeed(seed)
	pub := priv.Public().(ed25519.PublicKey)

	a := sample()
	msg, err := attest.Encode(a)
	if err != nil {
		panic(err)
	}
	sig := ed25519.Sign(priv, msg)

	aSolana := a
	aSolana.Chain = attest.ChainSolana
	msgSolana, err := attest.Encode(aSolana)
	if err != nil {
		panic(err)
	}
	sigSolana := ed25519.Sign(priv, msgSolana)

	raw, err := os.ReadFile(attestationAkPath)
	if err != nil {
		panic(err)
	}
	out := string(raw)

	out = replaceBlock(out, "gen:cardano-attest-vectors", fmt.Sprintf(
		"const vector_cell_vk: ByteArray =\n  #\"%s\"\n\nconst vector_signature: ByteArray =\n  #\"%s\"\n\nconst vector_message: ByteArray =\n  #\"%s\"",
		hex.EncodeToString(pub), hex.EncodeToString(sig), hex.EncodeToString(msg),
	))
	out = replaceBlock(out, "gen:cardano-attest-solana-signature", fmt.Sprintf(
		"const vector_solana_signature: ByteArray =\n  #\"%s\"",
		hex.EncodeToString(sigSolana),
	))

	if err := os.WriteFile(attestationAkPath, []byte(out), 0o644); err != nil {
		panic(err)
	}
	fmt.Printf("wrote %s\n", attestationAkPath)
}

// replaceBlock swaps the text between "// tag:begin" and "// tag:end" markers
// for newBody, leaving the markers and everything else untouched.
func replaceBlock(src, tag, newBody string) string {
	begin := "// " + tag + ":begin\n"
	end := "\n// " + tag + ":end"
	startAt := strings.Index(src, begin)
	if startAt == -1 {
		panic(fmt.Sprintf("marker %s:begin not found in %s", tag, attestationAkPath))
	}
	bodyStart := startAt + len(begin)
	endAt := strings.Index(src[bodyStart:], end)
	if endAt == -1 {
		panic(fmt.Sprintf("marker %s:end not found in %s", tag, attestationAkPath))
	}
	bodyEnd := bodyStart + endAt
	return src[:bodyStart] + newBody + src[bodyEnd:]
}
