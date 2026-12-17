package solana

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	solanago "github.com/gagliardetto/solana-go"
)

func TestAddressSourceMintsPersistsAndRepeats(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "keystore")
	src, err := NewAddressSource(dir)
	if err != nil {
		t.Fatalf("NewAddressSource: %v", err)
	}
	ctx := context.Background()

	addr, err := src.NewDepositAddress(ctx, "swap-0001")
	if err != nil {
		t.Fatalf("NewDepositAddress: %v", err)
	}
	pub, err := solanago.PublicKeyFromBase58(addr)
	if err != nil {
		t.Fatalf("address %q is not a base58 pubkey: %v", addr, err)
	}

	// The key is on disk, named by swap id, readable only by the daemon.
	path := filepath.Join(dir, "swap-0001.json")
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat key file: %v", err)
	}
	if got := info.Mode().Perm(); got != 0o600 {
		t.Fatalf("key file mode = %v, want 0600", got)
	}
	if di, err := os.Stat(dir); err != nil {
		t.Fatalf("stat keystore: %v", err)
	} else if got := di.Mode().Perm(); got != 0o700 {
		t.Fatalf("keystore mode = %v, want 0700", got)
	}

	// It is the key behind the address, in solana-keygen format.
	key, err := readKeyFile(path)
	if err != nil {
		t.Fatalf("readKeyFile: %v", err)
	}
	if !key.PublicKey().Equals(pub) {
		t.Fatalf("key file holds %s, address is %s", key.PublicKey(), pub)
	}
	if raw, err := os.ReadFile(path); err != nil {
		t.Fatalf("read: %v", err)
	} else if raw[0] != '[' {
		t.Fatalf("key file is not a solana-keygen byte array: %s", raw[:1])
	}

	// Idempotent per swap id: a daemon that crashed after minting resumes on
	// the same address instead of stranding the first one.
	same, err := src.NewDepositAddress(ctx, "swap-0001")
	if err != nil {
		t.Fatalf("NewDepositAddress again: %v", err)
	}
	if same != addr {
		t.Fatalf("second call minted %s, want %s", same, addr)
	}

	// Fresh key per swap.
	other, err := src.NewDepositAddress(ctx, "swap-0002")
	if err != nil {
		t.Fatalf("NewDepositAddress other: %v", err)
	}
	if other == addr {
		t.Fatal("two swaps got the same deposit address")
	}

	got, err := src.List()
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(got) != 2 || got["swap-0001"] != addr || got["swap-0002"] != other {
		t.Fatalf("List = %v", got)
	}

	stored, err := src.KeyFor("swap-0002")
	if err != nil {
		t.Fatalf("KeyFor: %v", err)
	}
	if stored.PublicKey().String() != other {
		t.Fatalf("KeyFor = %s, want %s", stored.PublicKey(), other)
	}
}

func TestAddressSourceRejectsUnsafeSwapIDs(t *testing.T) {
	src, err := NewAddressSource(t.TempDir())
	if err != nil {
		t.Fatalf("NewAddressSource: %v", err)
	}
	for _, id := range []string{"", "..", "../evil", "a/b", "a\\b", ".hidden", "sw ap", "swap\x00", string(make([]byte, 200))} {
		if _, err := src.NewDepositAddress(context.Background(), id); err == nil {
			t.Errorf("NewDepositAddress(%q) succeeded, want an error", id)
		}
	}
}

func TestKeyFileRoundTrip(t *testing.T) {
	dir := t.TempDir()
	key, err := solanago.NewRandomPrivateKey()
	if err != nil {
		t.Fatalf("NewRandomPrivateKey: %v", err)
	}

	arrayPath := filepath.Join(dir, "array.json")
	if err := writeKeyFile(arrayPath, key); err != nil {
		t.Fatalf("writeKeyFile: %v", err)
	}
	back, err := readKeyFile(arrayPath)
	if err != nil {
		t.Fatalf("readKeyFile array: %v", err)
	}
	if back.String() != key.String() {
		t.Fatal("round trip through the solana-keygen array changed the key")
	}

	// An operator who pasted a base58 key into a file is also readable.
	b58Path := filepath.Join(dir, "base58.txt")
	if err := os.WriteFile(b58Path, []byte(key.String()+"\n"), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}
	back, err = readKeyFile(b58Path)
	if err != nil {
		t.Fatalf("readKeyFile base58: %v", err)
	}
	if back.String() != key.String() {
		t.Fatal("round trip through base58 changed the key")
	}

	// Garbage is rejected, not half loaded.
	badPath := filepath.Join(dir, "bad.json")
	if err := os.WriteFile(badPath, []byte("[1,2,3]"), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}
	if _, err := readKeyFile(badPath); err == nil {
		t.Fatal("readKeyFile accepted a 3 byte key")
	}
}

func TestAddressSourceRemoveKey(t *testing.T) {
	dir := t.TempDir()
	src, err := NewAddressSource(dir)
	if err != nil {
		t.Fatalf("NewAddressSource: %v", err)
	}
	ctx := context.Background()
	if _, err := src.NewDepositAddress(ctx, "swap-0007"); err != nil {
		t.Fatalf("NewDepositAddress: %v", err)
	}
	path := filepath.Join(dir, "swap-0007.json")
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("key file should exist before removal: %v", err)
	}

	if err := src.RemoveKey("swap-0007"); err != nil {
		t.Fatalf("RemoveKey: %v", err)
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("key file should be gone after RemoveKey, stat err = %v", err)
	}

	// Removing a missing key is a no-op, never an error: that keeps the
	// retention sweep crash-safe and idempotent.
	if err := src.RemoveKey("swap-0007"); err != nil {
		t.Errorf("RemoveKey on a missing file = %v, want nil", err)
	}
	if err := src.RemoveKey("swap-never-minted"); err != nil {
		t.Errorf("RemoveKey on an unknown swap = %v, want nil", err)
	}

	// An unsafe id names no real key file and is refused.
	if err := src.RemoveKey("../escape"); err == nil {
		t.Error("RemoveKey(../escape) succeeded, want an error")
	}
}
