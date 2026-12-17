package cardanosign

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// sidecarRequest is the JSON written to the sidecar's stdin. The first six
// fields are the contract from docs/solada-demo-plan.md (work package A4);
// blockfrost_url and metadata_label are optional extensions so tests and
// non default deployments do not have to patch the script.
//
// blockfrost_key travels on stdin and never on argv or in the environment, so
// it does not show up in ps output on the shared demo box.
type sidecarRequest struct {
	Network           string `json:"network"`
	BlockfrostKey     string `json:"blockfrost_key"`
	BlockfrostURL     string `json:"blockfrost_url,omitempty"`
	VaultKeyFile      string `json:"vault_key_file,omitempty"`
	VaultMnemonicFile string `json:"vault_mnemonic_file,omitempty"`
	ToAddress         string `json:"to_address"`
	AmountLovelace    int64  `json:"amount_lovelace"`
	WithdrawalID      string `json:"withdrawal_id"`
	MetadataLabel     string `json:"metadata_label,omitempty"`
	// Sweep drains the source wallet (VaultKeyFile, here the swap's deposit key)
	// into ToAddress, everything minus the fee, ignoring AmountLovelace. It is
	// how a per-swap deposit address is recycled into the vault; a plain payout
	// leaves it false.
	Sweep bool `json:"sweep,omitempty"`
}

// sidecarResponse is the JSON read back from the sidecar's stdout: {"tx_id"}
// on success, {"error","phase"} on failure.
//
// Phase is the extension that makes idempotency safe. "submit" (or an absent
// phase, read conservatively) means the transaction may have reached the
// network, so the executor must go through metadata recovery before it ever
// signs again. Any earlier phase (input, load, connect, wallet, build, sign)
// proves nothing was broadcast and a retry is free.
type sidecarResponse struct {
	TxID  string `json:"tx_id"`
	Error string `json:"error"`
	Phase string `json:"phase"`
}

// phaseSettled reports whether a sidecar error phase proves the transaction
// never reached the network.
func phaseSettled(phase string) bool {
	switch phase {
	case "input", "load", "connect", "wallet", "build", "sign":
		return true
	}
	return false
}

// errSidecarUnresolved is returned when the sidecar's outcome is unknown: it
// hung, was killed, crashed without writing a result, or failed at submit.
var errSidecarUnresolved = errors.New("cardanosign: sidecar outcome unknown")

// sidecarRunner runs one payout. The production implementation spawns the Node
// script; tests substitute a stub through the Executor's exec fields.
type sidecarRunner interface {
	run(ctx context.Context, req sidecarRequest) (sidecarResponse, error)
}

// execRunner invokes the sidecar once and waits for it to exit. It is never a
// resident process: the script builds, signs, submits and exits, which is what
// keeps the 1 GiB demo box alive while the CML wasm module costs ~220 MiB.
type execRunner struct {
	bin     string        // interpreter, normally "node"
	script  string        // path to sidecar/index.js
	timeout time.Duration // hard wall clock cap on one invocation
}

const maxSidecarOutput = 256 << 10

func (r *execRunner) run(ctx context.Context, req sidecarRequest) (sidecarResponse, error) {
	payload, err := json.Marshal(req)
	if err != nil {
		return sidecarResponse{}, fmt.Errorf("cardanosign: encode sidecar request: %w", err)
	}

	runCtx := ctx
	if r.timeout > 0 {
		var cancel context.CancelFunc
		runCtx, cancel = context.WithTimeout(ctx, r.timeout)
		defer cancel()
	}

	cmd := exec.CommandContext(runCtx, r.bin, r.script)
	// The script resolves node_modules relative to its own directory, so run
	// it from there.
	cmd.Dir = filepath.Dir(r.script)
	cmd.Stdin = bytes.NewReader(append(payload, '\n'))
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &limitedWriter{w: &stdout, remaining: maxSidecarOutput}
	cmd.Stderr = &limitedWriter{w: &stderr, remaining: maxSidecarOutput}
	// A sidecar that ignores the kill signal must not wedge the daemon.
	cmd.WaitDelay = 5 * time.Second
	cmd.Env = sidecarEnv()

	runErr := cmd.Run()

	// The exit code is advisory. A sidecar that wrote a well formed result
	// has told us the truth about the payout, so that wins over the code:
	// the script exits 1 on {"error"} by CLI convention.
	if resp, ok := parseSidecarOutput(stdout.Bytes()); ok {
		if resp.TxID != "" {
			return resp, nil
		}
		if phaseSettled(resp.Phase) {
			return resp, nil
		}
		return resp, fmt.Errorf("%w: phase %q: %s", errSidecarUnresolved, resp.Phase, resp.Error)
	}

	detail := strings.TrimSpace(stderr.String())
	if detail == "" {
		detail = strings.TrimSpace(stdout.String())
	}
	if len(detail) > 512 {
		detail = detail[:512] + "..."
	}
	switch {
	case runErr != nil && errors.Is(runCtx.Err(), context.DeadlineExceeded):
		return sidecarResponse{}, fmt.Errorf("%w: timed out after %s: %s", errSidecarUnresolved, r.timeout, detail)
	case runErr != nil:
		return sidecarResponse{}, fmt.Errorf("%w: %v: %s", errSidecarUnresolved, runErr, detail)
	default:
		return sidecarResponse{}, fmt.Errorf("%w: no result on stdout: %s", errSidecarUnresolved, detail)
	}
}

// parseSidecarOutput takes the last non empty line of stdout that decodes as a
// JSON object with a tx_id or an error. Reading the last line rather than the
// whole buffer keeps a stray console.log from a dependency out of the way.
func parseSidecarOutput(out []byte) (sidecarResponse, bool) {
	lines := bytes.Split(out, []byte("\n"))
	for i := len(lines) - 1; i >= 0; i-- {
		line := bytes.TrimSpace(lines[i])
		if len(line) == 0 || line[0] != '{' {
			continue
		}
		var resp sidecarResponse
		if err := json.Unmarshal(line, &resp); err != nil {
			continue
		}
		if resp.TxID == "" && resp.Error == "" {
			continue
		}
		return resp, true
	}
	return sidecarResponse{}, false
}

// sidecarEnv hands the child a minimal environment. No secret is passed here.
func sidecarEnv() []string {
	keep := []string{"PATH", "HOME", "TMPDIR", "LANG", "NODE_OPTIONS", "NODE_PATH"}
	env := make([]string, 0, len(keep))
	for _, k := range keep {
		if v, ok := os.LookupEnv(k); ok {
			env = append(env, k+"="+v)
		}
	}
	return env
}

// limitedWriter caps what a runaway sidecar can push into memory.
type limitedWriter struct {
	w         *bytes.Buffer
	remaining int
}

func (l *limitedWriter) Write(p []byte) (int, error) {
	if l.remaining <= 0 {
		return len(p), nil
	}
	if len(p) > l.remaining {
		l.w.Write(p[:l.remaining])
		l.remaining = 0
		return len(p), nil
	}
	l.remaining -= len(p)
	return l.w.Write(p)
}
