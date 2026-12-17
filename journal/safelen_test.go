package journal

import (
	"os"
	"testing"

	"github.com/clobberhq/clobber/engine"
)

// SafeLen is the shipper's cut: the exact prefix of a segment that is complete records. It has
// to agree with what recovery would keep, and a torn tail must never be counted.
func TestSafeLenCutsAtTheLastCompleteRecord(t *testing.T) {
	dir := t.TempDir()
	j, err := Open(dir)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	for i := 0; i < 5; i++ {
		if _, err := j.Append(engine.Command{
			Tenant: "t", ID: engine.CommandID("cmd_" + string(rune('a'+i))), IssuedAt: int64(i + 1),
			Body: engine.CreateAccount{Account: "acc", Reference: "r"},
		}); err != nil {
			t.Fatalf("append: %v", err)
		}
	}
	if err := j.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	segs, err := Segments(dir)
	if err != nil || len(segs) != 1 {
		t.Fatalf("segments: %v (%v)", segs, err)
	}
	path := segs[0]
	info, _ := os.Stat(path)
	whole := info.Size()

	if got, err := SafeLen(path); err != nil || got != whole {
		t.Fatalf("SafeLen of an intact segment = %d (%v), want the file size %d", got, err, whole)
	}

	// A torn write at the tail: half a frame of garbage. The cut must stay where the good
	// data ends, and the loose last-sequence read must agree with a full recovery scan.
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	if _, err := f.Write([]byte{0x13, 0x00, 0x00}); err != nil {
		t.Fatalf("tear: %v", err)
	}
	f.Close()

	if got, err := SafeLen(path); err != nil || got != whole {
		t.Fatalf("SafeLen of a torn segment = %d (%v), want %d", got, err, whole)
	}
	if seq, err := LastSeqAnyBehaviour(dir); err != nil || seq != 5 {
		t.Fatalf("LastSeqAnyBehaviour = %d (%v), want 5", seq, err)
	}
}

// OpenAt continues a sealed log: an empty directory, a position, and the next append lands one
// past it. Anything else would let a later replay's from filter silently skip new records.
func TestOpenAtContinuesFromAPosition(t *testing.T) {
	dir := t.TempDir()
	j, err := OpenAt(dir, 42)
	if err != nil {
		t.Fatalf("open at: %v", err)
	}
	defer j.Close()
	if got := j.LastSeq(); got != 42 {
		t.Fatalf("LastSeq = %d, want 42", got)
	}
	seq, err := j.Append(engine.Command{
		Tenant: "t", ID: "cmd_x", IssuedAt: 1,
		Body: engine.CreateAccount{Account: "acc", Reference: "r"},
	})
	if err != nil || seq != 43 {
		t.Fatalf("first append stamped %d (%v), want 43", seq, err)
	}

	// Replay from the position sees exactly the new record, no skips, no gap complaints.
	var got []uint64
	if err := j.Replay(42, func(c engine.Command) error {
		got = append(got, c.Seq)
		return nil
	}); err != nil {
		t.Fatalf("replay: %v", err)
	}
	if len(got) != 1 || got[0] != 43 {
		t.Fatalf("replay saw %v, want [43]", got)
	}
}
