package journal

import (
	"os"
	"testing"

	"github.com/clobberhq/clobber/engine"
)

// The Tail's contract: deliver every command exactly once in order across rotations, report
// end-for-now at the durable frontier instead of erroring, and resume from its own offset when
// more bytes land, including the case where a torn tail is truncated and rewritten by the
// writer's recovery in between.

func tailAppend(t *testing.T, j *Journal, i int) {
	t.Helper()
	if _, err := j.Append(engine.Command{
		Tenant: "ten_tail", ID: engine.CommandID(rune('a' + i%26)),
		IssuedAt: int64(i + 1), Body: engine.Tick{},
	}); err != nil {
		t.Fatalf("append %d: %v", i, err)
	}
}

// drainTail reads until end-for-now, checking contiguity from the last delivered sequence.
func drainTail(t *testing.T, tail *Tail, last uint64) uint64 {
	t.Helper()
	for {
		cmd, ok, err := tail.Next()
		if err != nil {
			t.Fatalf("next after seq %d: %v", last, err)
		}
		if !ok {
			return last
		}
		if cmd.Seq != last+1 {
			t.Fatalf("tail jumped from %d to %d", last, cmd.Seq)
		}
		last = cmd.Seq
	}
}

func TestTailFollowsAcrossRotations(t *testing.T) {
	withSmallSegments(t, 128)
	dir := t.TempDir()
	w, err := Open(dir)
	if err != nil {
		t.Fatalf("open writer: %v", err)
	}
	defer w.Close()

	ro, err := OpenReadOnly(dir)
	if err != nil {
		t.Fatalf("open read-only: %v", err)
	}
	tail := ro.Tail(0)
	defer tail.Close()

	// Interleave: write a few, drain, write more, so the tail crosses several segment
	// boundaries while the writer is alive.
	var last uint64
	total := 0
	for round := 0; round < 6; round++ {
		for i := 0; i < 7; i++ {
			tailAppend(t, w, total)
			total++
		}
		last = drainTail(t, tail, last)
		if last != uint64(total) {
			t.Fatalf("round %d: tail is at %d, writer at %d", round, last, total)
		}
	}

	segs, err := ro.segments()
	if err != nil {
		t.Fatalf("segments: %v", err)
	}
	if len(segs) < 2 {
		t.Fatalf("the log stayed in %d segment(s), rotation was never exercised", len(segs))
	}
}

func TestTailStartsMidLogAndAtEmptyJournal(t *testing.T) {
	dir := t.TempDir()

	// Before the journal exists at all, Tail(0) on a read-only handle... needs the dir, so
	// create an empty journal first: a writer that never appended.
	w, err := Open(dir)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer w.Close()

	ro, err := OpenReadOnly(dir)
	if err != nil {
		t.Fatalf("open read-only: %v", err)
	}
	tail := ro.Tail(0)
	defer tail.Close()
	if _, ok, err := tail.Next(); ok || err != nil {
		t.Fatalf("an empty journal should report end-for-now, got ok=%v err=%v", ok, err)
	}

	for i := 0; i < 10; i++ {
		tailAppend(t, w, i)
	}
	if last := drainTail(t, tail, 0); last != 10 {
		t.Fatalf("tail caught up to %d, want 10", last)
	}

	// A second tail starting mid-log skips exactly the prefix.
	mid := ro.Tail(7)
	defer mid.Close()
	if last := drainTail(t, mid, 7); last != 10 {
		t.Fatalf("mid tail caught up to %d, want 10", last)
	}
}

// The crash-and-recover case: the tail stalls on torn bytes, the writer's next Open truncates
// them and appends real records at that same offset, and the tail resumes cleanly.
func TestTailSurvivesTornTailRecovery(t *testing.T) {
	dir := t.TempDir()
	w, err := Open(dir)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	for i := 0; i < 5; i++ {
		tailAppend(t, w, i)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	ro, err := OpenReadOnly(dir)
	if err != nil {
		t.Fatalf("open read-only: %v", err)
	}
	tail := ro.Tail(0)
	defer tail.Close()
	last := drainTail(t, tail, 0)
	if last != 5 {
		t.Fatalf("tail at %d, want 5", last)
	}

	// The crash artifact: garbage at the tail, exactly where the tail reader is positioned.
	segs, err := ro.segments()
	if err != nil {
		t.Fatalf("segments: %v", err)
	}
	f, err := os.OpenFile(segs[len(segs)-1], os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		t.Fatalf("opening segment: %v", err)
	}
	if _, err := f.Write([]byte{0xff, 0xff, 0xff, 0xff, 0xde, 0xad}); err != nil {
		t.Fatalf("writing garbage: %v", err)
	}
	f.Close()

	// The tail must stall on the garbage, not error and not deliver anything.
	if last = drainTail(t, tail, last); last != 5 {
		t.Fatalf("tail read into torn bytes, at %d", last)
	}

	// The writer recovers (truncating the garbage) and appends; the tail resumes at its own
	// offset, which is exactly where the truncation put the new bytes.
	w2, err := Open(dir)
	if err != nil {
		t.Fatalf("reopen writer: %v", err)
	}
	defer w2.Close()
	for i := 5; i < 9; i++ {
		tailAppend(t, w2, i)
	}
	if last = drainTail(t, tail, last); last != 9 {
		t.Fatalf("tail resumed to %d, want 9", last)
	}
}
