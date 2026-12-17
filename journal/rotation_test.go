package journal

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"testing"

	"github.com/clobberhq/clobber/engine"
)

// Rotation is the path that only runs in production.
//
// A log rotates at 64 MiB, which a test never reaches and a real cell reaches on its first busy
// day. Until this file existed it was the least covered code in the package: written once, never
// exercised, and waiting to be discovered by a customer. Shrinking the threshold makes it ordinary.

// withSmallSegments makes the log rotate every few records for the duration of a test.
func withSmallSegments(t *testing.T, size int64) {
	t.Helper()
	previous := maxSegment
	maxSegment = size
	t.Cleanup(func() { maxSegment = previous })
}

func TestRotationWritesAndReplaysAcrossSegments(t *testing.T) {
	withSmallSegments(t, 300) // a few records each

	dir := t.TempDir()
	j, err := Open(dir)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	const commands = 200
	for i := 1; i <= commands; i++ {
		if _, err := j.Append(credit("acc_1", engine.Amount(i))); err != nil {
			t.Fatalf("append %d: %v", i, err)
		}
	}
	if err := j.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	segments, err := filepath.Glob(filepath.Join(dir, "*"+segmentExt))
	if err != nil {
		t.Fatalf("glob: %v", err)
	}
	if len(segments) < 5 {
		t.Fatalf("the log stayed in %d segments, so rotation was never exercised", len(segments))
	}

	// Reopening finds the last segment and continues the sequence across the boundary.
	j2, err := Open(dir)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer j2.Close()
	if got := j2.LastSeq(); got != commands {
		t.Fatalf("reopened at %d, want %d", got, commands)
	}

	var seen []uint64
	if err := j2.Replay(0, func(c engine.Command) error {
		seen = append(seen, c.Seq)
		if got := c.Body.(engine.Credit).Amount; got != engine.Amount(c.Seq) {
			t.Errorf("command %d carries amount %d, so a segment boundary reordered something",
				c.Seq, got)
		}
		return nil
	}); err != nil {
		t.Fatalf("replay: %v", err)
	}
	if len(seen) != commands {
		t.Fatalf("replayed %d commands across %d segments, want %d", len(seen), len(segments), commands)
	}
	for i, seq := range seen {
		if seq != uint64(i+1) {
			t.Fatalf("replay is out of order at %d: got %d", i, seq)
		}
	}

	// And replaying from partway through, which has to skip whole segments and then resume mid
	// segment, still lands exactly.
	var tail []uint64
	if err := j2.Replay(commands-3, func(c engine.Command) error {
		tail = append(tail, c.Seq)
		return nil
	}); err != nil {
		t.Fatalf("replay from a sequence: %v", err)
	}
	if len(tail) != 3 || tail[0] != commands-2 {
		t.Fatalf("replay from %d gave %v", commands-3, tail)
	}
}

// A torn tail belongs to the last segment. Corruption anywhere earlier is not a crash, it is a bad
// disk or a bad copy, and quietly truncating there would throw away every command that came after
// it while reporting success.
func TestCorruptionInAnEarlierSegmentIsNotSilent(t *testing.T) {
	withSmallSegments(t, 300)

	dir := t.TempDir()
	j, _ := Open(dir)
	for i := 1; i <= 200; i++ {
		if _, err := j.Append(credit("acc_1", engine.Amount(i))); err != nil {
			t.Fatalf("append: %v", err)
		}
	}
	j.Close()

	segments, _ := filepath.Glob(filepath.Join(dir, "*"+segmentExt))
	if len(segments) < 3 {
		t.Fatalf("need several segments, got %d", len(segments))
	}
	// Damage the payload of a record in the middle of the first segment.
	victim := segments[0]
	raw, err := os.ReadFile(victim)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	raw[len(raw)-2] ^= 0xff
	if err := os.WriteFile(victim, raw, 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}

	j2, err := Open(dir)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer j2.Close()

	// Replay has to refuse. Before this was enforced it handed back 199 of 200 commands and
	// reported success, which is the one outcome a system whose whole story is "the log is the
	// truth" cannot have: a cell back on its feet with an order missing and nobody told.
	var seen []uint64
	err = j2.Replay(0, func(c engine.Command) error {
		seen = append(seen, c.Seq)
		return nil
	})
	if err == nil {
		t.Fatalf("a corrupted record in an earlier segment went unnoticed: %d commands replayed",
			len(seen))
	}
	// And it stopped at the hole rather than carrying on past it.
	for i, seq := range seen {
		if seq != uint64(i+1) {
			t.Fatalf("replay delivered command %d after the hole at %d", seq, i+1)
		}
	}
}

// A crash during rotation leaves a segment that exists but has no usable header. Opening the log
// has to say so rather than treat the file as empty and start writing over a name that already
// carries a sequence range.
func TestPartialRotationIsDetected(t *testing.T) {
	dir := t.TempDir()
	j, _ := Open(dir)
	for i := 1; i <= 5; i++ {
		if _, err := j.Append(credit("acc_1", engine.Amount(i))); err != nil {
			t.Fatalf("append: %v", err)
		}
	}
	j.Close()

	// The shape a crash between creating a segment and writing its header leaves behind.
	half := filepath.Join(dir, "00000000000000000006"+segmentExt)
	if err := os.WriteFile(half, []byte(magic[:4]), 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}
	if _, err := Open(dir); err == nil {
		t.Error("a segment with half a header opened as if it were fine")
	}

	// An empty segment file is the same story one instruction earlier.
	if err := os.WriteFile(half, nil, 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}
	if _, err := Open(dir); err == nil {
		t.Error("an empty segment file opened as if it were fine")
	}
}

// Rotation under concurrent writers: the boundary is the one moment where two writers could
// disagree about which file they are appending to.
func TestRotationUnderConcurrentWriters(t *testing.T) {
	withSmallSegments(t, 200)

	dir := t.TempDir()
	j, _ := Open(dir)
	defer j.Close()

	const writers, each = 8, 40
	done := make(chan error, writers)
	for w := 0; w < writers; w++ {
		go func() {
			for i := 0; i < each; i++ {
				if _, err := j.Append(credit("acc_1", 1)); err != nil {
					done <- err
					return
				}
			}
			done <- nil
		}()
	}
	for w := 0; w < writers; w++ {
		if err := <-done; err != nil {
			t.Fatalf("append: %v", err)
		}
	}

	var replayed int
	if err := j.Replay(0, func(engine.Command) error {
		replayed++
		return nil
	}); err != nil {
		t.Fatalf("replay: %v", err)
	}
	if replayed != writers*each {
		t.Errorf("replayed %d commands across the rotations, want %d", replayed, writers*each)
	}
}

// TestSyncSurvivesRotationRace is KNOWN-ISSUES 18: syncTo reads the current segment's handle under
// j.mu, releases the lock, and only then fsyncs it. rotateLocked, which also runs under j.mu, used
// to close that same handle when a segment filled. A rotation landing in the window between
// syncTo's unlock and its Sync() call hit a closed file and Append returned
// "sync <segment>.jrnl: file already closed", even though the record had reached the page cache.
//
// The race needs a rotation to land inside a window a few instructions wide while another writer
// is between the unlock and the fsync, so it is rare under light contention (KNOWN-ISSUES 18 saw
// 18 consecutive clean runs). Two things widen the window here to make the test reliable: a tiny
// segment size, so nearly every Append rotates, and spinning CPU hogs, which is exactly what
// turned "vanishingly rare" into "inside 40 iterations" for the original report.
func TestSyncSurvivesRotationRace(t *testing.T) {
	if testing.Short() {
		t.Skip("stresses the rotation/fsync race; skipped under -short")
	}
	withSmallSegments(t, 120) // rotates every couple of records

	dir := t.TempDir()
	j, err := Open(dir)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer j.Close()

	stop := make(chan struct{})
	var hogs sync.WaitGroup
	for i := 0; i < runtime.NumCPU(); i++ {
		hogs.Add(1)
		go func() {
			defer hogs.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
			}
		}()
	}
	defer func() {
		close(stop)
		hogs.Wait()
	}()

	const writers, each = 8, 300
	errs := make(chan error, writers)
	for w := 0; w < writers; w++ {
		go func() {
			for i := 0; i < each; i++ {
				if _, err := j.Append(credit("acc_1", 1)); err != nil {
					errs <- fmt.Errorf("append: %w", err)
					return
				}
			}
			errs <- nil
		}()
	}
	for w := 0; w < writers; w++ {
		if err := <-errs; err != nil {
			t.Fatalf("a rotating segment was fsynced after it was closed: %v", err)
		}
	}

	var replayed int
	if err := j.Replay(0, func(engine.Command) error {
		replayed++
		return nil
	}); err != nil {
		t.Fatalf("replay: %v", err)
	}
	if replayed != writers*each {
		t.Errorf("replayed %d commands, want %d", replayed, writers*each)
	}
}
