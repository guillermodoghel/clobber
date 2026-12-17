package cardanosign

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

// sweepExecutor is a testExecutor whose executor is also the deposit sweeper: a
// real keystore mints a per-swap deposit key, and the fake Blockfrost answers
// that address's balance.
type sweepExecutor struct {
	*testExecutor
	keystore    *KeyStore
	swapID      string
	depositAddr string
	depositKey  string
	vault       string
}

func newSweepExecutor(t *testing.T) *sweepExecutor {
	t.Helper()
	keystoreDir := filepath.Join(t.TempDir(), "deposit-keys")
	ks, err := NewKeyStore(keystoreDir, NetworkPreprod)
	if err != nil {
		t.Fatalf("NewKeyStore: %v", err)
	}
	te := newTestExecutor(t, func(cfg *Config) { cfg.Keystore = ks })

	swapID := "sw_c0ffee01"
	depositAddr, err := ks.NewDepositAddress(context.Background(), swapID)
	if err != nil {
		t.Fatalf("NewDepositAddress: %v", err)
	}
	keyPath, err := ks.KeyPath(swapID)
	if err != nil {
		t.Fatalf("KeyPath: %v", err)
	}
	return &sweepExecutor{
		testExecutor: te,
		keystore:     ks,
		swapID:       swapID,
		depositAddr:  depositAddr,
		depositKey:   keyPath,
		vault:        testToAddress,
	}
}

func (s *sweepExecutor) setBalance(lovelace int64) {
	s.bf.mu.Lock()
	defer s.bf.mu.Unlock()
	s.bf.balances[s.depositAddr] = lovelace
}

func TestSweepDrainsTheDepositAddressToTheVault(t *testing.T) {
	s := newSweepExecutor(t)
	s.setBalance(40_000_000)
	ctx := context.Background()

	txID, swept, err := s.SweepDepositToVault(ctx, s.swapID, s.vault)
	if err != nil {
		t.Fatalf("SweepDepositToVault: %v", err)
	}
	if !swept || txID == "" {
		t.Fatalf("swept=%v txID=%q, want a real sweep", swept, txID)
	}

	reqs := s.stub.requests(t)
	if len(reqs) != 1 {
		t.Fatalf("sidecar invoked %d times, want 1", len(reqs))
	}
	req := reqs[0]
	if !req.Sweep {
		t.Error("the sidecar request must carry sweep=true")
	}
	if req.VaultKeyFile != s.depositKey {
		t.Errorf("source wallet = %q, want the deposit key %q", req.VaultKeyFile, s.depositKey)
	}
	if req.ToAddress != s.vault {
		t.Errorf("destination = %q, want the vault %q", req.ToAddress, s.vault)
	}
	if req.WithdrawalID != "sweep-"+s.swapID {
		t.Errorf("withdrawal id = %q, want sweep-%s", req.WithdrawalID, s.swapID)
	}

	rec := s.record(t, "sweep-"+s.swapID)
	if rec.Kind != "sweep" {
		t.Errorf("record kind = %q, want sweep", rec.Kind)
	}
	if rec.State != stateSubmitted || rec.TxID != txID {
		t.Errorf("record state=%s tx=%s, want submitted %s", rec.State, rec.TxID, txID)
	}
}

func TestSweepIsIdempotent(t *testing.T) {
	s := newSweepExecutor(t)
	s.setBalance(40_000_000)
	ctx := context.Background()

	first, _, err := s.SweepDepositToVault(ctx, s.swapID, s.vault)
	if err != nil {
		t.Fatalf("first sweep: %v", err)
	}

	// A second call resolves the recorded sweep (the chain reports it pending,
	// which is a transaction that can still land) and never spawns another
	// sidecar: one deposit address, one drain.
	second, swept, err := s.SweepDepositToVault(ctx, s.swapID, s.vault)
	if err != nil {
		t.Fatalf("second sweep: %v", err)
	}
	if !swept || second != first {
		t.Fatalf("second sweep returned %q swept=%v, want the same tx %q", second, swept, first)
	}
	if n := s.stub.calls(t); n != 1 {
		t.Fatalf("sidecar invoked %d times across two sweeps, want 1", n)
	}
}

func TestSweepEmptyOrDustAddressRunsNoSidecar(t *testing.T) {
	ctx := context.Background()
	for _, bal := range []int64{0, DefaultSweepMinLovelace - 1} {
		s := newSweepExecutor(t)
		s.setBalance(bal)
		txID, swept, err := s.SweepDepositToVault(ctx, s.swapID, s.vault)
		if err != nil {
			t.Fatalf("balance %d: SweepDepositToVault: %v", bal, err)
		}
		if swept || txID != "" {
			t.Fatalf("balance %d: swept=%v txID=%q, want nothing swept", bal, swept, txID)
		}
		if n := s.stub.calls(t); n != 0 {
			t.Fatalf("balance %d: sidecar invoked %d times, want 0", bal, n)
		}
		if _, err := os.Stat(filepath.Join(s.stateDir, "sweep-"+s.swapID+".json")); !os.IsNotExist(err) {
			t.Fatalf("balance %d: a dust sweep left a record behind: %v", bal, err)
		}
	}
}

func TestSweepWithoutAKeystoreIsAConfigError(t *testing.T) {
	te := newTestExecutor(t, nil) // no Keystore configured
	if _, _, err := te.SweepDepositToVault(context.Background(), "sw_1", testToAddress); err == nil {
		t.Fatal("an executor with no keystore cannot sweep and must say so")
	}
}
