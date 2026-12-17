package solana

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/gagliardetto/solana-go/rpc"
)

// TestDevnetSmoke is the only test in this package that touches the network,
// and it is skipped unless SOLADA_SOLANA_DEVNET is set. It is read only on
// purpose: it reads a finalized blockhash and polls a watcher over an address
// with no history. It never sends, never airdrops, never spends.
//
//	SOLADA_SOLANA_DEVNET=1 go test ./solana/ -run TestDevnetSmoke -v
//
// SOLADA_SOLANA_RPC_URL overrides the endpoint, SOLADA_SOLANA_SMOKE_ADDRESS
// polls a real address instead of a fresh empty one.
func TestDevnetSmoke(t *testing.T) {
	if os.Getenv("SOLADA_SOLANA_DEVNET") == "" {
		t.Skip("set SOLADA_SOLANA_DEVNET=1 to run the live devnet smoke test")
	}
	url := os.Getenv("SOLADA_SOLANA_RPC_URL")
	if url == "" {
		url = DefaultRPCURL
	}

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	cli := rpc.NewWithTimeout(url, DefaultHTTPTimeout)
	bh, err := cli.GetLatestBlockhash(ctx, finality)
	if err != nil {
		t.Fatalf("getLatestBlockhash on %s: %v", url, err)
	}
	if bh == nil || bh.Value == nil || bh.Value.Blockhash.IsZero() {
		t.Fatalf("getLatestBlockhash returned no blockhash: %+v", bh)
	}
	t.Logf("devnet finalized blockhash %s, last valid block height %d", bh.Value.Blockhash, bh.Value.LastValidBlockHeight)

	addr := os.Getenv("SOLADA_SOLANA_SMOKE_ADDRESS")
	if addr == "" {
		src, err := NewAddressSource(t.TempDir())
		if err != nil {
			t.Fatalf("NewAddressSource: %v", err)
		}
		addr, err = src.NewDepositAddress(ctx, "smoke-0001")
		if err != nil {
			t.Fatalf("NewDepositAddress: %v", err)
		}
	}

	w, err := NewWatcher(WatcherConfig{RPCURL: url})
	if err != nil {
		t.Fatalf("NewWatcher: %v", err)
	}
	deps, cur, err := w.Poll(ctx, nil, []string{addr})
	if err != nil {
		t.Fatalf("Poll %s: %v", addr, err)
	}
	t.Logf("polled %s: %d deposits, cursor %s", addr, len(deps), cur)
	for _, d := range deps {
		t.Logf("  deposit %s: %d minor units", d.TxID, d.AmountMinor)
	}
}
