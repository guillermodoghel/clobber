package cardanosign

import (
	"context"
	"crypto/ed25519"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestEnterpriseAddressKnownAnswers pins the derivation against two vectors
// from two independent sources. If this test ever goes red, deposits are being
// sent to addresses whose keys we do not hold, so it is the load bearing test
// of this package.
//
// Vector 1 is PUBLISHED. CIP-19's "Test vectors" section fixes the payment key
//
//	addr_vk1w0l2sr2zgfm26ztc6nl9xy8ghsk5sh6ldwemlpmp9xylzy4dtf7st80zhd
//
// and lists the resulting type-06 (enterprise, key hash payment part)
// addresses for mainnet and testnet. The public key bytes below are that
// bech32 string decoded, which the test does again from the vk itself so the
// hex is not taken on faith. Source:
// https://github.com/cardano-foundation/CIPs/blob/master/CIP-0019/README.md
//
// Vector 2 is DERIVED INDEPENDENTLY of this package, with the Cardano
// Multiplatform Library (the wasm library lucid itself signs with), from a
// fixed all-ascending seed. Reproduce it with, in a directory where
// @anastasia-labs/cardano-multiplatform-lib-nodejs is installed:
//
//	const CML = require("@anastasia-labs/cardano-multiplatform-lib-nodejs");
//	const seed = Buffer.from(Array.from({length:32},(_,i)=>i+1));
//	const sk  = CML.PrivateKey.from_normal_bytes(seed);
//	const kh  = sk.to_public().hash();
//	const cred = CML.Credential.new_pub_key(kh);
//	console.log(sk.to_bech32());
//	console.log(CML.EnterpriseAddress.new(0, cred).to_address().to_bech32());
//	console.log(CML.EnterpriseAddress.new(1, cred).to_address().to_bech32());
//
// Run on 2026-08-23 against cardano-multiplatform-lib 6.2.0-1. Running the
// same script on vector 1's key reproduces the published CIP-19 addresses
// exactly, which is what ties the two sources together.
func TestEnterpriseAddressKnownAnswers(t *testing.T) {
	cases := []struct {
		name       string
		pubHex     string
		keyHashHex string
		testnet    string
		mainnet    string
	}{
		{
			name:       "CIP-19 published vector",
			pubHex:     "73fea80d424276ad0978d4fe5310e8bc2d485f5f6bb3bf87612989f112ad5a7d",
			keyHashHex: "9493315cd92eb5d8c4304e67b7e16ae36d61d34502694657811a2c8e",
			testnet:    "addr_test1vz2fxv2umyhttkxyxp8x0dlpdt3k6cwng5pxj3jhsydzerspjrlsz",
			mainnet:    "addr1vx2fxv2umyhttkxyxp8x0dlpdt3k6cwng5pxj3jhsydzers66hrl8",
		},
		{
			name:       "CML derived from seed 01..20",
			pubHex:     "79b5562e8fe654f94078b112e8a98ba7901f853ae695bed7e0e3910bad049664",
			keyHashHex: "0d05c5a2442286038aaf1205a4aaf41a2e9c3bb1c34962d98e63a504",
			testnet:    "addr_test1vqxst3dzgs3gvqu24ufqtf927sdza8pmk8p5jcke3e362pq9ck9xr",
			mainnet:    "addr1vyxst3dzgs3gvqu24ufqtf927sdza8pmk8p5jcke3e362pq7szefx",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			pub, err := hex.DecodeString(tc.pubHex)
			if err != nil {
				t.Fatal(err)
			}

			hash, err := KeyHash(pub)
			if err != nil {
				t.Fatalf("KeyHash: %v", err)
			}
			if got := hex.EncodeToString(hash); got != tc.keyHashHex {
				t.Errorf("blake2b-224 key hash = %s, want %s", got, tc.keyHashHex)
			}

			for _, net := range []struct {
				net  Network
				want string
			}{
				{NetworkPreprod, tc.testnet},
				{NetworkPreview, tc.testnet},
				{NetworkMainnet, tc.mainnet},
			} {
				got, err := EnterpriseAddress(pub, net.net)
				if err != nil {
					t.Fatalf("EnterpriseAddress(%s): %v", net.net, err)
				}
				if got != net.want {
					t.Errorf("EnterpriseAddress(%s) = %q, want %q", net.net, got, net.want)
				}
			}

			// The header byte is the whole reason enterprise addresses are
			// short: 0x60 is type 6 (enterprise, key hash) on network 0.
			_, raw, err := bech32Decode(tc.testnet)
			if err != nil {
				t.Fatalf("bech32Decode: %v", err)
			}
			if len(raw) != 1+keyHashSize {
				t.Fatalf("address payload is %d bytes, want %d", len(raw), 1+keyHashSize)
			}
			if raw[0] != 0x60 {
				t.Errorf("testnet header byte = %#x, want 0x60", raw[0])
			}
			if got := hex.EncodeToString(raw[1:]); got != tc.keyHashHex {
				t.Errorf("address payload key hash = %s, want %s", got, tc.keyHashHex)
			}
		})
	}
}

// The CIP-19 vector's public key must actually decode out of the published
// addr_vk string, so the hex above is not a transcription this package invented.
func TestCIP19VectorPublicKeyMatchesPublishedVK(t *testing.T) {
	const vk = "addr_vk1w0l2sr2zgfm26ztc6nl9xy8ghsk5sh6ldwemlpmp9xylzy4dtf7st80zhd"
	hrp, pub, err := bech32Decode(vk)
	if err != nil {
		t.Fatalf("bech32Decode(%q): %v", vk, err)
	}
	if hrp != "addr_vk" {
		t.Fatalf("hrp = %q, want addr_vk", hrp)
	}
	const want = "73fea80d424276ad0978d4fe5310e8bc2d485f5f6bb3bf87612989f112ad5a7d"
	if got := hex.EncodeToString(pub); got != want {
		t.Errorf("decoded vk = %s, want %s", got, want)
	}
	addr, err := EnterpriseAddress(pub, NetworkPreprod)
	if err != nil {
		t.Fatal(err)
	}
	const wantAddr = "addr_test1vz2fxv2umyhttkxyxp8x0dlpdt3k6cwng5pxj3jhsydzerspjrlsz"
	if addr != wantAddr {
		t.Errorf("EnterpriseAddress = %q, want %q", addr, wantAddr)
	}
}

func TestEnterpriseAddressRejectsBadInput(t *testing.T) {
	if _, err := EnterpriseAddress(make([]byte, 31), NetworkPreprod); err == nil {
		t.Error("a short public key should fail")
	}
	if _, err := EnterpriseAddress(make([]byte, ed25519.PublicKeySize), Network("regtest")); err == nil {
		t.Error("an unknown network should fail")
	}
}

func TestKeyStoreMintsPersistsAndRepeats(t *testing.T) {
	dir := t.TempDir()
	ks, err := NewKeyStore(filepath.Join(dir, "keys"), NetworkPreprod)
	if err != nil {
		t.Fatalf("NewKeyStore: %v", err)
	}
	ctx := context.Background()

	addr, err := ks.NewDepositAddress(ctx, "swap-abc")
	if err != nil {
		t.Fatalf("NewDepositAddress: %v", err)
	}
	if !strings.HasPrefix(addr, "addr_test1") {
		t.Errorf("address %q is not a testnet address", addr)
	}
	if _, raw, err := bech32Decode(addr); err != nil {
		t.Errorf("minted address does not decode: %v", err)
	} else if raw[0] != 0x60 {
		t.Errorf("minted header byte = %#x, want 0x60", raw[0])
	}

	// Idempotent: the same swap id must never mint a second key, or the
	// deposits under the first address become unspendable.
	again, err := ks.NewDepositAddress(ctx, "swap-abc")
	if err != nil {
		t.Fatalf("NewDepositAddress (second call): %v", err)
	}
	if again != addr {
		t.Errorf("second call returned %q, want %q", again, addr)
	}

	other, err := ks.NewDepositAddress(ctx, "swap-def")
	if err != nil {
		t.Fatalf("NewDepositAddress (other swap): %v", err)
	}
	if other == addr {
		t.Error("two swaps got the same address")
	}

	// A fresh KeyStore over the same directory reads the persisted key back.
	reopened, err := NewKeyStore(filepath.Join(dir, "keys"), NetworkPreprod)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	got, err := reopened.AddressFor("swap-abc")
	if err != nil {
		t.Fatalf("AddressFor: %v", err)
	}
	if got != addr {
		t.Errorf("reopened AddressFor = %q, want %q", got, addr)
	}
}

func TestKeyStoreFilePermissions(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "keys")
	ks, err := NewKeyStore(dir, NetworkPreprod)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ks.NewDepositAddress(context.Background(), "swap-perm"); err != nil {
		t.Fatal(err)
	}

	dirInfo, err := os.Stat(dir)
	if err != nil {
		t.Fatal(err)
	}
	if perm := dirInfo.Mode().Perm(); perm != 0o700 {
		t.Errorf("keystore directory mode = %o, want 700", perm)
	}

	path, err := ks.KeyPath("swap-perm")
	if err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Errorf("key file mode = %o, want 600", perm)
	}

	// The file holds a CIP-5 signing key and nothing else, so it can be
	// handed to the sidecar as vault_key_file unchanged.
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(string(raw), "ed25519_sk1") {
		t.Errorf("key file starts with %.16q, want an ed25519_sk1 bech32 key", raw)
	}
	if _, err := DecodePrivateKey(string(raw)); err != nil {
		t.Errorf("key file does not decode: %v", err)
	}

	// No temp file survived the write.
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".tmp-") {
			t.Errorf("leftover temp file %s", e.Name())
		}
	}
}

func TestKeyStoreRejectsUnsafeSwapIDs(t *testing.T) {
	ks, err := NewKeyStore(t.TempDir(), NetworkPreprod)
	if err != nil {
		t.Fatal(err)
	}
	bad := []string{
		"",
		"../escape",
		"a/b",
		"..",
		".hidden",
		"swap id",
		strings.Repeat("x", 65),
	}
	for _, id := range bad {
		if _, err := ks.NewDepositAddress(context.Background(), id); !errors.Is(err, ErrBadID) {
			t.Errorf("NewDepositAddress(%q) error = %v, want ErrBadID", id, err)
		}
	}
}

func TestKeyStoreNeverOverwritesAnExistingKey(t *testing.T) {
	dir := t.TempDir()
	ks, err := NewKeyStore(dir, NetworkPreprod)
	if err != nil {
		t.Fatal(err)
	}
	path, err := ks.KeyPath("swap-fixed")
	if err != nil {
		t.Fatal(err)
	}
	// Plant a key of our own: the vector 2 seed, whose address is known.
	const planted = "ed25519_sk1qypqxpq9qcrsszg2pvxq6rs0zqg3yyc5z5tpwxqergd3c8g7rusqgpkqf6"
	if err := os.WriteFile(path, []byte(planted+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	addr, err := ks.NewDepositAddress(context.Background(), "swap-fixed")
	if err != nil {
		t.Fatalf("NewDepositAddress: %v", err)
	}
	const want = "addr_test1vqxst3dzgs3gvqu24ufqtf927sdza8pmk8p5jcke3e362pq9ck9xr"
	if addr != want {
		t.Errorf("address = %q, want %q (the planted key was replaced)", addr, want)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(string(raw)) != planted {
		t.Error("the planted key file was rewritten")
	}
}

func TestKeyStoreRemoveKey(t *testing.T) {
	dir := t.TempDir()
	ks, err := NewKeyStore(dir, NetworkPreprod)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if _, err := ks.NewDepositAddress(ctx, "swap-remove"); err != nil {
		t.Fatalf("NewDepositAddress: %v", err)
	}
	path, err := ks.KeyPath("swap-remove")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("key file should exist before removal: %v", err)
	}

	if err := ks.RemoveKey("swap-remove"); err != nil {
		t.Fatalf("RemoveKey: %v", err)
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("key file should be gone after RemoveKey, stat err = %v", err)
	}

	// Removing a missing key is a no-op, never an error: that is what keeps the
	// retention sweep crash-safe and idempotent.
	if err := ks.RemoveKey("swap-remove"); err != nil {
		t.Errorf("RemoveKey on a missing file = %v, want nil", err)
	}
	if err := ks.RemoveKey("swap-never-minted"); err != nil {
		t.Errorf("RemoveKey on an unknown swap = %v, want nil", err)
	}

	// An unsafe id is still refused: it never names a real key file.
	if err := ks.RemoveKey("../escape"); !errors.Is(err, ErrBadID) {
		t.Errorf("RemoveKey(../escape) = %v, want ErrBadID", err)
	}
}
