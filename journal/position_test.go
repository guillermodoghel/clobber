package journal

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/clobberhq/clobber/engine"
)

// The position hint (CLO-157): a clean Close writes where the log ended, the next Open stands
// on it instead of scanning the tail segment, and every way the hint can be wrong sends Open
// down the scan it always did. Nothing here measures the time saved; what is testable is that
// the log opens at the same sequence, appends at the same next sequence and replays the same
// commands whether the hint was believed, refused, stale or never there.

func posAppend(t *testing.T, j *Journal, i int) uint64 {
	t.Helper()
	seq, err := j.Append(engine.Command{
		Tenant: "ten_pos", ID: engine.CommandID(rune('a' + i)),
		IssuedAt: int64(i + 1), Body: engine.Tick{},
	})
	if err != nil {
		t.Fatalf("append %d: %v", i, err)
	}
	return seq
}

func hintPath(dir string) string { return filepath.Join(dir, positionFile) }

func lastSegment(t *testing.T, dir string) string {
	t.Helper()
	segs, err := (&Journal{dir: dir}).segments()
	if err != nil || len(segs) == 0 {
		t.Fatalf("segments: %v (%d)", err, len(segs))
	}
	return segs[len(segs)-1]
}

func replayCount(t *testing.T, j *Journal) (n int, last uint64) {
	t.Helper()
	if err := j.Replay(0, func(c engine.Command) error {
		n++
		last = c.Seq
		return nil
	}); err != nil {
		t.Fatalf("replay: %v", err)
	}
	return n, last
}

// A clean close leaves the hint; the open that follows consumes it and stands exactly where the
// scan would have; the log appends and replays as before.
func TestCleanCloseLeavesAHintAndOpenConsumesIt(t *testing.T) {
	dir := t.TempDir()
	j, err := Open(dir)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	for i := 0; i < 5; i++ {
		posAppend(t, j, i)
	}
	if _, err := os.Stat(hintPath(dir)); !os.IsNotExist(err) {
		t.Fatalf("a hint exists while the journal is open: %v", err)
	}
	if err := j.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	hint, ok := readPosition(dir)
	if !ok {
		t.Fatal("a clean close wrote no hint")
	}
	fi, err := os.Stat(lastSegment(t, dir))
	if err != nil {
		t.Fatal(err)
	}
	if hint.Seq != 5 || hint.Offset != fi.Size() || hint.Segment != filepath.Base(lastSegment(t, dir)) {
		t.Fatalf("hint %+v, want seq 5 at the end of %s (%d bytes)", hint, filepath.Base(lastSegment(t, dir)), fi.Size())
	}

	// Inspect reads it without consuming it.
	boot, err := Inspect(dir)
	if err != nil {
		t.Fatalf("inspect: %v", err)
	}
	if boot.JournalSeq != 5 || boot.TornBytes != 0 {
		t.Fatalf("inspect with the hint: %+v", boot)
	}
	if _, err := os.Stat(hintPath(dir)); err != nil {
		t.Fatalf("inspect consumed the hint: %v", err)
	}

	j2, err := Open(dir)
	if err != nil {
		t.Fatalf("open with the hint: %v", err)
	}
	if _, err := os.Stat(hintPath(dir)); !os.IsNotExist(err) {
		t.Fatalf("open did not consume the hint: %v", err)
	}
	if got := j2.LastSeq(); got != 5 {
		t.Fatalf("last seq with the hint = %d, want 5", got)
	}
	if seq := posAppend(t, j2, 5); seq != 6 {
		t.Fatalf("append after the hinted open got seq %d, want 6", seq)
	}
	if n, last := replayCount(t, j2); n != 6 || last != 6 {
		t.Fatalf("replay after the hinted open: %d commands to %d, want 6 to 6", n, last)
	}
	if err := j2.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
}

// A process that opened the log and died leaves no hint behind (the open consumed it), so its
// successor scans, finds the torn tail, and recovers exactly as it did before hints existed.
func TestACrashAfterOpenLeavesNoHintAndTheScanRecovers(t *testing.T) {
	dir := t.TempDir()
	j, _ := Open(dir)
	for i := 0; i < 5; i++ {
		posAppend(t, j, i)
	}
	j.Close()
	j2, err := Open(dir) // consumes the hint
	if err != nil {
		t.Fatal(err)
	}
	for i := 5; i < 8; i++ {
		posAppend(t, j2, i)
	}
	// The crash: no Close. Then a torn record at the tail, the way a kill leaves one.
	last := lastSegment(t, dir)
	f, err := os.OpenFile(last, os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	f.Write([]byte{9, 0, 0, 0, 1, 2, 3, 4, 5})
	f.Close()
	if _, ok := readPosition(dir); ok {
		t.Fatal("a hint survived an open that should have consumed it")
	}
	boot, err := Inspect(dir)
	if err != nil {
		t.Fatal(err)
	}
	if boot.JournalSeq != 8 || boot.TornBytes != 9 {
		t.Fatalf("inspect after the crash: %+v", boot)
	}
	j3, err := Open(dir)
	if err != nil {
		t.Fatalf("open after the crash: %v", err)
	}
	if got := j3.LastSeq(); got != 8 {
		t.Fatalf("last seq after the crash = %d, want 8", got)
	}
	if seq := posAppend(t, j3, 8); seq != 9 {
		t.Fatalf("append after the crash got seq %d, want 9", seq)
	}
	if n, _ := replayCount(t, j3); n != 9 {
		t.Fatalf("replay after the crash: %d commands, want 9", n)
	}
	j3.Close()
}

// A hint that survived past its close (it could not be removed, or somebody copied a
// directory) and now names an offset the log has moved past is still a true statement about
// the bytes before its offset: Open reads on from there, finds the newer records and the torn
// tail, and lands where the scan lands.
func TestAStaleHintBehindTheTailIsReadOnFrom(t *testing.T) {
	dir := t.TempDir()
	j, _ := Open(dir)
	for i := 0; i < 5; i++ {
		posAppend(t, j, i)
	}
	j.Close()
	stale, _ := readPosition(dir)
	j2, _ := Open(dir)
	for i := 5; i < 8; i++ {
		posAppend(t, j2, i)
	}
	j2.Close()
	// Put the old hint back over the new one, and tear the tail.
	if err := writePosition(dir, stale); err != nil {
		t.Fatal(err)
	}
	last := lastSegment(t, dir)
	f, _ := os.OpenFile(last, os.O_WRONLY|os.O_APPEND, 0o644)
	f.Write([]byte{0xde, 0xad, 0xbe})
	f.Close()

	// Inspect: the file is longer than the hint says, so it scans.
	boot, err := Inspect(dir)
	if err != nil {
		t.Fatal(err)
	}
	if boot.JournalSeq != 8 || boot.TornBytes != 3 {
		t.Fatalf("inspect with a stale hint: %+v", boot)
	}
	seq, end, trusted, err := scanSegmentFrom(last, stale.Offset, stale.Seq, nil)
	if err != nil || !trusted || seq != 8 {
		t.Fatalf("scan from the stale hint: seq %d trusted %v err %v, want 8 trusted", seq, trusted, err)
	}
	if fi, _ := os.Stat(last); end != fi.Size()-3 {
		t.Fatalf("the read from the hint ended at %d, want %d (the torn tail excluded)", end, fi.Size()-3)
	}
	j3, err := Open(dir)
	if err != nil {
		t.Fatalf("open with a stale hint: %v", err)
	}
	if got := j3.LastSeq(); got != 8 {
		t.Fatalf("last seq with a stale hint = %d, want 8", got)
	}
	if fi, _ := os.Stat(last); fi.Size() != end {
		t.Fatalf("the torn tail was not truncated: %d bytes, want %d", fi.Size(), end)
	}
	if n, _ := replayCount(t, j3); n != 8 {
		t.Fatalf("replay with a stale hint: %d commands, want 8", n)
	}
	j3.Close()
}

// A hint that does not describe the tail segment at all is refused, and the scan decides: an
// offset in the middle of a record, an offset past the end of the file, a sequence that does
// not match the record at the offset, and a segment name that is no longer the last one.
func TestAHintThatDoesNotMatchTheTailIsRefused(t *testing.T) {
	dir := t.TempDir()
	j, _ := Open(dir)
	for i := 0; i < 6; i++ {
		posAppend(t, j, i)
	}
	j.Close()
	good, _ := readPosition(dir)
	last := lastSegment(t, dir)
	size := good.Offset

	cases := []struct {
		name string
		hint Position
	}{
		{"mid record", Position{Segment: good.Segment, Offset: int64(headerSize) + 3, Seq: 1}},
		{"past the end", Position{Segment: good.Segment, Offset: size + 40, Seq: 9}},
		{"wrong sequence at the offset", Position{Segment: good.Segment, Offset: int64(headerSize), Seq: 3}},
		{"another segment", Position{Segment: "00000000000000000099.jrnl", Offset: size, Seq: 6}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if err := writePosition(dir, tc.hint); err != nil {
				t.Fatal(err)
			}
			if tc.hint.Segment == good.Segment {
				_, _, trusted, err := scanSegmentFrom(last, tc.hint.Offset, tc.hint.Seq, nil)
				if err != nil || trusted {
					t.Fatalf("scan from a wrong hint: trusted %v err %v, want refused", trusted, err)
				}
			}
			j2, err := Open(dir)
			if err != nil {
				t.Fatalf("open with a wrong hint: %v", err)
			}
			if got := j2.LastSeq(); got != 6 {
				t.Fatalf("last seq with a wrong hint = %d, want 6", got)
			}
			if fi, _ := os.Stat(last); fi.Size() != size {
				t.Fatalf("a wrong hint changed the segment: %d bytes, want %d", fi.Size(), size)
			}
			if n, _ := replayCount(t, j2); n != 6 {
				t.Fatalf("replay with a wrong hint: %d commands, want 6", n)
			}
			if _, ok := readPosition(dir); ok {
				t.Fatal("the wrong hint was not consumed")
			}
			j2.Close()
		})
	}

	// A hint that does not parse is no hint.
	if err := os.WriteFile(hintPath(dir), []byte("{not json"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, ok := readPosition(dir); ok {
		t.Fatal("garbage parsed as a hint")
	}
	j2, err := Open(dir)
	if err != nil || j2.LastSeq() != 6 {
		t.Fatalf("open with a garbage hint: %v, seq %d", err, j2.LastSeq())
	}
	j2.Close()
}

// The hint that a rotation leaves behind names the sealed segment, which is no longer the
// last: refused as stale, and the new tail segment is scanned. Then a clean close of the
// rotated log names the new segment and is believed.
func TestAHintAcrossARotationIsStaleAndTheNextCloseIsNot(t *testing.T) {
	restore := SetMaxSegmentForTests(int64(headerSize) + 120)
	defer restore()
	dir := t.TempDir()
	j, _ := Open(dir)
	for i := 0; i < 3; i++ {
		posAppend(t, j, i)
	}
	j.Close()
	before, _ := readPosition(dir)
	j2, _ := Open(dir)
	for i := 3; i < 12; i++ {
		posAppend(t, j2, i)
	}
	segs, _ := (&Journal{dir: dir}).segments()
	if len(segs) < 2 {
		t.Fatalf("no rotation happened: %d segments", len(segs))
	}
	// Leave without closing, and put the pre-rotation hint back: it names the first segment.
	if err := writePosition(dir, before); err != nil {
		t.Fatal(err)
	}
	j3, err := Open(dir)
	if err != nil {
		t.Fatalf("open with a hint from before a rotation: %v", err)
	}
	if got := j3.LastSeq(); got != 12 {
		t.Fatalf("last seq = %d, want 12", got)
	}
	posAppend(t, j3, 12)
	if err := j3.Close(); err != nil {
		t.Fatal(err)
	}
	after, ok := readPosition(dir)
	if !ok || after.Segment != filepath.Base(lastSegment(t, dir)) || after.Seq != 13 {
		t.Fatalf("the hint after a rotated log's close: %+v ok %v", after, ok)
	}
	j4, err := Open(dir)
	if err != nil || j4.LastSeq() != 13 {
		t.Fatalf("open after the rotated close: %v, seq %d", err, j4.LastSeq())
	}
	if n, _ := replayCount(t, j4); n != 13 {
		t.Fatalf("replay across the rotation: %d commands, want 13", n)
	}
	j4.Close()
	j2.Close()
}

// OpenAt on an empty directory and a fresh Open both clear a hint that describes nothing.
func TestAHintWithNoSegmentsIsCleared(t *testing.T) {
	dir := t.TempDir()
	if err := writePosition(dir, Position{Segment: "gone.jrnl", Offset: 100, Seq: 7}); err != nil {
		t.Fatal(err)
	}
	j, err := Open(dir)
	if err != nil || j.LastSeq() != 0 {
		t.Fatalf("fresh open with a hint: %v, seq %d", err, j.LastSeq())
	}
	if _, ok := readPosition(dir); ok {
		t.Fatal("a fresh open left a hint that names no segment")
	}
	j.Close()
}
