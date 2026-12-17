// Package solana implements the solada adapter contract (solada/adapter.go)
// for Solana devnet: per-swap deposit addresses, a deposit watcher at
// finalized commitment, and a sign-once payout executor.
//
// Native SOL system accounts only, no SPL tokens. Finality policy is the
// finalized commitment and nothing else: every read this package makes is at
// finalized, so a deposit it reports cannot be rolled back and a blockhash it
// declares expired can never come back to life.
//
// Amounts cross the boundary as SOL minor units at scale 3 (solada.ScaleSOL).
// Lamports are 1e-9 SOL, so one minor unit is 10 lamports: incoming amounts
// floor-divide and the sub-minor dust stays on chain, on the safe side of
// proof of reserves.
package solana

import (
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	solanago "github.com/gagliardetto/solana-go"
	"github.com/gagliardetto/solana-go/rpc"
)

const (
	// DefaultRPCURL is the public Solana devnet JSON-RPC endpoint.
	DefaultRPCURL = "https://api.devnet.solana.com"

	// DefaultHTTPTimeout bounds a single JSON-RPC call.
	DefaultHTTPTimeout = 30 * time.Second

	// lamportsPerMinor is 10^(9 - solada.ScaleSOL): SOL carries 9 decimals on
	// chain and the demo currency is scale 3 (the pair grid rule pins it, see
	// adapter.go), so one minor unit is 1e6 lamports.
	lamportsPerMinor = 1_000_000

	// finality is the commitment every read in this package uses. It is the
	// whole finality policy for the Solana edge of the corridor.
	finality = rpc.CommitmentFinalized
)

// newRPCClient builds the JSON-RPC client for url, defaulting to devnet.
func newRPCClient(url string, timeout time.Duration) *rpc.Client {
	if url == "" {
		url = DefaultRPCURL
	}
	if timeout <= 0 {
		timeout = DefaultHTTPTimeout
	}
	return rpc.NewWithTimeout(url, timeout)
}

// minorFromLamports converts lamports to SOL minor units at scale 3, flooring.
// Negative input (an outgoing balance delta) is not a deposit and yields 0.
func minorFromLamports(lamports int64) int64 {
	if lamports <= 0 {
		return 0
	}
	return lamports / lamportsPerMinor
}

// lamportsFromMinor converts SOL minor units at scale 3 to lamports. It
// rejects non-positive amounts and amounts that would overflow int64.
func lamportsFromMinor(minor int64) (uint64, error) {
	if minor <= 0 {
		return 0, fmt.Errorf("amount_minor must be positive, got %d", minor)
	}
	if minor > math.MaxInt64/lamportsPerMinor {
		return 0, fmt.Errorf("amount_minor %d overflows lamports", minor)
	}
	return uint64(minor) * lamportsPerMinor, nil
}

// idPattern is what a swap id or withdrawal id must match before it is used as
// a file name. Anything outside it (path separators, dots on their own, NUL)
// is rejected rather than escaped: an id from the orchestrator that could walk
// out of the keystore or state directory is a bug, not an input to sanitize.
var idPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)

// fileNameFor validates id and returns the file name that stores it.
func fileNameFor(id string) (string, error) {
	if !idPattern.MatchString(id) {
		return "", fmt.Errorf("invalid id %q: must match %s", id, idPattern.String())
	}
	if strings.Contains(id, "..") {
		return "", fmt.Errorf("invalid id %q: must not contain %q", id, "..")
	}
	return id + ".json", nil
}

// writeFileAtomic writes data to path through a temp file in the same
// directory, fsynced and renamed, so a crash leaves either the old file or the
// new one and never a half written one.
func writeFileAtomic(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	f, err := os.CreateTemp(dir, ".tmp-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer os.Remove(tmp)

	if err := f.Chmod(perm); err != nil {
		f.Close()
		return err
	}
	if _, err := f.Write(data); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		return err
	}
	return syncDir(dir)
}

// syncDir fsyncs a directory so a rename into it survives a crash.
func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	// Directory fsync is not supported everywhere; a failure here is not
	// worth failing the write over, the rename itself is already durable on
	// the filesystems this runs on.
	_ = d.Sync()
	return nil
}

// writeKeyFile persists key in the solana-keygen JSON format (an array of the
// 64 private key bytes), mode 0600, so the solana CLI can sweep or audit it.
func writeKeyFile(path string, key solanago.PrivateKey) error {
	if err := key.Validate(); err != nil {
		return fmt.Errorf("refusing to persist invalid key: %w", err)
	}
	nums := make([]int, len(key))
	for i, b := range key {
		nums[i] = int(b)
	}
	data, err := json.Marshal(nums)
	if err != nil {
		return err
	}
	return writeFileAtomic(path, data, 0o600)
}

// readKeyFile loads a private key written by writeKeyFile, by solana-keygen
// (JSON byte array) or as a bare base58 string, which is what an operator
// pasting a key into a file tends to produce.
func readKeyFile(path string) (solanago.PrivateKey, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" {
		return nil, fmt.Errorf("key file %s is empty", path)
	}
	if strings.HasPrefix(trimmed, "[") {
		var nums []int
		if err := json.Unmarshal([]byte(trimmed), &nums); err != nil {
			return nil, fmt.Errorf("key file %s: %w", path, err)
		}
		key := make(solanago.PrivateKey, len(nums))
		for i, n := range nums {
			if n < 0 || n > 255 {
				return nil, fmt.Errorf("key file %s: byte %d out of range: %d", path, i, n)
			}
			key[i] = byte(n)
		}
		if err := key.Validate(); err != nil {
			return nil, fmt.Errorf("key file %s: %w", path, err)
		}
		return key, nil
	}
	key, err := solanago.PrivateKeyFromBase58(trimmed)
	if err != nil {
		return nil, fmt.Errorf("key file %s: %w", path, err)
	}
	return key, nil
}

// ensureDir creates dir (0700) if it is missing and checks it is a directory.
func ensureDir(dir string) error {
	if dir == "" {
		return fmt.Errorf("directory must be configured")
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	info, err := os.Stat(dir)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return fmt.Errorf("%s is not a directory", dir)
	}
	return nil
}
