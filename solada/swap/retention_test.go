package swap

import (
	"context"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/clobberhq/clobber/solada"
	"github.com/clobberhq/clobber/solada/fake"
	"github.com/clobberhq/clobber/solada/solana"
)

// sweepHarness is a daemon wired for the retention sweep. The Solana side uses a
// real solana keystore as its address source, so a deposit mints a real key file
// on disk that the sweep can be seen deleting; the Cardano side keeps the fake
// address source, which does not implement RemoveKey, so the same sweep exercises
// the path where only the store row is removed.
type sweepHarness struct {
	t         *testing.T
	path      string
	api       *stubClobber
	sol       *fake.Chain
	ada       *fake.Chain
	solKeys   *solana.AddressSource
	solKeyDir string
	now       time.Time
	ids       int
	orch      *Orchestrator
	chain     map[solada.Chain]ChainSet
	retention time.Duration
	grace     time.Duration
	sweep     bool
}

// newSweepHarness builds a retention harness with the deposit sweeper off, which
// is what the retention tests exercise.
func newSweepHarness(t *testing.T, retention, grace time.Duration) *sweepHarness {
	return buildSweepHarness(t, retention, grace, false)
}

// newSweepingHarness builds the same harness with the deposit sweeper on. Both
// chains carry a vault address, and the fake executors are the sweepers, so a
// credited deposit is recycled into the vault before its key is ever reaped.
func newSweepingHarness(t *testing.T, retention, grace time.Duration) *sweepHarness {
	return buildSweepHarness(t, retention, grace, true)
}

func buildSweepHarness(t *testing.T, retention, grace time.Duration, sweep bool) *sweepHarness {
	t.Helper()
	solKeyDir := filepath.Join(t.TempDir(), "solana-keys")
	solKeys, err := solana.NewAddressSource(solKeyDir)
	if err != nil {
		t.Fatalf("NewAddressSource: %v", err)
	}
	h := &sweepHarness{
		t:         t,
		path:      filepath.Join(t.TempDir(), "state.json"),
		api:       newStubClobber(),
		sol:       fake.New(solada.ChainSolana),
		ada:       fake.New(solada.ChainCardano),
		solKeys:   solKeys,
		solKeyDir: solKeyDir,
		now:       time.Date(2026, 8, 23, 12, 0, 0, 0, time.UTC),
		retention: retention,
		grace:     grace,
		sweep:     sweep,
	}
	h.chain = map[solada.Chain]ChainSet{
		solada.ChainSolana: {
			Chain: solada.ChainSolana, Currency: "SOL", Scale: solada.ScaleSOL, Confirmations: 1,
			MinMinor: solMinor(t, "0.01"), MaxMinor: solMinor(t, "5"), MinPayoutMinor: solMinor(t, "0.01"),
			VaultAddress: "sol-vault", Watcher: h.sol, Executor: h.sol, Addresses: h.solKeys,
			ExplorerTx: "https://example.invalid/sol/%s",
		},
		solada.ChainCardano: {
			Chain: solada.ChainCardano, Currency: "ADA", Scale: solada.ScaleADA, Confirmations: 15,
			MinMinor: adaMinor(t, "5"), MaxMinor: adaMinor(t, "2000"), MinPayoutMinor: adaMinor(t, "2"),
			VaultAddress: "ada-vault", Watcher: h.ada, Executor: h.ada, Addresses: h.ada,
			ExplorerTx: "https://example.invalid/ada/%s",
		},
	}
	h.start()
	return h
}

func (h *sweepHarness) start() {
	h.t.Helper()
	store, err := Open(h.path)
	if err != nil {
		h.t.Fatalf("Open: %v", err)
	}
	market, err := DiscoverMarket(context.Background(), h.api, "SOL-ADA")
	if err != nil {
		h.t.Fatalf("DiscoverMarket: %v", err)
	}
	orch, err := New(Config{
		Store: store, Market: market, Admin: h.api, Trading: h.api, Chains: h.chain,
		SwapTTL: 30 * time.Minute, LateDepositGrace: h.grace, TerminalRetention: h.retention,
		SweepDeposits: h.sweep,
		SlippageBps:   50, AccountPrefix: "solada", QuoteTTL: 0,
		Now:   func() time.Time { return h.now },
		NewID: func() string { h.ids++; return "sw_" + strconv.Itoa(h.ids) },
		Log:   slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		h.t.Fatalf("New: %v", err)
	}
	h.orch = orch
}

func (h *sweepHarness) step() {
	h.t.Helper()
	if err := h.orch.Step(context.Background()); err != nil {
		h.t.Fatalf("Step: %v", err)
	}
}

func (h *sweepHarness) create(dir Direction) Swap {
	h.t.Helper()
	sw, err := h.orch.Create(context.Background(), CreateRequest{
		Direction: dir, ToAddress: "user-wallet", ClientIP: "203.0.113.9",
	})
	if err != nil {
		h.t.Fatalf("Create: %v", err)
	}
	return sw
}

// driveDone runs a swap to done. SOL to ADA deposits on the real Solana keystore
// (a real key file), ADA to SOL on the fake Cardano source (no key file).
func (h *sweepHarness) driveDone(dir Direction) Swap {
	h.t.Helper()
	sw := h.create(dir)
	if dir == SOLToADA {
		h.sol.Deposit(sw.DepositAddress, solChain(h.t, 1_000)+solChain(h.t, 1)/2)
	} else {
		h.ada.Deposit(sw.DepositAddress, adaChain(h.t, 100_000_000))
	}
	for i := 0; i < 10; i++ {
		cur, ok := h.orch.Get(sw.ID)
		if !ok {
			h.t.Fatalf("swap %s vanished mid-drive", sw.ID)
		}
		if cur.State == StateDone {
			return cur
		}
		if cur.State == StateFailed {
			h.t.Fatalf("swap %s failed: %s", sw.ID, cur.FailReason)
		}
		h.step()
	}
	sw, _ = h.orch.Get(sw.ID)
	h.t.Fatalf("swap %s did not reach done, stuck at %s", sw.ID, sw.State)
	return sw
}

func (h *sweepHarness) solKeyPath(swapID string) string {
	return filepath.Join(h.solKeyDir, swapID+".json")
}

// TestRetentionSweepDeletesKeyAndRow is the core case: a terminal swap older than
// the retention window has its deposit key file deleted and its store row removed.
func TestRetentionSweepDeletesKeyAndRow(t *testing.T) {
	h := newSweepHarness(t, 2*time.Hour, time.Hour)
	sw := h.driveDone(SOLToADA)

	keyPath := h.solKeyPath(sw.ID)
	if _, err := os.Stat(keyPath); err != nil {
		t.Fatalf("the deposit key file should exist while the swap does: %v", err)
	}
	terminal, _ := h.orch.Get(sw.ID)
	if terminal.TerminalAt.IsZero() {
		t.Fatal("a done swap must carry a TerminalAt stamp")
	}

	// Move past the retention window and run the maintenance pass.
	h.now = terminal.TerminalAt.Add(3 * time.Hour)
	h.step()

	if _, ok := h.orch.Get(sw.ID); ok {
		t.Error("the swap row should be gone after the sweep")
	}
	if _, err := os.Stat(keyPath); !os.IsNotExist(err) {
		t.Errorf("the deposit key file should be deleted, stat err = %v", err)
	}
}

// TestRetentionSweepLeavesYoungTerminalSwaps: a terminal swap inside the window
// keeps its row and its key.
func TestRetentionSweepLeavesYoungTerminalSwaps(t *testing.T) {
	h := newSweepHarness(t, 48*time.Hour, time.Hour)
	sw := h.driveDone(SOLToADA)

	// Ten hours later, well inside the 48h window.
	h.now = h.now.Add(10 * time.Hour)
	h.step()

	if _, ok := h.orch.Get(sw.ID); !ok {
		t.Error("a swap still inside the retention window must not be swept")
	}
	if _, err := os.Stat(h.solKeyPath(sw.ID)); err != nil {
		t.Errorf("its key file must survive too: %v", err)
	}
}

// TestRetentionSweepSpareSwapsWithinGrace: an expired swap still inside its
// late-deposit grace is never swept, because the retention window sits far above
// the grace. The same swap is reaped once it is old enough.
func TestRetentionSweepSpareSwapsWithinGrace(t *testing.T) {
	// Retention 90m, grace 60m: retention is above grace, as New requires.
	h := newSweepHarness(t, 90*time.Minute, 60*time.Minute)
	sw := h.create(SOLToADA)

	// No deposit before the 30m TTL: the swap expires.
	h.now = h.now.Add(31 * time.Minute)
	h.step()
	exp := h.mustGet(sw.ID)
	if exp.State != StateExpired {
		t.Fatalf("swap is %s, want expired", exp.State)
	}
	if exp.TerminalAt.IsZero() {
		t.Fatal("an expired swap must carry a TerminalAt stamp")
	}

	// 50 minutes after it expired: still inside the 60m grace, and only 50m into
	// the 90m retention. It must not be swept.
	h.now = exp.TerminalAt.Add(50 * time.Minute)
	h.step()
	if _, ok := h.orch.Get(sw.ID); !ok {
		t.Fatal("a swap still inside its late-deposit grace must never be swept")
	}

	// Past the retention window: now it goes.
	h.now = exp.TerminalAt.Add(91 * time.Minute)
	h.step()
	if _, ok := h.orch.Get(sw.ID); ok {
		t.Error("an expired swap older than the retention window should be swept")
	}
}

// TestRetentionSweepRemovesRowForAdapterWithoutRemoveKey: the Cardano fake source
// does not implement RemoveKey, yet the store row is still removed. The sweep must
// never depend on the adapter advertising deletion.
func TestRetentionSweepRemovesRowForAdapterWithoutRemoveKey(t *testing.T) {
	h := newSweepHarness(t, 2*time.Hour, time.Hour)
	sw := h.driveDone(ADAToSOL) // deposits on the fake Cardano source

	if _, ok := h.chain[solada.ChainCardano].Addresses.(interface{ RemoveKey(string) error }); ok {
		t.Fatal("this test needs the Cardano address source to lack RemoveKey")
	}

	h.now = h.now.Add(3 * time.Hour)
	h.step()

	if _, ok := h.orch.Get(sw.ID); ok {
		t.Error("the store row must be removed even when the adapter cannot delete a key")
	}
}

// TestRetentionSweepCrashSafeAndIdempotent: deleting the key first and the row
// second means a crash in between resumes cleanly, and a second sweep is a no-op.
// The test forces the crash by deleting the key file out from under the sweep,
// which is exactly the state a daemon that died after the key delete would find.
func TestRetentionSweepCrashSafeAndIdempotent(t *testing.T) {
	h := newSweepHarness(t, 2*time.Hour, time.Hour)
	sw := h.driveDone(SOLToADA)
	keyPath := h.solKeyPath(sw.ID)

	// Simulate a crash right after the key file was deleted but before the row
	// was removed: the file is gone, the row is not.
	if err := os.Remove(keyPath); err != nil {
		t.Fatalf("pre-deleting the key file: %v", err)
	}

	h.now = h.now.Add(3 * time.Hour)
	h.step() // the sweep meets a missing key file and must not fail
	if _, ok := h.orch.Get(sw.ID); ok {
		t.Error("the row should be removed even though the key file was already gone")
	}

	// A second sweep has nothing left to do and must be a clean no-op.
	before := len(h.orch.store.List())
	h.step()
	if after := len(h.orch.store.List()); after != before {
		t.Errorf("a second sweep changed the store: %d then %d", before, after)
	}
}

func (h *sweepHarness) mustGet(id string) Swap {
	h.t.Helper()
	sw, ok := h.orch.Get(id)
	if !ok {
		h.t.Fatalf("no swap %s", id)
	}
	return sw
}
