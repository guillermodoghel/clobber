package solana

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	solanago "github.com/gagliardetto/solana-go"
)

// sweepFixture wires an Executor that is also the deposit sweeper: a real
// keystore mints a deposit key on disk, and the fake node answers the balance,
// the blockhash and the signature status the sweep reads. No test here touches
// the network.
type sweepFixture struct {
	t          *testing.T
	rpc        *fakeRPC
	ex         *Executor
	dir        string
	keys       *AddressSource
	swapID     string
	depositPub solanago.PublicKey
	vault      solanago.PublicKey

	blockhash      solanago.Hash
	lastValid      uint64
	status         string
	blockhashValid bool
	blockHeight    uint64
	balance        uint64
	sent           []string
}

func newSweepFixture(t *testing.T) *sweepFixture {
	t.Helper()

	vault, err := solanago.NewRandomPrivateKey()
	if err != nil {
		t.Fatalf("vault key: %v", err)
	}
	home := t.TempDir()
	keyPath := filepath.Join(home, "vault.json")
	if err := writeKeyFile(keyPath, vault); err != nil {
		t.Fatalf("writeKeyFile: %v", err)
	}
	keystore, err := NewAddressSource(filepath.Join(home, "deposit-keys"))
	if err != nil {
		t.Fatalf("NewAddressSource: %v", err)
	}
	swapID := "sw_00c0ffee"
	addr, err := keystore.NewDepositAddress(context.Background(), swapID)
	if err != nil {
		t.Fatalf("NewDepositAddress: %v", err)
	}
	depositPub, err := solanago.PublicKeyFromBase58(addr)
	if err != nil {
		t.Fatalf("deposit pubkey: %v", err)
	}

	x := &sweepFixture{
		t:              t,
		rpc:            newFakeRPC(t),
		dir:            filepath.Join(home, "state"),
		keys:           keystore,
		swapID:         swapID,
		depositPub:     depositPub,
		vault:          vault.PublicKey(),
		blockhash:      testHash(1),
		lastValid:      315_000_100,
		status:         "null",
		blockhashValid: true,
		blockHeight:    315_000_400,
		balance:        50_000_000,
	}

	x.rpc.handle("getBalance", func([]json.RawMessage) (string, *rpcError) {
		return fmt.Sprintf(`{"context":{"slot":315000000},"value":%d}`, x.balance), nil
	})
	x.rpc.handle("getLatestBlockhash", func([]json.RawMessage) (string, *rpcError) {
		return fmt.Sprintf(`{"context":{"slot":315000000},"value":{"blockhash":"%s","lastValidBlockHeight":%d}}`,
			x.blockhash, x.lastValid), nil
	})
	x.rpc.handle("sendTransaction", func(params []json.RawMessage) (string, *rpcError) {
		var encoded string
		if err := json.Unmarshal(params[0], &encoded); err != nil {
			t.Fatalf("sendTransaction param: %v", err)
		}
		x.sent = append(x.sent, encoded)
		tx := decodeBroadcast(t, encoded)
		return fmt.Sprintf("%q", tx.Signatures[0].String()), nil
	})
	x.rpc.handle("getSignatureStatuses", func([]json.RawMessage) (string, *rpcError) {
		return fmt.Sprintf(`{"context":{"slot":315000000},"value":[%s]}`, x.status), nil
	})
	x.rpc.handle("isBlockhashValid", func([]json.RawMessage) (string, *rpcError) {
		return fmt.Sprintf(`{"context":{"slot":315000000},"value":%t}`, x.blockhashValid), nil
	})
	x.rpc.handle("getBlockHeight", func([]json.RawMessage) (string, *rpcError) {
		return fmt.Sprintf("%d", x.blockHeight), nil
	})

	ex, err := NewExecutor(ExecutorConfig{
		RPCURL: x.rpc.URL(), StateDir: x.dir, VaultKeyPath: keyPath, Keys: keystore,
	})
	if err != nil {
		t.Fatalf("NewExecutor: %v", err)
	}
	x.ex = ex
	return x
}

func (x *sweepFixture) record() *payoutRecord {
	x.t.Helper()
	raw, err := os.ReadFile(filepath.Join(x.dir, sweepID(x.swapID)+".json"))
	if err != nil {
		x.t.Fatalf("read sweep record: %v", err)
	}
	var rec payoutRecord
	if err := json.Unmarshal(raw, &rec); err != nil {
		x.t.Fatalf("parse sweep record: %v", err)
	}
	return &rec
}

func TestSweepSignsOnceAndDrainsToTheVault(t *testing.T) {
	x := newSweepFixture(t)
	ctx := context.Background()

	txID, swept, err := x.ex.SweepDepositToVault(ctx, x.swapID, x.vault.String())
	if err != nil {
		t.Fatalf("SweepDepositToVault: %v", err)
	}
	if !swept || txID == "" {
		t.Fatalf("swept=%v txID=%q, want a real sweep", swept, txID)
	}
	if len(x.sent) != 1 {
		t.Fatalf("broadcasts = %d, want 1", len(x.sent))
	}

	rec := x.record()
	if rec.Kind != "sweep" {
		t.Errorf("record kind = %q, want sweep", rec.Kind)
	}
	if rec.From != x.depositPub.String() {
		t.Errorf("record from = %s, want the deposit address %s", rec.From, x.depositPub)
	}
	if rec.ToAddress != x.vault.String() {
		t.Errorf("record to = %s, want the vault %s", rec.ToAddress, x.vault)
	}
	// balance minus the one base fee (5000 lamports), everything else moves.
	if want := x.balance - DefaultSweepFeeLamports; rec.Lamports != want {
		t.Errorf("record lamports = %d, want balance minus the fee = %d", rec.Lamports, want)
	}

	tx := decodeBroadcast(t, x.sent[0])
	if got := transferLamports(t, tx); got != x.balance-DefaultSweepFeeLamports {
		t.Errorf("transfer = %d lamports, want %d", got, x.balance-DefaultSweepFeeLamports)
	}
	if !tx.Message.AccountKeys[0].Equals(x.depositPub) {
		t.Errorf("fee payer = %s, want the deposit address %s", tx.Message.AccountKeys[0], x.depositPub)
	}
	if !tx.Message.AccountKeys[1].Equals(x.vault) {
		t.Errorf("recipient = %s, want the vault %s", tx.Message.AccountKeys[1], x.vault)
	}
}

func TestSweepRebroadcastsTheSameBytes(t *testing.T) {
	x := newSweepFixture(t)
	ctx := context.Background()

	first, _, err := x.ex.SweepDepositToVault(ctx, x.swapID, x.vault.String())
	if err != nil {
		t.Fatalf("first sweep: %v", err)
	}

	// The cluster has not seen it and the blockhash is still good: a retry
	// rebroadcasts rather than signing a second sweep.
	x.status = "null"
	x.blockhashValid = true

	second, swept, err := x.ex.SweepDepositToVault(ctx, x.swapID, x.vault.String())
	if err != nil {
		t.Fatalf("second sweep: %v", err)
	}
	if !swept || second != first {
		t.Fatalf("second sweep returned %q swept=%v, want the same signature %q", second, swept, first)
	}
	if len(x.sent) != 2 || x.sent[0] != x.sent[1] {
		t.Fatalf("want two identical broadcasts, got %d and equal=%v", len(x.sent), len(x.sent) == 2 && x.sent[0] == x.sent[1])
	}
	if got := x.rpc.countOf("getLatestBlockhash"); got != 1 {
		t.Fatalf("getLatestBlockhash calls = %d, want 1: the sweep is signed once", got)
	}
	if got := x.rpc.countOf("getBalance"); got != 1 {
		t.Fatalf("getBalance calls = %d, want 1: the amount is fixed at the first signing", got)
	}
	rec := x.record()
	if rec.Signings != 1 || rec.Broadcasts != 2 {
		t.Fatalf("record signings=%d broadcasts=%d, want 1 and 2", rec.Signings, rec.Broadcasts)
	}
}

func TestSweepEmptyOrDustAddressSignsNothing(t *testing.T) {
	ctx := context.Background()
	for _, bal := range []uint64{0, DefaultSweepFeeLamports, DefaultSweepFeeLamports - 1} {
		x := newSweepFixture(t)
		x.balance = bal
		txID, swept, err := x.ex.SweepDepositToVault(ctx, x.swapID, x.vault.String())
		if err != nil {
			t.Fatalf("balance %d: SweepDepositToVault: %v", bal, err)
		}
		if swept || txID != "" {
			t.Fatalf("balance %d: swept=%v txID=%q, want nothing swept", bal, swept, txID)
		}
		if len(x.sent) != 0 {
			t.Fatalf("balance %d: %d broadcasts, want none", bal, len(x.sent))
		}
		if _, err := os.Stat(filepath.Join(x.dir, sweepID(x.swapID)+".json")); !os.IsNotExist(err) {
			t.Fatalf("balance %d: a dust sweep left a record behind: %v", bal, err)
		}
	}
}

func TestSweepResignsOnlyAfterBlockhashExpiry(t *testing.T) {
	x := newSweepFixture(t)
	ctx := context.Background()

	first, _, err := x.ex.SweepDepositToVault(ctx, x.swapID, x.vault.String())
	if err != nil {
		t.Fatalf("first sweep: %v", err)
	}

	// Never seen by the cluster and the blockhash is provably gone: the one
	// moment a second signature is safe.
	x.status = "null"
	x.blockhashValid = false
	x.blockhash = testHash(2)
	x.lastValid = 315_000_500

	second, swept, err := x.ex.SweepDepositToVault(ctx, x.swapID, x.vault.String())
	if err != nil {
		t.Fatalf("sweep after expiry: %v", err)
	}
	if !swept || second == first {
		t.Fatalf("want a fresh signature after expiry, got %q (first %q)", second, first)
	}
	if got := x.rpc.countOf("getLatestBlockhash"); got != 2 {
		t.Fatalf("getLatestBlockhash calls = %d, want 2 (one per signing)", got)
	}
	if got := x.rpc.countOf("getBalance"); got != 1 {
		t.Fatalf("getBalance calls = %d, want 1: the re-sign reuses the fixed amount", got)
	}
	rec := x.record()
	if rec.Signings != 2 || len(rec.Abandoned) != 1 {
		t.Fatalf("record signings=%d abandoned=%d, want 2 and 1", rec.Signings, len(rec.Abandoned))
	}
	if rec.Abandoned[0].Signature != first || rec.Abandoned[0].Reason != "blockhash_expired" {
		t.Fatalf("abandoned = %+v, want %s expired", rec.Abandoned[0], first)
	}
	// The two signed sweeps move the same amount: the re-sign never re-reads a
	// balance that could have moved.
	tx := decodeBroadcast(t, x.sent[1])
	if got := transferLamports(t, tx); got != x.balance-DefaultSweepFeeLamports {
		t.Errorf("replacement transfer = %d lamports, want %d", got, x.balance-DefaultSweepFeeLamports)
	}
}

func TestSweepWithoutAKeystoreIsAConfigError(t *testing.T) {
	x := newExecFixture(t)
	if _, _, err := x.ex.SweepDepositToVault(context.Background(), "sw_1", x.vault.PublicKey().String()); err == nil {
		t.Fatal("an executor with no keystore cannot sweep and must say so")
	}
}
