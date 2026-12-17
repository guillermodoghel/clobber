package journal

import (
	"bufio"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/clobberhq/clobber/engine"
	"github.com/clobberhq/clobber/internal/clog"
)

// The append only command log. Everything the engine will ever do passes through here first, and
// an acknowledged command is a durable command: that is the whole promise, and the crash test in
// difftest/ is what keeps us honest about it.
//
// Layout on disk: one directory, one file per segment, each segment a header followed by records.
//
//	header  magic "CLBRJRNL", format version, engine behaviour version, first sequence
//	record  length, crc32c of the payload, payload
//
// A process killed mid write leaves a torn record at the tail. Open() finds it, truncates it, and
// carries on from the last record that survived its checksum. That record is the last command that
// was acknowledged, which is exactly the recovery point the durability promise implies.

const (
	// MaxRecord is the largest record this format will read or write, 1 GiB. It is a sanity
	// bound on a length field that comes off disk, not a design limit: anything bigger is
	// corruption, and believing it would mean allocating from a number an attacker or a bad
	// sector chose. The number is honest rather than small because a record is whatever one
	// command carries, and the biggest command there is, engine.MergeTenant, carries a whole
	// tenant's snapshot: the 242 MB tenant that could not migrate under the old 64 MiB bound
	// (docs/DECISIONS.md, 2026-09-01) was a perfectly ordinary tenant. What a replay pays for
	// such a record is that record's bytes, held while it decodes and the engine restores it,
	// once, at that record; nothing after it costs more for its having been there.
	//
	// The gateway names this same number when it bounds a merge request body, and Append
	// refuses a record above it before writing anything (ErrRecordTooLarge), so a record the
	// reader would refuse can never reach the log.
	MaxRecord  = 1 << 30
	segmentExt = ".jrnl"
	headerSize = len(magic) + 1 + 4 + 8
)

// maxRecord is the bound in force: MaxRecord, unless a test shrank it. A variable for the same
// reason maxSegment is one: a test that proves an oversized append writes nothing cannot
// afford to build a gigabyte to prove it.
var maxRecord int64 = MaxRecord

// SetMaxRecordForTests shrinks the record bound so a test can exercise the refusal path and
// the oversized-segment layout without gigabyte payloads, and returns the undo. Nothing outside
// a test may call it: the bound is part of the format, not configuration.
func SetMaxRecordForTests(n int64) (restore func()) {
	old := maxRecord
	maxRecord = n
	return func() { maxRecord = old }
}

// ErrRecordTooLarge means a command encodes to more bytes than MaxRecord. Append returns it
// wrapped with both numbers, having written nothing and consumed no sequence: the caller is
// free to try a smaller command, and the log holds no record its own reader would refuse.
var ErrRecordTooLarge = errors.New("journal: record exceeds MaxRecord")

// ErrBehaviourMismatch means this log was written by an engine that would answer these commands
// differently than this build does, so replaying it would rebuild a state nobody was ever told
// about. See engine.BehaviourVersion for what that means and Replay for what to do about it.
var ErrBehaviourMismatch = errors.New("journal: written by a different engine behaviour version")

// maxSegment is where the log rotates, 64 MiB. Segments are the unit that gets shipped to object
// storage in M4, so they want to be big enough to be cheap and small enough to be handy.
//
// It is a rotation threshold, not a ceiling on a segment's size. A record that would not fit in
// a fresh segment on its own (a merge carrying a big tenant) is written whole into a segment of
// its own: AppendFunc rolls before it if the open segment already holds records, and the append
// after it rolls again because the segment is past the threshold. Every reader walks records by
// their length prefix and the shipper ships a closed segment whole whatever its size, so an
// oversized segment is ordinary to both; only its size is unusual.
//
// It is a variable rather than a constant so tests can make it small and actually exercise
// rotation, which is otherwise dead code until a cell has been running for a while: the least
// tested path in the system and the one that only runs in production.
var maxSegment int64 = 64 << 20

// SetMaxSegmentForTests shrinks the rotation threshold so a test can exercise rotation and
// shipping without writing 64 MiB, and returns the undo. Nothing outside a test may call it:
// rotation size is not configuration, it is part of the shipping design.
func SetMaxSegmentForTests(n int64) (restore func()) {
	old := maxSegment
	maxSegment = n
	return func() { maxSegment = old }
}

var crcTable = crc32.MakeTable(crc32.Castagnoli)

// logger is where this package's lifecycle lines go. Nil until composition sets one, which is
// what keeps the journal usable and silent from tests, difftest, the offline dump and anything
// else that opens a log without being a cell. An atomic pointer because the shipper and the
// projector both open journals from their own goroutines.
var logger atomic.Pointer[clog.Logger]

// SetLogger points the journal's lifecycle lines at a logger. Composition only, before any
// journal is opened. The journal's whole story (a torn tail truncated, a segment rotated, a
// snapshot written, a replay) used to be invisible; this is where it becomes a series.
func SetLogger(l clog.Logger) {
	c := l.Component("journal")
	logger.Store(&c)
}

// log is the current logger, or a working no-op.
func log() clog.Logger {
	if p := logger.Load(); p != nil {
		return *p
	}
	return clog.Logger{}
}

// fsyncBounds are the histogram bounds for one group commit's fsync, in seconds.
//
// DECISIONS 2026-08-03 says the group commit window is not a timer: it is whatever arrives
// during the in-flight fsync, so the window IS one fsync latency and the storage sets it.
// That was a measurement written down once; this histogram is the same statement as a live
// series, so a disk that got slower shows up as a shape change rather than as a support
// ticket. The bounds bracket what the deployment disks measure (io2 well under a millisecond,
// gp3 around one, a swapping box far above).
// An array rather than a slice so its length is a constant and can size the bucket counts.
var fsyncBounds = [12]float64{0.0001, 0.00025, 0.0005, 0.001, 0.0025, 0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 1}

// FsyncStats is one journal's fsync histogram, read at a moment. Counts are per bucket (not
// cumulative), with the overflow bucket last, so len(Counts) is len(Bounds)+1. Commands is how
// many journal records those fsyncs made durable, which divided by Count is the group commit
// batch size: the other half of the same claim.
type FsyncStats struct {
	Bounds   []float64
	Counts   []uint64
	Sum      float64
	Count    uint64
	Commands uint64
}

// Quantile is the upper bound of the bucket that holds the q-th fsync, the same reading
// Prometheus's histogram_quantile gives without interpolating. Zero when nothing has been
// measured, +Inf when the quantile falls in the overflow bucket (which is itself the news).
func (s FsyncStats) Quantile(q float64) float64 {
	if s.Count == 0 {
		return 0
	}
	want := q * float64(s.Count)
	var cum float64
	for i, b := range s.Bounds {
		cum += float64(s.Counts[i])
		if cum >= want {
			return b
		}
	}
	return math.Inf(1)
}

// observeFsync records one group commit: how long the fsync took and how many commands it made
// durable. Called with syncMu held, from the only goroutine that fsyncs at a time.
func (j *Journal) observeFsync(d time.Duration, commands uint64) {
	secs := d.Seconds()
	i := 0
	for i < len(fsyncBounds) && secs > fsyncBounds[i] {
		i++
	}
	j.fsyncMu.Lock()
	j.fsyncCounts[i]++
	j.fsyncSum += secs
	j.fsyncN++
	j.fsyncCommands += commands
	j.fsyncMu.Unlock()
}

// FsyncStats reads the histogram. The metrics scrape calls it from its own goroutine.
func (j *Journal) FsyncStats() FsyncStats {
	j.fsyncMu.Lock()
	defer j.fsyncMu.Unlock()
	return FsyncStats{
		Bounds:   fsyncBounds[:],
		Counts:   append([]uint64(nil), j.fsyncCounts[:]...),
		Sum:      j.fsyncSum,
		Count:    j.fsyncN,
		Commands: j.fsyncCommands,
	}
}

// segment wraps one open segment's file handle with a reference count, so that rotating away from
// it does not close the handle out from under an fsync already in flight on it (KNOWN-ISSUES 18).
//
// syncTo takes a reference under Journal.mu, in the same critical section where it already reads
// the handle it is about to sync, then calls Sync() outside the lock. rotateLocked, running under
// Journal.mu, retires the segment instead of closing it directly: retire closes the file only if
// nothing holds a reference at that moment, and otherwise leaves the close to whichever release
// drops the last one. Either way the handle is closed exactly once, and never while a Sync() on it
// can still be outstanding.
type segment struct {
	file *os.File

	mu      sync.Mutex
	refs    int
	retired bool
}

// acquire takes a reference to the segment. Callers take it while still holding Journal.mu, in the
// same critical section that reads the segment pointer, so it can never race retire.
func (s *segment) acquire() {
	s.mu.Lock()
	s.refs++
	s.mu.Unlock()
}

// release drops a reference taken by acquire. If the segment has been retired and this was the
// last outstanding reference, it closes the file now.
func (s *segment) release() error {
	s.mu.Lock()
	s.refs--
	closeNow := s.retired && s.refs == 0
	s.mu.Unlock()
	if !closeNow {
		return nil
	}
	return s.file.Close()
}

// retire marks the segment as superseded by rotation. If nobody currently holds a reference, it
// closes the file immediately; otherwise the last release() closes it.
func (s *segment) retire() error {
	s.mu.Lock()
	s.retired = true
	closeNow := s.refs == 0
	s.mu.Unlock()
	if !closeNow {
		return nil
	}
	return s.file.Close()
}

// Journal is one cell's command log. It is safe for concurrent Append: the gateway may have many
// requests in flight, and group commit below is what turns them into few fsyncs.
type Journal struct {
	dir string
	// readOnly refuses appends and means no file is held open: OpenReadOnly's journal reads
	// segments on demand and never writes, truncates or creates anything.
	readOnly bool

	// mu guards the buffer and everything about where the next record goes.
	mu      sync.Mutex
	file    *os.File
	seg     *segment // wraps file for the refcounted close; see segment
	writer  *bufio.Writer
	size    int64
	seq     uint64 // the last sequence assigned
	segFrom uint64 // first sequence in the open segment

	// syncMu serialises fsyncs. synced is the last sequence known to be on disk; it is written
	// only under syncMu (or before the journal is shared, at Open), and it is atomic so that
	// DurableSeq can be read by a follower's loop without queueing behind an fsync in flight.
	syncMu sync.Mutex
	synced atomic.Uint64
	closed bool

	// Deferred tail scan, OpenReadOnly only (CLO-172). OpenReadOnly used to pay for a full walk
	// of the tail segment, the one a live writer may still be appending to, just to populate seq
	// so LastSeq could answer it. Follow (gateway/follower.go) opens exactly this kind of journal
	// on every engine handover and never calls LastSeq: it tails from the engine's own applied
	// position (Tail, keyed off `from`, not seq). So the scan was 185ms of a 189ms handover stall
	// spent computing a number nobody in that call path reads. seqTail names the segment the
	// first LastSeq call will scan; seqOnce makes concurrent callers share one scan instead of
	// racing it; seqErr is what that scan found wrong, if anything, past the header (see LastSeq
	// and LastSeqErr). Both are empty/zero for a journal opened for writing, where seq is already
	// known synchronously and this machinery never engages.
	seqTail string
	seqOnce sync.Once
	seqErr  error

	// The group commit histogram: one observation per fsync, guarded by its own mutex because
	// the metrics scrape reads it from another goroutine while a writer is mid-commit.
	fsyncMu       sync.Mutex
	fsyncCounts   [len(fsyncBounds) + 1]uint64
	fsyncSum      float64
	fsyncN        uint64
	fsyncCommands uint64
}

// OpenSteps is what opening a journal is made of. Two of the three are boundary crossings that
// most boots skip, and the point of numbering them is that the skips are what an operator wants
// to see: a log that went straight from scan to open had a clean last run.
//
//	1 scan   the tail segment read to its last intact record
//	2 seal   a torn tail truncated, or a segment from another build sealed and a fresh one opened
//	3 done   the log is open, at a sequence, and appends continue from it
const OpenSteps = 3

// OpenRoutine is the shape opening a journal reports itself in.
func OpenRoutine() *clog.Routine {
	return &clog.Routine{
		Name:   "journal-open",
		Steps:  OpenSteps,
		Mark:   "📖",
		Glyphs: map[string]string{"scan": "🔎", "seal": "🧷"},
		Log:    log(),
	}
}

// replayNarrateAfter is how long a replay runs before it starts reporting each segment at info.
// A fast recovery stays as quiet as it always was; a slow one narrates itself, which is the
// difference between a cell that is two minutes from serving and a cell that is never coming
// back. Both looked identical until this, and only one of them is worth waiting for.
const replayNarrateAfter = 5 * time.Second

// segWord counts segments in words. A line that says "1 segments" is a line somebody wrote
// without reading it back, and every line here is meant to be read at three in the morning.
func segWord(n int) string {
	if n == 1 {
		return "1 segment"
	}
	return fmt.Sprintf("%d segments", n)
}

// Open prepares a journal in dir, creating it if needed, and recovers from whatever the last run
// left behind. It reports the last durable sequence, which is where replay ends and appending
// begins.
func Open(dir string) (*Journal, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, fmt.Errorf("journal: creating %s: %w", dir, err)
	}
	j := &Journal{dir: dir}

	run := OpenRoutine().Start("open", clog.F("path", dir))
	segments, err := j.segments()
	if err != nil {
		return nil, err
	}
	run.Announce("%s, %s on disk", dir, segWord(len(segments)))
	if len(segments) == 0 {
		// A hint with no segment to describe (a sealed directory, a directory emptied by
		// hand) says nothing about this log; it goes before the log is created.
		consumePosition(dir)
		if err := j.rotate(1); err != nil {
			return nil, err
		}
		run.Skip("scan")
		run.Skip("seal")
		run.Send(run.Done().Uint64("seq", 0).Int("segments", 1),
			"journal opened, fresh directory")
		return j, nil
	}
	run.Next("scan")

	// Only the last segment can have a torn tail: earlier ones were complete before the next
	// was created. A clean close left a position hint (position.go), and a hint that
	// describes the tail segment replaces its scan with a read of the bytes at the offset it
	// names; anything else is the scan this log always did.
	last := segments[len(segments)-1]
	seq, end, tail, err := openTail(dir, last)
	if err != nil {
		if errors.Is(err, ErrBehaviourMismatch) {
			// Not fatal by itself: the cell's recovery seals these segments and stands on the
			// snapshot that covers them. It is a boundary crossing, and boundaries are exactly
			// what an operator wants to see with a timestamp.
			run.Send(run.Info().Str("segment", filepath.Base(last)).
				Uint32("behaviour_version", engine.BehaviourVersion),
				"behaviour version boundary: the tail segment was written by another engine, recovery must stand on a snapshot")
		}
		return nil, err
	}
	// A torn record at the tail is the signature of a process that was killed rather than
	// stopped: the bytes it was mid-write on never got their fsync. This is the cell saying so
	// about itself, which until now only systemd could say.
	if fi, serr := os.Stat(last); serr == nil && end < fi.Size() {
		run.At(2, "seal")
		run.Send(run.Event(clog.LevelError).
			Str("segment", filepath.Base(last)).
			Int64("torn_bytes", fi.Size()-end).
			Int64("bytes", end).
			Uint64("seq", seq),
			"unclean shutdown: a torn record at the journal tail, truncating to the last durable command")
	}
	// A tail segment with no intact records scans to zero, but zero is not the last durable
	// sequence: a crash between rotation and the first append leaves exactly this shape, and
	// every sequence below the segment's declared first was complete before rotation created
	// it. Believing the scan here would restamp sequences the log already holds, and the very
	// next replay would refuse the whole log as holed.
	if first := segmentFirstSeq(last); seq < first-1 {
		seq = first - 1
	}
	if err := os.Truncate(last, end); err != nil {
		return nil, fmt.Errorf("journal: truncating %s: %w", last, err)
	}

	// A segment declares exactly one format, so a tail segment written by an older build is
	// sealed and a fresh one opened for appends: its old records stay readable under its own
	// version, and every new record lands in a segment that says what it is.
	version, err := segmentFormatVersion(last)
	if err != nil {
		return nil, err
	}
	if version < formatVersion {
		j.seq = seq
		j.synced.Store(seq)
		run.At(2, "seal")
		run.Send(run.Info().Str("segment", filepath.Base(last)).
			Uint("from_format_version", uint(version)).Uint("to_format_version", uint(formatVersion)).
			Uint64("seq", seq),
			"format version boundary: sealing the tail segment, appends continue in a new one")
		if err := j.rotate(seq + 1); err != nil {
			return nil, err
		}
		run.Send(run.Done().Uint64("seq", seq).Int("segments", len(segments)+1).Str("tail", tail).
			Uint64("floor_seq", segmentFirstSeq(segments[0])), "journal opened")
		return j, nil
	}

	f, err := os.OpenFile(last, os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return nil, fmt.Errorf("journal: opening %s: %w", last, err)
	}
	j.file = f
	j.seg = &segment{file: f}
	j.writer = bufio.NewWriterSize(f, 1<<20)
	j.size = end
	j.seq = seq
	j.synced.Store(seq)
	j.segFrom = segmentFirstSeq(last)
	run.Send(run.Done().Uint64("seq", seq).Int("segments", len(segments)).
		Str("segment", filepath.Base(last)).Int64("bytes", end).Str("tail", tail).
		Uint64("floor_seq", segmentFirstSeq(segments[0])), "journal opened")
	return j, nil
}

// OpenReadOnly prepares the journal at dir for replay without touching it: no directory is
// created, no torn tail is truncated, nothing is opened for writing and Append refuses. It is
// how the projection follows a LIVE cell's log from the same filesystem: recovery is the
// writer's job and only the writer's, so a reader that "helpfully" truncated a tail the writer
// was mid-fsync on would be corrupting the log, not recovering it.
//
// A reader catching up calls Replay(from) again whenever it wants more; a torn or still-in-
// flight record at the tail ends the walk cleanly and the next Replay picks up whatever has
// become durable since. LastSeq reports the position seen at the first call that asks for it,
// not necessarily at open (see LastSeq): opening no longer walks the tail segment to get there.
//
// What it does check, still at open: the tail segment's header (magic, format version, engine
// behaviour version). That is a fixed number of bytes regardless of how big the segment is, so
// it costs nothing to keep eager, and a caller that opens a log another build wrote still finds
// out at OpenReadOnly time, exactly as before (see ErrBehaviourMismatch).
func OpenReadOnly(dir string) (*Journal, error) {
	if _, err := os.Stat(dir); err != nil {
		return nil, fmt.Errorf("journal: %s is not readable: %w", dir, err)
	}
	j := &Journal{dir: dir, readOnly: true}
	segments, err := j.segments()
	if err != nil {
		return nil, err
	}
	if len(segments) > 0 {
		last := segments[len(segments)-1]
		if _, err := checkSegmentHeader(last); err != nil {
			return nil, err
		}
		j.seqTail = last
	}
	return j, nil
}

// resolveSeq walks the tail segment the first time anything asks for LastSeq or LastSeqErr, and
// memoizes the result: the scan OpenReadOnly used to do eagerly, moved to where it is actually
// needed and shared by every later caller. A journal opened for writing never has a seqTail, so
// the Do body is a no-op there and j.seq stays whatever Open already computed synchronously.
//
// A torn or still-in-flight record at the tail ends the scan cleanly with no error, same as it
// always has (scanSegment): that is the live-writer case OpenReadOnly exists to tolerate, not
// corruption. A record whose checksum is intact but that fails to decode is corruption even at
// the tail (the format changed under us), and scanSegment reports that as an error; it lands in
// seqErr rather than being dropped. See LastSeq and LastSeqErr for how a caller sees it.
func (j *Journal) resolveSeq() {
	j.seqOnce.Do(func() {
		if j.seqTail == "" {
			return
		}
		seq, _, err := scanSegment(j.seqTail, nil)
		if err != nil {
			j.seqErr = err
			// scanSegment still reports the last sequence it decoded before the failure, and
			// LastSeq keeps returning it: a caller that checks LastSeqErr first learns the tail
			// is corrupt and stops there, but one that does not at least gets the honest floor
			// rather than zero standing in for "unknown".
			j.mu.Lock()
			j.seq = seq
			j.mu.Unlock()
			return
		}
		if first := segmentFirstSeq(j.seqTail); seq < first-1 {
			seq = first - 1
		}
		j.mu.Lock()
		j.seq = seq
		j.mu.Unlock()
	})
}

// LastSeq is the highest sequence in the log. A fresh journal reports zero.
//
// For a journal opened OpenReadOnly, the first call to either this or LastSeqErr pays for a walk
// of the tail segment (resolveSeq); every call after that, and every call on a journal opened for
// writing, is a mutex guarded field read. LastSeq itself has no way to say the walk found the
// tail corrupted rather than merely torn: a caller that needs to know that, before it trusts the
// number this returns, calls LastSeqErr (bufio.Scanner.Err's shape, for the same reason).
func (j *Journal) LastSeq() uint64 {
	j.resolveSeq()
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.seq
}

// LastSeqErr reports whatever the deferred tail scan LastSeq relies on found wrong, past the
// header OpenReadOnly already checked: nil on an ordinary log, nil on a torn or still-in-flight
// tail (the live writer's normal state, not corruption), and the decode error scanSegment found
// otherwise. It forces that scan if nothing has yet, so it costs the same called before LastSeq
// or after. A journal opened for writing never sets it: seq is known synchronously there, and
// nothing can be wrong with a tail nobody deferred.
func (j *Journal) LastSeqErr() error {
	j.resolveSeq()
	return j.seqErr
}

// DurableSeq is the highest sequence that is on disk. It is never above LastSeq, and the gap
// between them is a command that has been appended and stamped but whose fsync has not returned.
//
// The gap is brief and it matters to exactly one kind of caller: anything that hands a command to
// another machine. A follower fed from the append hook (AppendFunc's fn runs before durability, on
// purpose) can be given a command that this process then loses in a crash before the fsync. On
// restart the torn tail is truncated and that same sequence is stamped on a different command, so
// the follower and the primary now disagree at one number, which is the one failure the whole
// determinism story cannot survive. Publish eagerly if it helps; send nothing above this
// watermark.
func (j *Journal) DurableSeq() uint64 { return j.synced.Load() }

// Append stamps a command with the next sequence, writes it, and returns only once it is durable.
//
// Durability comes from group commit without a timer or a background goroutine. A writer adds its
// bytes under mu, then queues on syncMu; whoever gets there first flushes and fsyncs everything
// buffered so far, and everyone behind them finds their own bytes already on disk and returns
// immediately. Under load that is one fsync per batch, and the batch is however many commands
// arrived while the previous fsync was in flight, which is the right amount by definition.
func (j *Journal) Append(cmd engine.Command) (uint64, error) {
	return j.AppendFunc(cmd, nil)
}

// AppendFunc is Append with a hook for the caller that owns the engine queue. When fn is not nil
// it runs with the command exactly as stamped, after the record is buffered and before the append
// lock is released. Two writers therefore observe their hooks in the order their records hold in
// the log, which is what lets a cell promise that the engine applies commands in journal order
// without a second ordering mechanism.
//
// The hook runs before durability: the caller must not acknowledge anything until AppendFunc
// itself returns. It also runs under the append lock, so a hook that blocks stalls every other
// writer; hand the command off and get out.
func (j *Journal) AppendFunc(cmd engine.Command, fn func(engine.Command)) (uint64, error) {
	if j.readOnly {
		return 0, fmt.Errorf("journal: opened read-only, appends are the writer's alone")
	}
	j.mu.Lock()
	if j.closed {
		j.mu.Unlock()
		return 0, fmt.Errorf("journal: closed")
	}

	// Encode first, at the sequence this record will get if it is written, and refuse an
	// oversized record before anything else moves: no rotation, no sequence, no bytes. The
	// reader refuses a length above the bound as a torn tail, so a record above it would be a
	// record the log could hold and never read back, which is the one thing a durable ack must
	// not mean.
	cmd.Seq = j.seq + 1
	payload, err := EncodeCommand(nil, cmd)
	if err != nil {
		j.mu.Unlock()
		return 0, err
	}
	if int64(len(payload)) > maxRecord {
		j.mu.Unlock()
		return 0, fmt.Errorf("%w: %s encodes to %d bytes, the bound is %d",
			ErrRecordTooLarge, cmd.Kind(), len(payload), maxRecord)
	}
	var frame [8]byte
	binary.LittleEndian.PutUint32(frame[0:4], uint32(len(payload)))
	binary.LittleEndian.PutUint32(frame[4:8], crc32.Checksum(payload, crcTable))

	// Rotation. The ordinary rule: a segment past the threshold closes before the next record.
	// The oversized rule: a record that would not fit in a fresh segment by itself gets a segment
	// of its own, so it never shares one with anything and never sits at an offset that makes an
	// otherwise ordinary segment enormous. Rolling before it only when the open segment holds
	// records keeps an empty segment from being abandoned; the roll after it needs no special
	// case, because the segment it fills is past the threshold by definition.
	recordLen := int64(len(frame) + len(payload))
	oversized := int64(headerSize)+recordLen > maxSegment
	if j.size >= maxSegment || (oversized && j.size > int64(headerSize)) {
		if err := j.rotateLocked(j.seq + 1); err != nil {
			j.mu.Unlock()
			return 0, err
		}
	}

	j.seq++
	seq := j.seq

	if _, err := j.writer.Write(frame[:]); err != nil {
		j.mu.Unlock()
		return 0, err
	}
	if _, err := j.writer.Write(payload); err != nil {
		j.mu.Unlock()
		return 0, err
	}
	j.size += recordLen
	if fn != nil {
		fn(cmd)
	}
	j.mu.Unlock()

	return seq, j.syncTo(seq)
}

// readPayload reads an n byte record payload from r into buf, reusing buf's capacity when it is
// enough and otherwise growing as bytes actually arrive. The length came off disk, so it is
// checked against maxRecord before this is called, but a length under the bound can still be a
// lie: a torn frame at the tail, a bad sector in the middle. Growing with the bytes means a lie
// costs the reader what the file holds plus one step, never an allocation the size of the lie,
// which is what lets the bound be an honest gigabyte rather than a buffer size.
//
// ok is false when the stream ended before n bytes; the returned slice is then meaningless.
func readPayload(r io.Reader, buf []byte, n uint32) (payload []byte, ok bool) {
	const step = 4 << 20
	want := int(n)
	if cap(buf) >= want {
		buf = buf[:want]
		_, err := io.ReadFull(r, buf)
		return buf, err == nil
	}
	buf = buf[:0]
	for len(buf) < want {
		chunk := want - len(buf)
		if chunk > step {
			chunk = step
		}
		if cap(buf)-len(buf) < chunk {
			grown := 2*cap(buf) + chunk
			if grown > want {
				grown = want
			}
			next := make([]byte, len(buf), grown)
			copy(next, buf)
			buf = next
		}
		if _, err := io.ReadFull(r, buf[len(buf):len(buf)+chunk]); err != nil {
			return buf, false
		}
		buf = buf[:len(buf)+chunk]
	}
	return buf, true
}

// syncTo returns once everything up to seq is on disk, doing the work itself if nobody else has.
func (j *Journal) syncTo(seq uint64) (err error) {
	j.syncMu.Lock()
	defer j.syncMu.Unlock()
	if j.synced.Load() >= seq {
		return nil // somebody else's fsync covered this command while we waited
	}
	from := j.synced.Load()

	j.mu.Lock()
	upTo := j.seq
	flushErr := j.writer.Flush()
	file := j.file
	seg := j.seg
	// Taken in the same critical section that reads the handle, so a rotation landing right
	// after we unlock retires the segment we already hold a reference to instead of closing it:
	// the fsync below always lands on an open file. See segment's doc comment (KNOWN-ISSUES 18).
	seg.acquire()
	j.mu.Unlock()
	// The reference is released once we are done with the handle, whether the sync below
	// succeeds or fails; a retirement that arrived meanwhile then finally gets to close it.
	defer func() {
		if rerr := seg.release(); rerr != nil && err == nil {
			err = rerr
		}
	}()
	if flushErr != nil {
		return flushErr
	}
	start := time.Now()
	if err := file.Sync(); err != nil {
		return err
	}
	took := time.Since(start)
	// The batch is every command that became durable through this one fsync, which is the
	// group commit window measured rather than asserted.
	var batch uint64
	if upTo > from {
		batch = upTo - from
	}
	j.observeFsync(took, batch)
	if upTo > j.synced.Load() {
		j.synced.Store(upTo)
	}
	log().Debug().Uint64("seq", upTo).Uint64("commands", batch).
		Float64("duration_ms", clog.MS(took)).Msg("group commit")
	return nil
}

// Replay feeds every command from the log to fn, in order, starting at the first sequence greater
// than from. It is how a cell comes back after a crash, how a standby follows a primary, and how
// a projection is rebuilt.
// Replay also refuses a log with a hole in it. A torn tail is a crash and gets truncated; a record
// that fails its checksum in the middle of the log is a bad disk or a bad copy, and everything
// after it in that segment is unreachable. Delivering the commands either side of the hole and
// reporting success would bring a cell back with somebody's orders missing and no complaint, which
// is the one outcome a system whose whole story is "the log is the truth" cannot have.
//
// Found by corrupting a record in an earlier segment: replay handed back 199 of 200 commands and
// returned no error.
//
// It refuses one more thing, for the same reason in a different disguise: a segment written by a
// different engine behaviour version fails with ErrBehaviourMismatch. Those bytes parse perfectly
// and this build would answer them differently, so replaying them rebuilds a state that no engine
// ever produced and nothing about the file looks wrong. The remedy is a snapshot taken at the
// version boundary, which is the deploy procedure and the reason snapshots record the version and
// restore across it. See engine.BehaviourVersion.
func (j *Journal) Replay(from uint64, fn func(engine.Command) error) (err error) {
	segments, err := j.segments()
	if err != nil {
		return err
	}
	// Replay is the boot's long pole and, until now, its silent one: a cell that took two
	// minutes to come back looked exactly like a cell that was never going to. Start and
	// finish, with the count and the duration between them.
	start := time.Now()
	// One step per segment, because that is the only unit of progress a replay has: a cell
	// three minutes into recovery can now say it is on segment 40 of 51, rather than repeating
	// that it started. Steps come from this call's own listing rather than a constant, since
	// the length of a log is not a property of the code.
	run := (&clog.Routine{
		Name: "replay", Steps: len(segments), Mark: "📼",
		Glyphs: map[string]string{"segment": "📼", "skip": "⏭️"},
		Log:    log(),
	}).Start("recover", clog.F("from_seq", from))
	run.Announce("from seq %d, %s to read, replay started", from, segWord(len(segments)))
	var replayed uint64
	expected := from + 1
	defer func() {
		if err != nil {
			run.Fail(err, "replay failed",
				clog.F("to_seq", expected-1), clog.F("commands", replayed),
				clog.F("duration_ms", clog.MS(time.Since(start))))
			return
		}
		run.Send(run.Done().Uint64("to_seq", expected-1).
			Uint64("commands", replayed).Float64("duration_ms", clog.MS(time.Since(start))),
			"replay finished")
	}()
	for i, path := range segments {
		// A segment whose successor starts at or below the next wanted sequence holds nothing
		// above from: skip the file instead of decoding it record by record. This is what keeps
		// a tailing reader's catch-up loop proportional to what is new rather than to the whole
		// log. Records at or below from were exempt from the gap check anyway, so the semantics
		// are unchanged.
		if i+1 < len(segments) && segmentFirstSeq(segments[i+1]) <= expected {
			run.Skip("skip", clog.F("segment", filepath.Base(path)))
			continue
		}
		before := replayed
		if _, _, err := scanSegment(path, func(c engine.Command) error {
			if c.Seq <= from {
				return nil
			}
			if c.Seq != expected {
				return fmt.Errorf(
					"journal: %s jumps from sequence %d to %d, so the log is missing commands "+
						"and this state cannot be rebuilt from it", path, expected-1, c.Seq)
			}
			expected++
			replayed++
			return fn(c)
		}); err != nil {
			return err
		}
		// A replay that is taking long enough for somebody to be watching it starts saying
		// where it is; a fast one stays as quiet as it always was.
		lv := clog.LevelDebug
		if time.Since(start) >= replayNarrateAfter {
			lv = clog.LevelInfo
		}
		run.Next("segment")
		run.Send(run.Event(lv).Str("segment", filepath.Base(path)).
			Uint64("commands", replayed-before).Uint64("seq", expected-1),
			"replay: segment read")
	}
	return nil
}

// Close flushes and closes the log. A read-only journal holds no file open, so its Close is a
// bookkeeping no-op.
func (j *Journal) Close() error {
	j.mu.Lock()
	if j.closed || j.readOnly {
		j.closed = true
		j.mu.Unlock()
		return nil
	}
	j.closed = true
	err := j.writer.Flush()
	file := j.file
	seq, size := j.seq, j.size
	j.mu.Unlock()
	if err != nil {
		log().Error().Err(err).Uint64("seq", seq).Msg("journal close failed to flush")
		return err
	}
	start := time.Now()
	if err := file.Sync(); err != nil {
		log().Error().Err(err).Uint64("seq", seq).Msg("journal close failed to fsync")
		return err
	}
	// Retire rather than close directly: the same handoff rotation uses (KNOWN-ISSUES 18). If a
	// syncTo on this same segment is still mid Sync(), its own reference keeps the file open and
	// its release() performs the close once that fsync returns, instead of Close() pulling the
	// handle out from under it.
	if err := j.seg.retire(); err != nil {
		log().Error().Err(err).Uint64("seq", seq).Msg("journal close failed")
		return err
	}
	// Where the log ended, for the next Open to stand on instead of scanning the tail segment
	// (position.go). Written after the fsync, so it never describes bytes that are not on
	// disk; a hint that fails to write costs the next boot the scan and nothing else.
	pos := Position{Segment: filepath.Base(file.Name()), Offset: size, Seq: seq}
	if perr := writePosition(j.dir, pos); perr != nil {
		log().Warn().Err(perr).Uint64("seq", seq).Msg("journal: the position hint was not written, the next open scans the tail")
	}
	// The last phase of a clean stop, and the one KNOWN-ISSUES 16 says nothing ever reported:
	// between "draining" and a SIGKILL at TimeoutStopSec there was no line at all.
	log().Info().Uint64("seq", seq).Int64("bytes", size).
		Str("segment", filepath.Base(file.Name())).
		Float64("duration_ms", clog.MS(time.Since(start))).Msg("journal closed")
	return nil
}

// Segments lists the log's files under dir in sequence order, without opening a journal. The
// shipper and the cell's upgrade path both need the listing, and neither should hold the log.
func Segments(dir string) ([]string, error) {
	j := &Journal{dir: dir}
	return j.segments()
}

// segments lists the log's files in sequence order.
func (j *Journal) segments() ([]string, error) {
	entries, err := os.ReadDir(j.dir)
	if err != nil {
		return nil, fmt.Errorf("journal: reading %s: %w", j.dir, err)
	}
	var out []string
	for _, e := range entries {
		if !e.IsDir() && strings.HasSuffix(e.Name(), segmentExt) {
			out = append(out, filepath.Join(j.dir, e.Name()))
		}
	}
	// Names are zero padded sequence numbers, so lexical order is sequence order.
	sort.Strings(out)
	return out, nil
}

func (j *Journal) rotate(firstSeq uint64) error {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.rotateLocked(firstSeq)
}

func (j *Journal) rotateLocked(firstSeq uint64) error {
	var sealed string
	var sealedBytes int64
	var sealedFrom uint64
	if j.writer != nil {
		if err := j.writer.Flush(); err != nil {
			return err
		}
		if err := j.file.Sync(); err != nil {
			return err
		}
		sealed, sealedBytes, sealedFrom = filepath.Base(j.file.Name()), j.size, j.segFrom
		// Retire, not Close: a syncTo may already hold a reference to this segment, having read
		// j.file and taken its reference under this same j.mu before we got here, and now be
		// between the unlock and its own Sync() call. Closing the handle here would race that
		// in-flight fsync (KNOWN-ISSUES 18: "sync <segment>.jrnl: file already closed"). retire
		// closes immediately only if nobody holds it; otherwise the syncer's release() does, once
		// its Sync() returns.
		if err := j.seg.retire(); err != nil {
			return err
		}
	}

	path := filepath.Join(j.dir, fmt.Sprintf("%020d%s", firstSeq, segmentExt))
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		return fmt.Errorf("journal: creating segment %s: %w", path, err)
	}
	header := make([]byte, 0, headerSize)
	header = append(header, magic...)
	header = append(header, formatVersion)
	header = binary.LittleEndian.AppendUint32(header, engine.BehaviourVersion)
	header = binary.LittleEndian.AppendUint64(header, firstSeq)
	if _, err := f.Write(header); err != nil {
		return err
	}
	if err := f.Sync(); err != nil {
		return err
	}

	j.file = f
	j.seg = &segment{file: f}
	j.writer = bufio.NewWriterSize(f, 1<<20)
	j.size = int64(len(header))
	j.segFrom = firstSeq

	// Rotation is the least exercised path in the system and the one that only runs in
	// production, so it says exactly what it did: which file it sealed, over which sequences,
	// and which one is taking the appends now.
	if sealed != "" {
		log().Debug().
			Str("segment", sealed).Int64("bytes", sealedBytes).
			Uint64("from_seq", sealedFrom).Uint64("to_seq", firstSeq-1).
			Str("opened", filepath.Base(path)).Uint64("opened_from_seq", firstSeq).
			Msg("segment rotated")
	} else {
		log().Debug().Str("segment", filepath.Base(path)).Uint64("from_seq", firstSeq).
			Msg("segment opened")
	}
	return nil
}

// segmentFormatVersion reads which format one segment declares, header only.
func segmentFormatVersion(path string) (byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return 0, fmt.Errorf("journal: opening %s: %w", path, err)
	}
	defer f.Close()
	header := make([]byte, headerSize)
	if _, err := io.ReadFull(f, header); err != nil {
		return 0, fmt.Errorf("journal: %s has no header: %w", path, err)
	}
	return header[len(magic)], nil
}

func segmentFirstSeq(path string) uint64 {
	base := strings.TrimSuffix(filepath.Base(path), segmentExt)
	v, _ := strconv.ParseUint(base, 10, 64)
	return v
}

// checkSegmentHeader reads and validates one segment's header: magic, format version, and engine
// behaviour version. It is the part of scanning a segment whose cost does not grow with the
// segment (headerSize bytes, always), which is what lets OpenReadOnly keep checking format and
// behaviour version eagerly (see ErrBehaviourMismatch) without paying to walk a segment that
// might be gigabytes into an in-progress write just to do it (CLO-172). scanSegment calls this
// for the same check before it does the part that does grow with the segment: the record walk.
func checkSegmentHeader(path string) (version byte, err error) {
	f, err := os.Open(path)
	if err != nil {
		return 0, fmt.Errorf("journal: opening %s: %w", path, err)
	}
	defer f.Close()
	header := make([]byte, headerSize)
	if _, err := io.ReadFull(f, header); err != nil {
		return 0, fmt.Errorf("journal: %s has no header: %w", path, err)
	}
	if string(header[:len(magic)]) != magic {
		return 0, fmt.Errorf("journal: %s is not a journal segment", path)
	}
	// Old segments stay readable forever, so anything from minFormatVersion up decodes; each
	// record is decoded under the version its own segment declares. Newer than this build, or
	// older than the floor, is refused rather than guessed at.
	version = header[len(magic)]
	if version < minFormatVersion || version > formatVersion {
		return 0, fmt.Errorf("journal: %s has format version %d, this build speaks %d to %d",
			path, version, minFormatVersion, formatVersion)
	}
	// The bytes parse, and this is the separate question of whether the engine that wrote them
	// would have answered them the way this build will. A mismatch is refused rather than replayed
	// into a plausible wrong state: see engine.BehaviourVersion.
	if bv := binary.LittleEndian.Uint32(header[len(magic)+1:]); bv != engine.BehaviourVersion {
		return 0, fmt.Errorf(
			"%w: %s was written by engine behaviour version %d and this build is %d, so "+
				"replaying it would rebuild a state that engine never produced. Start from a "+
				"snapshot taken at the version boundary instead",
			ErrBehaviourMismatch, path, bv, engine.BehaviourVersion)
	}
	return version, nil
}

// scanSegmentCalls counts calls to scanSegment, the full per-record walk. Test only: it is how a
// test proves OpenReadOnly does not walk the tail segment eagerly (CLO-172) honestly, rather than
// by timing something that is fast either way on a small test fixture.
var scanSegmentCalls atomic.Uint64

// ScanSegmentCallsForTests reports scanSegmentCalls's current value. Tests only.
func ScanSegmentCallsForTests() uint64 { return scanSegmentCalls.Load() }

// scanSegment walks one segment, calling fn for every intact record, and reports the last sequence
// it saw and the offset where the good data ends.
//
// A record that fails its checksum, or ends early, stops the scan. On the last segment that is a
// write interrupted by a crash, and the offset returned is where to truncate. Anywhere else it is
// real corruption, and the caller finds out because the next segment's first sequence will not
// line up.
func scanSegment(path string, fn func(engine.Command) error) (lastSeq uint64, end int64, err error) {
	scanSegmentCalls.Add(1)
	version, err := checkSegmentHeader(path)
	if err != nil {
		return 0, 0, err
	}
	f, err := os.Open(path)
	if err != nil {
		return 0, 0, fmt.Errorf("journal: opening %s: %w", path, err)
	}
	defer f.Close()
	if _, err := f.Seek(int64(headerSize), io.SeekStart); err != nil {
		return 0, 0, fmt.Errorf("journal: seeking %s: %w", path, err)
	}

	r := bufio.NewReaderSize(f, 1<<20)
	end = int64(headerSize)

	var frame [8]byte
	payload := make([]byte, 0, 1024)
	for {
		if _, err := io.ReadFull(r, frame[:]); err != nil {
			// A clean end of file, or a tail too short to be a frame: either way the good
			// data ends here.
			return lastSeq, end, nil
		}
		n := binary.LittleEndian.Uint32(frame[0:4])
		sum := binary.LittleEndian.Uint32(frame[4:8])
		if n == 0 || int64(n) > maxRecord {
			return lastSeq, end, nil // length nobody could have written: torn tail
		}
		var ok bool
		if payload, ok = readPayload(r, payload, n); !ok {
			return lastSeq, end, nil // the record was cut short by the crash
		}
		if crc32.Checksum(payload, crcTable) != sum {
			return lastSeq, end, nil // half written bytes that happen to be the right length
		}

		cmd, err := decodeCommandAt(version, payload)
		if err != nil {
			// The bytes are intact by checksum but do not decode, which means the format
			// changed under us. Guessing here would corrupt state silently.
			return lastSeq, end, fmt.Errorf("journal: %s at offset %d: %w", path, end, err)
		}
		if fn != nil {
			if err := fn(cmd); err != nil {
				return lastSeq, end, err
			}
		}
		lastSeq = cmd.Seq
		end += int64(len(frame) + len(payload))
	}
}
