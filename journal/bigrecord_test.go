package journal

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/clobberhq/clobber/engine"
)

// The record bound, and the segment layout a record bigger than a segment produces.
//
// The 64 MiB the bound used to be was read as a buffer size by the gateway, and a 242 MB tenant
// could not migrate through it (docs/DECISIONS.md, 2026-09-01). The bound is now an honest 1 GiB
// (MaxRecord), Append refuses anything above it before writing a byte, and a record that would
// not fit in a segment on its own gets a segment of its own. These tests pin all three, plus the
// property that made raising the bound safe: a length prefix that lies never becomes an
// allocation the size of the lie.

// mergeOf returns a MergeTenant carrying n bytes of snapshot: the one command kind whose size is a
// tenant's rather than a request's. The bytes are a cheap deterministic pattern; the journal
// checksums and copies them and never looks inside.
func mergeOf(n int) engine.Command {
	snap := make([]byte, n)
	for i := range snap {
		snap[i] = byte(i*7 + i>>8)
	}
	return engine.Command{
		Tenant: "env_big", ID: "req_merge", IssuedAt: 2,
		Body: engine.MergeTenant{Snapshot: snap},
	}
}

// segmentFirstSeqs lists the log's segments by the sequence each one starts at, in order.
func segmentFirstSeqs(t *testing.T, dir string) []uint64 {
	t.Helper()
	paths, err := Segments(dir)
	if err != nil {
		t.Fatalf("listing segments: %v", err)
	}
	out := make([]uint64, 0, len(paths))
	for _, p := range paths {
		out = append(out, segmentFirstSeq(p))
	}
	return out
}

// encodedLen is the byte length one command occupies on disk once stamped with seq: frame plus
// payload, which is what a segment holding exactly that record measures above its header.
func encodedLen(t *testing.T, cmd engine.Command, seq uint64) int64 {
	t.Helper()
	cmd.Seq = seq
	payload, err := EncodeCommand(nil, cmd)
	if err != nil {
		t.Fatalf("encoding: %v", err)
	}
	return int64(8 + len(payload))
}

func fileSize(t *testing.T, path string) int64 {
	t.Helper()
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat %s: %v", path, err)
	}
	return fi.Size()
}

// assertShippable checks what the shipper and the restore path need of a closed segment: every
// byte of it is header plus complete records (SafeLen is the whole file), and the cut the tail
// shipper would make lands at the end on the segment's last sequence.
func assertShippable(t *testing.T, path string, wantLastSeq uint64) {
	t.Helper()
	size := fileSize(t, path)
	safe, err := SafeLen(path)
	if err != nil {
		t.Fatalf("SafeLen(%s): %v", path, err)
	}
	if safe != size {
		t.Fatalf("SafeLen(%s) = %d, want the whole file, %d bytes", path, safe, size)
	}
	end, last, err := SafeCut(path)
	if err != nil {
		t.Fatalf("SafeCut(%s): %v", path, err)
	}
	if end != size || last != wantLastSeq {
		t.Fatalf("SafeCut(%s) = (%d, seq %d), want (%d, seq %d)", path, end, last, size, wantLastSeq)
	}
}

func TestOversizedRecordGetsASegmentOfItsOwn(t *testing.T) {
	withSmallSegments(t, 4096)
	dir := t.TempDir()
	j, err := Open(dir)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	big := mergeOf(10 << 10) // 10 KiB: more than a whole segment
	small := credit("acc_1", 1)

	// Into a fresh journal the open segment is empty, so the oversized record takes it rather
	// than leaving an empty file behind; the record after it rolls, because the segment is past
	// the threshold; the one after that still fits; the second oversized record finds a segment
	// with records in it and rolls BEFORE, so it never shares; and the last one rolls after it.
	for i, cmd := range []engine.Command{big, small, small, big, small} {
		seq, err := j.Append(cmd)
		if err != nil {
			t.Fatalf("append %d: %v", i+1, err)
		}
		if seq != uint64(i+1) {
			t.Fatalf("append %d got seq %d", i+1, seq)
		}
	}
	if err := j.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	got := segmentFirstSeqs(t, dir)
	want := []uint64{1, 2, 4, 5}
	if len(got) != len(want) {
		t.Fatalf("segments start at %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("segments start at %v, want %v", got, want)
		}
	}
	paths, _ := Segments(dir)
	for _, seq := range []uint64{1, 4} {
		path := paths[indexOf(got, seq)]
		if size, wantSize := fileSize(t, path), int64(headerSize)+encodedLen(t, big, seq); size != wantSize {
			t.Fatalf("segment %d holds %d bytes, want header plus exactly the oversized record, %d", seq, size, wantSize)
		}
		if fileSize(t, path) <= maxSegment {
			t.Fatalf("segment %d is not oversized, so the test is not testing what it says", seq)
		}
		assertShippable(t, path, seq)
	}
	assertShippable(t, paths[1], 3)
	assertShippable(t, paths[3], 5)

	// Reopened, the log continues from 5 and replays all five in order, the big ones intact.
	j2, err := Open(dir)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer j2.Close()
	if got := j2.LastSeq(); got != 5 {
		t.Fatalf("reopened at seq %d, want 5", got)
	}
	var seen []uint64
	if err := j2.Replay(0, func(c engine.Command) error {
		seen = append(seen, c.Seq)
		if m, ok := c.Body.(engine.MergeTenant); ok {
			if !bytes.Equal(m.Snapshot, big.Body.(engine.MergeTenant).Snapshot) {
				t.Errorf("seq %d came back with a different snapshot", c.Seq)
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("replay: %v", err)
	}
	if len(seen) != 5 {
		t.Fatalf("replayed %v, want seqs 1 to 5", seen)
	}
	for i, s := range seen {
		if s != uint64(i+1) {
			t.Fatalf("replayed %v, want seqs 1 to 5", seen)
		}
	}
	if seq, err := j2.Append(small); err != nil || seq != 6 {
		t.Fatalf("append after reopen: seq %d, err %v, want 6", seq, err)
	}
}

func indexOf(seqs []uint64, seq uint64) int {
	for i, s := range seqs {
		if s == seq {
			return i
		}
	}
	return -1
}

func TestAppendRefusesARecordAboveTheBoundAndWritesNothing(t *testing.T) {
	t.Cleanup(SetMaxRecordForTests(4096))
	dir := t.TempDir()
	j, err := Open(dir)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	if seq, err := j.Append(credit("acc_1", 1)); err != nil || seq != 1 {
		t.Fatalf("first append: seq %d, err %v", seq, err)
	}

	hookRan := false
	_, err = j.AppendFunc(mergeOf(8<<10), func(engine.Command) { hookRan = true })
	if !errors.Is(err, ErrRecordTooLarge) {
		t.Fatalf("an 8 KiB record under a 4 KiB bound got %v, want ErrRecordTooLarge", err)
	}
	if !strings.Contains(err.Error(), "the bound is 4096") || !strings.Contains(err.Error(), "merge_tenant") {
		t.Fatalf("the refusal does not name the size, the bound and the kind: %v", err)
	}
	if hookRan {
		t.Fatal("the append hook ran for a record that was never written")
	}
	if got := j.LastSeq(); got != 1 {
		t.Fatalf("a refused record consumed a sequence: LastSeq %d, want 1", got)
	}
	if got := j.DurableSeq(); got != 1 {
		t.Fatalf("DurableSeq %d, want 1", got)
	}

	// The next record gets the sequence the refused one did not consume.
	if seq, err := j.Append(credit("acc_1", 2)); err != nil || seq != 2 {
		t.Fatalf("append after a refusal: seq %d, err %v, want 2", seq, err)
	}

	// Exactly at the bound is not above it: the off by one that would make MaxRecord a lie.
	atBound := credit("acc_1", 3)
	t.Cleanup(SetMaxRecordForTests(encodedLen(t, atBound, 3) - 8))
	if seq, err := j.Append(atBound); err != nil || seq != 3 {
		t.Fatalf("a record exactly at the bound: seq %d, err %v, want 3", seq, err)
	}
	if err := j.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	// On disk: one segment, three records, none of them the refused one.
	if got := segmentFirstSeqs(t, dir); len(got) != 1 || got[0] != 1 {
		t.Fatalf("segments start at %v, want just [1]", got)
	}
	paths, _ := Segments(dir)
	wantSize := int64(headerSize)
	for seq, cmd := range map[uint64]engine.Command{1: credit("acc_1", 1), 2: credit("acc_1", 2), 3: atBound} {
		wantSize += encodedLen(t, cmd, seq)
	}
	if size := fileSize(t, paths[0]); size != wantSize {
		t.Fatalf("the segment holds %d bytes, want %d: something of the refused record reached the disk", size, wantSize)
	}
	j2, err := Open(dir)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer j2.Close()
	var seen []uint64
	if err := j2.Replay(0, func(c engine.Command) error {
		if _, isMerge := c.Body.(engine.MergeTenant); isMerge {
			t.Errorf("the refused record came back at seq %d", c.Seq)
		}
		seen = append(seen, c.Seq)
		return nil
	}); err != nil {
		t.Fatalf("replay: %v", err)
	}
	if len(seen) != 3 || seen[0] != 1 || seen[1] != 2 || seen[2] != 3 {
		t.Fatalf("replayed %v, want [1 2 3]", seen)
	}
}

// A 100 MB merge record, the size class the sandbox tenant actually was, through the real bound
// and the real 64 MiB rotation threshold: it lands in a segment of its own, that segment reads,
// ships and cuts like any other, and the snapshot comes back byte for byte.
func TestHundredMegabyteRecordRoundTrips(t *testing.T) {
	if testing.Short() {
		t.Skip("writes and replays 100 MB; skipped under -short")
	}
	const n = 100 << 20
	dir := t.TempDir()
	j, err := Open(dir)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	big := mergeOf(n)
	want := sha256.Sum256(big.Body.(engine.MergeTenant).Snapshot)
	for i, cmd := range []engine.Command{credit("acc_1", 1), big, credit("acc_1", 3)} {
		seq, err := j.Append(cmd)
		if err != nil {
			t.Fatalf("append %d: %v", i+1, err)
		}
		if seq != uint64(i+1) {
			t.Fatalf("append %d got seq %d", i+1, seq)
		}
	}
	if err := j.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	got := segmentFirstSeqs(t, dir)
	if len(got) != 3 || got[0] != 1 || got[1] != 2 || got[2] != 3 {
		t.Fatalf("segments start at %v, want [1 2 3]: the big record did not get a segment of its own", got)
	}
	paths, _ := Segments(dir)
	bigSeg := paths[1]
	if size, wantSize := fileSize(t, bigSeg), int64(headerSize)+encodedLen(t, big, 2); size != wantSize {
		t.Fatalf("the big segment holds %d bytes, want %d", size, wantSize)
	}
	if fileSize(t, bigSeg) <= maxSegment {
		t.Fatalf("the big segment is under the rotation threshold, so this test is not testing an oversized segment")
	}
	assertShippable(t, bigSeg, 2)
	assertShippable(t, paths[0], 1)

	// The offset-aware reader the tape viewer and the restore path stand on reads it too, both
	// the whole record and the sequence-only index pass.
	f, err := os.Open(bigSeg)
	if err != nil {
		t.Fatalf("open segment: %v", err)
	}
	defer f.Close()
	sr, err := NewSegmentReader(f)
	if err != nil {
		t.Fatalf("segment reader: %v", err)
	}
	if sr.FirstSeq() != 2 {
		t.Fatalf("the big segment declares first seq %d, want 2", sr.FirstSeq())
	}
	cmd, ok, err := sr.Next()
	if err != nil || !ok {
		t.Fatalf("reading the big record: ok %v, err %v", ok, err)
	}
	if cmd.Seq != 2 {
		t.Fatalf("the big record has seq %d, want 2", cmd.Seq)
	}
	m, isMerge := cmd.Body.(engine.MergeTenant)
	if !isMerge || len(m.Snapshot) != n || sha256.Sum256(m.Snapshot) != want {
		t.Fatalf("the big record did not read back byte for byte (%d bytes)", len(m.Snapshot))
	}
	if _, ok, err := sr.Next(); ok || err != nil {
		t.Fatalf("the big segment holds more than one record: ok %v, err %v", ok, err)
	}
	if got := sr.Offset(); got != fileSize(t, bigSeg) {
		t.Fatalf("reader offset %d after the record, want the file size %d", got, fileSize(t, bigSeg))
	}
	if _, err := f.Seek(0, 0); err != nil {
		t.Fatal(err)
	}
	sr, _ = NewSegmentReader(f)
	if seq, ok, err := sr.NextSeq(); err != nil || !ok || seq != 2 {
		t.Fatalf("NextSeq over the big record: seq %d, ok %v, err %v", seq, ok, err)
	}

	// Replay from a reopen, the way a cell comes back: the three commands in order, the
	// snapshot intact, the sequence continuing.
	j2, err := Open(dir)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer j2.Close()
	if got := j2.LastSeq(); got != 3 {
		t.Fatalf("reopened at seq %d, want 3", got)
	}
	var seen []uint64
	if err := j2.Replay(0, func(c engine.Command) error {
		seen = append(seen, c.Seq)
		if m, ok := c.Body.(engine.MergeTenant); ok {
			if len(m.Snapshot) != n || sha256.Sum256(m.Snapshot) != want {
				t.Errorf("seq %d replayed with a different snapshot", c.Seq)
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("replay: %v", err)
	}
	if len(seen) != 3 || seen[0] != 1 || seen[1] != 2 || seen[2] != 3 {
		t.Fatalf("replayed %v, want [1 2 3]", seen)
	}
	if seq, err := j2.Append(credit("acc_1", 4)); err != nil || seq != 4 {
		t.Fatalf("append after reopen: seq %d, err %v, want 4", seq, err)
	}
}

// What made the gigabyte bound safe to raise: a length prefix that lies (a torn frame at the
// tail, a bad sector) is paid for in the bytes the stream actually holds plus one growth step,
// never in an allocation the size of the lie.
func TestReadPayloadGrowsWithTheBytesNotTheLength(t *testing.T) {
	const step = 4 << 20
	lying := bytes.NewReader(make([]byte, 1000))
	buf, ok := readPayload(lying, nil, 512<<20)
	if ok {
		t.Fatal("a 512 MiB length over a 1000 byte stream read successfully")
	}
	if cap(buf) > step {
		t.Fatalf("a lying length allocated %d bytes, want at most one %d byte step", cap(buf), step)
	}

	// An honest length reads exactly, across several growth steps, and reuses a big enough
	// buffer on the next call rather than allocating again.
	data := make([]byte, 9<<20+123)
	for i := range data {
		data[i] = byte(i)
	}
	buf, ok = readPayload(bytes.NewReader(data), nil, uint32(len(data)))
	if !ok || !bytes.Equal(buf, data) {
		t.Fatalf("an honest %d byte length did not read back: ok %v, %d bytes", len(data), ok, len(buf))
	}
	if cap(buf) != len(data) {
		t.Fatalf("the buffer grew to %d, want exactly the record, %d", cap(buf), len(data))
	}
	again, ok := readPayload(bytes.NewReader(data[:100]), buf, 100)
	if !ok || !bytes.Equal(again, data[:100]) {
		t.Fatalf("reuse: ok %v, %d bytes", ok, len(again))
	}
	if &again[0] != &buf[0] {
		t.Fatal("a record that fits the buffer allocated a new one")
	}
}
