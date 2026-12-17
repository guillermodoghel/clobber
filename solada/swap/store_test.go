package swap

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/clobberhq/clobber/solada"
)

func TestStoreWritesThroughAndReloads(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "state.json")
	s, err := Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	now := time.Date(2026, 8, 23, 12, 0, 0, 0, time.UTC)
	if err := s.Mutate(func(f *File) error {
		f.Swaps["sw_1"] = &Swap{
			ID: "sw_1", State: StateAwaitingDeposit, Direction: ADAToSOL,
			DepositChain: solada.ChainCardano, DepositAddress: "addr1", CreatedAt: now,
		}
		return nil
	}); err != nil {
		t.Fatalf("Mutate: %v", err)
	}

	// The write is through to disk before Mutate returns: that is what makes a
	// transition durable before the action it triggers.
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("the state file must exist right after Mutate: %v", err)
	}
	var onDisk File
	if err := json.Unmarshal(raw, &onDisk); err != nil {
		t.Fatalf("the state file must be valid JSON: %v", err)
	}
	if onDisk.Swaps["sw_1"].DepositAddress != "addr1" {
		t.Fatalf("on disk: %+v", onDisk.Swaps["sw_1"])
	}

	reopened, err := Open(path)
	if err != nil {
		t.Fatalf("Open again: %v", err)
	}
	sw, ok := reopened.SwapAt(solada.ChainCardano, "addr1")
	if !ok || sw.ID != "sw_1" {
		t.Fatalf("the address index must survive a restart, got %+v %v", sw, ok)
	}
	if _, ok := reopened.SwapAt(solada.ChainSolana, "addr1"); ok {
		t.Fatal("an address on one chain must not resolve on the other")
	}
}

func TestStoreLeavesNoTemporaryFilesBehind(t *testing.T) {
	dir := t.TempDir()
	s, err := Open(filepath.Join(dir, "state.json"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	for i := 0; i < 5; i++ {
		if err := s.Mutate(func(f *File) error {
			f.Swaps["sw_1"] = &Swap{ID: "sw_1", State: StateQuoted}
			return nil
		}); err != nil {
			t.Fatalf("Mutate: %v", err)
		}
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".soladad-state-") {
			t.Errorf("a temporary file survived the rename: %s", e.Name())
		}
	}
	if len(entries) != 1 {
		t.Errorf("the directory holds %d entries, want just the state file", len(entries))
	}
}

func TestStoreRollsBackWhenTheMutationFails(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "state.json"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	want := os.ErrInvalid
	if err := s.Mutate(func(f *File) error {
		f.Swaps["sw_ghost"] = &Swap{ID: "sw_ghost"}
		return want
	}); err != want {
		t.Fatalf("Mutate returned %v, want the mutation's own error", err)
	}
	if _, ok := s.Get("sw_ghost"); ok {
		t.Fatal("a failed mutation must leave nothing behind")
	}
}

func TestStoreRefusesAFileItCannotParse(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	if err := os.WriteFile(path, []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(path); err == nil {
		t.Fatal("a corrupt state file must be an error: starting empty would abandon in-flight swaps silently")
	}
}

func TestCursorRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	s, err := Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if cur := s.Cursor(solada.ChainSolana); cur != nil {
		t.Fatalf("a fresh store has no cursor, got %q", cur)
	}
	if err := s.SetCursor(solada.ChainSolana, solada.Cursor("slot:12345")); err != nil {
		t.Fatalf("SetCursor: %v", err)
	}
	reopened, err := Open(path)
	if err != nil {
		t.Fatalf("Open again: %v", err)
	}
	if got := string(reopened.Cursor(solada.ChainSolana)); got != "slot:12345" {
		t.Fatalf("cursor %q after a restart", got)
	}
	if got := reopened.Cursor(solada.ChainCardano); got != nil {
		t.Fatalf("the other chain's cursor is not this one's, got %q", got)
	}
}
