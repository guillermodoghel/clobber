package cardanosign

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/clobberhq/clobber/solada"
)

// A valid preprod destination: the CIP-19 published type-06 test vector.
const testToAddress = "addr_test1vz2fxv2umyhttkxyxp8x0dlpdt3k6cwng5pxj3jhsydzerspjrlsz"

// The vault key the stub is configured with. Same seed as address vector 2.
const testVaultKey = "ed25519_sk1qypqxpq9qcrsszg2pvxq6rs0zqg3yyc5z5tpwxqergd3c8g7rusqgpkqf6"

// stubSidecar is a shell script standing in for the Node sidecar. Tests drive
// its behaviour through a mode file and read back every request it was given,
// so "how many times did we pay" is a question with a hard answer.
//
// It is invoked through the REAL execRunner (NodeBin is /bin/sh), so these
// tests cover the process boundary, the stdin encoding, the stdout parsing and
// the timeout, not just the Executor's branching.
type stubSidecar struct {
	dir      string
	script   string
	logPath  string
	modePath string
	txID     string
}

const stubScript = `#!/bin/sh
cat >> '%[1]s'
mode=success
if [ -f '%[2]s' ]; then mode=$(cat '%[2]s'); fi
case "$mode" in
  success)
    printf '%%s\n' '{"tx_id":"%[3]s"}'
    ;;
  noisy)
    printf '%%s\n' 'a dependency logged something on stdout'
    printf '%%s\n' '{"tx_id":"%[3]s"}'
    ;;
  reject)
    printf '%%s\n' '{"error":"not enough lovelace in the vault","phase":"build"}'
    exit 1
    ;;
  submitfail)
    printf '%%s\n' '{"error":"blockfrost returned 500 on submit","phase":"submit"}'
    exit 1
    ;;
  garbage)
    printf '%%s\n' 'this is not json at all'
    exit 1
    ;;
  crash)
    printf '%%s\n' 'segfault' >&2
    exit 7
    ;;
  hang)
    exec sleep 30
    ;;
esac
`

func newStubSidecar(t *testing.T, txID string) *stubSidecar {
	t.Helper()
	dir := t.TempDir()
	s := &stubSidecar{
		dir:      dir,
		script:   filepath.Join(dir, "stub.sh"),
		logPath:  filepath.Join(dir, "calls.log"),
		modePath: filepath.Join(dir, "mode"),
		txID:     txID,
	}
	body := fmt.Sprintf(stubScript, s.logPath, s.modePath, txID)
	if err := os.WriteFile(s.script, []byte(body), 0o700); err != nil {
		t.Fatal(err)
	}
	return s
}

func (s *stubSidecar) setMode(t *testing.T, mode string) {
	t.Helper()
	if err := os.WriteFile(s.modePath, []byte(mode), 0o600); err != nil {
		t.Fatal(err)
	}
}

// requests returns every request the stub was handed, in order.
func (s *stubSidecar) requests(t *testing.T) []sidecarRequest {
	t.Helper()
	raw, err := os.ReadFile(s.logPath)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	var out []sidecarRequest
	for _, line := range strings.Split(string(raw), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		var req sidecarRequest
		if err := json.Unmarshal([]byte(line), &req); err != nil {
			t.Fatalf("stub logged a line that is not a request: %q: %v", line, err)
		}
		out = append(out, req)
	}
	return out
}

func (s *stubSidecar) calls(t *testing.T) int {
	t.Helper()
	return len(s.requests(t))
}

// testExecutor wires an Executor to the stub sidecar and the fake Blockfrost.
type testExecutor struct {
	*Executor
	stub     *stubSidecar
	bf       *fakeBlockfrost
	stateDir string
	clock    *fakeClock
}

type fakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

func newTestExecutor(t *testing.T, tweak func(*Config)) *testExecutor {
	t.Helper()
	stub := newStubSidecar(t, "tx-happy-0001")
	bf := newFakeBlockfrost(t)
	stateDir := filepath.Join(t.TempDir(), "payouts")
	keyFile := filepath.Join(t.TempDir(), "vault.skey")
	if err := os.WriteFile(keyFile, []byte(testVaultKey+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	clock := &fakeClock{now: time.Date(2026, 8, 23, 12, 0, 0, 0, time.UTC)}

	cfg := Config{
		StateDir:       stateDir,
		Network:        NetworkPreprod,
		BlockfrostKey:  "preprodTESTKEY",
		BlockfrostURL:  bf.server.URL,
		VaultKeyFile:   keyFile,
		NodeBin:        "/bin/sh",
		SidecarScript:  stub.script,
		SidecarTimeout: 10 * time.Second,
		Now:            clock.Now,
	}
	if tweak != nil {
		tweak(&cfg)
	}
	bf.projectID = cfg.BlockfrostKey
	ex, err := New(cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return &testExecutor{Executor: ex, stub: stub, bf: bf, stateDir: stateDir, clock: clock}
}

func (te *testExecutor) payout(id string) solada.Payout {
	return solada.Payout{
		Chain:        solada.ChainCardano,
		WithdrawalID: id,
		ToAddress:    testToAddress,
		AmountMinor:  2_500_000,
	}
}

// seed writes a record straight into the state directory, which is how these
// tests reconstruct a crash: the record is exactly what the daemon would have
// left behind at that moment.
func (te *testExecutor) seed(t *testing.T, rec *record) {
	t.Helper()
	if rec.CreatedAt.IsZero() {
		rec.CreatedAt = te.clock.Now()
	}
	rec.UpdatedAt = te.clock.Now()
	if err := te.store.save(rec); err != nil {
		t.Fatal(err)
	}
}

func (te *testExecutor) record(t *testing.T, id string) *record {
	t.Helper()
	rec, err := te.store.load(id)
	if err != nil {
		t.Fatalf("load record %s: %v", id, err)
	}
	return rec
}

func (te *testExecutor) baseRecord(id string) *record {
	return &record{
		WithdrawalID:   id,
		Chain:          string(solada.ChainCardano),
		Network:        string(NetworkPreprod),
		ToAddress:      testToAddress,
		AmountLovelace: 2_500_000,
		MetadataLabel:  DefaultMetadataLabel,
	}
}

func TestExecutorImplementsSoladaExecutor(t *testing.T) {
	var _ solada.Executor = (*Executor)(nil)
	var _ solada.AddressSource = (*KeyStore)(nil)
}

func TestExecutorSendHappyPath(t *testing.T) {
	te := newTestExecutor(t, nil)
	ctx := context.Background()

	txID, err := te.Send(ctx, te.payout("wd-001"))
	if err != nil {
		t.Fatalf("Send: %v", err)
	}
	if txID != "tx-happy-0001" {
		t.Errorf("tx id = %q, want tx-happy-0001", txID)
	}

	reqs := te.stub.requests(t)
	if len(reqs) != 1 {
		t.Fatalf("sidecar was invoked %d times, want 1", len(reqs))
	}
	req := reqs[0]
	if req.WithdrawalID != "wd-001" {
		t.Errorf("withdrawal_id = %q", req.WithdrawalID)
	}
	if req.ToAddress != testToAddress {
		t.Errorf("to_address = %q", req.ToAddress)
	}
	if req.AmountLovelace != 2_500_000 {
		t.Errorf("amount_lovelace = %d", req.AmountLovelace)
	}
	if req.Network != "preprod" {
		t.Errorf("network = %q", req.Network)
	}
	if req.BlockfrostKey != "preprodTESTKEY" {
		t.Errorf("blockfrost_key was not forwarded on stdin")
	}
	if req.MetadataLabel != DefaultMetadataLabel {
		t.Errorf("metadata_label = %q, want %q", req.MetadataLabel, DefaultMetadataLabel)
	}
	if req.VaultKeyFile == "" || req.VaultMnemonicFile != "" {
		t.Errorf("vault fields = %q / %q", req.VaultKeyFile, req.VaultMnemonicFile)
	}

	rec := te.record(t, "wd-001")
	if rec.State != stateSubmitted || rec.TxID != "tx-happy-0001" || rec.Attempts != 1 {
		t.Errorf("record after send = %+v", rec)
	}

	// The state file must not be world readable: it names payout targets.
	path, _ := te.store.path("wd-001")
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Errorf("state file mode = %o, want 600", perm)
	}
}

// The core promise: two Sends, one payment.
func TestExecutorDoubleSendPaysOnce(t *testing.T) {
	te := newTestExecutor(t, nil)
	ctx := context.Background()

	first, err := te.Send(ctx, te.payout("wd-double"))
	if err != nil {
		t.Fatalf("first Send: %v", err)
	}
	// The transaction lands three blocks deep.
	te.bf.addPayment(DefaultMetadataLabel, "wd-double", first, te.bf.tipHeight-2)

	second, err := te.Send(ctx, te.payout("wd-double"))
	if err != nil {
		t.Fatalf("second Send: %v", err)
	}
	if second != first {
		t.Errorf("second Send returned %q, want %q", second, first)
	}
	if calls := te.stub.calls(t); calls != 1 {
		t.Fatalf("sidecar was invoked %d times, want exactly 1", calls)
	}

	// A third Send, after it is buried deep enough to be final, still pays
	// nothing.
	te.bf.tipHeight += 100
	third, err := te.Send(ctx, te.payout("wd-double"))
	if err != nil {
		t.Fatalf("third Send: %v", err)
	}
	if third != first {
		t.Errorf("third Send returned %q, want %q", third, first)
	}
	if calls := te.stub.calls(t); calls != 1 {
		t.Fatalf("sidecar was invoked %d times, want exactly 1", calls)
	}
}

// Crash between persisting the intent and invoking the sidecar: nothing was
// paid, so the retry is free and must not need the chain at all.
func TestExecutorRecoversFromCrashBeforeSidecar(t *testing.T) {
	te := newTestExecutor(t, nil)
	te.seed(t, func() *record {
		rec := te.baseRecord("wd-crash-pre")
		rec.State = stateIntent
		return rec
	}())

	before := func() int { _, _, m := te.bf.counts(); return m }()
	txID, err := te.Send(context.Background(), te.payout("wd-crash-pre"))
	if err != nil {
		t.Fatalf("Send: %v", err)
	}
	if txID != "tx-happy-0001" {
		t.Errorf("tx id = %q", txID)
	}
	if calls := te.stub.calls(t); calls != 1 {
		t.Errorf("sidecar was invoked %d times, want 1", calls)
	}
	if after := func() int { _, _, m := te.bf.counts(); return m }(); after != before {
		t.Errorf("an intent record should not need a metadata search, %d were made", after-before)
	}
	if rec := te.record(t, "wd-crash-pre"); rec.Attempts != 1 {
		t.Errorf("attempts = %d, want 1", rec.Attempts)
	}
}

// Crash after the sidecar submitted but before the tx id reached the record.
// The withdrawal id in the transaction's metadata is the only surviving link,
// and it must be enough.
func TestExecutorRecoversPaymentFromMetadataAfterCrash(t *testing.T) {
	te := newTestExecutor(t, nil)
	te.seed(t, func() *record {
		rec := te.baseRecord("wd-crash-post")
		rec.State = stateSubmitting
		rec.Attempts = 1
		rec.LastAttemptAt = te.clock.Now()
		return rec
	}())
	// The payment is on chain, one block deep, with our stamp on it.
	te.bf.addPayment(DefaultMetadataLabel, "wd-crash-post", "tx-recovered", te.bf.tipHeight)

	txID, err := te.Send(context.Background(), te.payout("wd-crash-post"))
	if err != nil {
		t.Fatalf("Send: %v", err)
	}
	if txID != "tx-recovered" {
		t.Errorf("tx id = %q, want tx-recovered", txID)
	}
	if calls := te.stub.calls(t); calls != 0 {
		t.Fatalf("sidecar was invoked %d times after a recovered payment, want 0", calls)
	}

	rec := te.record(t, "wd-crash-post")
	if rec.TxID != "tx-recovered" || rec.State != stateSubmitted {
		t.Errorf("record was not repaired: %+v", rec)
	}

	// Status agrees, and now answers from the local record.
	st, err := te.Status(context.Background(), "wd-crash-post")
	if err != nil {
		t.Fatalf("Status: %v", err)
	}
	if st.TxID != "tx-recovered" || st.State != solada.PayoutPending {
		t.Errorf("status = %+v, want pending tx-recovered", st)
	}
}

// The metadata search has to survive other people's traffic under the label
// and its own pagination.
func TestExecutorMetadataSearchPaginates(t *testing.T) {
	te := newTestExecutor(t, nil)
	// The target is the OLDEST entry, so a newest-first search only reaches
	// it on the third page.
	te.bf.addPayment(DefaultMetadataLabel, "wd-buried", "tx-buried", 900)
	te.bf.addRawMetadata(DefaultMetadataLabel, "tx-foreign", `{"some":"other shape"}`)
	te.bf.addRawMetadata(DefaultMetadataLabel, "tx-foreign-2", `"a bare string"`)
	for i := 0; i < 250; i++ {
		te.bf.addPayment(DefaultMetadataLabel, fmt.Sprintf("wd-other-%d", i), fmt.Sprintf("tx-other-%d", i), 900+int64(i))
	}
	te.seed(t, func() *record {
		rec := te.baseRecord("wd-buried")
		rec.State = stateUnresolved
		rec.Attempts = 1
		rec.LastAttemptAt = te.clock.Now()
		return rec
	}())

	txID, err := te.Send(context.Background(), te.payout("wd-buried"))
	if err != nil {
		t.Fatalf("Send: %v", err)
	}
	if txID != "tx-buried" {
		t.Errorf("tx id = %q, want tx-buried", txID)
	}
	if calls := te.stub.calls(t); calls != 0 {
		t.Errorf("sidecar was invoked %d times, want 0", calls)
	}
	te.bf.mu.Lock()
	pages := append([]int(nil), te.bf.metadataPages...)
	te.bf.mu.Unlock()
	if len(pages) != 3 || pages[0] != 1 || pages[1] != 2 || pages[2] != 3 {
		t.Errorf("pages requested = %v, want 1,2,3", pages)
	}
}

// A search that runs out of pages must NOT answer "not paid": that answer is
// how a double payment happens.
func TestExecutorMetadataSearchRefusesToGuessWhenTruncated(t *testing.T) {
	te := newTestExecutor(t, func(cfg *Config) { cfg.SearchPages = 1 })
	for i := 0; i < 250; i++ {
		te.bf.addPayment(DefaultMetadataLabel, fmt.Sprintf("wd-other-%d", i), fmt.Sprintf("tx-other-%d", i), 900+int64(i))
	}
	te.seed(t, func() *record {
		rec := te.baseRecord("wd-nowhere")
		rec.State = stateUnresolved
		rec.Attempts = 1
		rec.LastAttemptAt = te.clock.Now().Add(-time.Hour)
		return rec
	}())

	_, err := te.Send(context.Background(), te.payout("wd-nowhere"))
	if err == nil {
		t.Fatal("Send should fail when the recovery search is truncated")
	}
	if !strings.Contains(err.Error(), "exhausted") {
		t.Errorf("error = %v, want it to name the exhausted search", err)
	}
	if calls := te.stub.calls(t); calls != 0 {
		t.Errorf("sidecar was invoked %d times on a truncated search, want 0", calls)
	}
}

// An unresolved attempt with nothing on chain: refuse, do not gamble.
func TestExecutorRefusesToPayWhileUnresolved(t *testing.T) {
	te := newTestExecutor(t, nil)
	te.bf.addPayment(DefaultMetadataLabel, "someone-else", "tx-else", 900)
	te.seed(t, func() *record {
		rec := te.baseRecord("wd-inflight")
		rec.State = stateSubmitting
		rec.Attempts = 1
		rec.LastAttemptAt = te.clock.Now()
		return rec
	}())

	_, err := te.Send(context.Background(), te.payout("wd-inflight"))
	if !errors.Is(err, ErrUnresolved) {
		t.Fatalf("Send error = %v, want ErrUnresolved", err)
	}
	if calls := te.stub.calls(t); calls != 0 {
		t.Errorf("sidecar was invoked %d times while unresolved, want 0", calls)
	}

	// Once the grace has passed and the chain still shows nothing, a fresh
	// attempt is allowed.
	te.clock.advance(DefaultRecoveryGrace + time.Minute)
	txID, err := te.Send(context.Background(), te.payout("wd-inflight"))
	if err != nil {
		t.Fatalf("Send after the grace: %v", err)
	}
	if txID != "tx-happy-0001" {
		t.Errorf("tx id = %q", txID)
	}
	if calls := te.stub.calls(t); calls != 1 {
		t.Errorf("sidecar was invoked %d times, want 1", calls)
	}
}

// A record in flight with no attempt time did not come from this package, and
// a zero time must not read as "long ago" and let a second payment through.
func TestExecutorRefusesAnInFlightRecordWithNoAttemptTime(t *testing.T) {
	te := newTestExecutor(t, nil)
	te.seed(t, func() *record {
		rec := te.baseRecord("wd-notime")
		rec.State = stateSubmitting
		rec.Attempts = 1
		return rec
	}())

	_, err := te.Send(context.Background(), te.payout("wd-notime"))
	if !errors.Is(err, ErrUnresolved) {
		t.Fatalf("Send error = %v, want ErrUnresolved", err)
	}
	if calls := te.stub.calls(t); calls != 0 {
		t.Errorf("sidecar was invoked %d times, want 0", calls)
	}
}

// A sidecar failure at submit is NOT a settled failure: the transaction may
// have reached the network.
func TestExecutorSubmitPhaseFailureStaysUnresolved(t *testing.T) {
	te := newTestExecutor(t, nil)
	te.stub.setMode(t, "submitfail")
	ctx := context.Background()

	_, err := te.Send(ctx, te.payout("wd-submitfail"))
	if err == nil {
		t.Fatal("Send should fail")
	}
	if !errors.Is(err, errSidecarUnresolved) {
		t.Errorf("error = %v, want an unresolved sidecar outcome", err)
	}
	if rec := te.record(t, "wd-submitfail"); rec.State != stateUnresolved {
		t.Errorf("record state = %q, want unresolved", rec.State)
	}

	// Immediately after, the executor refuses rather than paying again.
	te.stub.setMode(t, "success")
	_, err = te.Send(ctx, te.payout("wd-submitfail"))
	if !errors.Is(err, ErrUnresolved) {
		t.Errorf("second Send error = %v, want ErrUnresolved", err)
	}
	if calls := te.stub.calls(t); calls != 1 {
		t.Errorf("sidecar was invoked %d times, want 1", calls)
	}
}

// A failure the sidecar proves happened before broadcast is retriable at once.
func TestExecutorRejectedAttemptIsRetriable(t *testing.T) {
	te := newTestExecutor(t, nil)
	te.stub.setMode(t, "reject")
	ctx := context.Background()

	_, err := te.Send(ctx, te.payout("wd-reject"))
	if err == nil {
		t.Fatal("Send should fail")
	}
	if !strings.Contains(err.Error(), "not enough lovelace") {
		t.Errorf("error = %v, want the sidecar message", err)
	}
	rec := te.record(t, "wd-reject")
	if rec.State != stateRejected || rec.LastPhase != "build" {
		t.Errorf("record = %+v, want rejected in phase build", rec)
	}

	st, err := te.Status(ctx, "wd-reject")
	if err != nil {
		t.Fatalf("Status: %v", err)
	}
	if st.State != solada.PayoutFailed {
		t.Errorf("status = %+v, want failed", st)
	}

	// The vault is topped up and the retry goes through, with no grace wait.
	te.stub.setMode(t, "success")
	txID, err := te.Send(ctx, te.payout("wd-reject"))
	if err != nil {
		t.Fatalf("retry: %v", err)
	}
	if txID != "tx-happy-0001" {
		t.Errorf("tx id = %q", txID)
	}
	if calls := te.stub.calls(t); calls != 2 {
		t.Errorf("sidecar was invoked %d times, want 2", calls)
	}
	if rec := te.record(t, "wd-reject"); rec.Attempts != 2 {
		t.Errorf("attempts = %d, want 2", rec.Attempts)
	}
}

// A sidecar that hangs is killed and leaves an unresolved record.
func TestExecutorSidecarTimeoutIsUnresolved(t *testing.T) {
	te := newTestExecutor(t, func(cfg *Config) { cfg.SidecarTimeout = 200 * time.Millisecond })
	te.stub.setMode(t, "hang")
	ctx := context.Background()

	start := time.Now()
	_, err := te.Send(ctx, te.payout("wd-hang"))
	elapsed := time.Since(start)
	if err == nil {
		t.Fatal("Send should fail on a hung sidecar")
	}
	if !errors.Is(err, errSidecarUnresolved) {
		t.Errorf("error = %v, want an unresolved sidecar outcome", err)
	}
	if elapsed > 10*time.Second {
		t.Errorf("the hung sidecar was not killed promptly: %s", elapsed)
	}
	if rec := te.record(t, "wd-hang"); rec.State != stateUnresolved {
		t.Errorf("record state = %q, want unresolved", rec.State)
	}

	te.stub.setMode(t, "success")
	if _, err := te.Send(ctx, te.payout("wd-hang")); !errors.Is(err, ErrUnresolved) {
		t.Errorf("Send after a timeout = %v, want ErrUnresolved", err)
	}
}

// Output the wrapper cannot read is unresolved too: silence proves nothing.
func TestExecutorUnreadableSidecarOutputIsUnresolved(t *testing.T) {
	for _, mode := range []string{"garbage", "crash"} {
		t.Run(mode, func(t *testing.T) {
			te := newTestExecutor(t, nil)
			te.stub.setMode(t, mode)
			_, err := te.Send(context.Background(), te.payout("wd-"+mode))
			if !errors.Is(err, errSidecarUnresolved) {
				t.Fatalf("error = %v, want an unresolved sidecar outcome", err)
			}
			if rec := te.record(t, "wd-"+mode); rec.State != stateUnresolved {
				t.Errorf("record state = %q, want unresolved", rec.State)
			}
		})
	}
}

// A dependency writing to stdout must not hide the result.
func TestExecutorReadsResultPastNoisyStdout(t *testing.T) {
	te := newTestExecutor(t, nil)
	te.stub.setMode(t, "noisy")
	txID, err := te.Send(context.Background(), te.payout("wd-noisy"))
	if err != nil {
		t.Fatalf("Send: %v", err)
	}
	if txID != "tx-happy-0001" {
		t.Errorf("tx id = %q", txID)
	}
}

// The state directory can be younger than the payout (restore from backup,
// fresh box). The chain still knows, so ask before paying.
func TestExecutorFindsPaymentWithNoLocalRecord(t *testing.T) {
	te := newTestExecutor(t, nil)
	te.bf.addPayment(DefaultMetadataLabel, "wd-orphan", "tx-orphan", 995)

	txID, err := te.Send(context.Background(), te.payout("wd-orphan"))
	if err != nil {
		t.Fatalf("Send: %v", err)
	}
	if txID != "tx-orphan" {
		t.Errorf("tx id = %q, want tx-orphan", txID)
	}
	if calls := te.stub.calls(t); calls != 0 {
		t.Fatalf("sidecar was invoked %d times, want 0", calls)
	}
	rec := te.record(t, "wd-orphan")
	if rec.State != stateSubmitted || rec.TxID != "tx-orphan" {
		t.Errorf("record = %+v", rec)
	}
}

func TestExecutorStatusMapping(t *testing.T) {
	cases := []struct {
		name  string
		setup func(t *testing.T, te *testExecutor)
		want  solada.PayoutState
		txID  string
	}{
		{
			name:  "no record and nothing on chain is unknown",
			setup: func(t *testing.T, te *testExecutor) {},
			want:  solada.PayoutUnknown,
		},
		{
			name: "an intent that never ran is unknown",
			setup: func(t *testing.T, te *testExecutor) {
				rec := te.baseRecord("wd-status")
				rec.State = stateIntent
				te.seed(t, rec)
			},
			want: solada.PayoutUnknown,
		},
		{
			name: "a rejected attempt is failed",
			setup: func(t *testing.T, te *testExecutor) {
				rec := te.baseRecord("wd-status")
				rec.State = stateRejected
				rec.LastPhase = "build"
				te.seed(t, rec)
			},
			want: solada.PayoutFailed,
		},
		{
			name: "a submitted tx that is not on chain yet is pending",
			setup: func(t *testing.T, te *testExecutor) {
				rec := te.baseRecord("wd-status")
				rec.State = stateSubmitted
				rec.TxID = "tx-in-mempool"
				te.seed(t, rec)
			},
			want: solada.PayoutPending,
			txID: "tx-in-mempool",
		},
		{
			name: "one block deep is pending",
			setup: func(t *testing.T, te *testExecutor) {
				rec := te.baseRecord("wd-status")
				rec.State = stateSubmitted
				rec.TxID = "tx-shallow"
				te.seed(t, rec)
				te.bf.addPayment(DefaultMetadataLabel, "wd-status", "tx-shallow", te.bf.tipHeight)
			},
			want: solada.PayoutPending,
			txID: "tx-shallow",
		},
		{
			name: "fourteen deep is still pending",
			setup: func(t *testing.T, te *testExecutor) {
				rec := te.baseRecord("wd-status")
				rec.State = stateSubmitted
				rec.TxID = "tx-14"
				te.seed(t, rec)
				te.bf.addPayment(DefaultMetadataLabel, "wd-status", "tx-14", te.bf.tipHeight-13)
			},
			want: solada.PayoutPending,
			txID: "tx-14",
		},
		{
			name: "fifteen deep is final",
			setup: func(t *testing.T, te *testExecutor) {
				rec := te.baseRecord("wd-status")
				rec.State = stateSubmitted
				rec.TxID = "tx-15"
				te.seed(t, rec)
				te.bf.addPayment(DefaultMetadataLabel, "wd-status", "tx-15", te.bf.tipHeight-14)
			},
			want: solada.PayoutFinal,
			txID: "tx-15",
		},
		{
			name: "buried deep is final",
			setup: func(t *testing.T, te *testExecutor) {
				rec := te.baseRecord("wd-status")
				rec.State = stateSubmitted
				rec.TxID = "tx-deep"
				te.seed(t, rec)
				te.bf.addPayment(DefaultMetadataLabel, "wd-status", "tx-deep", te.bf.tipHeight-500)
			},
			want: solada.PayoutFinal,
			txID: "tx-deep",
		},
		{
			name: "no record but a stamped tx on chain is resolved from the chain",
			setup: func(t *testing.T, te *testExecutor) {
				te.bf.addPayment(DefaultMetadataLabel, "wd-status", "tx-chain-only", te.bf.tipHeight-20)
			},
			want: solada.PayoutFinal,
			txID: "tx-chain-only",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			te := newTestExecutor(t, nil)
			tc.setup(t, te)
			st, err := te.Status(context.Background(), "wd-status")
			if err != nil {
				t.Fatalf("Status: %v", err)
			}
			if st.State != tc.want {
				t.Errorf("state = %q, want %q", st.State, tc.want)
			}
			if st.TxID != tc.txID {
				t.Errorf("tx id = %q, want %q", st.TxID, tc.txID)
			}
			if calls := te.stub.calls(t); calls != 0 {
				t.Errorf("Status invoked the sidecar %d times, want 0", calls)
			}
		})
	}
}

func TestExecutorStatusPropagatesBlockfrostFailures(t *testing.T) {
	te := newTestExecutor(t, nil)
	rec := te.baseRecord("wd-bf-down")
	rec.State = stateSubmitted
	rec.TxID = "tx-somewhere"
	te.seed(t, rec)
	te.bf.mu.Lock()
	te.bf.status = map[string]int{"/txs/": 500}
	te.bf.mu.Unlock()

	if _, err := te.Status(context.Background(), "wd-bf-down"); err == nil {
		t.Fatal("Status should fail when Blockfrost does")
	}
	// And Send must not pay while it cannot see the chain.
	if _, err := te.Send(context.Background(), te.payout("wd-bf-down")); err == nil {
		t.Fatal("Send should fail when Blockfrost does")
	}
	if calls := te.stub.calls(t); calls != 0 {
		t.Errorf("sidecar was invoked %d times with a blind chain view, want 0", calls)
	}
}

func TestExecutorConflictingTerms(t *testing.T) {
	te := newTestExecutor(t, nil)
	ctx := context.Background()
	if _, err := te.Send(ctx, te.payout("wd-conflict")); err != nil {
		t.Fatal(err)
	}
	te.bf.addPayment(DefaultMetadataLabel, "wd-conflict", "tx-happy-0001", 999)

	changed := te.payout("wd-conflict")
	changed.AmountMinor = 9_000_000
	if _, err := te.Send(ctx, changed); !errors.Is(err, ErrConflict) {
		t.Errorf("error = %v, want ErrConflict", err)
	}

	changed = te.payout("wd-conflict")
	changed.ToAddress = "addr_test1vqxst3dzgs3gvqu24ufqtf927sdza8pmk8p5jcke3e362pq9ck9xr"
	if _, err := te.Send(ctx, changed); !errors.Is(err, ErrConflict) {
		t.Errorf("error = %v, want ErrConflict", err)
	}
	if calls := te.stub.calls(t); calls != 1 {
		t.Errorf("sidecar was invoked %d times, want 1", calls)
	}
}

func TestExecutorValidatesPayouts(t *testing.T) {
	te := newTestExecutor(t, nil)
	ctx := context.Background()

	bad := []struct {
		name string
		p    solada.Payout
	}{
		{"wrong chain", solada.Payout{Chain: solada.ChainSolana, WithdrawalID: "wd-x", ToAddress: testToAddress, AmountMinor: 1}},
		{"empty id", solada.Payout{WithdrawalID: "", ToAddress: testToAddress, AmountMinor: 1}},
		{"path traversal id", solada.Payout{WithdrawalID: "../../etc/passwd", ToAddress: testToAddress, AmountMinor: 1}},
		{"no address", solada.Payout{WithdrawalID: "wd-x", AmountMinor: 1}},
		{"not bech32", solada.Payout{WithdrawalID: "wd-x", ToAddress: "not an address", AmountMinor: 1}},
		{"mainnet address", solada.Payout{WithdrawalID: "wd-x", ToAddress: "addr1vx2fxv2umyhttkxyxp8x0dlpdt3k6cwng5pxj3jhsydzers66hrl8", AmountMinor: 1}},
		{"zero amount", solada.Payout{WithdrawalID: "wd-x", ToAddress: testToAddress, AmountMinor: 0}},
		{"negative amount", solada.Payout{WithdrawalID: "wd-x", ToAddress: testToAddress, AmountMinor: -5}},
		{"amount past the sidecar limit", solada.Payout{WithdrawalID: "wd-x", ToAddress: testToAddress, AmountMinor: maxSidecarAmount + 1}},
	}
	for _, tc := range bad {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := te.Send(ctx, tc.p); err == nil {
				t.Error("Send should reject this payout")
			}
		})
	}
	if calls := te.stub.calls(t); calls != 0 {
		t.Errorf("sidecar was invoked %d times on invalid payouts, want 0", calls)
	}
	if entries, err := os.ReadDir(te.stateDir); err != nil {
		t.Fatal(err)
	} else if len(entries) != 0 {
		t.Errorf("invalid payouts left %d state files behind", len(entries))
	}
}

// Eight callers, one withdrawal id, one payment.
func TestExecutorConcurrentSendsPayOnce(t *testing.T) {
	te := newTestExecutor(t, nil)
	te.bf.txs["tx-happy-0001"] = 999

	const callers = 8
	var wg sync.WaitGroup
	results := make([]string, callers)
	errs := make([]error, callers)
	for i := 0; i < callers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			results[i], errs[i] = te.Send(context.Background(), te.payout("wd-race"))
		}(i)
	}
	wg.Wait()

	for i, err := range errs {
		if err != nil {
			t.Errorf("caller %d: %v", i, err)
			continue
		}
		if results[i] != "tx-happy-0001" {
			t.Errorf("caller %d got tx id %q", i, results[i])
		}
	}
	if calls := te.stub.calls(t); calls != 1 {
		t.Fatalf("sidecar was invoked %d times, want exactly 1", calls)
	}
}

func TestExecutorNewValidatesConfig(t *testing.T) {
	dir := t.TempDir()
	key := filepath.Join(dir, "vault.skey")
	if err := os.WriteFile(key, []byte(testVaultKey), 0o600); err != nil {
		t.Fatal(err)
	}
	script := filepath.Join(dir, "stub.sh")
	if err := os.WriteFile(script, []byte("#!/bin/sh\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	base := Config{StateDir: filepath.Join(dir, "state"), Network: NetworkPreprod, VaultKeyFile: key, SidecarScript: script}

	cases := []struct {
		name  string
		tweak func(*Config)
	}{
		{"unknown network", func(c *Config) { c.Network = "regtest" }},
		{"no state dir", func(c *Config) { c.StateDir = "" }},
		{"no sidecar script", func(c *Config) { c.SidecarScript = "" }},
		{"missing sidecar script", func(c *Config) { c.SidecarScript = filepath.Join(dir, "absent.js") }},
		{"no vault secret", func(c *Config) { c.VaultKeyFile = "" }},
		{"both vault secrets", func(c *Config) { c.VaultMnemonicFile = key }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := base
			tc.tweak(&cfg)
			if _, err := New(cfg); err == nil {
				t.Error("New should reject this config")
			}
		})
	}

	ex, err := New(base)
	if err != nil {
		t.Fatalf("New on a good config: %v", err)
	}
	if ex.MetadataLabel() != DefaultMetadataLabel {
		t.Errorf("label = %q, want %q", ex.MetadataLabel(), DefaultMetadataLabel)
	}
	if ex.cfg.FinalDepth != DefaultFinalDepth {
		t.Errorf("final depth = %d, want %d", ex.cfg.FinalDepth, DefaultFinalDepth)
	}
}

func TestParseSidecarOutput(t *testing.T) {
	cases := []struct {
		name string
		out  string
		ok   bool
		want sidecarResponse
	}{
		{"success", `{"tx_id":"abc"}`, true, sidecarResponse{TxID: "abc"}},
		{"error with phase", `{"error":"boom","phase":"build"}`, true, sidecarResponse{Error: "boom", Phase: "build"}},
		{"trailing newline", "{\"tx_id\":\"abc\"}\n", true, sidecarResponse{TxID: "abc"}},
		{"noise before the result", "loading\n{\"tx_id\":\"abc\"}\n", true, sidecarResponse{TxID: "abc"}},
		{"empty", "", false, sidecarResponse{}},
		{"not json", "boom", false, sidecarResponse{}},
		{"an unrelated object", `{"hello":"world"}`, false, sidecarResponse{}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := parseSidecarOutput([]byte(tc.out))
			if ok != tc.ok {
				t.Fatalf("ok = %v, want %v", ok, tc.ok)
			}
			if ok && got != tc.want {
				t.Errorf("got %+v, want %+v", got, tc.want)
			}
		})
	}
}

func TestPhaseSettled(t *testing.T) {
	settled := []string{"input", "load", "connect", "wallet", "build", "sign"}
	for _, phase := range settled {
		if !phaseSettled(phase) {
			t.Errorf("phase %q should be settled", phase)
		}
	}
	for _, phase := range []string{"submit", "", "unknown", "Submit"} {
		if phaseSettled(phase) {
			t.Errorf("phase %q must NOT be treated as settled", phase)
		}
	}
}
