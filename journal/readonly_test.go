package journal

import (
	"encoding/binary"
	"hash/crc32"
	"os"
	"path/filepath"
	"testing"

	"github.com/clobberhq/clobber/engine"
)

// OpenReadOnly's whole contract: observe the log, change nothing. Recovery (truncating a torn
// tail) belongs to the writer alone, appends refuse, and a reader can tail a live journal by
// calling Replay again from wherever it stopped.

func roAppend(t *testing.T, j *Journal, i int) {
	t.Helper()
	if _, err := j.Append(engine.Command{
		Tenant: "ten_ro", ID: engine.CommandID(rune('a' + i)),
		IssuedAt: int64(i + 1), Body: engine.Tick{},
	}); err != nil {
		t.Fatalf("append %d: %v", i, err)
	}
}

// A torn tail must survive OpenReadOnly byte for byte: truncating it while the writer is alive
// would be corruption, and even against a dead writer it is the writer's next Open that decides.
func TestOpenReadOnlyLeavesTheTornTailAlone(t *testing.T) {
	dir := t.TempDir()
	j, err := Open(dir)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	for i := 0; i < 3; i++ {
		roAppend(t, j, i)
	}
	if err := j.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	// The torn tail: half a frame of garbage after the last intact record.
	segs, err := (&Journal{dir: dir}).segments()
	if err != nil || len(segs) == 0 {
		t.Fatalf("segments: %v (%d)", err, len(segs))
	}
	last := segs[len(segs)-1]
	f, err := os.OpenFile(last, os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		t.Fatalf("opening segment: %v", err)
	}
	if _, err := f.Write([]byte{0xde, 0xad, 0xbe}); err != nil {
		t.Fatalf("writing torn tail: %v", err)
	}
	f.Close()
	before, err := os.Stat(last)
	if err != nil {
		t.Fatalf("stat: %v", err)
	}

	ro, err := OpenReadOnly(dir)
	if err != nil {
		t.Fatalf("open read-only over a torn tail: %v", err)
	}
	defer ro.Close()

	after, err := os.Stat(last)
	if err != nil {
		t.Fatalf("stat: %v", err)
	}
	if after.Size() != before.Size() {
		t.Fatalf("OpenReadOnly changed the segment from %d to %d bytes: a reader truncated the writer's log",
			before.Size(), after.Size())
	}
	if got := ro.LastSeq(); got != 3 {
		t.Fatalf("LastSeq %d, want 3: the torn bytes should not count", got)
	}
	var n int
	if err := ro.Replay(0, func(engine.Command) error { n++; return nil }); err != nil {
		t.Fatalf("replay: %v", err)
	}
	if n != 3 {
		t.Fatalf("replay delivered %d commands, want the 3 intact ones", n)
	}
}

// The point of CLO-172: OpenReadOnly must not walk the tail segment. It is the exact scan
// scanSegment does, counted honestly (ScanSegmentCallsForTests), not inferred from timing, which
// would not tell an in-progress-write segment of a few KB from one of 64 MiB apart.
func TestOpenReadOnlyDoesNotScan(t *testing.T) {
	dir := t.TempDir()
	j, err := Open(dir)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	for i := 0; i < 5; i++ {
		roAppend(t, j, i)
	}
	if err := j.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	before := ScanSegmentCallsForTests()
	ro, err := OpenReadOnly(dir)
	if err != nil {
		t.Fatalf("open read-only: %v", err)
	}
	defer ro.Close()
	if got := ScanSegmentCallsForTests(); got != before {
		t.Fatalf("OpenReadOnly ran %d scanSegment calls, want 0: it must not walk the tail segment",
			got-before)
	}

	// LastSeq is still correct once something actually asks for it, and asking for it is what
	// finally pays for the one scan.
	if got := ro.LastSeq(); got != 5 {
		t.Fatalf("LastSeq %d, want 5", got)
	}
	if got := ScanSegmentCallsForTests(); got != before+1 {
		t.Fatalf("LastSeq ran %d scanSegment calls, want exactly 1", got-before)
	}

	// A second call, and LastSeqErr, are free: the scan is memoized, not repeated.
	if got := ro.LastSeq(); got != 5 {
		t.Fatalf("second LastSeq %d, want 5", got)
	}
	if err := ro.LastSeqErr(); err != nil {
		t.Fatalf("LastSeqErr: %v", err)
	}
	if got := ScanSegmentCallsForTests(); got != before+1 {
		t.Fatalf("a second LastSeq/LastSeqErr ran %d scanSegment calls, want the memoized 1", got-before)
	}
}

// LastSeq's answer must not depend on when it is asked for: same value on a journal with several
// segments, whether the tail is quiet or being appended to by a live writer at the moment the
// scan actually runs.
func TestLastSeqIsCorrectAcrossSegmentsAndLive(t *testing.T) {
	withSmallSegments(t, 128)
	dir := t.TempDir()
	w, err := Open(dir)
	if err != nil {
		t.Fatalf("open writer: %v", err)
	}
	defer w.Close()
	for i := 0; i < 20; i++ {
		roAppend(t, w, i)
	}

	ro, err := OpenReadOnly(dir)
	if err != nil {
		t.Fatalf("open read-only: %v", err)
	}
	defer ro.Close()
	if got := ro.LastSeq(); got != 20 {
		t.Fatalf("LastSeq over several segments: got %d, want 20", got)
	}

	// A second reader, opened before more commands land, still reports what was there at the
	// moment its (deferred) scan actually runs, matching an eager scan's semantics.
	ro2, err := OpenReadOnly(dir)
	if err != nil {
		t.Fatalf("open second read-only: %v", err)
	}
	defer ro2.Close()
	roAppend(t, w, 20) // seq 21, lands after ro2's open but before its first LastSeq call
	if got := ro2.LastSeq(); got != 21 {
		t.Fatalf("LastSeq resolved after a live append: got %d, want 21 (the scan runs at first use, not at open)", got)
	}
}

// A tail segment that fails to decode past its checksum, not merely a torn write, is real
// corruption (scanSegment's documented distinction). CLO-172 moved that discovery from
// OpenReadOnly to the first LastSeq/LastSeqErr call; this pins that it is still reported, not
// silently turned into a wrong sequence number.
func TestLastSeqErrReportsATrulyCorruptTail(t *testing.T) {
	dir := t.TempDir()
	j, err := Open(dir)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	for i := 0; i < 3; i++ {
		roAppend(t, j, i)
	}
	if err := j.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	segs, err := (&Journal{dir: dir}).segments()
	if err != nil || len(segs) == 0 {
		t.Fatalf("segments: %v (%d)", err, len(segs))
	}
	last := segs[len(segs)-1]

	// Corrupt a record's payload in place without touching its length or checksum prefix, so the
	// frame still claims a valid length: readPayload succeeds, but the checksum stored for it no
	// longer matches. That is scanSegment's "half written bytes that happen to be the right
	// length" branch, which it treats as a torn tail (no error) rather than corruption, exactly
	// because it cannot tell the two apart from bytes alone. To pin the branch that IS reported
	// (decode failure past an intact checksum) we instead truncate the file mid-frame at a length
	// that is itself corrupted: overwrite the length prefix of the last record with a value that
	// is under maxRecord but leaves a payload whose checksum reads as intact garbage that fails
	// to decode as a command.
	data, err := os.ReadFile(last)
	if err != nil {
		t.Fatalf("read segment: %v", err)
	}
	// Locate the last record's frame: walk from the header the same way scanSegment does, using
	// the package's own reader so the test does not duplicate the frame format.
	var lastFrameAt int
	end := headerSize
	for end < len(data) {
		frameAt := end
		n := binary.LittleEndian.Uint32(data[end : end+4])
		end += 8 + int(n)
		if end > len(data) {
			break
		}
		lastFrameAt = frameAt
	}
	if lastFrameAt == 0 {
		t.Fatalf("could not locate a record frame in %s", last)
	}
	n := binary.LittleEndian.Uint32(data[lastFrameAt : lastFrameAt+4])
	payloadAt := lastFrameAt + 8
	garbage := make([]byte, n)
	for i := range garbage {
		garbage[i] = byte(0xaa + i)
	}
	copy(data[payloadAt:payloadAt+int(n)], garbage)
	newSum := crc32.Checksum(garbage, crcTable)
	binary.LittleEndian.PutUint32(data[lastFrameAt+4:lastFrameAt+8], newSum)
	if err := os.WriteFile(last, data, 0o644); err != nil {
		t.Fatalf("rewrite segment: %v", err)
	}

	ro, err := OpenReadOnly(dir)
	if err != nil {
		t.Fatalf("OpenReadOnly refused a corrupt tail before the deferred scan even ran: %v", err)
	}
	defer ro.Close()

	if err := ro.LastSeqErr(); err == nil {
		t.Fatal("LastSeqErr saw nil for a tail record with an intact checksum that does not decode; corruption went unreported")
	}
	// LastSeq must not silently report a wrong number in place of the error: it can only account
	// for what decoded before the bad record, seq 2.
	if got := ro.LastSeq(); got != 2 {
		t.Fatalf("LastSeq %d after a corrupt tail, want 2 (the last record that actually decoded)", got)
	}
}

func TestOpenReadOnlyRefusesToAppendOrCreate(t *testing.T) {
	// A missing directory is an error, never a creation: a reader that mkdirs an empty journal
	// where a typo pointed it would then "replay" nothing and call itself caught up.
	if _, err := OpenReadOnly(filepath.Join(t.TempDir(), "nope")); err == nil {
		t.Fatal("OpenReadOnly created or accepted a missing directory")
	}

	dir := t.TempDir()
	j, err := Open(dir)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	roAppend(t, j, 0)
	if err := j.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	ro, err := OpenReadOnly(dir)
	if err != nil {
		t.Fatalf("open read-only: %v", err)
	}
	defer ro.Close()
	if _, err := ro.Append(engine.Command{Tenant: "ten_ro", ID: "x", IssuedAt: 9, Body: engine.Tick{}}); err == nil {
		t.Fatal("a read-only journal accepted an append")
	}
}

// The projector's loop: a reader replays, the writer appends more, the reader replays again from
// where it stopped and sees exactly the new commands. Both handles live on the same directory at
// once, the writer with rotation forced on so the tail crosses segment boundaries mid-test.
func TestReadOnlyTailsALiveWriter(t *testing.T) {
	withSmallSegments(t, 128)
	dir := t.TempDir()
	w, err := Open(dir)
	if err != nil {
		t.Fatalf("open writer: %v", err)
	}
	defer w.Close()

	for i := 0; i < 10; i++ {
		roAppend(t, w, i)
	}

	ro, err := OpenReadOnly(dir)
	if err != nil {
		t.Fatalf("open read-only beside a live writer: %v", err)
	}
	defer ro.Close()

	var last uint64
	catchUp := func() (n int) {
		t.Helper()
		if err := ro.Replay(last, func(c engine.Command) error {
			if c.Seq != last+1 {
				t.Fatalf("catch-up jumped from %d to %d", last, c.Seq)
			}
			last = c.Seq
			n++
			return nil
		}); err != nil {
			t.Fatalf("replay from %d: %v", last, err)
		}
		return n
	}
	if n := catchUp(); n != 10 {
		t.Fatalf("first catch-up saw %d commands, want 10", n)
	}
	if n := catchUp(); n != 0 {
		t.Fatalf("an idle catch-up saw %d commands, want 0", n)
	}

	for i := 10; i < 25; i++ {
		roAppend(t, w, i)
	}
	if n := catchUp(); n != 15 {
		t.Fatalf("second catch-up saw %d commands, want the 15 new ones", n)
	}
}
