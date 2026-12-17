package gateway

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/clobberhq/clobber/engine"
	"github.com/clobberhq/clobber/journal"
)

// The production invariant check, proved by breaking it.
//
// A check that has never been seen failing is not a check, it is a comment. These tests run in an
// ordinary release build (no -tags debug, so engine.InvariantChecksEnabled is false and the per
// command check is off), which is the exact configuration that shipped with no production proof at
// all until this file's counterpart landed.

// invariantCell builds a cell with a market, two accounts, a fill and therefore an escrow balance
// worth breaking. It returns the cell, its tenant and its market.
func invariantCell(t *testing.T) (*Gateway, engine.TenantID, engine.MarketID) {
	t.Helper()
	dir := t.TempDir()
	c, err := Open(dir)
	if err != nil {
		t.Fatalf("new cell: %v", err)
	}
	t.Cleanup(func() { c.Close() })
	if _, err := c.CreateTenant(context.Background(), snapTenant()); err != nil {
		t.Fatalf("tenant: %v", err)
	}
	snapSeed(t, c)
	return c, snapTenant(), "mkt_snap"
}

// escrowOf reads a market's escrow balance, which is the number the collateralisation invariant
// compares against the open interest.
func escrowOf(t *testing.T, c *Gateway, tenant engine.TenantID, market engine.MarketID) engine.Amount {
	t.Helper()
	var got engine.Amount
	if err := c.LocalCell().Read(func(st *engine.State) {
		got = st.Ledger().Balance(tenant, engine.EscrowAccount(market), engine.Cash("USDC")).Total
	}); err != nil {
		t.Fatalf("read: %v", err)
	}
	return got
}

// corruptEscrow moves settlement currency out of a market's escrow without touching anyone's
// position, which is the shape of the bug the invariant exists to catch: the winners can no longer
// all be paid. It goes through the ledger's own exported posting API, on the engine goroutine, so
// it is exactly what a mis-posting command handler would leave behind.
func corruptEscrow(t *testing.T, c *Gateway, tenant engine.TenantID, market engine.MarketID, amount engine.Amount) {
	t.Helper()
	if err := c.LocalCell().Read(func(st *engine.State) {
		if err := st.Ledger().Credit(tenant, engine.EscrowAccount(market), "USDC", -amount); err != nil {
			t.Errorf("corrupting escrow: %v", err)
		}
	}); err != nil {
		t.Fatalf("read: %v", err)
	}
}

func snapshotCount(t *testing.T, dir string) int {
	t.Helper()
	snaps, err := journal.Snapshots(dir)
	if err != nil {
		t.Fatalf("listing snapshots: %v", err)
	}
	return len(snaps)
}

// A healthy cell snapshots exactly as it did before: the proof runs, passes, and costs the caller
// nothing but a counter. This is the no-false-positives half, and it covers all three market kinds
// through the ordinary seed plus a settled market, because a settled market is where escrow is
// supposed to end at zero and a sloppy check would flag it.
func TestSnapshotProvesAHealthyLedger(t *testing.T) {
	c, tenant, market := invariantCell(t)

	before, _, _, _ := c.LocalCell().invariants().read()
	seq, err := c.LocalCell().Snapshot()
	if err != nil {
		t.Fatalf("snapshot: %v", err)
	}
	if seq == 0 {
		t.Fatalf("snapshot reported sequence 0")
	}
	checks, violations, at, took := c.LocalCell().invariants().read()
	if checks != before+1 {
		t.Errorf("checks: got %d, want %d", checks, before+1)
	}
	if violations != 0 {
		t.Errorf("violations: got %d, want 0", violations)
	}
	if at.IsZero() {
		t.Errorf("last check time was never recorded")
	}
	if took <= 0 {
		t.Errorf("last check duration: got %v, want something positive", took)
	}

	// Settle the market and snapshot again: escrow empties, positions clear, and the proof must
	// still pass. An escrow that is empty because everything paid out is not the same as an
	// escrow that is empty because value went missing, and the checker has to know it.
	ctx := context.Background()
	if _, err := c.Submit(ctx, engine.Command{Tenant: tenant, Body: engine.ResolveMarket{
		Market: market, Outcome: engine.Outcome{Kind: engine.OutcomeYes}, CancelResting: true,
	}}); err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if _, err := c.LocalCell().Snapshot(); err != nil {
		t.Fatalf("snapshot after settlement: %v", err)
	}
	if _, violations, _, _ := c.LocalCell().invariants().read(); violations != 0 {
		t.Errorf("a settled market tripped the invariant %d times", violations)
	}
}

// The one that matters: a real corruption of the ledger, caught by the production path, in a
// release build.
func TestSnapshotCatchesACorruptedLedger(t *testing.T) {
	c, tenant, market := invariantCell(t)
	dir := c.dir

	// A first, clean snapshot: this is the one that must survive the failure below, because it
	// is what a restart or a standby stands on.
	if _, err := c.LocalCell().Snapshot(); err != nil {
		t.Fatalf("clean snapshot: %v", err)
	}
	good := snapshotCount(t, dir)
	if good != 1 {
		t.Fatalf("snapshots on disk after the clean snapshot: got %d, want 1", good)
	}
	if escrow := escrowOf(t, c, tenant, market); escrow <= 0 {
		t.Fatalf("escrow is %d, the fixture is not holding collateral to steal", escrow)
	}

	var got []InvariantViolation
	c.LocalCell().OnInvariantViolation(func(v InvariantViolation) { got = append(got, v) })

	corruptEscrow(t, c, tenant, market, 7)

	seq, err := c.LocalCell().Snapshot()
	if err == nil {
		t.Fatalf("the snapshot succeeded over a ledger that is short 7 in escrow")
	}
	if seq != 0 {
		t.Errorf("a failed snapshot reported sequence %d, want 0", seq)
	}

	// The corrupt state never reached the disk, and the last good snapshot is still the newest.
	if now := snapshotCount(t, dir); now != good {
		t.Errorf("snapshots on disk: got %d, want %d: a state that failed its proof was published", now, good)
	}

	// The handler heard about it, with the fields an operator needs at three in the morning.
	if len(got) != 1 {
		t.Fatalf("handler calls: got %d, want 1", len(got))
	}
	v := got[0]
	if v.Seq == 0 {
		t.Errorf("the violation does not name the journal sequence it reflects")
	}
	if v.Took <= 0 {
		t.Errorf("the violation does not carry how long the proof took: %v", v.Took)
	}
	vs := v.Violations()
	if len(vs) == 0 {
		t.Fatalf("the error carries no structured violations: %v", v.Err)
	}
	var found bool
	for _, x := range vs {
		if x.Invariant != engine.InvEscrowFullyCollateralised {
			continue
		}
		found = true
		if x.Tenant != tenant {
			t.Errorf("violation tenant: got %q, want %q", x.Tenant, tenant)
		}
		if x.Asset != engine.Contract(market) {
			t.Errorf("violation asset: got %q, want %q", x.Asset, engine.Contract(market))
		}
		if x.Delta != -7 {
			t.Errorf("violation delta: got %d, want -7", x.Delta)
		}
		if x.Account != engine.EscrowAccount(market) {
			t.Errorf("violation account: got %q, want %q", x.Account, engine.EscrowAccount(market))
		}
	}
	if !found {
		t.Errorf("no escrow collateralisation violation among %v", vs)
	}

	// And the metric moved, so the alert has something to fire on.
	checks, violations, _, _ := c.LocalCell().invariants().read()
	if violations != 1 {
		t.Errorf("violations counter: got %d, want 1", violations)
	}
	if checks < 2 {
		t.Errorf("checks counter: got %d, want at least 2", checks)
	}
}

// The other side of the same corruption: escrow driven below zero trips the invariant that says a
// market can never pay out more than it took in, and the check reports both rules at once.
func TestSnapshotCatchesNegativeEscrow(t *testing.T) {
	c, tenant, market := invariantCell(t)
	c.LocalCell().OnInvariantViolation(func(InvariantViolation) {})

	escrow := escrowOf(t, c, tenant, market)
	corruptEscrow(t, c, tenant, market, escrow+1)

	_, err := c.LocalCell().Snapshot()
	if err == nil {
		t.Fatalf("the snapshot succeeded over an escrow of %d", -1)
	}
	v := InvariantViolation{Err: err}
	var negative bool
	for _, x := range v.Violations() {
		if x.Invariant == engine.InvEscrowNonNegative {
			negative = true
		}
	}
	if !negative {
		t.Errorf("a negative escrow did not trip escrow_non_negative: %v", err)
	}
}

// A cell whose ledger is fine but whose disk is not must not be reported as a violation: the two
// failures want opposite responses, one pages a human and the other retries.
func TestSnapshotDiskFailureIsNotAViolation(t *testing.T) {
	c, _, _ := invariantCell(t)
	c.LocalCell().OnInvariantViolation(func(v InvariantViolation) {
		t.Errorf("a disk failure was reported as a ledger violation: %v", v.Err)
	})
	// A snapshot directory that cannot be created: the journal directory's snapshot path is
	// occupied by a file.
	if err := writeFileAt(journal.SnapshotDir(c.dir)); err != nil {
		t.Skipf("cannot stage the disk failure: %v", err)
	}
	if _, err := c.LocalCell().Snapshot(); err == nil {
		t.Fatalf("the snapshot succeeded with its directory blocked")
	}
	if _, violations, _, _ := c.LocalCell().invariants().read(); violations != 0 {
		t.Errorf("violations: got %d, want 0", violations)
	}
	if checks, _, _, _ := c.LocalCell().invariants().read(); checks == 0 {
		t.Errorf("the proof did not run at all")
	}
}

// The default handler: what an operator actually reads, and the fact that it stops the cell.
func TestLogAndHaltReportsTheFieldsThenStops(t *testing.T) {
	var buf bytes.Buffer
	var exits int
	oldTo, oldExit := invariantLogTo, invariantExit
	invariantLogTo, invariantExit = &buf, func() { exits++ }
	defer func() { invariantLogTo, invariantExit = oldTo, oldExit }()

	LogAndHalt(InvariantViolation{
		Seq:  4242,
		Took: 3 * time.Millisecond,
		Err: &engine.ViolationError{Violations: []engine.Violation{{
			Invariant: engine.InvConservation,
			Tenant:    "t_acme",
			Asset:     engine.Cash("USDC"),
			Delta:     -1500,
			Note:      "found by the snapshot proof",
		}}},
	})

	out := buf.String()
	for _, want := range []string{
		"event=invariant_violated", "seq=4242", "violations=1",
		"invariant=conservation", `tenant="t_acme"`, `asset="USDC"`, "delta=-1500",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("the log line is missing %q:\n%s", want, out)
		}
	}
	if exits != 1 {
		t.Errorf("the cell was not stopped: exits=%d", exits)
	}
}

// A ledger broken in many places must not take the log pipeline down with it.
func TestLogAndHaltCapsTheLines(t *testing.T) {
	var buf bytes.Buffer
	oldTo, oldExit := invariantLogTo, invariantExit
	invariantLogTo, invariantExit = &buf, func() {}
	defer func() { invariantLogTo, invariantExit = oldTo, oldExit }()

	var vs []engine.Violation
	for i := 0; i < invariantLogLimit*3; i++ {
		vs = append(vs, engine.Violation{
			Invariant: engine.InvConservation,
			Tenant:    engine.TenantID(fmt.Sprintf("t_%03d", i)),
			Asset:     engine.Cash("USDC"),
			Delta:     1,
		})
	}
	LogAndHalt(InvariantViolation{Seq: 1, Err: &engine.ViolationError{Violations: vs}})

	lines := strings.Count(buf.String(), "\n")
	if lines > invariantLogLimit+2 {
		t.Errorf("printed %d lines for %d violations, cap is %d", lines, len(vs), invariantLogLimit)
	}
	if !strings.Contains(buf.String(), "more violations, not printed") {
		t.Errorf("the cap is silent about what it dropped:\n%s", buf.String())
	}
}

// An error that is not a ledger violation still reaches the log with something usable in it.
func TestLogAndHaltHandlesAnUnstructuredFailure(t *testing.T) {
	var buf bytes.Buffer
	oldTo, oldExit := invariantLogTo, invariantExit
	invariantLogTo, invariantExit = &buf, func() {}
	defer func() { invariantLogTo, invariantExit = oldTo, oldExit }()

	LogAndHalt(InvariantViolation{Seq: 9, Err: fmt.Errorf("engine: tenant t says it holds 3 open orders, its books hold 2")})
	if !strings.Contains(buf.String(), "its books hold 2") {
		t.Errorf("the underlying error did not reach the log:\n%s", buf.String())
	}
}

// The series an operator alerts on, rendered the way a scrape sees them.
func TestInvariantGaugesRender(t *testing.T) {
	c, tenant, market := invariantCell(t)
	c.LocalCell().RegisterInvariantGauges()

	render := func() string {
		var buf bytes.Buffer
		c.metrics.Render(&buf)
		return buf.String()
	}
	for _, name := range []string{
		"clobber_invariant_checks",
		"clobber_invariant_violations",
		"clobber_invariant_last_check_timestamp_seconds",
		"clobber_invariant_last_check_duration_seconds",
	} {
		if !strings.Contains(render(), "# TYPE "+name+" gauge") {
			t.Errorf("%s is not exposed", name)
		}
	}
	if !strings.Contains(render(), "clobber_invariant_violations 0\n") {
		t.Errorf("violations does not start at zero:\n%s", render())
	}
	if !strings.Contains(render(), "clobber_invariant_last_check_timestamp_seconds 0\n") {
		t.Errorf("a cell that never snapshotted claims a last check time:\n%s", render())
	}

	if _, err := c.LocalCell().Snapshot(); err != nil {
		t.Fatalf("snapshot: %v", err)
	}
	if !strings.Contains(render(), "clobber_invariant_checks 1\n") {
		t.Errorf("the clean proof was not counted:\n%s", render())
	}
	if strings.Contains(render(), "clobber_invariant_last_check_timestamp_seconds 0\n") {
		t.Errorf("the last check time is still zero after a proof ran:\n%s", render())
	}

	c.LocalCell().OnInvariantViolation(func(InvariantViolation) {})
	corruptEscrow(t, c, tenant, market, 1)
	if _, err := c.LocalCell().Snapshot(); err == nil {
		t.Fatalf("the snapshot succeeded over a corrupt ledger")
	}
	if !strings.Contains(render(), "clobber_invariant_violations 1\n") {
		t.Errorf("the violation is not on the series an operator alerts on:\n%s", render())
	}
}

// The shutdown snapshot is the one a behaviour upgrade stands on: the next build starts from its
// contents with none of the journal replayed over them, so a corrupt state published here is a
// corruption a restart cannot walk back. Close writes it through its own path rather than through
// Snapshot, so it needs its own proof and its own test.
func TestCloseProvesTheShutdownSnapshot(t *testing.T) {
	dir := t.TempDir()
	c, err := Open(dir)
	if err != nil {
		t.Fatalf("new cell: %v", err)
	}
	if _, err := c.CreateTenant(context.Background(), snapTenant()); err != nil {
		t.Fatalf("tenant: %v", err)
	}
	snapSeed(t, c)

	var got []InvariantViolation
	c.LocalCell().OnInvariantViolation(func(v InvariantViolation) { got = append(got, v) })
	corruptEscrow(t, c, snapTenant(), "mkt_snap", 5)

	if err := c.Close(); err != nil {
		t.Logf("close reported: %v", err)
	}
	if len(got) != 1 {
		t.Fatalf("the shutdown snapshot did not prove the ledger: handler calls = %d", len(got))
	}
	if n := snapshotCount(t, dir); n != 0 {
		t.Errorf("snapshots on disk: got %d, want 0: a broken shutdown snapshot was published", n)
	}
}

// And the ordinary case: a clean Close still writes the snapshot the upgrade path needs.
func TestCloseStillWritesAProvenShutdownSnapshot(t *testing.T) {
	dir := t.TempDir()
	c, err := Open(dir)
	if err != nil {
		t.Fatalf("new cell: %v", err)
	}
	if _, err := c.CreateTenant(context.Background(), snapTenant()); err != nil {
		t.Fatalf("tenant: %v", err)
	}
	snapSeed(t, c)
	before, _, _, _ := c.LocalCell().invariants().read()
	if err := c.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	if n := snapshotCount(t, dir); n != 1 {
		t.Errorf("snapshots on disk: got %d, want 1", n)
	}
	checks, violations, _, _ := c.LocalCell().invariants().read()
	if checks != before+1 {
		t.Errorf("checks: got %d, want %d", checks, before+1)
	}
	if violations != 0 {
		t.Errorf("violations: got %d, want 0", violations)
	}
}

// writeFileAt puts a plain file where a directory is expected, which is how the disk failure test
// makes journal.WriteSnapshot fail before it ever drains the pipe.
func writeFileAt(path string) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	return f.Close()
}
