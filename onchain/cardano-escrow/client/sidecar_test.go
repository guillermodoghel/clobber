package client

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// stubSidecar is a shell script standing in for the Node sidecar, invoked
// through the REAL execRunner (bin is /bin/sh). These tests cover the process
// boundary, the stdin encoding and the stdout parsing, not just Client logic.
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
    printf '%%s\n' '{"error":"escrow output does not preserve the token","phase":"build"}'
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
			t.Fatalf("stub logged a non-request line %q: %v", line, err)
		}
		out = append(out, req)
	}
	return out
}

func newExecRunner(s *stubSidecar, timeout time.Duration) *execRunner {
	return &execRunner{bin: "/bin/sh", script: s.script, timeout: timeout}
}

func sampleFundRequest() sidecarRequest {
	return sidecarRequest{
		Op:             "fund",
		Network:        "preprod",
		BlockfrostKey:  "preprodTESTKEY",
		ScriptAddress:  testScriptAddr,
		StatePolicy:    testPolicyID,
		StateNameHex:   testStateName,
		AmountLovelace: 10_000_000,
		Genesis:        true,
	}
}

func TestExecRunnerSuccess(t *testing.T) {
	stub := newStubSidecar(t, "tx-abc")
	r := newExecRunner(stub, 10*time.Second)
	resp, err := r.run(context.Background(), sampleFundRequest())
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if resp.TxID != "tx-abc" {
		t.Fatalf("txID = %q, want tx-abc", resp.TxID)
	}
	reqs := stub.requests(t)
	if len(reqs) != 1 {
		t.Fatalf("stub saw %d requests, want 1", len(reqs))
	}
	if reqs[0].Op != "fund" || reqs[0].AmountLovelace != 10_000_000 {
		t.Fatalf("stub saw a mangled request: %+v", reqs[0])
	}
	// The blockfrost key must survive stdin encoding (it travels on stdin, not
	// argv or env).
	if reqs[0].BlockfrostKey != "preprodTESTKEY" {
		t.Fatalf("blockfrost key not delivered on stdin: %q", reqs[0].BlockfrostKey)
	}
}

func TestExecRunnerIgnoresNoisyStdout(t *testing.T) {
	stub := newStubSidecar(t, "tx-noisy")
	stub.setMode(t, "noisy")
	r := newExecRunner(stub, 10*time.Second)
	resp, err := r.run(context.Background(), sampleFundRequest())
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if resp.TxID != "tx-noisy" {
		t.Fatalf("txID = %q, want tx-noisy", resp.TxID)
	}
}

func TestExecRunnerSettledRejection(t *testing.T) {
	stub := newStubSidecar(t, "tx-x")
	stub.setMode(t, "reject")
	r := newExecRunner(stub, 10*time.Second)
	_, err := r.run(context.Background(), sampleFundRequest())
	if err == nil {
		t.Fatal("want an error for a build-phase rejection")
	}
	// A build-phase failure is settled: it must NOT read as unresolved.
	if errors.Is(err, errSidecarUnresolved) {
		t.Fatalf("build-phase rejection must be settled, got %v", err)
	}
}

func TestExecRunnerSubmitFailIsUnresolved(t *testing.T) {
	stub := newStubSidecar(t, "tx-x")
	stub.setMode(t, "submitfail")
	r := newExecRunner(stub, 10*time.Second)
	_, err := r.run(context.Background(), sampleFundRequest())
	if !errors.Is(err, errSidecarUnresolved) {
		t.Fatalf("want errSidecarUnresolved, got %v", err)
	}
}

func TestExecRunnerGarbageIsUnresolved(t *testing.T) {
	stub := newStubSidecar(t, "tx-x")
	stub.setMode(t, "garbage")
	r := newExecRunner(stub, 10*time.Second)
	_, err := r.run(context.Background(), sampleFundRequest())
	if !errors.Is(err, errSidecarUnresolved) {
		t.Fatalf("want errSidecarUnresolved, got %v", err)
	}
}

func TestExecRunnerTimeoutIsUnresolved(t *testing.T) {
	stub := newStubSidecar(t, "tx-x")
	stub.setMode(t, "hang")
	r := newExecRunner(stub, 200*time.Millisecond)
	_, err := r.run(context.Background(), sampleFundRequest())
	if !errors.Is(err, errSidecarUnresolved) {
		t.Fatalf("want errSidecarUnresolved, got %v", err)
	}
}
