package client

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

// sidecarRequest is the JSON written to the escrow sidecar's stdin. One escrow
// transaction is built and submitted per invocation, then the process exits,
// exactly as solada/cardanosign's payout sidecar does: the CML wasm module is
// expensive to hold resident, so it is never left running.
//
// blockfrost_key travels on stdin and never on argv or in the environment.
type sidecarRequest struct {
	// Op is "fund" or "payout".
	Op string `json:"op"`

	Network       string `json:"network"`
	BlockfrostKey string `json:"blockfrost_key"`
	BlockfrostURL string `json:"blockfrost_url,omitempty"`

	// The operator wallet that pays fees and signs the transaction. It is NOT
	// the cell key: the escrow releases funds on the attestation's signature,
	// not on the operator's, so this key can never move funds on its own.
	OperatorKeyFile      string `json:"operator_key_file,omitempty"`
	OperatorMnemonicFile string `json:"operator_mnemonic_file,omitempty"`

	// The escrow instance.
	ScriptAddress   string `json:"script_address"`
	SpendScriptCbor string `json:"spend_script_cbor"`
	StatePolicy     string `json:"state_policy"`
	StateNameHex    string `json:"state_name_hex"`
	CellVKHex       string `json:"cell_vk_hex"`

	// Fund fields.
	AmountLovelace int64  `json:"amount_lovelace,omitempty"`
	Genesis        bool   `json:"genesis,omitempty"`
	MintScriptCbor string `json:"mint_script_cbor,omitempty"`
	GenesisTxHash  string `json:"genesis_tx_hash,omitempty"`
	GenesisIndex   int    `json:"genesis_index,omitempty"`

	// Payout fields: the attestation and its signature. Big integers travel as
	// decimal strings so a JSON double never rounds them.
	CellID        string `json:"cell_id,omitempty"`
	Market        string `json:"market,omitempty"`
	SwapID        string `json:"swap_id,omitempty"`
	Chain         int    `json:"chain,omitempty"`
	RecipientHex  string `json:"recipient_hex,omitempty"`
	Currency      string `json:"currency,omitempty"`
	AmountMinor   string `json:"amount_minor,omitempty"`
	SettleSeq     string `json:"settle_seq,omitempty"`
	IssuedAt      int64  `json:"issued_at,omitempty"`
	Expiry        int64  `json:"expiry,omitempty"`
	SignatureHex  string `json:"signature_hex,omitempty"`
	CellPubKeyHex string `json:"cell_pubkey_hex,omitempty"`
}

// sidecarResponse is the JSON read back on stdout: {"tx_id"} on success,
// {"error","phase"} on failure. Phase is what makes a retry safe or unsafe:
// any phase before "submit" proves nothing was broadcast.
type sidecarResponse struct {
	TxID  string `json:"tx_id"`
	Error string `json:"error"`
	Phase string `json:"phase"`
}

// phaseSettled reports whether a sidecar error phase proves the transaction
// never reached the network.
func phaseSettled(phase string) bool {
	switch phase {
	case "input", "load", "connect", "wallet", "query", "build", "sign":
		return true
	}
	return false
}

// errSidecarUnresolved is returned when the sidecar's outcome is unknown: it
// hung, was killed, crashed without writing a result, or failed at submit.
var errSidecarUnresolved = errors.New("escrowclient: sidecar outcome unknown")

// sidecarRunner runs one escrow transaction. Production spawns the Node script;
// tests substitute a stub through the Client's runner seam.
type sidecarRunner interface {
	run(ctx context.Context, req sidecarRequest) (sidecarResponse, error)
}

// execRunner invokes the sidecar once and waits for it to exit.
type execRunner struct {
	bin     string
	script  string
	timeout time.Duration
}

const maxSidecarOutput = 256 << 10

func (r *execRunner) run(ctx context.Context, req sidecarRequest) (sidecarResponse, error) {
	payload, err := json.Marshal(req)
	if err != nil {
		return sidecarResponse{}, fmt.Errorf("escrowclient: encode sidecar request: %w", err)
	}

	runCtx := ctx
	if r.timeout > 0 {
		var cancel context.CancelFunc
		runCtx, cancel = context.WithTimeout(ctx, r.timeout)
		defer cancel()
	}

	cmd := exec.CommandContext(runCtx, r.bin, r.script)
	cmd.Dir = filepath.Dir(r.script)
	cmd.Stdin = bytes.NewReader(append(payload, '\n'))
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &limitedWriter{w: &stdout, remaining: maxSidecarOutput}
	cmd.Stderr = &limitedWriter{w: &stderr, remaining: maxSidecarOutput}
	cmd.WaitDelay = 5 * time.Second
	cmd.Env = sidecarEnv()

	runErr := cmd.Run()

	// A sidecar that wrote a well formed result told us the truth about the
	// transaction, so that wins over the exit code.
	if resp, ok := parseSidecarOutput(stdout.Bytes()); ok {
		if resp.TxID != "" {
			return resp, nil
		}
		if phaseSettled(resp.Phase) {
			return resp, fmt.Errorf("escrowclient: sidecar rejected at phase %q: %s", resp.Phase, resp.Error)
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

// parseSidecarOutput reads the last non empty JSON object line from stdout, so a
// stray console.log from a dependency does not get in the way.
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
