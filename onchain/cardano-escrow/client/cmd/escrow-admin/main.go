// Command escrow-admin is the operator tool for the Cardano escrow: genesis
// fund (mint the one-shot thread token and create the escrow UTxO with the
// cell key in its datum), top up, and read its state. It is the setup half; the
// payout path lives in soladad. Testnet reference tool.
//
// The escrow instance parameters (script address, applied validator CBOR, the
// state token policy id and name) are derived out of band from `aiken build`
// plus the chosen genesis output ref; see onchain/cardano-escrow/README.md and
// the derive step. This tool consumes those, it does not derive them.
package main

import (
	"context"
	"flag"
	"fmt"
	"os"

	client "github.com/clobberhq/clobber/onchain/cardano-escrow/client"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "escrow-admin:", err)
		os.Exit(1)
	}
}

func run() error {
	action := flag.String("action", "show", "genesis | fund | show | redeemed")
	network := flag.String("network", "preprod", "preprod | preview")
	scriptAddr := flag.String("script-address", "", "escrow validator bech32 script address (addr_test...)")
	spendCBOR := flag.String("spend-script-cbor", "", "applied escrow spend validator, hex")
	statePolicy := flag.String("state-policy-id", "", "escrow state (thread) token policy id, hex")
	stateName := flag.String("state-name-hex", "", "escrow state token asset name, hex")
	cellVK := flag.String("cell-vk-hex", "", "cell ed25519 verification key for the datum, 64 hex chars (genesis only)")
	mintCBOR := flag.String("mint-script-cbor", "", "applied one-shot state-token minting policy, hex (genesis only)")
	genesisTx := flag.String("genesis-txhash", "", "tx hash of the output the genesis mint consumes (genesis only)")
	genesisIdx := flag.Int("genesis-index", 0, "output index paired with -genesis-txhash (genesis only)")
	opKey := flag.String("operator-key-file", "", "operator signing key file (.skey); exactly one of this or -operator-mnemonic-file")
	opMnemonic := flag.String("operator-mnemonic-file", "", "operator mnemonic file; exactly one of this or -operator-key-file")
	bfKey := flag.String("blockfrost-key", os.Getenv("SOLADA_BLOCKFROST_KEY"), "Blockfrost project id; defaults to SOLADA_BLOCKFROST_KEY")
	bfURL := flag.String("blockfrost-url", "", "Blockfrost base URL; empty uses the client default for the network")
	sidecar := flag.String("sidecar", "", "path to the escrow sidecar index.js")
	nodeBin := flag.String("node-bin", "node", "node binary name")
	amount := flag.Int64("amount-lovelace", 0, "lovelace to fund (genesis or top up)")
	swapID := flag.String("swap-id", "", "swap id to check (redeemed)")
	flag.Parse()

	cfg := client.Config{
		Network:              *network,
		ScriptAddress:        *scriptAddr,
		SpendScriptCBOR:      *spendCBOR,
		StatePolicyID:        *statePolicy,
		StateNameHex:         *stateName,
		CellVKHex:            *cellVK,
		MintScriptCBOR:       *mintCBOR,
		GenesisTxHash:        *genesisTx,
		GenesisIndex:         *genesisIdx,
		OperatorKeyFile:      *opKey,
		OperatorMnemonicFile: *opMnemonic,
		BlockfrostKey:        *bfKey,
		BlockfrostURL:        *bfURL,
		NodeBin:              *nodeBin,
		SidecarScript:        *sidecar,
	}
	c, err := client.New(cfg)
	if err != nil {
		return err
	}
	ctx := context.Background()

	switch *action {
	case "genesis", "fund":
		if *amount <= 0 {
			return fmt.Errorf("-amount-lovelace must be positive")
		}
		txID, err := c.Fund(ctx, *amount)
		if err != nil {
			return fmt.Errorf("fund: %w", err)
		}
		fmt.Printf("funded %d lovelace to escrow %s\n  tx: %s\n", *amount, *scriptAddr, txID)
	case "show":
		bal, err := c.Balance(ctx)
		if err != nil {
			return fmt.Errorf("balance: %w", err)
		}
		fmt.Printf("escrow balance: %d lovelace (%.6f ADA)\n", bal, float64(bal)/1e6)
	case "redeemed":
		if *swapID == "" {
			return fmt.Errorf("-swap-id is required for redeemed")
		}
		done, err := c.IsRedeemed(ctx, *swapID)
		if err != nil {
			return fmt.Errorf("redeemed: %w", err)
		}
		fmt.Printf("swap %s redeemed: %v\n", *swapID, done)
	default:
		return fmt.Errorf("unknown action %q", *action)
	}
	return nil
}
