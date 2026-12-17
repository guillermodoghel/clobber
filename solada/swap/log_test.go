package swap

import (
	"bytes"
	"encoding/json"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/clobberhq/clobber/solada"
)

// logger is the harness's logger: discarded unless a test asked to read it, and otherwise the
// very logger soladad builds in production, so these tests read the shape Datadog receives.
func (h *harness) logger() *slog.Logger {
	if h.logw == nil {
		return slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	return solada.NewLogger(h.logw, "debug")
}

// newLogHarness is a harness whose log is readable.
func newLogHarness(t *testing.T) (*harness, *bytes.Buffer) {
	t.Helper()
	buf := &bytes.Buffer{}
	h := &harness{logw: buf}
	*h = *newHarness(t)
	h.logw = buf
	h.start() // rebuild the orchestrator now that the sink is set
	return h, buf
}

// swapLines decodes the daemon's log, keeping the events this file is about.
func swapLines(t *testing.T, buf *bytes.Buffer) []map[string]any {
	t.Helper()
	var out []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(buf.String()), "\n") {
		if line == "" {
			continue
		}
		var m map[string]any
		if err := json.Unmarshal([]byte(line), &m); err != nil {
			t.Fatalf("log line is not JSON: %v in %q", err, line)
		}
		out = append(out, m)
	}
	return out
}

// find returns the first line whose fields all match, and fails when there is none.
func find(t *testing.T, lines []map[string]any, want map[string]any) map[string]any {
	t.Helper()
	for _, line := range lines {
		ok := true
		for k, v := range want {
			if line[k] != v {
				ok = false
				break
			}
		}
		if ok {
			return line
		}
	}
	t.Fatalf("no log line matching %v in %v", want, lines)
	return nil
}

// The whole life of a swap is legible from the log alone: every transition, both transactions,
// the order that moved the value and the links to look them up.
func TestSwapLogCarriesEveryTransitionAndTransaction(t *testing.T) {
	h, buf := newLogHarness(t)
	sw := h.create(ADAToSOL)
	depositTx := h.ada.Deposit(sw.DepositAddress, adaChain(t, 100_000_000))
	final := h.drive(sw.ID, 8)
	if final.State != StateDone {
		t.Fatalf("swap ended %s (%s)", final.State, final.FailReason)
	}
	lines := swapLines(t, buf)

	created := find(t, lines, map[string]any{"message": "swap created", "swap": sw.ID})
	if created["direction"] != string(ADAToSOL) || created["deposit_chain"] != "cardano" ||
		created["payout_chain"] != "solana" {
		t.Fatalf("the creation line does not describe the corridor: %v", created)
	}
	// The address is minted one transition later, when the swap opens for funding.
	open := find(t, lines, map[string]any{"message": "swap", "state": "awaiting_deposit"})
	if open["deposit_address"] != sw.DepositAddress {
		t.Fatalf("deposit_address = %v, want the minted address", open["deposit_address"])
	}

	// The deposit transaction, on the transition it caused.
	confirming := find(t, lines, map[string]any{"message": "swap", "state": "confirming"})
	if confirming["deposit_txid"] != depositTx {
		t.Fatalf("deposit_txid = %v, want %q", confirming["deposit_txid"], depositTx)
	}
	if confirming["prev_state"] != "awaiting_deposit" {
		t.Fatalf("prev_state = %v", confirming["prev_state"])
	}
	if !strings.Contains(confirming["deposit_explorer"].(string), depositTx) {
		t.Fatalf("deposit_explorer = %v, want the transaction's link", confirming["deposit_explorer"])
	}

	credited := find(t, lines, map[string]any{"message": "swap", "state": "credited"})
	if credited["credited_minor"] != float64(100_000_000) || credited["credited"] != true {
		t.Fatalf("the credit is not on its line: %v", credited)
	}

	// The Clobber leg and the payout transaction, on the line that ends the swap.
	done := find(t, lines, map[string]any{"message": "swap", "state": "done"})
	for _, field := range []string{"order_id", "rate", "payout_txid", "withdrawal_id", "account", "to_address"} {
		if done[field] == nil || done[field] == "" {
			t.Fatalf("%s missing on the done line: %v", field, done)
		}
	}
	if done["payout_txid"] != final.PayoutTxID {
		t.Fatalf("payout_txid = %v, want %q", done["payout_txid"], final.PayoutTxID)
	}
	if !strings.Contains(done["payout_explorer"].(string), final.PayoutTxID) {
		t.Fatalf("payout_explorer = %v", done["payout_explorer"])
	}
	if done["filled_qty_minor"] == nil || done["payout_chain_minor"] == nil {
		t.Fatalf("the amounts are missing on the done line: %v", done)
	}

	// And the send itself, which is the only record when a chain does not answer.
	send := find(t, lines, map[string]any{"message": "chain send", "send": "payout"})
	if send["swap"] != sw.ID || send["chain"] != "solana" || send["to_address"] != "user-wallet" {
		t.Fatalf("the payout send line does not name the payout: %v", send)
	}
	if send["txid"] != final.PayoutTxID || send["withdrawal_id"] != "wd-"+sw.ID {
		t.Fatalf("the payout send line does not carry its transaction: %v", send)
	}
	if send["level"] != "info" {
		t.Fatalf("level = %v, want info for a send that worked", send["level"])
	}
}

// How long a swap has been alive, and how long it sat in the state it just left, are on the
// line: they are the latency of a corridor, one stage at a time.
func TestSwapLogTimesTheStages(t *testing.T) {
	h, buf := newLogHarness(t)
	sw := h.create(ADAToSOL)
	buf.Reset()
	h.now = h.now.Add(90 * time.Second)
	cur, _ := h.orch.Get(sw.ID)
	cur.State = StateConfirming
	cur.DepositTxID = "tx-1"
	if err := h.orch.put(cur); err != nil {
		t.Fatalf("put: %v", err)
	}
	line := find(t, swapLines(t, buf), map[string]any{"message": "swap", "state": "confirming"})
	if line["state_ms"] != float64(90_000) {
		t.Fatalf("state_ms = %v, want the 90 seconds it waited", line["state_ms"])
	}
	if line["age_ms"] != float64(90_000) {
		t.Fatalf("age_ms = %v, want the swap's age", line["age_ms"])
	}
}

// A swap that parks says so at error level, with the reason and everything else about it.
func TestFailedSwapLogsAtErrorWithItsReason(t *testing.T) {
	h, buf := newLogHarness(t)
	sw := h.create(ADAToSOL)
	h.ada.Deposit(sw.DepositAddress, adaChain(t, 100_000_000))
	h.step() // credit
	h.api.setFill(0)
	h.step() // the order takes nothing
	h.mustState(sw.ID, StateFailed)

	failed := find(t, swapLines(t, buf), map[string]any{"message": "swap", "state": "failed"})
	if failed["level"] != "error" {
		t.Fatalf("level = %v, want error", failed["level"])
	}
	if failed["fail_reason"] == nil || failed["fail_reason"] == "" {
		t.Fatalf("fail_reason missing: %v", failed)
	}
	if failed["credited_minor"] != float64(100_000_000) {
		t.Fatalf("the failed line does not say what is still credited: %v", failed)
	}
}

// A write that moves nothing an operator would ask about is real but not news, so it stays at
// debug and does not fill the log with one info line per pass.
func TestQuietRewritesStayAtDebug(t *testing.T) {
	h, buf := newLogHarness(t)
	sw := h.create(ADAToSOL)
	cur, _ := h.orch.Get(sw.ID)
	buf.Reset()
	cur.Confirmations++
	if err := h.orch.put(cur); err != nil {
		t.Fatalf("put: %v", err)
	}
	lines := swapLines(t, buf)
	if len(lines) != 1 {
		t.Fatalf("want one line, got %d: %s", len(lines), buf.String())
	}
	if lines[0]["level"] != "debug" {
		t.Fatalf("level = %v, want debug for a rewrite that says nothing new", lines[0]["level"])
	}
	// The same write with a transaction on it is news.
	buf.Reset()
	cur.SweepTxID = "swept-tx"
	if err := h.orch.put(cur); err != nil {
		t.Fatalf("put: %v", err)
	}
	lines = swapLines(t, buf)
	if lines[0]["level"] != "info" || lines[0]["sweep_txid"] != "swept-tx" {
		t.Fatalf("a new transaction did not raise the line: %v", lines[0])
	}
}

// Empty fields stay off the line: a swap that has not been paid yet carries no payout zeros.
func TestSwapLogOmitsWhatHasNotHappenedYet(t *testing.T) {
	h, buf := newLogHarness(t)
	sw := h.create(ADAToSOL)
	created := find(t, swapLines(t, buf), map[string]any{"message": "swap created", "swap": sw.ID})
	for _, field := range []string{"payout_txid", "payout_minor", "order_id", "credited_minor",
		"fail_reason", "deposit_txid", "payout_explorer"} {
		if _, ok := created[field]; ok {
			t.Fatalf("%s is on a swap that has not got there yet: %v", field, created)
		}
	}
}
