// Command escrow-admin is the operator tool for the Solana escrow: initialize an
// escrow with the cell's attestation public key, fund it, and read its state. It
// is the setup half; the payout path lives in soladad. Testnet reference tool.
package main

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"os"

	client "github.com/clobberhq/clobber/onchain/solana-escrow/client"
	"github.com/clobberhq/clobber/solada/attest"
	solanago "github.com/gagliardetto/solana-go"
)

// signerResponse is what clobberd's POST /admin/v1/attestations returns: the
// attestation fields plus the cell pubkey and signature, all bytes as hex.
type signerResponse struct {
	Attestation struct {
		CellID      string `json:"cell_id"`
		Market      string `json:"market"`
		SwapID      string `json:"swap_id"`
		Chain       uint8  `json:"chain"`
		Recipient   string `json:"recipient"`
		Currency    string `json:"currency"`
		AmountMinor uint64 `json:"amount_minor"`
		SettleSeq   uint64 `json:"settle_seq"`
		IssuedAt    int64  `json:"issued_at"`
		Expiry      int64  `json:"expiry"`
	} `json:"attestation"`
	PubKey string `json:"pubkey"`
	Sig    string `json:"signature"`
}

func loadSigned(path string) (attest.Signed, error) {
	var out attest.Signed
	raw, err := os.ReadFile(path)
	if err != nil {
		return out, err
	}
	var r signerResponse
	if err := json.Unmarshal(raw, &r); err != nil {
		return out, fmt.Errorf("attestation json: %w", err)
	}
	rcpt, err := hex.DecodeString(r.Attestation.Recipient)
	if err != nil {
		return out, fmt.Errorf("recipient hex: %w", err)
	}
	pub, err := hex.DecodeString(r.PubKey)
	if err != nil {
		return out, fmt.Errorf("pubkey hex: %w", err)
	}
	sig, err := hex.DecodeString(r.Sig)
	if err != nil {
		return out, fmt.Errorf("signature hex: %w", err)
	}
	out.Attestation = attest.Attestation{
		CellID:      r.Attestation.CellID,
		Market:      r.Attestation.Market,
		SwapID:      r.Attestation.SwapID,
		Chain:       attest.Chain(r.Attestation.Chain),
		Recipient:   rcpt,
		Currency:    r.Attestation.Currency,
		AmountMinor: r.Attestation.AmountMinor,
		SettleSeq:   r.Attestation.SettleSeq,
		IssuedAt:    r.Attestation.IssuedAt,
		Expiry:      r.Attestation.Expiry,
	}
	out.PubKey = pub
	out.Sig = sig
	return out, nil
}

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "escrow-admin:", err)
		os.Exit(1)
	}
}

func run() error {
	action := flag.String("action", "init", "init | fund | show")
	programID := flag.String("program-id", "", "deployed escrow program id")
	cellHex := flag.String("cell-pubkey", "", "cell ed25519 pubkey, 64 hex chars (for init)")
	keypair := flag.String("keypair", "", "payer/authority keypair file (solana-keygen json)")
	rpc := flag.String("rpc", "", "RPC url; empty means devnet default")
	fundLamports := flag.Uint64("fund-lamports", 0, "lamports to fund (for fund)")
	attestFile := flag.String("attestation", "", "path to the signer's attestation JSON (for payout)")
	flag.Parse()

	pid, err := solanago.PublicKeyFromBase58(*programID)
	if err != nil {
		return fmt.Errorf("program-id: %w", err)
	}
	payer, err := solanago.PrivateKeyFromSolanaKeygenFile(*keypair)
	if err != nil {
		return fmt.Errorf("keypair: %w", err)
	}
	c, err := client.NewClient(client.Config{RPCURL: *rpc, ProgramID: pid, Payer: payer})
	if err != nil {
		return err
	}
	ctx := context.Background()

	switch *action {
	case "init":
		raw, err := hex.DecodeString(*cellHex)
		if err != nil || len(raw) != 32 {
			return fmt.Errorf("cell-pubkey must be 64 hex chars (32 bytes)")
		}
		var cell [32]byte
		copy(cell[:], raw)
		sig, err := c.Initialize(ctx, cell, 1)
		if err != nil {
			return err
		}
		fmt.Printf("initialized escrow, chain=solana, cell=%s\n  tx: %s\n", *cellHex, sig)
	case "fund":
		sig, err := c.Fund(ctx, int64(*fundLamports))
		if err != nil {
			return err
		}
		fmt.Printf("funded %d lamports\n  tx: %s\n", *fundLamports, sig)
	case "payout":
		signed, err := loadSigned(*attestFile)
		if err != nil {
			return err
		}
		sig, err := c.Payout(ctx, signed)
		if err != nil {
			return fmt.Errorf("payout: %w", err)
		}
		fmt.Printf("payout released to %x, %d lamports, swap %s\n  tx: %s\n",
			signed.Attestation.Recipient, signed.Attestation.AmountMinor, signed.Attestation.SwapID, sig)
	case "show":
		bal, err := c.Balance(ctx)
		if err != nil {
			return err
		}
		fmt.Printf("escrow vault balance: %d lamports (%.6f SOL)\n", bal, float64(bal)/1e9)
	default:
		return fmt.Errorf("unknown action %q", *action)
	}
	return nil
}
