package ship

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/clobberhq/clobber/blob"
	"github.com/clobberhq/clobber/internal/clog"
	"github.com/clobberhq/clobber/journal"
)

// Restore rebuilds a cell's data directory from the bucket: the newest epoch's newest snapshot
// plus every segment after it, whole ones as they are, chunked ones concatenated in offset
// order. What comes out is exactly what recovery expects to find on a disk, torn tail
// conventions included, so the caller starts a cell on destDir and the ordinary startup path
// does the rest.
//
// It reports the snapshot sequence the directory stands on and the last journal sequence it
// holds, which is what a drill compares against the source.
func Restore(ctx context.Context, store blob.Store, prefix, destDir string) (snapSeq, lastSeq uint64, err error) {
	prefix = strings.TrimSuffix(prefix, "/")
	start := time.Now()
	var objects int
	var bytes int64
	run := RestoreRoutine().Start("restore", clog.F("path", prefix), clog.F("dir", destDir))
	run.Announce("%s into %s, restore started", prefix, destDir)
	defer func() {
		if err != nil {
			run.Fail(err, "restore failed", clog.F("objects", objects), clog.F("bytes", bytes),
				clog.F("duration_ms", clog.MS(time.Since(start))))
			return
		}
		run.Send(run.Done().
			Uint64("snapshot_seq", snapSeq).Uint64("seq", lastSeq).
			Int("objects", objects).Int64("bytes", bytes).
			Float64("duration_ms", clog.MS(time.Since(start))), "restore finished")
	}()

	// The lease names the live epoch; a bucket without one has never been shipped to.
	raw, err := store.Get(ctx, prefix+"/lease")
	if err != nil {
		if errors.Is(err, blob.ErrNotFound) {
			return 0, 0, fmt.Errorf("ship: nothing to restore: no lease under %s", prefix)
		}
		return 0, 0, err
	}
	var l lease
	if err := json.Unmarshal(raw, &l); err != nil {
		return 0, 0, fmt.Errorf("ship: the lease under %s does not parse: %w", prefix, err)
	}
	epochPrefix := fmt.Sprintf("%s/e%010d", prefix, l.Epoch)
	run.Next("lease")
	run.Send(run.Info().Uint64("epoch", l.Epoch).Str("holder", l.Holder).
		Uint32("behaviour_version", l.Behaviour).Str("claimed_at", l.ClaimedAt),
		"restore reading the newest epoch")

	if err := os.MkdirAll(destDir, 0o755); err != nil {
		return 0, 0, err
	}

	// The newest snapshot in the epoch is the floor everything stands on.
	snaps, err := store.List(ctx, epochPrefix+"/snapshots/")
	if err != nil {
		return 0, 0, err
	}
	if len(snaps) == 0 {
		// A bucket whose epoch holds no snapshot yet restores from segments alone. Rare, and
		// worth seeing as a skipped step rather than as an absence.
		run.Skip("snapshot")
	} else {
		newest := snaps[len(snaps)-1]
		data, err := store.Get(ctx, newest.Key)
		if err != nil {
			return 0, 0, err
		}
		base := path.Base(newest.Key)
		snapSeq = journal.SnapshotSeq(base)
		// The "restore" trigger, and only the two write steps of the snapshot routine: a restore
		// has no ledger of its own to prove yet and hands the file to no shipper, so its lines
		// are 2/4 and 3/4 and nothing else. That is the honest fraction, and it is what tells a
		// restore's snapshot lines apart from a running cell's.
		if _, err := journal.WriteSnapshot(journal.SnapshotRun("restore"), destDir, snapSeq, func(w io.Writer) error {
			_, werr := w.Write(data)
			return werr
		}); err != nil {
			return 0, 0, err
		}
		objects++
		bytes += int64(len(data))
		run.Next("snapshot")
		run.Send(run.Info().Uint64("snapshot_seq", snapSeq).Int("bytes", len(data)),
			"restore laid down the base snapshot")
	}

	// Whole segments first: they are authoritative for their name.
	whole := map[string]bool{}
	segs, err := store.List(ctx, epochPrefix+"/segments/")
	if err != nil {
		return 0, 0, err
	}
	run.At(3, "segments")
	for _, o := range segs {
		base := path.Base(o.Key)
		data, err := store.Get(ctx, o.Key)
		if err != nil {
			return 0, 0, err
		}
		if err := writeFileDurable(filepath.Join(destDir, base), data); err != nil {
			return 0, 0, err
		}
		whole[base] = true
		objects++
		bytes += int64(len(data))
		run.Send(run.Debug().Str("segment", base).Int("bytes", len(data)).Str("key", o.Key),
			"segment restored whole")
	}
	run.Send(run.Event(levelIf(len(segs) > 0)).Int("segments", len(segs)),
		"restore wrote the whole segments")

	// Chunked segments: group by segment, verify the offsets chain from zero, concatenate.
	// A whole copy of the same segment wins; a broken chain is refused rather than guessed at.
	chunks, err := store.List(ctx, epochPrefix+"/chunks/")
	if err != nil {
		return 0, 0, err
	}
	bySeg := map[string][]blob.Object{}
	for _, o := range chunks {
		rest := strings.TrimPrefix(o.Key, epochPrefix+"/chunks/")
		seg, _, ok := strings.Cut(rest, "/")
		if !ok || whole[seg] {
			continue
		}
		bySeg[seg] = append(bySeg[seg], o)
	}
	segNames := make([]string, 0, len(bySeg))
	for seg := range bySeg {
		segNames = append(segNames, seg)
	}
	sort.Strings(segNames)
	run.At(4, "chunks")
	for _, seg := range segNames {
		list := bySeg[seg]
		assembled, n, size, aerr := assembleChain(ctx, store, seg, list)
		if aerr != nil {
			return 0, 0, aerr
		}
		objects += n
		bytes += size
		if err := writeFileDurable(filepath.Join(destDir, seg), assembled); err != nil {
			return 0, 0, err
		}
		run.Send(run.Info().Str("segment", seg).Int("chunks", len(list)).Int("bytes", len(assembled)),
			"segment reassembled from its tail chunks")
	}
	if len(segNames) == 0 {
		run.Send(run.Debug(), "restore found no chunked segments to assemble")
	}

	lastSeq, err = journal.LastSeqAnyBehaviour(destDir)
	if err != nil {
		return 0, 0, err
	}
	if lastSeq < snapSeq {
		// A snapshot with no journal reaching it is still a complete restore point: OpenAt
		// continues from the snapshot. The cell's recovery handles it; report the truth.
		lastSeq = snapSeq
	}
	return snapSeq, lastSeq, nil
}

// assembleChain concatenates one segment's tail chunks in offset order. The offsets have to
// chain from zero with no gap: a hole means the bucket is missing bytes, and a journal with a
// hole is worse than no journal, so it is refused rather than guessed at.
func assembleChain(ctx context.Context, store blob.Store, seg string, list []blob.Object) (assembled []byte, objects int, bytes int64, err error) {
	sort.Slice(list, func(i, j int) bool { return list[i].Key < list[j].Key })
	var at int64
	for _, o := range list {
		off, perr := strconv.ParseInt(path.Base(o.Key), 10, 64)
		if perr != nil {
			return nil, 0, 0, fmt.Errorf("ship: chunk %s has no offset", o.Key)
		}
		if off != at {
			return nil, 0, 0, fmt.Errorf(
				"ship: %s is missing bytes: chunks jump from %d to %d, refusing to "+
					"assemble a journal with a hole", seg, at, off)
		}
		data, gerr := store.Get(ctx, o.Key)
		if gerr != nil {
			return nil, 0, 0, gerr
		}
		assembled = append(assembled, data...)
		at = off + int64(len(data))
		objects++
		bytes += int64(len(data))
	}
	return assembled, objects, bytes, nil
}

// emptyEpochsToStop is how many consecutive objectless epochs end a descent: one can be a
// claimant that died before it shipped anything, several is the bucket's floor. Same constant
// and same reasoning as journal/tape, which walks the same epochs for the same reason.
const emptyEpochsToStop = 3

// RestoreWindow rebuilds a data directory that COVERS a sequence, rather than the newest epoch:
// the newest snapshot at or below atOrBelowSeq, wherever it lives, plus every segment above it
// across every epoch from that one forward.
//
// Restore's reach is the live epoch alone, which is the right answer for a disaster (bring the
// cell back as it was) and the wrong one for an audit. Every blue-green swap claims a new epoch,
// so a month of trading spans a dozen of them, and counting that month means standing on a
// snapshot that may be several epochs down and replaying forward through all of them.
//
// This is possible because the bucket is append-only: the bucket shipper prunes local files and
// never objects (pruneStore runs only for the shadow's keepLocal store, ship.go). A lifecycle
// rule on that bucket would break this function silently, with no test to go red, which is why
// the runbook carries a standing check that there is none.
//
// Precedence when the same segment name appears more than once, which a handoff can produce
// because a fresh shipper re-ships what it still holds locally into its own epoch: a whole
// segment always beats a chunk chain, and between two of a kind the newer epoch wins. The newer
// writer's copy is the one that kept going.
//
// It reports the snapshot sequence the directory stands on (zero when it stands on the log's
// origin) and the last sequence it holds, the same two numbers Restore reports.
func RestoreWindow(ctx context.Context, store blob.Store, prefix, destDir string, atOrBelowSeq uint64) (snapSeq, lastSeq uint64, err error) {
	prefix = strings.TrimSuffix(prefix, "/")
	start := time.Now()
	var objects int
	var bytes int64
	run := RestoreRoutine().Start("restore-window",
		clog.F("path", prefix), clog.F("dir", destDir), clog.F("at_or_below_seq", atOrBelowSeq))
	run.Announce("%s into %s, restore of the window covering seq %d started", prefix, destDir, atOrBelowSeq)
	defer func() {
		if err != nil {
			run.Fail(err, "restore failed", clog.F("objects", objects), clog.F("bytes", bytes),
				clog.F("duration_ms", clog.MS(time.Since(start))))
			return
		}
		run.Send(run.Done().
			Uint64("snapshot_seq", snapSeq).Uint64("seq", lastSeq).
			Int("objects", objects).Int64("bytes", bytes).
			Float64("duration_ms", clog.MS(time.Since(start))), "restore finished")
	}()

	raw, err := store.Get(ctx, prefix+"/lease")
	if err != nil {
		if errors.Is(err, blob.ErrNotFound) {
			return 0, 0, fmt.Errorf("ship: nothing to restore: no lease under %s", prefix)
		}
		return 0, 0, err
	}
	var l lease
	if err := json.Unmarshal(raw, &l); err != nil {
		return 0, 0, fmt.Errorf("ship: the lease under %s does not parse: %w", prefix, err)
	}
	run.Next("lease")
	run.Send(run.Info().Uint64("epoch", l.Epoch).Str("holder", l.Holder).
		Uint32("behaviour_version", l.Behaviour).Str("claimed_at", l.ClaimedAt),
		"restore reading the live epoch before descending")

	// Descend from the live epoch until an epoch holds a snapshot at or below the sequence, or
	// until the bucket's floor. Everything collected on the way down is what gets laid down.
	type epochObjects struct {
		epoch  uint64
		snaps  []blob.Object
		segs   []blob.Object
		chunks []blob.Object
	}
	var collected []epochObjects // newest first
	var chosen *blob.Object
	var oldestSnapSeen, oldestSegSeen uint64
	empties := 0
	for e := l.Epoch; e >= 1 && empties < emptyEpochsToStop; e-- {
		ep := fmt.Sprintf("%s/e%010d", prefix, e)
		snaps, lerr := store.List(ctx, ep+"/snapshots/")
		if lerr != nil {
			return 0, 0, lerr
		}
		segs, lerr := store.List(ctx, ep+"/segments/")
		if lerr != nil {
			return 0, 0, lerr
		}
		chunks, lerr := store.List(ctx, ep+"/chunks/")
		if lerr != nil {
			return 0, 0, lerr
		}
		if len(snaps)+len(segs)+len(chunks) == 0 {
			empties++
			continue
		}
		empties = 0
		collected = append(collected, epochObjects{epoch: e, snaps: snaps, segs: segs, chunks: chunks})
		// Both shapes count towards the floor: a segment shipped whole, and one still arriving as
		// a chain of tail chunks, whose name is the path component under chunks/ (SegmentSeq of
		// a chunk key reads the offset, not the segment, so it has to be taken from there).
		note := func(s uint64) {
			if s != 0 && (oldestSegSeen == 0 || s < oldestSegSeen) {
				oldestSegSeen = s
			}
		}
		for _, o := range segs {
			note(journal.SegmentSeq(o.Key))
		}
		for _, o := range chunks {
			rest := strings.TrimPrefix(o.Key, ep+"/chunks/")
			if seg, _, ok := strings.Cut(rest, "/"); ok {
				note(journal.SegmentSeq(seg))
			}
		}
		// List returns keys in order and a snapshot's name is its zero padded sequence, so the
		// last one at or below the target is the newest one that covers it.
		for i := len(snaps) - 1; i >= 0; i-- {
			s := journal.SnapshotSeq(path.Base(snaps[i].Key))
			if oldestSnapSeen == 0 || s < oldestSnapSeen {
				oldestSnapSeen = s
			}
			if s <= atOrBelowSeq && chosen == nil {
				chosen = &snaps[i]
				snapSeq = s
			}
		}
		if chosen != nil {
			break
		}
	}
	if len(collected) == 0 {
		return 0, 0, fmt.Errorf("ship: nothing to restore under %s: the lease names epoch %d and no epoch holds an object", prefix, l.Epoch)
	}

	// No snapshot bridges the window. That is survivable in exactly one case: the oldest segment
	// reachable starts the log at seq 1, so replaying from the origin covers everything. Any
	// other floor, including no segments at all, would rebuild a book from a partial log, which
	// is a book that never existed, and a count taken off it would be wrong quietly.
	if chosen == nil && oldestSegSeen != 1 {
		return 0, 0, fmt.Errorf(
			"ship: nothing under %s covers seq %d: the oldest snapshot stands at %d and the "+
				"oldest segment starts at %d, and replaying a partial log would rebuild a book "+
				"that never existed", prefix, atOrBelowSeq, oldestSnapSeen, oldestSegSeen)
	}

	if err := os.MkdirAll(destDir, 0o755); err != nil {
		return 0, 0, err
	}

	if chosen == nil {
		run.Skip("snapshot")
		run.Send(run.Info().Uint64("oldest_segment_seq", oldestSegSeen),
			"no snapshot bridges the window, the log reaches its origin and the replay starts there")
	} else {
		data, gerr := store.Get(ctx, chosen.Key)
		if gerr != nil {
			return 0, 0, gerr
		}
		if _, werr := journal.WriteSnapshot(journal.SnapshotRun("restore"), destDir, snapSeq, func(w io.Writer) error {
			_, e := w.Write(data)
			return e
		}); werr != nil {
			return 0, 0, werr
		}
		objects++
		bytes += int64(len(data))
		run.Next("snapshot")
		run.Send(run.Info().Uint64("snapshot_seq", snapSeq).Int("bytes", len(data)).
			Uint64("epoch", collected[len(collected)-1].epoch),
			"restore laid down the base snapshot the window stands on")
	}

	// Pick one source per segment name across every collected epoch, oldest epoch first so a
	// newer epoch's copy wins, and a whole segment beating a chain whatever their epochs.
	wholes := map[string]blob.Object{}
	chains := map[string][]blob.Object{}
	for i := len(collected) - 1; i >= 0; i-- {
		ec := collected[i]
		ep := fmt.Sprintf("%s/e%010d", prefix, ec.epoch)
		for _, o := range ec.segs {
			wholes[path.Base(o.Key)] = o
		}
		byName := map[string][]blob.Object{}
		for _, o := range ec.chunks {
			rest := strings.TrimPrefix(o.Key, ep+"/chunks/")
			seg, _, ok := strings.Cut(rest, "/")
			if !ok {
				continue
			}
			byName[seg] = append(byName[seg], o)
		}
		for seg, list := range byName {
			chains[seg] = list
		}
	}

	run.At(3, "segments")
	for _, name := range sortedNames(wholes) {
		o := wholes[name]
		data, gerr := store.Get(ctx, o.Key)
		if gerr != nil {
			return 0, 0, gerr
		}
		if werr := writeFileDurable(filepath.Join(destDir, name), data); werr != nil {
			return 0, 0, werr
		}
		objects++
		bytes += int64(len(data))
		run.Send(run.Debug().Str("segment", name).Int("bytes", len(data)).Str("key", o.Key),
			"segment restored whole")
	}
	run.Send(run.Event(levelIf(len(wholes) > 0)).Int("segments", len(wholes)).Int("epochs", len(collected)),
		"restore wrote the whole segments of the window")

	run.At(4, "chunks")
	var assembledCount int
	for _, name := range sortedChainNames(chains) {
		if _, ok := wholes[name]; ok {
			continue
		}
		assembled, n, size, aerr := assembleChain(ctx, store, name, chains[name])
		if aerr != nil {
			return 0, 0, aerr
		}
		objects += n
		bytes += size
		if werr := writeFileDurable(filepath.Join(destDir, name), assembled); werr != nil {
			return 0, 0, werr
		}
		assembledCount++
		run.Send(run.Info().Str("segment", name).Int("chunks", len(chains[name])).Int("bytes", len(assembled)),
			"segment reassembled from its tail chunks")
	}
	if assembledCount == 0 {
		run.Send(run.Debug(), "restore found no chunked segments to assemble")
	}

	lastSeq, err = journal.LastSeqAnyBehaviour(destDir)
	if err != nil {
		return 0, 0, err
	}
	if lastSeq < snapSeq {
		lastSeq = snapSeq
	}
	return snapSeq, lastSeq, nil
}

func sortedNames(m map[string]blob.Object) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func sortedChainNames(m map[string][]blob.Object) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func writeFileDurable(dest string, data []byte) error {
	tmp := dest + ".tmp"
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		return err
	}
	f, err := os.Open(tmp)
	if err != nil {
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	f.Close()
	return os.Rename(tmp, dest)
}

// RestoreSteps is what pulling a cell's directory out of a bucket is made of. A restore is the
// one process here that only ever runs while somebody watches it (a drill, or the worst morning
// of the year), so every step speaks, and the two that can legitimately find nothing say so.
//
//	1 lease     which epoch is live, who claimed it and under which behaviour version
//	2 snapshot  the base the whole directory stands on
//	3 segments  the whole segments, authoritative for their names
//	4 chunks    the tail chunks, concatenated in offset order or refused for a hole
//	5 done      the two sequences a drill compares against the source
const RestoreSteps = 5

// RestoreRoutine is the shape a restore reports itself in.
func RestoreRoutine() *clog.Routine {
	return &clog.Routine{
		Name:  "restore",
		Steps: RestoreSteps,
		Mark:  "📥",
		Glyphs: map[string]string{
			"lease":    "📇",
			"snapshot": "📸",
			"segments": "📦",
			"chunks":   "🧩",
		},
		Log: log(),
	}
}

// levelIf keeps a step that found nothing at debug: the counter still advances, so the steps
// that DID something keep an honest fraction. Same rule as a retention sweep that deleted no
// rows (internal/clog/routine.go).
func levelIf(worked bool) clog.Level {
	if worked {
		return clog.LevelInfo
	}
	return clog.LevelDebug
}
