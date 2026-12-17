package journal

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/clobberhq/clobber/internal/clog"
)

// Snapshot files. The engine serialises its own state (engine.Snapshot, with its own header,
// checksum and behaviour version); this file owns where those bytes live on disk and how they
// are written so that a crash mid-write can never leave a plausible half snapshot: temp file,
// fsync, rename, fsync the directory. Files are named by the journal sequence they reflect,
// zero padded like segments, so lexical order is recovery order and the newest is last.
//
// Snapshots live in a subdirectory of the journal dir. One data directory per cell stays the
// deployment story, and segments() ignores directories, so the two never collide.

const (
	snapshotExt     = ".snap"
	snapshotsSubdir = "snapshots"
)

// SnapshotDir is where a journal's snapshots live.
func SnapshotDir(dir string) string { return filepath.Join(dir, snapshotsSubdir) }

// The snapshot routine: four steps, a glyph each, and a trigger that says why this snapshot is
// being taken at all. internal/clog/routine.go is the vocabulary.
//
//	1 prove    the ledger invariant pass, on the engine goroutine, before a byte is encoded
//	2 encode   the temp file is open and state is streaming into it
//	3 commit   fsync, rename, fsync the directory: the snapshot exists now
//	4 done     what it cost, and who picks it up next
//
// Steps 1 and 4 belong to the caller that owns the whole choreography (gateway.Cell.Snapshot);
// this file owns 2 and 3. A restore, which lays down a snapshot it pulled out of the bucket,
// runs only those two and says so through its trigger: it has no ledger of its own to prove and
// hands the file to nobody.
const (
	// SnapshotSteps is how long one snapshot is, so every line of it can be a fraction.
	SnapshotSteps = 4
	// SnapshotStepProve is the ledger proof, the caller's step.
	SnapshotStepProve = 1
	// SnapshotStepEncode is the temp file opening: the bracket KNOWN-ISSUES 16 asked for.
	SnapshotStepEncode = 2
	// SnapshotStepCommit is fsync plus rename: the bracket closing.
	SnapshotStepCommit = 3
	// SnapshotStepDone is the caller's last step, once the file is on disk.
	SnapshotStepDone = 4
)

// SnapshotRoutine is the shape every snapshot write reports itself in: the cell's hourly
// snapshotter, the shutdown snapshot, and a restore laying down the base it just downloaded.
func SnapshotRoutine() *clog.Routine {
	return &clog.Routine{
		Name:  "snapshot",
		Steps: SnapshotSteps,
		Mark:  "📸",
		Glyphs: map[string]string{
			"prove":  "🧮",
			"encode": "✍️",
			"commit": "💾",
			"done":   "✅",
		},
		Log: log(),
	}
}

// SnapshotRun opens a snapshot run for a caller that only does the write: a restore, a drill, a
// test. The cell builds its own, because it owns the proof step too.
func SnapshotRun(trigger string) *clog.Run { return SnapshotRoutine().Start(trigger) }

// WriteSnapshot streams one snapshot into the journal's snapshot directory, durably, and
// returns its path. write receives the file; it is the engine's Snapshot in practice.
//
// It brackets the write with a log line at each end, which is the cheapest half of the fix
// KNOWN-ISSUES 16 asks for: a shutdown snapshot that ran for 119 seconds and one that was
// never going to finish are indistinguishable to an operator, and to systemd, when the process
// says nothing between "draining" and the kill. Started, then written with its size and how
// long it took, turns that into two lines. They are steps 2 and 3 above, so the bracket now
// also says how far into the snapshot it is and what asked for one.
//
// run may be nil, which writes the same two lines under a run of its own on the "direct"
// trigger: a caller with no choreography to report is not made to invent one.
func WriteSnapshot(run *clog.Run, dir string, seq uint64, write func(io.Writer) error) (string, error) {
	if run == nil {
		run = SnapshotRun("direct")
	}
	sdir := SnapshotDir(dir)
	if err := os.MkdirAll(sdir, 0o755); err != nil {
		return "", fmt.Errorf("journal: creating %s: %w", sdir, err)
	}
	final := filepath.Join(sdir, fmt.Sprintf("%020d%s", seq, snapshotExt))
	tmp := final + ".tmp"

	start := time.Now()
	run.At(SnapshotStepEncode, "encode")
	run.Send(run.Info().Uint64("seq", seq).Str("path", final), "snapshot started")
	fail := func(stage string, err error) (string, error) {
		run.Fail(err, "snapshot failed",
			clog.F("seq", seq), clog.F("path", final), clog.F("stage", stage),
			clog.F("duration_ms", clog.MS(time.Since(start))))
		return "", err
	}

	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o644)
	if err != nil {
		return fail("create", fmt.Errorf("journal: creating %s: %w", tmp, err))
	}
	// counted wraps the file so the finished line can say how big the snapshot was without
	// stat'ing it back off a disk that is, on the boxes where this matters, already busy.
	counted := &countingWriter{w: f}
	if err := write(counted); err != nil {
		f.Close()
		os.Remove(tmp)
		return fail("write", err)
	}
	// From here the bytes are written and what is left is making them durable and visible, so
	// the counter moves before the first of those can fail: a snapshot that died on the rename
	// should not report itself as having died while encoding.
	run.At(SnapshotStepCommit, "commit")
	if err := f.Sync(); err != nil {
		f.Close()
		os.Remove(tmp)
		return fail("fsync", err)
	}
	if err := f.Close(); err != nil {
		os.Remove(tmp)
		return fail("close", err)
	}
	if err := os.Rename(tmp, final); err != nil {
		os.Remove(tmp)
		return fail("rename", err)
	}
	if d, err := os.Open(sdir); err == nil {
		d.Sync()
		d.Close()
	}
	run.Send(run.Info().Uint64("seq", seq).Str("path", final).Int64("bytes", counted.n).
		Float64("duration_ms", clog.MS(time.Since(start))), "snapshot written")
	return final, nil
}

// countingWriter counts what passes through it. The snapshot is streamed, so the size is only
// known by counting as it goes.
type countingWriter struct {
	w io.Writer
	n int64
}

func (c *countingWriter) Write(p []byte) (int, error) {
	n, err := c.w.Write(p)
	c.n += int64(n)
	return n, err
}

// Snapshots lists the snapshot files under dir, oldest first. A missing directory is an empty
// list: a cell that never snapshotted is a cell that replays from the start, not an error.
func Snapshots(dir string) ([]string, error) {
	entries, err := os.ReadDir(SnapshotDir(dir))
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("journal: reading %s: %w", SnapshotDir(dir), err)
	}
	var out []string
	for _, e := range entries {
		if !e.IsDir() && strings.HasSuffix(e.Name(), snapshotExt) {
			out = append(out, filepath.Join(SnapshotDir(dir), e.Name()))
		}
	}
	sort.Strings(out)
	return out, nil
}

// LatestSnapshot returns the newest snapshot's path and the sequence its name declares, or ok
// false when there is none. The sequence inside the file is authoritative; the name is how it
// is found.
func LatestSnapshot(dir string) (path string, seq uint64, ok bool, err error) {
	snaps, err := Snapshots(dir)
	if err != nil || len(snaps) == 0 {
		return "", 0, false, err
	}
	path = snaps[len(snaps)-1]
	return path, SnapshotSeq(path), true, nil
}

// SnapshotSeq reads the sequence a snapshot file's name declares.
func SnapshotSeq(path string) uint64 {
	base := strings.TrimSuffix(filepath.Base(path), snapshotExt)
	v, _ := strconv.ParseUint(base, 10, 64)
	return v
}

// KeepSnapshots is how many snapshots stay on a cell's local disk. Two, so a corrupt newest
// snapshot still leaves a local recovery point. Both retention paths use it: the shipper's, which
// deletes only what the bucket already holds, and the bucketless cell's own
// (gateway.Cell.SetLocalSnapshotRetention).
const KeepSnapshots = 2

// PrunedSnapshot is one snapshot PruneSnapshots deleted, for the caller to log and account for.
type PrunedSnapshot struct {
	Path  string
	Seq   uint64
	Bytes int64
}

// PruneSnapshots deletes all but the newest keep of the paths given, oldest first, which is the
// order Snapshots returns. A file already gone is not an error; anything else stops the pass and
// is returned along with what was deleted before it.
//
// Callers hand in a list they have already filtered, because who may delete what is exactly what
// differs between them: a cell that ships offers only the snapshots the bucket already holds, and
// a cell that ships nowhere offers all of them. That difference is the whole safety argument, so
// it stays at the call site instead of becoming a flag in here.
//
// Snapshots are derived state and the log rebuilds every one of them, which is what makes this
// safe on a cell with no bucket at all. Segments are not derived, and nothing here touches them.
func PruneSnapshots(paths []string, keep int) ([]PrunedSnapshot, error) {
	if keep < 0 || len(paths) <= keep {
		return nil, nil
	}
	var out []PrunedSnapshot
	for _, path := range paths[:len(paths)-keep] {
		var bytes int64
		if fi, err := os.Stat(path); err == nil {
			bytes = fi.Size()
		}
		if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
			return out, fmt.Errorf("journal: pruning %s: %w", path, err)
		}
		out = append(out, PrunedSnapshot{Path: path, Seq: SnapshotSeq(path), Bytes: bytes})
	}
	return out, nil
}

// SnapshotInfo is one snapshot seen from the outside: where it is, the sequence its name
// declares, how big it is and when it landed. ModTime is the rename, so it is the moment the
// file became a restore point rather than the moment the write started.
type SnapshotInfo struct {
	Path    string
	Seq     uint64
	Bytes   int64
	ModTime time.Time
}

// LatestSnapshotInfo stats the newest snapshot. ok false means this cell has never written one,
// which is not an error: it replays from the top.
//
// Recovery time is a function of this file's age (everything after it has to be replayed), so
// the age of the newest snapshot is a gauge, and this is what samples it.
func LatestSnapshotInfo(dir string) (SnapshotInfo, bool, error) {
	path, seq, ok, err := LatestSnapshot(dir)
	if err != nil || !ok {
		return SnapshotInfo{}, false, err
	}
	fi, err := os.Stat(path)
	if err != nil {
		return SnapshotInfo{}, false, err
	}
	return SnapshotInfo{Path: path, Seq: seq, Bytes: fi.Size(), ModTime: fi.ModTime()}, true, nil
}

// TempFile is one orphan temporary file found in a cell's data directory, and what was done
// about it.
type TempFile struct {
	Path    string
	Bytes   int64
	Removed bool
}

// Boot is what a cell's data directory looked like before anything opened it: the restore point
// it holds, where the log ends, and whether the previous run left the tail torn.
//
// It exists so the cell can say for itself where it is coming from. Two of the five OOM kills
// on the sandbox "passed unrecorded until the audit", and a 413 MB orphan .tmp was found by
// looking at the disk rather than at a log; both are visible from here in one stat pass.
type Boot struct {
	Dir          string
	Snapshot     SnapshotInfo
	HaveSnapshot bool
	// JournalSeq is the last sequence the log holds, read across behaviour versions, so a boot
	// that is about to seal an old version's segments still reports the truth.
	JournalSeq uint64
	// FloorSeq is the first sequence still on this disk; below it, recovery needs a snapshot.
	FloorSeq uint64
	Segments int
	// TornSegment and TornBytes are the signature of a kill: bytes at the tail that never got
	// their fsync and that Open will truncate.
	TornSegment string
	TornBytes   int64
	// WriterOnly says the process inspecting is the split cell's writer (clobberd -mode
	// gateway): the snapshots are another process's, taken on its cadence, and a log that
	// runs past the newest one is the ordinary state of the directory, not an unclean stop.
	// Only a torn tail is then unclean. Set by the caller before Log.
	WriterOnly bool
}

// Unclean reports whether the previous run of this directory ended without closing its journal.
//
// Two signatures, either of which is enough. A torn record at the tail is a process killed
// mid-write. A newest snapshot that does not cover the log is a process that never got to
// write its shutdown snapshot, which is exactly the shape KNOWN-ISSUES 16 describes and the
// precondition a behaviour version bump depends on. A directory restored from the bucket also
// reads as unclean, correctly: the cell it came from did not stop cleanly either.
func (b Boot) Unclean() bool {
	if b.WriterOnly {
		return b.TornBytes > 0
	}
	return b.TornBytes > 0 || (b.JournalSeq > 0 && b.Snapshot.Seq < b.JournalSeq)
}

// Inspect reads a cell's data directory without opening it for writing: safe before recovery,
// safe on a copy, safe on a scratch machine. A directory that does not exist yet is a fresh
// cell, reported as one rather than as an error.
func Inspect(dir string) (Boot, error) {
	b := Boot{Dir: dir}
	info, ok, err := LatestSnapshotInfo(dir)
	if err != nil {
		return b, err
	}
	b.Snapshot, b.HaveSnapshot = info, ok

	segs, err := Segments(dir)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			// A directory that does not exist yet is a cell about to be created, not a fault.
			// Segments wraps its error, so this has to unwrap: os.IsNotExist does not.
			return b, nil
		}
		return b, err
	}
	b.Segments = len(segs)
	if len(segs) == 0 {
		return b, nil
	}
	b.FloorSeq = segmentFirstSeq(segs[0])
	last := segs[len(segs)-1]
	// A clean close left a position hint (position.go): when it says the tail segment ends
	// where the file ends, the report reads it and stats the file instead of scanning it.
	seq, end, serr := inspectTail(dir, last)
	if serr != nil {
		return b, serr
	}
	if first := segmentFirstSeq(last); seq < first-1 {
		seq = first - 1
	}
	b.JournalSeq = seq
	if fi, ferr := os.Stat(last); ferr == nil && end < fi.Size() {
		b.TornSegment, b.TornBytes = filepath.Base(last), fi.Size()-end
	}
	return b, nil
}

// Log writes the boot report: one info line always, and one error line when the start is
// unclean. The error line carries both sequences the operator asks for first, the one the log
// held and the one recovery will stand on, plus how many commands sit between them.
func (b Boot) Log() {
	l := log()
	e := l.Info().Str("path", b.Dir).
		Int("segments", b.Segments).
		Uint64("journal_seq", b.JournalSeq).
		Uint64("floor_seq", b.FloorSeq).
		Uint64("snapshot_seq", b.Snapshot.Seq)
	if b.HaveSnapshot {
		e = e.Int64("snapshot_bytes", b.Snapshot.Bytes).
			Float64("snapshot_age_seconds", time.Since(b.Snapshot.ModTime).Seconds())
	}
	e.Bool("unclean", b.Unclean()).Msg("🔍 boot: journal directory inspected")

	if !b.Unclean() {
		return
	}
	var behind uint64
	if b.JournalSeq > b.Snapshot.Seq {
		behind = b.JournalSeq - b.Snapshot.Seq
	}
	l.Error().Str("path", b.Dir).
		Uint64("journal_seq", b.JournalSeq).
		Uint64("snapshot_seq", b.Snapshot.Seq).
		Uint64("commands", behind).
		Str("segment", b.TornSegment).
		Int64("torn_bytes", b.TornBytes).
		Msg("🚨 unclean start: the previous run did not close this journal, recovery stands on the newest snapshot and replays the rest")
}

// SweepTemps removes the half written temporary files a killed process leaves behind: a
// snapshot's <seq>.snap.tmp and a restore's <segment>.tmp. Neither can ever be part of a
// restore point (both become real only at the rename), so an orphan is dead weight that
// nothing will ever clean up on its own.
//
// It is loud about every one of them. A deploy once left a 413 MB orphan on a 25 GiB volume
// and it was found by looking at the disk, not at a log; on a small box that is the difference
// between a full volume and a warning.
//
// Call it at startup, before the journal is opened, and only where exactly one process owns
// the directory. It returns what it found, removed or not.
func SweepTemps(dir string) ([]TempFile, error) {
	l := log()
	var out []TempFile
	for _, d := range []string{dir, SnapshotDir(dir)} {
		entries, err := os.ReadDir(d)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return out, fmt.Errorf("journal: reading %s: %w", d, err)
		}
		for _, e := range entries {
			if e.IsDir() || !strings.HasSuffix(e.Name(), ".tmp") {
				continue
			}
			t := TempFile{Path: filepath.Join(d, e.Name())}
			if fi, ferr := e.Info(); ferr == nil {
				t.Bytes = fi.Size()
			}
			rerr := os.Remove(t.Path)
			t.Removed = rerr == nil || os.IsNotExist(rerr)
			out = append(out, t)
			if t.Removed {
				l.Warn().Str("path", t.Path).Int64("bytes", t.Bytes).Bool("removed", true).
					Msg("🧹 orphan temporary file from a killed write, removed")
			} else {
				l.Error().Err(rerr).Str("path", t.Path).Int64("bytes", t.Bytes).Bool("removed", false).
					Msg("🚨 orphan temporary file from a killed write, left in place")
			}
		}
	}
	return out, nil
}

// SafeCut is SafeLen plus the sequence the cut lands on: how many bytes of a segment are header
// and complete records, and the last sequence inside them.
//
// The shipper needs both. It already cuts its tail chunks at SafeLen; knowing which sequence
// that byte offset corresponds to is what turns "the bucket holds some bytes" into
// clobber_shipped_seq, and the distance from clobber_journal_seq into the RPO as a live number
// rather than a promise about a cadence. Only the last record is decoded, so this costs the
// same scan SafeLen already pays.
func SafeCut(path string) (end int64, lastSeq uint64, err error) {
	f, err := os.Open(path)
	if err != nil {
		return 0, 0, fmt.Errorf("journal: opening %s: %w", path, err)
	}
	defer f.Close()
	lr := newLooseReader(f)
	if err := lr.header(); err != nil {
		return 0, 0, err
	}
	var last []byte
	for {
		payload, ok := lr.next()
		if !ok {
			break
		}
		// next reuses its buffer, so the candidate for "last record" has to be copied out.
		last = append(last[:0], payload...)
		lr.commit()
	}
	if len(last) == 0 {
		return lr.end, 0, nil
	}
	cmd, derr := decodeCommandAt(lr.version, last)
	if derr != nil {
		return lr.end, 0, fmt.Errorf("journal: %s at offset %d: %w", path, lr.end, derr)
	}
	return lr.end, cmd.Seq, nil
}

// OpenAt is Open for a journal that continues from a position. On an empty directory the first
// segment is named last+1 and the next append is stamped last+1, which is how a cell restored
// from a snapshot, after its old segments were sealed away at an upgrade, keeps its sequence:
// a journal restarted at 1 underneath a state at N would have its new records silently skipped
// by the next replay's from filter. On a directory that already has segments it is exactly
// Open, and the caller owns checking that the log's position agrees with its snapshot.
func OpenAt(dir string, last uint64) (*Journal, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, fmt.Errorf("journal: creating %s: %w", dir, err)
	}
	probe := &Journal{dir: dir}
	segments, err := probe.segments()
	if err != nil {
		return nil, err
	}
	if len(segments) > 0 {
		return Open(dir)
	}
	j := &Journal{dir: dir}
	j.seq = last
	j.synced.Store(last)
	if err := j.rotate(last + 1); err != nil {
		return nil, err
	}
	run := OpenRoutine().Start("open-at", clog.F("path", dir))
	run.Announce("an empty directory continuing a state at seq %d", last)
	run.Skip("scan")
	run.Skip("seal")
	run.Send(run.Done().Uint64("seq", last).Uint64("from_seq", last+1),
		"journal opened at a position, continuing from a snapshot")
	return j, nil
}

// LastSeqAnyBehaviour reports the last sequence in the log, reading across behaviour versions.
//
// Replay refuses a segment from another behaviour version because replaying it would rebuild a
// different state; this asks a smaller question, where does the log end, which the upgrade path
// needs in order to decide whether a snapshot covers everything the old build wrote. Decoding
// does not depend on behaviour, only meaning does, so reading the position is safe where
// replaying the commands is not.
func LastSeqAnyBehaviour(dir string) (uint64, error) {
	j := &Journal{dir: dir}
	segments, err := j.segments()
	if err != nil {
		return 0, err
	}
	if len(segments) == 0 {
		return 0, nil
	}
	last := segments[len(segments)-1]
	seq, _, err := scanSegmentLoose(last)
	if err != nil {
		return 0, err
	}
	if first := segmentFirstSeq(last); seq < first-1 {
		seq = first - 1
	}
	return seq, nil
}

// SealSegments moves every segment aside, into a subdirectory, leaving the journal directory
// empty of them. It is the upgrade step: a new behaviour version starts from the snapshot that
// covers the old log, and the old segments stay on disk, readable by the build that wrote them,
// instead of being deleted or refusing every future Open.
func SealSegments(dir, subdir string) error {
	j := &Journal{dir: dir}
	segments, err := j.segments()
	if err != nil {
		return err
	}
	if len(segments) == 0 {
		return nil
	}
	dest := filepath.Join(dir, subdir)
	if err := os.MkdirAll(dest, 0o755); err != nil {
		return fmt.Errorf("journal: creating %s: %w", dest, err)
	}
	var bytes int64
	for _, s := range segments {
		if fi, ferr := os.Stat(s); ferr == nil {
			bytes += fi.Size()
		}
		if err := os.Rename(s, filepath.Join(dest, filepath.Base(s))); err != nil {
			return fmt.Errorf("journal: sealing %s: %w", s, err)
		}
	}
	if d, err := os.Open(dir); err == nil {
		d.Sync()
		d.Close()
	}
	// A seal is a behaviour version boundary being crossed, which is the rarest and most
	// consequential thing that happens to a journal directory: everything before it is
	// readable only by the build that wrote it.
	bv, _ := SegmentBehaviourVersion(filepath.Join(dest, filepath.Base(segments[0])))
	log().Info().Str("path", dest).Int("segments", len(segments)).Int64("bytes", bytes).
		Uint64("from_seq", segmentFirstSeq(segments[0])).
		Uint32("behaviour_version", bv).
		Msg("🧷 behaviour version boundary: segments sealed, the log continues from the snapshot")
	return nil
}

// SegmentBehaviourVersion reads which engine behaviour version one segment declares, header
// only, the way engine.SnapshotBehaviourVersion reads a snapshot's.
func SegmentBehaviourVersion(path string) (uint32, error) {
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
	return binary.LittleEndian.Uint32(header[len(magic)+1:]), nil
}

// scanSegmentLoose walks one segment's frames for its last sequence and valid length, without
// the behaviour check and without handing commands to anyone. Shared by LastSeqAnyBehaviour and
// the shipper's tail cut.
func scanSegmentLoose(path string) (lastSeq uint64, end int64, err error) {
	f, err := os.Open(path)
	if err != nil {
		return 0, 0, fmt.Errorf("journal: opening %s: %w", path, err)
	}
	defer f.Close()

	r := newLooseReader(f)
	if err := r.header(); err != nil {
		return 0, 0, err
	}
	for {
		payload, ok := r.next()
		if !ok {
			return lastSeq, r.end, nil
		}
		cmd, err := decodeCommandAt(r.version, payload)
		if err != nil {
			return lastSeq, r.end, fmt.Errorf("journal: %s at offset %d: %w", path, r.end, err)
		}
		lastSeq = cmd.Seq
		r.commit()
	}
}

// FloorSeq is the first sequence this journal directory can still replay: the opening sequence
// of its first remaining segment. Zero means the log runs from the top (or is empty). Sealing
// and local retention both move the floor up; a consumer resuming a position below the floor
// must stand on a snapshot instead, because the records between are not here anymore.
func FloorSeq(dir string) (uint64, error) {
	segs, err := Segments(dir)
	if err != nil {
		return 0, err
	}
	if len(segs) == 0 {
		return 0, nil
	}
	return segmentFirstSeq(segs[0]), nil
}
