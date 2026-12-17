package solana

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/clobberhq/clobber/solada"
	solanago "github.com/gagliardetto/solana-go"
)

var _ solada.AddressSource = (*AddressSource)(nil)

// AddressSource mints one fresh ed25519 keypair per swap and returns its
// base58 public key as the deposit address. The key is persisted as a
// solana-keygen JSON file (mode 0600) named by swap id under the keystore
// directory, so the daemon, or a human with the solana CLI, can sweep or audit
// the deposit set later. v1 does not sweep: proof of reserves sums the
// addresses, and the keys are what makes that reversible.
//
// It implements solada.AddressSource.
type AddressSource struct {
	dir string

	mu sync.Mutex
}

// NewAddressSource opens (creating it if needed, mode 0700) the keystore
// directory.
func NewAddressSource(keystoreDir string) (*AddressSource, error) {
	if err := ensureDir(keystoreDir); err != nil {
		return nil, fmt.Errorf("solana keystore: %w", err)
	}
	return &AddressSource{dir: keystoreDir}, nil
}

// NewDepositAddress mints the keypair for swapID and returns its base58
// pubkey. It is idempotent: called again with the same swapID it returns the
// address already on disk instead of minting a second key, so a daemon that
// crashed between minting and journaling resumes on the same address.
func (s *AddressSource) NewDepositAddress(_ context.Context, swapID string) (string, error) {
	name, err := fileNameFor(swapID)
	if err != nil {
		return "", fmt.Errorf("solana deposit address: %w", err)
	}
	path := filepath.Join(s.dir, name)

	s.mu.Lock()
	defer s.mu.Unlock()

	switch key, err := readKeyFile(path); {
	case err == nil:
		return key.PublicKey().String(), nil
	case !errors.Is(err, os.ErrNotExist):
		return "", fmt.Errorf("solana deposit address %s: %w", swapID, err)
	}

	key, err := solanago.NewRandomPrivateKey()
	if err != nil {
		return "", fmt.Errorf("solana deposit address %s: generate key: %w", swapID, err)
	}
	if err := writeKeyFile(path, key); err != nil {
		return "", fmt.Errorf("solana deposit address %s: persist key: %w", swapID, err)
	}
	return key.PublicKey().String(), nil
}

// RemoveKey deletes the key file minted for swapID. The path is derived exactly
// as NewDepositAddress derives it, and a missing file is not an error: the
// retention sweep calls this before it drops the swap row, so a crash between
// the two resumes cleanly and a second sweep is a no-op.
//
// Deleting the key abandons any devnet dust still at that deposit address, which
// is deliberate: v1 does not sweep deposit addresses, and the retention sweep
// only reaches a swap that ended far in the past, so bounded disk on the demo
// box is worth more than reclaiming worthless devnet dust.
func (s *AddressSource) RemoveKey(swapID string) error {
	name, err := fileNameFor(swapID)
	if err != nil {
		return fmt.Errorf("solana remove key: %w", err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := os.Remove(filepath.Join(s.dir, name)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("solana remove key %s: %w", swapID, err)
	}
	return nil
}

// KeyFor returns the private key minted for swapID, for a sweeper or an audit.
func (s *AddressSource) KeyFor(swapID string) (solanago.PrivateKey, error) {
	name, err := fileNameFor(swapID)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return readKeyFile(filepath.Join(s.dir, name))
}

// List returns swap id to deposit address for every key in the keystore, in no
// particular order. It is the address set proof of reserves sums over.
func (s *AddressSource) List() (map[string]string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	entries, err := os.ReadDir(s.dir)
	if err != nil {
		return nil, err
	}
	out := make(map[string]string, len(entries))
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") || strings.HasPrefix(e.Name(), ".") {
			continue
		}
		swapID := strings.TrimSuffix(e.Name(), ".json")
		key, err := readKeyFile(filepath.Join(s.dir, e.Name()))
		if err != nil {
			return nil, fmt.Errorf("solana keystore: %s: %w", e.Name(), err)
		}
		out[swapID] = key.PublicKey().String()
	}
	return out, nil
}
