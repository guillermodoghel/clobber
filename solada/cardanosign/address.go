package cardanosign

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"

	"golang.org/x/crypto/blake2b"

	"github.com/clobberhq/clobber/solada"
)

// keyHashSize is blake2b-224 in bytes, the size CIP-19 credentials use.
const keyHashSize = 28

// skHRP is the CIP-5 human readable part for a normal (non extended) ed25519
// signing key. The keystore writes keys in this form so the same file can be
// handed to the sidecar as vault_key_file without a conversion step.
const skHRP = "ed25519_sk"

// idPattern is the accepted shape of a swap id or a withdrawal id. It is
// deliberately narrow: these strings become file names in the keystore and the
// state directory, so anything that could escape a directory is rejected at the
// door rather than sanitized.
var idPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)

// ErrBadID is returned when a swap id or withdrawal id is not a safe
// identifier. See idPattern.
var ErrBadID = errors.New("cardanosign: identifier must match [A-Za-z0-9][A-Za-z0-9._-]{0,63} and contain no path separators")

func checkID(id string) error {
	if !idPattern.MatchString(id) || strings.Contains(id, "..") {
		return fmt.Errorf("%w: %q", ErrBadID, id)
	}
	return nil
}

// KeyHash is blake2b-224 of an ed25519 public key: the payment credential of a
// CIP-19 key hash address.
func KeyHash(pub ed25519.PublicKey) ([]byte, error) {
	if len(pub) != ed25519.PublicKeySize {
		return nil, fmt.Errorf("cardanosign: public key is %d bytes, want %d", len(pub), ed25519.PublicKeySize)
	}
	h, err := blake2b.New(keyHashSize, nil)
	if err != nil {
		return nil, fmt.Errorf("cardanosign: blake2b-224: %w", err)
	}
	// blake2b.digest.Write never returns an error.
	_, _ = h.Write(pub)
	return h.Sum(nil), nil
}

// EnterpriseAddress derives the CIP-19 type-6 address (enterprise, key hash
// payment part, no staking part) for a public key on a network.
//
// The binary address is one header byte followed by the 28 byte payment
// credential. The header packs the address type in the high nibble and the
// network id in the low nibble: type 6 is 0b0110, so the header is
// 0b0110_0000 | networkID, which is 0x60 on every testnet and 0x61 on mainnet.
// The result is bech32 encoded with hrp addr_test or addr.
func EnterpriseAddress(pub ed25519.PublicKey, net Network) (string, error) {
	if err := net.check(); err != nil {
		return "", err
	}
	hash, err := KeyHash(pub)
	if err != nil {
		return "", err
	}
	return enterpriseAddressFromKeyHash(hash, net)
}

func enterpriseAddressFromKeyHash(hash []byte, net Network) (string, error) {
	if len(hash) != keyHashSize {
		return "", fmt.Errorf("cardanosign: key hash is %d bytes, want %d", len(hash), keyHashSize)
	}
	raw := make([]byte, 0, 1+keyHashSize)
	raw = append(raw, 0x60|net.networkID())
	raw = append(raw, hash...)
	return bech32Encode(net.addressHRP(), raw)
}

// EncodePrivateKey renders an ed25519 seed as a CIP-5 ed25519_sk bech32 string.
// The seed is the 32 byte half of an ed25519 private key, which is what
// cardano tooling means by a normal signing key.
func EncodePrivateKey(seed []byte) (string, error) {
	if len(seed) != ed25519.SeedSize {
		return "", fmt.Errorf("cardanosign: seed is %d bytes, want %d", len(seed), ed25519.SeedSize)
	}
	return bech32Encode(skHRP, seed)
}

// DecodePrivateKey parses a CIP-5 ed25519_sk bech32 string back into a key.
func DecodePrivateKey(s string) (ed25519.PrivateKey, error) {
	hrp, payload, err := bech32Decode(strings.TrimSpace(s))
	if err != nil {
		return nil, err
	}
	if hrp != skHRP {
		return nil, fmt.Errorf("cardanosign: private key has hrp %q, want %q", hrp, skHRP)
	}
	if len(payload) != ed25519.SeedSize {
		return nil, fmt.Errorf("cardanosign: private key payload is %d bytes, want %d", len(payload), ed25519.SeedSize)
	}
	return ed25519.NewKeyFromSeed(payload), nil
}

// KeyStore mints and persists one ed25519 payment key per swap and derives the
// enterprise address that key controls. It implements solada.AddressSource.
//
// The keystore is the only copy of these keys: v1 does not sweep deposit
// addresses into the vault (see docs/solada-demo-plan.md), so proof of reserves
// sums the address set and losing the directory loses the deposits. Hence the
// two properties the write path guarantees: a key file is created atomically
// (write a temp file, fsync it, hard link it into place) and an existing key is
// NEVER overwritten, so a second call for the same swap id returns the same
// address instead of orphaning funds behind a replaced key.
type KeyStore struct {
	dir string
	net Network

	mu sync.Mutex
}

var _ solada.AddressSource = (*KeyStore)(nil)

// NewKeyStore opens (creating it if needed, 0700) the keystore directory.
func NewKeyStore(dir string, net Network) (*KeyStore, error) {
	if dir == "" {
		return nil, errors.New("cardanosign: keystore directory is required")
	}
	if err := net.check(); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("cardanosign: keystore directory: %w", err)
	}
	return &KeyStore{dir: dir, net: net}, nil
}

// Network reports which network this keystore derives addresses for.
func (k *KeyStore) Network() Network { return k.net }

// KeyPath is the file that holds the payment key for a swap.
func (k *KeyStore) KeyPath(swapID string) (string, error) {
	if err := checkID(swapID); err != nil {
		return "", err
	}
	return filepath.Join(k.dir, swapID+".skey"), nil
}

// NewDepositAddress returns the enterprise address of the payment key for
// swapID, generating and persisting the key the first time it is asked. It is
// idempotent: the same swapID always yields the same address.
func (k *KeyStore) NewDepositAddress(ctx context.Context, swapID string) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	path, err := k.KeyPath(swapID)
	if err != nil {
		return "", err
	}

	k.mu.Lock()
	defer k.mu.Unlock()

	if addr, err := k.addressAt(path); err == nil {
		return addr, nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", err
	}

	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return "", fmt.Errorf("cardanosign: generate key: %w", err)
	}
	encoded, err := EncodePrivateKey(priv.Seed())
	if err != nil {
		return "", err
	}
	if err := writeNewFile(path, []byte(encoded+"\n")); err != nil {
		if errors.Is(err, os.ErrExist) {
			// Another writer won the race; its key is authoritative.
			return k.addressAt(path)
		}
		return "", err
	}
	return EnterpriseAddress(pub, k.net)
}

// RemoveKey deletes the payment key file minted for swapID. The path is
// KeyPath, exactly the one NewDepositAddress writes, and a missing file is not
// an error: the retention sweep calls this before it drops the swap row, so a
// crash between the two resumes cleanly and a second sweep is a no-op.
//
// Deleting the key abandons any testnet dust still sitting at that deposit
// address, which is deliberate: v1 does not sweep deposit addresses, and the
// retention sweep only ever reaches a swap that ended far in the past, so the
// bounded disk on the demo box is worth more than reclaiming worthless preprod
// dust.
func (k *KeyStore) RemoveKey(swapID string) error {
	path, err := k.KeyPath(swapID)
	if err != nil {
		return err
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("cardanosign: remove key %s: %w", swapID, err)
	}
	return nil
}

// AddressFor returns the address for an already minted swap key without
// creating one. It reports os.ErrNotExist when the swap has no key.
func (k *KeyStore) AddressFor(swapID string) (string, error) {
	path, err := k.KeyPath(swapID)
	if err != nil {
		return "", err
	}
	return k.addressAt(path)
}

func (k *KeyStore) addressAt(path string) (string, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	priv, err := DecodePrivateKey(string(raw))
	if err != nil {
		return "", fmt.Errorf("cardanosign: key file %s: %w", path, err)
	}
	pub, ok := priv.Public().(ed25519.PublicKey)
	if !ok {
		return "", fmt.Errorf("cardanosign: key file %s does not hold an ed25519 key", path)
	}
	return EnterpriseAddress(pub, k.net)
}

// writeNewFile writes data to path atomically and fails with os.ErrExist if
// path is already there. The temp file is fsynced before the link so a crash
// cannot leave a truncated key behind, and the directory is fsynced after so
// the link itself survives.
func writeNewFile(path string, data []byte) (err error) {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".tmp-*")
	if err != nil {
		return fmt.Errorf("cardanosign: temp file: %w", err)
	}
	tmpName := tmp.Name()
	defer func() {
		_ = os.Remove(tmpName)
	}()
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return fmt.Errorf("cardanosign: chmod temp file: %w", err)
	}
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return fmt.Errorf("cardanosign: write temp file: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return fmt.Errorf("cardanosign: sync temp file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("cardanosign: close temp file: %w", err)
	}
	if err := os.Link(tmpName, path); err != nil {
		return err
	}
	return syncDir(dir)
}

func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return fmt.Errorf("cardanosign: open dir: %w", err)
	}
	defer d.Close()
	if err := d.Sync(); err != nil {
		return fmt.Errorf("cardanosign: sync dir: %w", err)
	}
	return nil
}
