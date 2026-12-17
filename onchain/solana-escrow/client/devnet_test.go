package client

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"

	solanago "github.com/gagliardetto/solana-go"
)

// TestDevnetSmoke is the only test here that touches the network, and it is
// skipped unless SOLADA_SOLANA_DEVNET_ESCROW is set. It is read only: it derives
// the escrow and vault PDAs for a configured program and authority, reads the
// vault balance, and checks whether a swap id is redeemed. It never funds, never
// pays out, never spends. A full round trip (initialize, fund, payout) needs a
// funded payer and a deployed program and is driven by the Anchor tests
// (anchor test) and, on devnet, by soladad, not from a Go unit test.
//
//	SOLADA_SOLANA_DEVNET_ESCROW=1 \
//	SOLADA_SOLANA_ESCROW_PROGRAM=<program pubkey> \
//	SOLADA_SOLANA_ESCROW_AUTHORITY=<authority pubkey> \
//	go test ./client/ -run TestDevnetSmoke -v
//
// SOLADA_SOLANA_RPC_URL overrides the endpoint (default devnet).
func TestDevnetSmoke(t *testing.T) {
	if os.Getenv("SOLADA_SOLANA_DEVNET_ESCROW") == "" {
		t.Skip("set SOLADA_SOLANA_DEVNET_ESCROW=1 to run the live devnet smoke test")
	}
	programStr := os.Getenv("SOLADA_SOLANA_ESCROW_PROGRAM")
	if programStr == "" {
		t.Skip("set SOLADA_SOLANA_ESCROW_PROGRAM to the deployed program pubkey")
	}
	programID, err := solanago.PublicKeyFromBase58(strings.TrimSpace(programStr))
	if err != nil {
		t.Fatalf("SOLADA_SOLANA_ESCROW_PROGRAM: %v", err)
	}

	// The authority identifies the escrow PDA. If not provided, use a throwaway
	// key: the read still exercises the RPC path, it just reads an empty vault.
	var authority solanago.PublicKey
	if a := os.Getenv("SOLADA_SOLANA_ESCROW_AUTHORITY"); a != "" {
		authority, err = solanago.PublicKeyFromBase58(strings.TrimSpace(a))
		if err != nil {
			t.Fatalf("SOLADA_SOLANA_ESCROW_AUTHORITY: %v", err)
		}
	}

	url := os.Getenv("SOLADA_SOLANA_RPC_URL")
	if url == "" {
		url = DefaultRPCURL
	}

	// A read-only client needs a payer only to satisfy the config; a throwaway
	// key is fine since this test never signs or sends.
	throwaway := solanago.PrivateKey(ed25519.NewKeyFromSeed(make([]byte, 32)))
	c, err := NewClient(Config{RPCURL: url, ProgramID: programID, Authority: authority, Payer: throwaway})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	bal, err := c.Balance(ctx)
	if err != nil {
		t.Fatalf("Balance: %v", err)
	}
	t.Logf("escrow %s vault %s balance %d lamports", c.EscrowAddress(), c.VaultAddress(), bal)

	swapID := os.Getenv("SOLADA_SOLANA_ESCROW_SWAP_ID")
	if swapID == "" {
		swapID = "smoke-swap-0001"
	}
	red, err := c.IsRedeemed(ctx, swapID)
	if err != nil {
		t.Fatalf("IsRedeemed: %v", err)
	}
	t.Logf("swap %q redeemed on chain: %v", swapID, red)

	// Sanity dump so a failing smoke run is debuggable.
	info := map[string]string{
		"program":   programID.String(),
		"authority": authority.String(),
		"escrow":    c.EscrowAddress().String(),
		"vault":     c.VaultAddress().String(),
		"redeemed":  c.RedeemedAddress(swapID).String(),
	}
	dump, _ := json.MarshalIndent(info, "", "  ")
	t.Logf("addresses:\n%s", dump)
}
