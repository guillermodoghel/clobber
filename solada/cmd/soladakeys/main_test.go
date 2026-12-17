package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Minting is idempotent per keystore: the second run prints the same address
// and leaves the same single key file behind.
func TestMintIsIdempotent(t *testing.T) {
	for _, chain := range []string{"solana", "cardano"} {
		t.Run(chain, func(t *testing.T) {
			dir := t.TempDir()
			first := captureRun(t, chain, dir)
			second := captureRun(t, chain, dir)
			if first != second {
				t.Fatalf("second run differs:\n%s\nvs\n%s", first, second)
			}
			files, err := filepath.Glob(filepath.Join(dir, "vault*"))
			if err != nil || len(files) != 1 {
				t.Fatalf("vault key files = %v, want exactly one", files)
			}
			if chain == "cardano" && !strings.Contains(first, "addr_test1") {
				t.Fatalf("preprod address missing from output:\n%s", first)
			}
		})
	}
}

func TestRefusesUnknownChain(t *testing.T) {
	if err := run([]string{"-chain", "dogecoin", "-dir", t.TempDir()}, os.Stdout); err == nil {
		t.Fatal("unknown chain accepted")
	}
	if err := run([]string{"-chain", "solana"}, os.Stdout); err == nil {
		t.Fatal("missing -dir accepted")
	}
}

func captureRun(t *testing.T, chain, dir string) string {
	t.Helper()
	f, err := os.CreateTemp(t.TempDir(), "out")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := run([]string{"-chain", chain, "-dir", dir}, f); err != nil {
		t.Fatalf("run %s: %v", chain, err)
	}
	out, err := os.ReadFile(f.Name())
	if err != nil {
		t.Fatal(err)
	}
	return string(out)
}
