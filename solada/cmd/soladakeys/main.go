// Command soladakeys mints a chain vault key for the Solada corridor and
// prints the address the operator must fund, plus the key file soladad's
// -solana-vault-key or -cardano-vault-key flag points at.
//
// It reuses the per-swap keystores with the reserved id "vault", which are
// idempotent by construction: running it twice prints the same address and
// never overwrites a key. Closing the loop A4's report left open: the three
// lines that print the funding address now have a home.
//
// Usage:
//
//	soladakeys -chain solana  -dir /data/solada/solana-vault
//	soladakeys -chain cardano -dir /data/solada/cardano-vault [-network preprod]
package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"path/filepath"

	"github.com/clobberhq/clobber/solada/cardanosign"
	"github.com/clobberhq/clobber/solada/solana"
)

const vaultID = "vault"

func main() {
	if err := run(os.Args[1:], os.Stdout); err != nil {
		fmt.Fprintf(os.Stderr, "soladakeys: %v\n", err)
		os.Exit(1)
	}
}

func run(args []string, out *os.File) error {
	fs := flag.NewFlagSet("soladakeys", flag.ContinueOnError)
	chain := fs.String("chain", "", "solana or cardano")
	dir := fs.String("dir", "", "directory to hold the vault key (created 0700 if absent)")
	network := fs.String("network", string(cardanosign.NetworkPreprod),
		"cardano network: preprod, preview or mainnet")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *dir == "" {
		return fmt.Errorf("-dir is required")
	}

	switch *chain {
	case "solana":
		src, err := solana.NewAddressSource(*dir)
		if err != nil {
			return err
		}
		addr, err := src.NewDepositAddress(context.Background(), vaultID)
		if err != nil {
			return err
		}
		path, err := vaultFile(*dir)
		if err != nil {
			return err
		}
		fmt.Fprintf(out, "chain:    solana\naddress:  %s\nkey file: %s\n", addr, path)
		fmt.Fprintf(out, "fund it:  solana airdrop (devnet), then point -solana-vault-key at the key file\n")
	case "cardano":
		net := cardanosign.Network(*network)
		ks, err := cardanosign.NewKeyStore(*dir, net)
		if err != nil {
			return err
		}
		addr, err := ks.NewDepositAddress(context.Background(), vaultID)
		if err != nil {
			return err
		}
		path, err := ks.KeyPath(vaultID)
		if err != nil {
			return err
		}
		fmt.Fprintf(out, "chain:    cardano (%s)\naddress:  %s\nkey file: %s\n", net, addr, path)
		fmt.Fprintf(out, "fund it:  the %s faucet, then point -cardano-vault-key at the key file\n", net)
	default:
		return fmt.Errorf("-chain must be solana or cardano, got %q", *chain)
	}
	return nil
}

// vaultFile finds the key file the solana keystore wrote for the vault id,
// whose exact name is the keystore's business.
func vaultFile(dir string) (string, error) {
	matches, err := filepath.Glob(filepath.Join(dir, vaultID+"*"))
	if err != nil || len(matches) != 1 {
		return "", fmt.Errorf("expected one %s* key file in %s, found %d", vaultID, dir, len(matches))
	}
	return matches[0], nil
}
