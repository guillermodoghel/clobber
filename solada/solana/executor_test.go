package solana

import (
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/clobberhq/clobber/solada"
	bin "github.com/gagliardetto/binary"
	solanago "github.com/gagliardetto/solana-go"
)

// execFixture wires an Executor to a fake node whose answers the test moves
// around: the blockhash it hands out, whether that blockhash is still valid,
// and what the cluster knows about a signature.
type execFixture struct {
	t     *testing.T
	rpc   *fakeRPC
	ex    *Executor
	dir   string
	vault solanago.PrivateKey

	blockhash solanago.Hash
	lastValid uint64
	// status is the JSON element getSignatureStatuses returns for the queried
	// signature. "null" means the cluster has never heard of it.
	status         string
	blockhashValid bool
	blockHeight    uint64
	sendErr        *rpcError
	sent           []string
}

func newExecFixture(t *testing.T) *execFixture {
	t.Helper()

	vault, err := solanago.NewRandomPrivateKey()
	if err != nil {
		t.Fatalf("NewRandomPrivateKey: %v", err)
	}
	home := t.TempDir()
	keyPath := filepath.Join(home, "vault.json")
	if err := writeKeyFile(keyPath, vault); err != nil {
		t.Fatalf("writeKeyFile: %v", err)
	}
	stateDir := filepath.Join(home, "state")

	x := &execFixture{
		t:              t,
		rpc:            newFakeRPC(t),
		dir:            stateDir,
		vault:          vault,
		blockhash:      testHash(1),
		lastValid:      315_000_100,
		status:         "null",
		blockhashValid: true,
		// Well past lastValid: a node that is caught up.
		blockHeight: 315_000_400,
	}

	x.rpc.handle("getLatestBlockhash", func([]json.RawMessage) (string, *rpcError) {
		return fmt.Sprintf(`{"context":{"slot":315000000},"value":{"blockhash":"%s","lastValidBlockHeight":%d}}`,
			x.blockhash, x.lastValid), nil
	})
	x.rpc.handle("sendTransaction", func(params []json.RawMessage) (string, *rpcError) {
		var encoded string
		if err := json.Unmarshal(params[0], &encoded); err != nil {
			t.Fatalf("sendTransaction param: %v", err)
		}
		if x.sendErr != nil {
			return "", x.sendErr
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

	ex, err := NewExecutor(ExecutorConfig{RPCURL: x.rpc.URL(), StateDir: stateDir, VaultKeyPath: keyPath})
	if err != nil {
		t.Fatalf("NewExecutor: %v", err)
	}
	x.ex = ex
	return x
}

func (x *execFixture) record(withdrawalID string) *payoutRecord {
	x.t.Helper()
	raw, err := os.ReadFile(filepath.Join(x.dir, withdrawalID+".json"))
	if err != nil {
		x.t.Fatalf("read record: %v", err)
	}
	var rec payoutRecord
	if err := json.Unmarshal(raw, &rec); err != nil {
		x.t.Fatalf("parse record: %v", err)
	}
	return &rec
}

func decodeBroadcast(t *testing.T, encoded string) *solanago.Transaction {
	t.Helper()
	raw, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		t.Fatalf("broadcast payload is not base64: %v", err)
	}
	tx, err := solanago.TransactionFromDecoder(bin.NewBinDecoder(raw))
	if err != nil {
		t.Fatalf("broadcast payload is not a transaction: %v", err)
	}
	if len(tx.Signatures) == 0 {
		t.Fatal("broadcast payload carries no signature")
	}
	return tx
}

// transferLamports reads the amount out of a system transfer instruction:
// a 4 byte little endian instruction index (2 is Transfer) then u64 lamports.
func transferLamports(t *testing.T, tx *solanago.Transaction) uint64 {
	t.Helper()
	if len(tx.Message.Instructions) != 1 {
		t.Fatalf("transaction carries %d instructions, want 1", len(tx.Message.Instructions))
	}
	data := tx.Message.Instructions[0].Data
	if len(data) != 12 {
		t.Fatalf("transfer data is %d bytes, want 12", len(data))
	}
	if got := binary.LittleEndian.Uint32(data[:4]); got != 2 {
		t.Fatalf("system instruction index = %d, want 2 (Transfer)", got)
	}
	return binary.LittleEndian.Uint64(data[4:])
}

func samplePayout(to solanago.PublicKey) solada.Payout {
	return solada.Payout{
		Chain:        solada.ChainSolana,
		WithdrawalID: "wd-0001",
		ToAddress:    to.String(),
		AmountMinor:  12_345,
	}
}

func TestExecutorSignsOnceAndRebroadcastsTheSameBytes(t *testing.T) {
	x := newExecFixture(t)
	to := testPubkey(70)
	p := samplePayout(to)
	ctx := context.Background()

	first, err := x.ex.Send(ctx, p)
	if err != nil {
		t.Fatalf("Send: %v", err)
	}

	// The cluster has not seen it yet and the blockhash is still good: the
	// retry rebroadcasts rather than signing anything new.
	x.status = "null"
	x.blockhashValid = true

	second, err := x.ex.Send(ctx, p)
	if err != nil {
		t.Fatalf("Send again: %v", err)
	}
	if second != first {
		t.Fatalf("second Send returned signature %s, want %s", second, first)
	}
	if len(x.sent) != 2 {
		t.Fatalf("broadcasts = %d, want 2", len(x.sent))
	}
	if x.sent[0] != x.sent[1] {
		t.Fatal("the rebroadcast payload differs from the first broadcast")
	}
	if got := x.rpc.countOf("getLatestBlockhash"); got != 1 {
		t.Fatalf("getLatestBlockhash calls = %d, want 1: the transaction is signed once", got)
	}

	// One withdrawal id, one state file, one signature, two broadcasts.
	entries, err := os.ReadDir(x.dir)
	if err != nil {
		t.Fatalf("read state dir: %v", err)
	}
	if len(entries) != 1 {
		t.Fatalf("state dir holds %d files, want 1", len(entries))
	}
	rec := x.record(p.WithdrawalID)
	if rec.Signature != first {
		t.Fatalf("record signature = %s, want %s", rec.Signature, first)
	}
	if rec.Signings != 1 || rec.Broadcasts != 2 {
		t.Fatalf("record signings = %d, broadcasts = %d, want 1 and 2", rec.Signings, rec.Broadcasts)
	}
	if len(rec.Abandoned) != 0 {
		t.Fatalf("record abandoned = %+v, want none", rec.Abandoned)
	}
	if rec.Blockhash != x.blockhash.String() || rec.LastValidBlockHeight != x.lastValid {
		t.Fatalf("record blockhash = %s/%d, want %s/%d", rec.Blockhash, rec.LastValidBlockHeight, x.blockhash, x.lastValid)
	}
	if info, err := os.Stat(filepath.Join(x.dir, p.WithdrawalID+".json")); err != nil {
		t.Fatalf("stat record: %v", err)
	} else if got := info.Mode().Perm(); got != 0o600 {
		t.Fatalf("record mode = %v, want 0600", got)
	}

	// The bytes on the wire are the payout: vault to user, minor units times
	// 1e6 lamports, on the blockhash that was persisted.
	tx := decodeBroadcast(t, x.sent[0])
	if tx.Signatures[0].String() != first {
		t.Fatalf("payload signature = %s, want %s", tx.Signatures[0], first)
	}
	if got := transferLamports(t, tx); got != 12_345_000_000 {
		t.Fatalf("transfer = %d lamports, want 12345000000", got)
	}
	if !tx.Message.AccountKeys[0].Equals(x.vault.PublicKey()) {
		t.Fatalf("fee payer = %s, want the vault %s", tx.Message.AccountKeys[0], x.vault.PublicKey())
	}
	if !tx.Message.AccountKeys[1].Equals(to) {
		t.Fatalf("recipient = %s, want %s", tx.Message.AccountKeys[1], to)
	}
	if tx.Message.RecentBlockhash.String() != x.blockhash.String() {
		t.Fatalf("payload blockhash = %s, want %s", tx.Message.RecentBlockhash, x.blockhash)
	}
}

func TestExecutorResignsOnlyAfterBlockhashExpiry(t *testing.T) {
	x := newExecFixture(t)
	p := samplePayout(testPubkey(71))
	ctx := context.Background()

	first, err := x.ex.Send(ctx, p)
	if err != nil {
		t.Fatalf("Send: %v", err)
	}

	// Never seen by the cluster, and the blockhash is gone: the only moment
	// a second signature is safe.
	x.status = "null"
	x.blockhashValid = false
	x.blockhash = testHash(2)
	x.lastValid = 315_000_500

	second, err := x.ex.Send(ctx, p)
	if err != nil {
		t.Fatalf("Send after expiry: %v", err)
	}
	if second == first {
		t.Fatal("the expired transaction was rebroadcast, want a fresh signature")
	}
	if len(x.sent) != 2 {
		t.Fatalf("broadcasts = %d, want 2", len(x.sent))
	}
	if x.sent[0] == x.sent[1] {
		t.Fatal("the replacement payload is identical to the expired one")
	}
	if got := x.rpc.countOf("getLatestBlockhash"); got != 2 {
		t.Fatalf("getLatestBlockhash calls = %d, want 2 (one per signing)", got)
	}

	rec := x.record(p.WithdrawalID)
	if rec.Signature != second {
		t.Fatalf("record signature = %s, want the live one %s", rec.Signature, second)
	}
	if rec.Signings != 2 {
		t.Fatalf("record signings = %d, want 2", rec.Signings)
	}
	if len(rec.Abandoned) != 1 {
		t.Fatalf("record abandoned = %+v, want exactly the expired attempt", rec.Abandoned)
	}
	if rec.Abandoned[0].Signature != first || rec.Abandoned[0].Reason != "blockhash_expired" {
		t.Fatalf("abandoned = %+v, want %s expired", rec.Abandoned[0], first)
	}
	if rec.Blockhash != testHash(2).String() {
		t.Fatalf("record blockhash = %s, want the fresh one %s", rec.Blockhash, testHash(2))
	}

	// The replacement is now the live transaction, and a further retry
	// rebroadcasts it rather than signing a third one.
	x.blockhashValid = true
	third, err := x.ex.Send(ctx, p)
	if err != nil {
		t.Fatalf("Send after re-sign: %v", err)
	}
	if third != second {
		t.Fatalf("third Send returned %s, want the live signature %s", third, second)
	}
	if x.sent[2] != x.sent[1] {
		t.Fatal("the third broadcast is not byte identical to the live transaction")
	}
	if x.record(p.WithdrawalID).Signings != 2 {
		t.Fatal("a third signing happened while the transaction was still landable")
	}
}

func TestExecutorDoesNotResignOnALaggingNode(t *testing.T) {
	x := newExecFixture(t)
	p := samplePayout(testPubkey(79))
	ctx := context.Background()

	first, err := x.ex.Send(ctx, p)
	if err != nil {
		t.Fatalf("Send: %v", err)
	}

	// A pool member that is behind has not seen the blockhash yet, so it
	// calls it invalid. Its block height gives it away: it has not reached
	// the last block that could still accept the transaction. Re-signing here
	// would put two live transactions on the cluster.
	x.status = "null"
	x.blockhashValid = false
	x.blockHeight = x.lastValid - 50

	second, err := x.ex.Send(ctx, p)
	if err != nil {
		t.Fatalf("Send against a lagging node: %v", err)
	}
	if second != first {
		t.Fatalf("Send re-signed on a lagging node: %s, want %s", second, first)
	}
	rec := x.record(p.WithdrawalID)
	if rec.Signings != 1 || len(rec.Abandoned) != 0 {
		t.Fatalf("record = %+v, want one signing and nothing abandoned", rec)
	}
	if len(x.sent) != 2 || x.sent[0] != x.sent[1] {
		t.Fatal("the lagging node retry did not rebroadcast the same bytes")
	}
}

func TestExecutorDoesNotResignWhatTheClusterHasSeen(t *testing.T) {
	x := newExecFixture(t)
	p := samplePayout(testPubkey(72))
	ctx := context.Background()

	first, err := x.ex.Send(ctx, p)
	if err != nil {
		t.Fatalf("Send: %v", err)
	}

	// In flight, and the blockhash has expired meanwhile. A transaction the
	// cluster knows is never replaced, expired blockhash or not: it may
	// already have landed.
	x.status = `{"slot":315000010,"confirmations":3,"err":null,"confirmationStatus":"confirmed"}`
	x.blockhashValid = false

	second, err := x.ex.Send(ctx, p)
	if err != nil {
		t.Fatalf("Send again: %v", err)
	}
	if second != first {
		t.Fatalf("Send returned %s, want the known signature %s", second, first)
	}
	if len(x.sent) != 1 {
		t.Fatalf("broadcasts = %d, want 1: a known transaction is not resent", len(x.sent))
	}
	if x.rpc.countOf("isBlockhashValid") != 0 {
		t.Fatal("isBlockhashValid was consulted for a transaction the cluster already has")
	}
	if rec := x.record(p.WithdrawalID); rec.Signings != 1 || len(rec.Abandoned) != 0 {
		t.Fatalf("record = %+v, want one signing and nothing abandoned", rec)
	}
}

func TestExecutorPersistsTheSignedTransactionBeforeBroadcasting(t *testing.T) {
	x := newExecFixture(t)
	p := samplePayout(testPubkey(73))
	ctx := context.Background()

	// The node refuses the first broadcast: the signed bytes must already be
	// on disk, or a crash here would strand a signature nobody can find.
	x.sendErr = &rpcError{Code: -32005, Message: "node is behind"}

	sig, err := x.ex.Send(ctx, p)
	if err == nil {
		t.Fatal("Send succeeded despite the broadcast failing")
	}
	if sig == "" {
		t.Fatal("Send returned no signature for a transaction it persisted")
	}
	rec := x.record(p.WithdrawalID)
	if rec.Signature != sig {
		t.Fatalf("record signature = %s, want %s", rec.Signature, sig)
	}
	if rec.Broadcasts != 0 {
		t.Fatalf("record broadcasts = %d, want 0", rec.Broadcasts)
	}

	// The retry sends the persisted bytes, not a new transaction.
	x.sendErr = nil
	x.status = "null"
	x.blockhashValid = true
	retry, err := x.ex.Send(ctx, p)
	if err != nil {
		t.Fatalf("Send retry: %v", err)
	}
	if retry != sig {
		t.Fatalf("retry signature = %s, want %s", retry, sig)
	}
	if len(x.sent) != 1 {
		t.Fatalf("successful broadcasts = %d, want 1", len(x.sent))
	}
	if decodeBroadcast(t, x.sent[0]).Signatures[0].String() != sig {
		t.Fatal("the retry broadcast a different transaction")
	}
	if got := x.rpc.countOf("getLatestBlockhash"); got != 1 {
		t.Fatalf("getLatestBlockhash calls = %d, want 1", got)
	}
}

func TestExecutorTreatsAlreadyProcessedAsSent(t *testing.T) {
	x := newExecFixture(t)
	p := samplePayout(testPubkey(78))
	ctx := context.Background()

	if _, err := x.ex.Send(ctx, p); err != nil {
		t.Fatalf("Send: %v", err)
	}

	// A retry reaches a node that has already seen the transaction while the
	// node answering status queries has not caught up. Deduplication working
	// is not a payout failure.
	x.status = "null"
	x.blockhashValid = true
	x.sendErr = &rpcError{Code: -32002, Message: "Transaction simulation failed: This transaction has already been processed"}

	sig, err := x.ex.Send(ctx, p)
	if err != nil {
		t.Fatalf("Send on an already processed transaction: %v", err)
	}
	if rec := x.record(p.WithdrawalID); rec.Signature != sig || rec.Signings != 1 {
		t.Fatalf("record = %+v, want the one signature %s", rec, sig)
	}
}

func TestExecutorRefusesADifferentPayoutUnderTheSameWithdrawalID(t *testing.T) {
	x := newExecFixture(t)
	p := samplePayout(testPubkey(74))
	ctx := context.Background()

	if _, err := x.ex.Send(ctx, p); err != nil {
		t.Fatalf("Send: %v", err)
	}

	changed := p
	changed.AmountMinor = p.AmountMinor + 1
	if _, err := x.ex.Send(ctx, changed); err == nil {
		t.Fatal("Send accepted a different amount under a signed withdrawal id")
	}
	changed = p
	changed.ToAddress = testPubkey(75).String()
	if _, err := x.ex.Send(ctx, changed); err == nil {
		t.Fatal("Send accepted a different recipient under a signed withdrawal id")
	}
	if len(x.sent) != 1 {
		t.Fatalf("broadcasts = %d, want 1", len(x.sent))
	}
	if rec := x.record(p.WithdrawalID); rec.AmountMinor != p.AmountMinor || rec.ToAddress != p.ToAddress {
		t.Fatalf("record was rewritten: %+v", rec)
	}
}

func TestExecutorRejectsBadPayouts(t *testing.T) {
	x := newExecFixture(t)
	ctx := context.Background()
	good := samplePayout(testPubkey(76))

	bad := []struct {
		name string
		p    solada.Payout
	}{
		{"wrong chain", solada.Payout{Chain: solada.ChainCardano, WithdrawalID: "wd-x", ToAddress: good.ToAddress, AmountMinor: 1}},
		{"empty id", solada.Payout{Chain: solada.ChainSolana, WithdrawalID: "", ToAddress: good.ToAddress, AmountMinor: 1}},
		{"path in id", solada.Payout{Chain: solada.ChainSolana, WithdrawalID: "../wd", ToAddress: good.ToAddress, AmountMinor: 1}},
		{"bad address", solada.Payout{Chain: solada.ChainSolana, WithdrawalID: "wd-y", ToAddress: "not-base58!", AmountMinor: 1}},
		{"zero amount", solada.Payout{Chain: solada.ChainSolana, WithdrawalID: "wd-z", ToAddress: good.ToAddress, AmountMinor: 0}},
		{"negative amount", solada.Payout{Chain: solada.ChainSolana, WithdrawalID: "wd-w", ToAddress: good.ToAddress, AmountMinor: -5}},
	}
	for _, c := range bad {
		if _, err := x.ex.Send(ctx, c.p); err == nil {
			t.Errorf("Send accepted %s", c.name)
		}
	}
	if len(x.sent) != 0 {
		t.Fatalf("broadcasts = %d, want none", len(x.sent))
	}
	if entries, err := os.ReadDir(x.dir); err != nil {
		t.Fatalf("read state dir: %v", err)
	} else if len(entries) != 0 {
		t.Fatalf("state dir holds %d files, want none", len(entries))
	}
}

func TestExecutorStatusMapping(t *testing.T) {
	x := newExecFixture(t)
	p := samplePayout(testPubkey(77))
	ctx := context.Background()

	// Nothing signed for this id yet.
	got, err := x.ex.Status(ctx, "wd-never")
	if err != nil {
		t.Fatalf("Status unknown: %v", err)
	}
	if got.State != solada.PayoutUnknown || got.TxID != "" {
		t.Fatalf("Status = %+v, want unknown", got)
	}

	sig, err := x.ex.Send(ctx, p)
	if err != nil {
		t.Fatalf("Send: %v", err)
	}

	cases := []struct {
		name   string
		status string
		want   solada.PayoutState
	}{
		{"not seen by the cluster", "null", solada.PayoutPending},
		{"processed", `{"slot":1,"confirmations":0,"err":null,"confirmationStatus":"processed"}`, solada.PayoutPending},
		{"confirmed", `{"slot":1,"confirmations":12,"err":null,"confirmationStatus":"confirmed"}`, solada.PayoutPending},
		{"finalized", `{"slot":1,"confirmations":null,"err":null,"confirmationStatus":"finalized"}`, solada.PayoutFinal},
		{"rooted without a status", `{"slot":1,"confirmations":null,"err":null,"confirmationStatus":""}`, solada.PayoutFinal},
		{"landed with an error", `{"slot":1,"confirmations":null,"err":{"InstructionError":[0,{"Custom":1}]},"confirmationStatus":"finalized"}`, solada.PayoutFailed},
	}
	for _, c := range cases {
		x.status = c.status
		got, err := x.ex.Status(ctx, p.WithdrawalID)
		if err != nil {
			t.Fatalf("Status %s: %v", c.name, err)
		}
		if got.State != c.want {
			t.Errorf("Status %s = %s, want %s", c.name, got.State, c.want)
		}
		if got.TxID != sig {
			t.Errorf("Status %s txid = %s, want %s", c.name, got.TxID, sig)
		}
	}

	// Status never signs and never broadcasts.
	if len(x.sent) != 1 {
		t.Fatalf("broadcasts = %d, want 1", len(x.sent))
	}
	if got := x.rpc.countOf("getLatestBlockhash"); got != 1 {
		t.Fatalf("getLatestBlockhash calls = %d, want 1", got)
	}
}

func TestExecutorVaultAddress(t *testing.T) {
	x := newExecFixture(t)
	if x.ex.VaultAddress() != x.vault.PublicKey().String() {
		t.Fatalf("VaultAddress = %s, want %s", x.ex.VaultAddress(), x.vault.PublicKey())
	}
}
