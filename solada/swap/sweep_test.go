package swap

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"
)

// driveToDone steps an already-created swap to done, failing on a Step error.
func (h *sweepHarness) driveToDone(sw Swap) Swap {
	h.t.Helper()
	for i := 0; i < 15; i++ {
		cur, ok := h.orch.Get(sw.ID)
		if !ok {
			h.t.Fatalf("swap %s vanished", sw.ID)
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
	h.t.Fatalf("swap %s stuck at %s", sw.ID, sw.State)
	return sw
}

// driveToDoneTolerant is the same but swallows Step errors, so a test can drive a
// swap while its sweeper keeps failing (the sweep error rides the same pass).
func (h *sweepHarness) driveToDoneTolerant(sw Swap) Swap {
	h.t.Helper()
	for i := 0; i < 15; i++ {
		cur, ok := h.orch.Get(sw.ID)
		if !ok {
			h.t.Fatalf("swap %s vanished", sw.ID)
		}
		if cur.State == StateDone {
			return cur
		}
		_ = h.orch.Step(context.Background())
	}
	sw, _ = h.orch.Get(sw.ID)
	h.t.Fatalf("swap %s stuck at %s", sw.ID, sw.State)
	return sw
}

// clearSweptMark rewrites a swap with its sweep mark gone, which is the state a
// daemon that crashed after a durable sweep send but before the mark would find.
func (h *sweepHarness) clearSweptMark(id string) {
	h.t.Helper()
	if err := h.orch.store.Mutate(func(f *File) error {
		sw := f.Swaps[id]
		sw.Swept = false
		sw.SweptAt = time.Time{}
		sw.SweepTxID = ""
		return nil
	}); err != nil {
		h.t.Fatalf("clearing the swept mark: %v", err)
	}
}

func TestSweepDrainsACreditedSwapAndMarksIt(t *testing.T) {
	h := newSweepingHarness(t, 48*time.Hour, time.Hour)
	sw := h.create(ADAToSOL) // deposits on the Cardano fake
	amount := adaChain(t, adaMinor(t, "40"))
	h.ada.SetDepositBalance(sw.ID, amount)
	h.ada.Deposit(sw.DepositAddress, amount)

	done := h.driveToDone(sw)
	if !done.Swept || done.SweptAt.IsZero() || done.SweepTxID == "" {
		t.Fatalf("a credited swap must be swept and marked: %+v", struct {
			Swept bool
			At    time.Time
			Tx    string
		}{done.Swept, done.SweptAt, done.SweepTxID})
	}
	if got := h.ada.SweptToVault(); got != amount {
		t.Errorf("swept %d into the vault, want the whole deposit %d", got, amount)
	}
	if got := h.ada.SweepCalls[sw.ID]; got != 1 {
		t.Errorf("SweepDepositToVault called %d times, want exactly once", got)
	}
}

func TestSweepDoesNotTouchAnUncreditedSwap(t *testing.T) {
	h := newSweepingHarness(t, 48*time.Hour, time.Hour)
	sw := h.create(ADAToSOL) // no deposit: it never credits, it just waits

	for i := 0; i < 5; i++ {
		h.step()
	}
	cur := h.mustGet(sw.ID)
	if cur.State != StateAwaitingDeposit {
		t.Fatalf("swap is %s, want awaiting_deposit", cur.State)
	}
	if cur.Swept {
		t.Error("an uncredited swap must never be swept")
	}
	if got := h.ada.SweepCalls[sw.ID]; got != 0 {
		t.Errorf("the sweeper was asked %d times about an uncredited swap, want never", got)
	}
}

func TestSweepDisabledLeavesNothingSwept(t *testing.T) {
	h := newSweepHarness(t, 48*time.Hour, time.Hour) // sweeper OFF
	sw := h.create(ADAToSOL)
	amount := adaChain(t, adaMinor(t, "40"))
	h.ada.SetDepositBalance(sw.ID, amount)
	h.ada.Deposit(sw.DepositAddress, amount)

	done := h.driveToDone(sw)
	if done.Swept {
		t.Error("with the sweeper off no swap is ever swept")
	}
	if got := h.ada.SweepCalls[sw.ID]; got != 0 {
		t.Errorf("the sweeper ran %d times while disabled, want never", got)
	}
}

// TestSweepMarksOnlyAfterADurableSend: a sweep that errors leaves the swap
// unswept, so the next pass tries again; the mark follows a successful send.
func TestSweepMarksOnlyAfterADurableSend(t *testing.T) {
	h := newSweepingHarness(t, 48*time.Hour, time.Hour)
	sw := h.create(ADAToSOL)
	amount := adaChain(t, adaMinor(t, "40"))
	h.ada.SetDepositBalance(sw.ID, amount)
	h.ada.Deposit(sw.DepositAddress, amount)
	h.ada.FailNextSweep(errors.New("chain rejected the sweep"))

	// Drive until credited. The step that credits the swap also runs the first
	// sweep, which fails: the swap is credited but must not be marked swept.
	for i := 0; i < 15; i++ {
		if h.mustGet(sw.ID).Credited {
			break
		}
		_ = h.orch.Step(context.Background())
	}
	credited := h.mustGet(sw.ID)
	if !credited.Credited {
		t.Fatal("precondition: the swap should be credited by now")
	}
	if credited.Swept {
		t.Fatal("a swap whose sweep errored must not be marked swept")
	}
	// The one-shot failure is spent; the next pass sweeps and marks.
	h.step()
	if cur := h.mustGet(sw.ID); !cur.Swept {
		t.Fatal("once the sweep succeeds the swap must be marked")
	}
	if got := h.ada.SweptToVault(); got != amount {
		t.Errorf("swept %d, want %d moved exactly once", got, amount)
	}
}

// TestSweepIdempotentAcrossACrash: a crash that lost the mark re-sweeps, and the
// funds move exactly once because the chain sweeper is idempotent.
func TestSweepIdempotentAcrossACrash(t *testing.T) {
	h := newSweepingHarness(t, 48*time.Hour, time.Hour)
	sw := h.create(ADAToSOL)
	amount := adaChain(t, adaMinor(t, "40"))
	h.ada.SetDepositBalance(sw.ID, amount)
	h.ada.Deposit(sw.DepositAddress, amount)
	done := h.driveToDone(sw)
	if !done.Swept {
		t.Fatal("precondition: the swap should be swept")
	}
	callsBefore := h.ada.SweepCalls[sw.ID]

	// The crash: the send was durable, the mark was not.
	h.clearSweptMark(sw.ID)
	h.step()

	if cur := h.mustGet(sw.ID); !cur.Swept {
		t.Fatal("the resumed pass must re-mark the swap swept")
	}
	if got := h.ada.SweepCalls[sw.ID]; got <= callsBefore {
		t.Errorf("the resumed pass did not re-ask the sweeper (calls %d then %d)", callsBefore, got)
	}
	if got := h.ada.SweptToVault(); got != amount {
		t.Errorf("funds moved %d in total, want the deposit exactly once (%d)", got, amount)
	}
}

// TestRetentionReapsASweptSwapsKey: the clean path, a swept swap past retention
// has its deposit key file deleted and its row removed.
func TestRetentionReapsASweptSwapsKey(t *testing.T) {
	h := newSweepingHarness(t, 2*time.Hour, time.Hour)
	sw := h.create(SOLToADA) // deposits on the real Solana keystore
	amount := solChain(h.t, 1_000) + solChain(h.t, 1)/2
	h.sol.SetDepositBalance(sw.ID, amount)
	h.sol.Deposit(sw.DepositAddress, amount)
	done := h.driveToDone(sw)
	if !done.Swept {
		t.Fatal("the swap should be swept before retention runs")
	}
	keyPath := h.solKeyPath(sw.ID)
	if _, err := os.Stat(keyPath); err != nil {
		t.Fatalf("the deposit key should exist while the swap does: %v", err)
	}

	h.now = done.TerminalAt.Add(3 * time.Hour)
	h.step()
	if _, ok := h.orch.Get(sw.ID); ok {
		t.Error("a swept swap past retention should be reaped")
	}
	if _, err := os.Stat(keyPath); !os.IsNotExist(err) {
		t.Errorf("its deposit key should be deleted, stat err = %v", err)
	}
}

// TestRetentionHoldsAnUnsweptSwapsKey: the coordination that matters, retention
// must never delete the deposit key of a credited swap the sweeper still owes,
// or the funds at that address are stranded. It holds the key until the sweep
// succeeds, then reaps normally.
func TestRetentionHoldsAnUnsweptSwapsKey(t *testing.T) {
	h := newSweepingHarness(t, 2*time.Hour, time.Hour)
	h.sol.FailSweepsAlways(errors.New("solana rpc down"))

	sw := h.create(SOLToADA)
	amount := solChain(h.t, 1_000) + solChain(h.t, 1)/2
	h.sol.SetDepositBalance(sw.ID, amount)
	h.sol.Deposit(sw.DepositAddress, amount)
	done := h.driveToDoneTolerant(sw)
	if done.Swept {
		t.Fatal("the sweeper is failing, so the swap must not be swept")
	}
	keyPath := h.solKeyPath(sw.ID)

	// Past the retention window, but still unswept: the key must be HELD, not
	// deleted, and the row must stay so the next pass can try again.
	h.now = done.TerminalAt.Add(3 * time.Hour)
	_ = h.orch.Step(context.Background()) // sweep still failing, so Step errors
	if _, ok := h.orch.Get(sw.ID); !ok {
		t.Fatal("an unswept swap past retention must not be reaped: its deposit would be stranded")
	}
	if _, err := os.Stat(keyPath); err != nil {
		t.Fatalf("the deposit key of an unswept swap must be held, stat err = %v", err)
	}

	// The chain recovers: the next pass sweeps, then reaps.
	h.sol.StopFailingSweeps()
	h.step()
	if _, ok := h.orch.Get(sw.ID); ok {
		t.Error("once swept, the swap past retention should be reaped")
	}
	if _, err := os.Stat(keyPath); !os.IsNotExist(err) {
		t.Errorf("once swept, its deposit key should be deleted, stat err = %v", err)
	}
	if got := h.sol.SweptToVault(); got != amount {
		t.Errorf("swept %d, want the deposit %d moved once", got, amount)
	}
}
