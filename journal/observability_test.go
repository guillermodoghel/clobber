package journal_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/clobberhq/clobber/engine"
	"github.com/clobberhq/clobber/internal/clog"
	"github.com/clobberhq/clobber/journal"
)

// capture points the package's logger at a buffer for the length of one test, and hands back a
// reader for the lines it wrote.
type capture struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (c *capture) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.buf.Write(p)
}

// lines decodes every JSON line written so far.
func (c *capture) lines(t *testing.T) []map[string]any {
	t.Helper()
	c.mu.Lock()
	raw := c.buf.String()
	c.mu.Unlock()
	var out []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(raw), "\n") {
		if line == "" {
			continue
		}
		var m map[string]any
		if err := json.Unmarshal([]byte(line), &m); err != nil {
			t.Fatalf("log line is not JSON: %v\n%s", err, line)
		}
		out = append(out, m)
	}
	return out
}

// find returns the first line whose message ENDS with msg, or nil. The suffix and not the whole
// message, because a line written by one of the background routines (internal/clog/routine.go)
// wears a glyph and a step fraction in front of the words it has always said, and the point of
// putting them in front rather than in place of anything is that a grep for those words keeps
// working. This is that grep.
func (c *capture) find(t *testing.T, msg string) map[string]any {
	t.Helper()
	for _, m := range c.lines(t) {
		if s, ok := m["message"].(string); ok && strings.HasSuffix(s, msg) {
			return m
		}
	}
	return nil
}

func (c *capture) mustFind(t *testing.T, msg string) map[string]any {
	t.Helper()
	m := c.find(t, msg)
	if m == nil {
		c.mu.Lock()
		defer c.mu.Unlock()
		t.Fatalf("no line said %q:\n%s", msg, c.buf.String())
	}
	return m
}

func captureLog(t *testing.T, level clog.Level) *capture {
	t.Helper()
	c := &capture{}
	journal.SetLogger(clog.New(c, clog.Options{Level: level}))
	t.Cleanup(func() { journal.SetLogger(clog.Nop()) })
	return c
}

func cmd(tenant string) engine.Command {
	return engine.Command{
		Tenant: engine.TenantID(tenant),
		Body:   engine.CreateAccount{Account: "acc_1", Reference: "user_alice"},
	}
}

// The snapshot's two lines are the cheap half of KNOWN-ISSUES 16: a stop that is slow and one
// that is wedged have to look different. Started, then written with a size and a duration.
func TestSnapshotLogsBothEnds(t *testing.T) {
	c := captureLog(t, clog.LevelInfo)
	dir := t.TempDir()
	body := bytes.Repeat([]byte("x"), 4096)
	if _, err := journal.WriteSnapshot(nil, dir, 4021, func(w io.Writer) error {
		_, err := w.Write(body)
		return err
	}); err != nil {
		t.Fatal(err)
	}

	started := c.mustFind(t, "snapshot started")
	if started["seq"] != float64(4021) {
		t.Fatalf("snapshot started seq: %v", started["seq"])
	}
	written := c.mustFind(t, "snapshot written")
	if written["seq"] != float64(4021) {
		t.Fatalf("snapshot written seq: %v", written["seq"])
	}
	if written["bytes"] != float64(len(body)) {
		t.Fatalf("snapshot written bytes: %v, want %d", written["bytes"], len(body))
	}
	if _, ok := written["duration_ms"]; !ok {
		t.Fatal("snapshot written carries no duration_ms")
	}
}

// A failing snapshot is an operator problem the same day, so it is an error line with the stage
// that failed on it.
func TestSnapshotFailureIsAnErrorLineWithItsStage(t *testing.T) {
	c := captureLog(t, clog.LevelInfo)
	dir := t.TempDir()
	if _, err := journal.WriteSnapshot(nil, dir, 7, func(io.Writer) error {
		return fmt.Errorf("the disk is full")
	}); err == nil {
		t.Fatal("a failing writer produced no error")
	}
	failed := c.mustFind(t, "snapshot failed")
	if failed["level"] != "error" || failed["stage"] != "write" {
		t.Fatalf("snapshot failed: %v", failed)
	}
	if !strings.Contains(fmt.Sprint(failed["error"]), "disk is full") {
		t.Fatalf("the error did not survive as a field: %v", failed["error"])
	}
}

// The 413 MB orphan was found by looking at the disk. Now it is a warn line with its size, and
// the file is gone.
func TestSweepTempsRemovesOrphansAndSaysSo(t *testing.T) {
	c := captureLog(t, clog.LevelInfo)
	dir := t.TempDir()
	if err := os.MkdirAll(journal.SnapshotDir(dir), 0o755); err != nil {
		t.Fatal(err)
	}
	orphan := filepath.Join(journal.SnapshotDir(dir), "00000000000000000009.snap.tmp")
	if err := os.WriteFile(orphan, bytes.Repeat([]byte("x"), 1024), 0o644); err != nil {
		t.Fatal(err)
	}
	segTmp := filepath.Join(dir, "00000000000000000001.jrnl.tmp")
	if err := os.WriteFile(segTmp, []byte("half a segment"), 0o644); err != nil {
		t.Fatal(err)
	}

	found, err := journal.SweepTemps(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(found) != 2 {
		t.Fatalf("swept %d files, want 2: %v", len(found), found)
	}
	for _, f := range found {
		if !f.Removed {
			t.Fatalf("%s was left behind", f.Path)
		}
		if _, err := os.Stat(f.Path); !os.IsNotExist(err) {
			t.Fatalf("%s still exists", f.Path)
		}
	}
	line := c.mustFind(t, "orphan temporary file from a killed write, removed")
	if line["level"] != "warn" || line["removed"] != true {
		t.Fatalf("orphan line: %v", line)
	}
	if line["bytes"] != float64(1024) && line["bytes"] != float64(len("half a segment")) {
		t.Fatalf("orphan line carries no size: %v", line["bytes"])
	}
}

// A clean stop leaves the newest snapshot covering the whole log. Anything else is a cell that
// did not close its journal, which is the thing the log never said out loud.
func TestInspectSeesACleanStopAndAnUncleanOne(t *testing.T) {
	dir := t.TempDir()
	j, err := journal.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 5; i++ {
		if _, err := j.Append(cmd("ten_a")); err != nil {
			t.Fatal(err)
		}
	}
	last := j.LastSeq()
	if err := j.Close(); err != nil {
		t.Fatal(err)
	}

	// No snapshot at all, with commands in the log: that is a cell that was killed.
	b, err := journal.Inspect(dir)
	if err != nil {
		t.Fatal(err)
	}
	if b.JournalSeq != last {
		t.Fatalf("journal seq %d, want %d", b.JournalSeq, last)
	}
	if !b.Unclean() {
		t.Fatal("a log past its newest snapshot did not read as unclean")
	}

	// The shutdown snapshot covers the log: clean.
	if _, err := journal.WriteSnapshot(nil, dir, last, func(w io.Writer) error {
		_, err := w.Write([]byte("state"))
		return err
	}); err != nil {
		t.Fatal(err)
	}
	b, err = journal.Inspect(dir)
	if err != nil {
		t.Fatal(err)
	}
	if b.Unclean() {
		t.Fatalf("a snapshot covering the log still read as unclean: %+v", b)
	}
	if b.Snapshot.Seq != last || b.Snapshot.Bytes != int64(len("state")) {
		t.Fatalf("snapshot info: %+v", b.Snapshot)
	}
}

// A torn record at the tail is the signature of a kill. Inspect names it before recovery
// touches anything, and Open says so at error level as it truncates.
func TestATornTailIsReportedAtBoot(t *testing.T) {
	dir := t.TempDir()
	j, err := journal.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 3; i++ {
		if _, err := j.Append(cmd("ten_torn")); err != nil {
			t.Fatal(err)
		}
	}
	last := j.LastSeq()
	if err := j.Close(); err != nil {
		t.Fatal(err)
	}
	// Half a record, the way a kill mid-write leaves one.
	segs, err := journal.Segments(dir)
	if err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(segs[len(segs)-1], os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.Write([]byte{40, 0, 0, 0, 9, 9, 9, 9, 1, 2, 3}); err != nil {
		t.Fatal(err)
	}
	f.Close()

	b, err := journal.Inspect(dir)
	if err != nil {
		t.Fatal(err)
	}
	if b.TornBytes != 11 || b.TornSegment == "" {
		t.Fatalf("torn tail: %d bytes in %q, want 11", b.TornBytes, b.TornSegment)
	}
	if b.JournalSeq != last {
		t.Fatalf("journal seq %d, want the last intact %d", b.JournalSeq, last)
	}
	if !b.Unclean() {
		t.Fatal("a torn tail did not read as unclean")
	}

	c := captureLog(t, clog.LevelInfo)
	b.Log()
	unclean := c.mustFind(t, "unclean start: the previous run did not close this journal, recovery stands on the newest snapshot and replays the rest")
	if unclean["level"] != "error" {
		t.Fatalf("the unclean start was not an error line: %v", unclean)
	}
	if unclean["journal_seq"] != float64(last) {
		t.Fatalf("the unclean line does not carry the sequence the log held: %v", unclean)
	}

	// And Open, which is where the truncation actually happens, says it too.
	c2 := captureLog(t, clog.LevelInfo)
	j2, err := journal.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer j2.Close()
	torn := c2.mustFind(t, "unclean shutdown: a torn record at the journal tail, truncating to the last durable command")
	if torn["level"] != "error" || torn["torn_bytes"] != float64(11) {
		t.Fatalf("Open's torn tail line: %v", torn)
	}
}

// The group commit histogram is the DECISIONS 2026-08-03 claim as a live series: one
// observation per fsync, and the commands each one made durable.
func TestFsyncHistogramCountsEveryGroupCommit(t *testing.T) {
	dir := t.TempDir()
	j, err := journal.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer j.Close()

	if s := j.FsyncStats(); s.Count != 0 || s.Quantile(0.99) != 0 {
		t.Fatalf("a fresh journal has fsync history: %+v", s)
	}
	const n = 12
	for i := 0; i < n; i++ {
		if _, err := j.Append(cmd("ten_fsync")); err != nil {
			t.Fatal(err)
		}
	}
	s := j.FsyncStats()
	// Serial appends mean one fsync each; a batch would only lower the count, never raise it.
	if s.Count == 0 || s.Count > n {
		t.Fatalf("fsyncs %d, want between 1 and %d", s.Count, n)
	}
	if s.Commands != n {
		t.Fatalf("commands made durable %d, want %d", s.Commands, n)
	}
	if s.Sum <= 0 {
		t.Fatalf("total fsync time %v, want positive", s.Sum)
	}
	var counted uint64
	for _, v := range s.Counts {
		counted += v
	}
	if counted != s.Count {
		t.Fatalf("buckets hold %d observations, count says %d", counted, s.Count)
	}
	if len(s.Counts) != len(s.Bounds)+1 {
		t.Fatalf("%d buckets for %d bounds", len(s.Counts), len(s.Bounds))
	}
	if q := s.Quantile(0.99); q <= 0 {
		t.Fatalf("p99 %v, want a bucket bound", q)
	}
}

// SafeCut is what turns the shipper's byte offset into clobber_shipped_seq: the same cut
// SafeLen makes, plus the sequence it lands on.
func TestSafeCutReportsTheSequenceAtTheCut(t *testing.T) {
	dir := t.TempDir()
	j, err := journal.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 6; i++ {
		if _, err := j.Append(cmd("ten_cut")); err != nil {
			t.Fatal(err)
		}
	}
	last := j.LastSeq()
	if err := j.Close(); err != nil {
		t.Fatal(err)
	}
	segs, err := journal.Segments(dir)
	if err != nil {
		t.Fatal(err)
	}
	end, seq, err := journal.SafeCut(segs[0])
	if err != nil {
		t.Fatal(err)
	}
	safe, err := journal.SafeLen(segs[0])
	if err != nil {
		t.Fatal(err)
	}
	if end != safe {
		t.Fatalf("SafeCut cut at %d, SafeLen at %d", end, safe)
	}
	if seq != last {
		t.Fatalf("SafeCut sequence %d, want %d", seq, last)
	}

	// A torn tail is excluded from both: the cut is the last COMPLETE record.
	f, err := os.OpenFile(segs[0], os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	f.Write([]byte{40, 0, 0, 0, 9, 9, 9, 9})
	f.Close()
	end2, seq2, err := journal.SafeCut(segs[0])
	if err != nil {
		t.Fatal(err)
	}
	if end2 != end || seq2 != last {
		t.Fatalf("a torn tail moved the cut: %d/%d, want %d/%d", end2, seq2, end, last)
	}
}

// Replay is the boot's long pole. It says where it started, how many commands it walked, how
// long it took and where it ended.
func TestReplayLogsItsExtentAndDuration(t *testing.T) {
	dir := t.TempDir()
	j, err := journal.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 4; i++ {
		if _, err := j.Append(cmd("ten_replay")); err != nil {
			t.Fatal(err)
		}
	}
	if err := j.Close(); err != nil {
		t.Fatal(err)
	}

	c := captureLog(t, clog.LevelInfo)
	j2, err := journal.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer j2.Close()
	var seen int
	if err := j2.Replay(1, func(engine.Command) error { seen++; return nil }); err != nil {
		t.Fatal(err)
	}
	c.mustFind(t, "replay started")
	done := c.mustFind(t, "replay finished")
	if done["from_seq"] != float64(1) || done["to_seq"] != float64(4) {
		t.Fatalf("replay extent: %v", done)
	}
	if done["commands"] != float64(seen) || seen != 3 {
		t.Fatalf("replay counted %v, walked %d", done["commands"], seen)
	}
	if _, ok := done["duration_ms"]; !ok {
		t.Fatal("replay finished carries no duration_ms")
	}
}

// Rotation is the least exercised path in the system. It is a debug line, so it is off in
// production and there the moment an operator turns it on.
func TestRotationIsADebugLineWithBothSegments(t *testing.T) {
	restore := journal.SetMaxSegmentForTests(512)
	defer restore()

	c := captureLog(t, clog.LevelDebug)
	dir := t.TempDir()
	j, err := journal.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer j.Close()
	for i := 0; i < 40; i++ {
		if _, err := j.Append(cmd("ten_rot")); err != nil {
			t.Fatal(err)
		}
	}
	rot := c.mustFind(t, "segment rotated")
	if rot["level"] != "debug" {
		t.Fatalf("rotation is not a debug line: %v", rot)
	}
	for _, k := range []string{"segment", "opened", "bytes", "from_seq", "to_seq"} {
		if _, ok := rot[k]; !ok {
			t.Fatalf("rotation line has no %s: %v", k, rot)
		}
	}
	// The group commit rides the same level.
	gc := c.mustFind(t, "group commit")
	if gc["level"] != "debug" {
		t.Fatalf("group commit is not a debug line: %v", gc)
	}
	if _, ok := gc["commands"]; !ok {
		t.Fatalf("group commit line has no batch size: %v", gc)
	}
}

// At info, the per-operation detail is not written at all: that is what makes it free to leave
// in on the hot path.
func TestDebugDetailIsSilentAtInfo(t *testing.T) {
	restore := journal.SetMaxSegmentForTests(512)
	defer restore()

	c := captureLog(t, clog.LevelInfo)
	dir := t.TempDir()
	j, err := journal.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer j.Close()
	for i := 0; i < 40; i++ {
		if _, err := j.Append(cmd("ten_quiet")); err != nil {
			t.Fatal(err)
		}
	}
	if m := c.find(t, "segment rotated"); m != nil {
		t.Fatalf("rotation logged at info: %v", m)
	}
	if m := c.find(t, "group commit"); m != nil {
		t.Fatalf("group commit logged at info: %v", m)
	}
}

// What a scrape costs. The five journal gauges each call FsyncStats, so this runs five times
// per scrape; it must stay far below anything that could matter next to a command.
func BenchmarkFsyncStats(b *testing.B) {
	j, err := journal.Open(b.TempDir())
	if err != nil {
		b.Fatal(err)
	}
	defer j.Close()
	for i := 0; i < 20; i++ {
		if _, err := j.Append(cmd("ten_bench")); err != nil {
			b.Fatal(err)
		}
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		s := j.FsyncStats()
		_ = s.Quantile(0.99)
	}
}
