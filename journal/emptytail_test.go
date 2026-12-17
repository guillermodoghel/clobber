package journal

import (
	"encoding/binary"
	"os"
	"path/filepath"
	"testing"

	"github.com/clobberhq/clobber/engine"
)

// A crash in the window between rotation and the first append into the new segment leaves a
// header-only tail segment. Before the fix, Open scanned it, found no records, took zero as the
// last sequence, and the next append restamped a sequence the log already held; the following
// replay then refused the entire log as holed. The last durable sequence of an empty segment is
// the one before its declared first, and this test freezes that.
func TestOpenAfterCrashBetweenRotationAndFirstAppend(t *testing.T) {
	dir := t.TempDir()
	j, err := Open(dir)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	for i := 0; i < 3; i++ {
		if _, err := j.Append(engine.Command{
			Tenant: "ten_j", ID: engine.CommandID(string(rune('a' + i))),
			IssuedAt: int64(i + 1), Body: engine.Tick{},
		}); err != nil {
			t.Fatalf("append %d: %v", i, err)
		}
	}
	if err := j.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	// The crash artifact: the next segment's header made it to disk, no record did.
	header := make([]byte, 0, headerSize)
	header = append(header, magic...)
	header = append(header, formatVersion)
	header = binary.LittleEndian.AppendUint32(header, engine.BehaviourVersion)
	header = binary.LittleEndian.AppendUint64(header, 4)
	empty := filepath.Join(dir, "00000000000000000004"+segmentExt)
	if err := os.WriteFile(empty, header, 0o644); err != nil {
		t.Fatalf("writing the empty tail segment: %v", err)
	}

	reopened, err := Open(dir)
	if err != nil {
		t.Fatalf("reopen over the empty tail: %v", err)
	}
	defer reopened.Close()
	if got := reopened.LastSeq(); got != 3 {
		t.Fatalf("LastSeq after reopen is %d, want 3: an empty tail segment reset the sequence", got)
	}

	// The next append continues the log rather than restamping it, and a full replay is
	// contiguous from the beginning.
	if _, err := reopened.Append(engine.Command{
		Tenant: "ten_j", ID: "d", IssuedAt: 4, Body: engine.Tick{},
	}); err != nil {
		t.Fatalf("append after reopen: %v", err)
	}
	var seqs []uint64
	if err := reopened.Replay(0, func(c engine.Command) error {
		seqs = append(seqs, c.Seq)
		return nil
	}); err != nil {
		t.Fatalf("replay: %v", err)
	}
	want := []uint64{1, 2, 3, 4}
	if len(seqs) != len(want) {
		t.Fatalf("replay saw %v, want %v", seqs, want)
	}
	for i := range want {
		if seqs[i] != want[i] {
			t.Fatalf("replay saw %v, want %v", seqs, want)
		}
	}
}
