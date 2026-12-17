package journal

import (
	"bufio"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"os"
	"path/filepath"

	"github.com/clobberhq/clobber/engine"
)

// The position hint (CLO-157). A clean Close writes where the log ended, next to the segments,
// and the next Open stands on it instead of reading the whole tail segment to find out. On the
// sandbox the tail segment is tens of megabytes and the scan was 120 to 350 ms of a gateway's
// boot (docs/measurements/2026-09-04-split-cell-on-the-box.md): the one cost of a restart that
// grows with how much was written since the last rotation, and the one that a deploy of the
// door made every client wait through.
//
// The hint is a claim, and Open checks it before believing it: the segment it names must be
// the last one on disk, and the bytes at its offset must be the end of the file or a record
// that decodes to the sequence after the one it names. Either is what a clean close leaves;
// anything else (a crash, a torn tail, a file somebody hand-edited) sends Open down the scan it
// always did. A hint is consumed by the Open that reads it, so a process that crashes after
// opening leaves none behind and its successor scans: the hint only ever says what a Close
// said, never what a run was in the middle of.
//
// Inspect reads the same file, without consuming it, so the boot report costs a stat and not a
// scan on a cleanly stopped directory.
//
// What the hint gives up, on purpose: a record damaged AFTER a clean close (a bad page under a
// segment that was whole when it was fsynced) is not found by the writer's Open, which no longer
// reads it. It is found by the engine's replay, which checksums every record it applies and
// stops at the damage, after which the writer's next command carries a sequence the engine did
// not reach and the boundary's sequence check refuses it, loudly. Before the hint the writer
// truncated the segment at the damage and re-stamped the lost sequences onto new commands,
// which was quieter and not better.

// positionFile is the hint's name, under the journal directory next to the segments. It is not
// a segment (no .jrnl suffix, so segments() never lists it) and not a temp (SweepTemps leaves
// it alone).
const positionFile = "position"

// Position is where a journal stood when it was closed cleanly: the tail segment, the byte
// offset the next record would be written at, and the last sequence in the log.
type Position struct {
	Segment string `json:"segment"`
	Offset  int64  `json:"offset"`
	Seq     uint64 `json:"seq"`
}

// writePosition records p under dir, atomically: a temp file, an fsync, a rename. A hint that
// is half written is a hint that fails to parse, which reads as no hint at all.
func writePosition(dir string, p Position) error {
	final := filepath.Join(dir, positionFile)
	tmp := final + ".tmp"
	body, err := json.Marshal(p)
	if err != nil {
		return err
	}
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o644)
	if err != nil {
		return fmt.Errorf("journal: writing %s: %w", tmp, err)
	}
	if _, err := f.Write(append(body, '\n')); err != nil {
		f.Close()
		os.Remove(tmp)
		return fmt.Errorf("journal: writing %s: %w", tmp, err)
	}
	if err := f.Sync(); err != nil {
		f.Close()
		os.Remove(tmp)
		return fmt.Errorf("journal: syncing %s: %w", tmp, err)
	}
	if err := f.Close(); err != nil {
		os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, final); err != nil {
		os.Remove(tmp)
		return fmt.Errorf("journal: renaming %s: %w", tmp, err)
	}
	if d, err := os.Open(dir); err == nil {
		d.Sync()
		d.Close()
	}
	return nil
}

// readPosition reads the hint under dir. ok is false when there is none, or when what is there
// does not parse, which is the same thing: a hint is believed whole or not at all.
func readPosition(dir string) (p Position, ok bool) {
	body, err := os.ReadFile(filepath.Join(dir, positionFile))
	if err != nil {
		return Position{}, false
	}
	if err := json.Unmarshal(body, &p); err != nil || p.Segment == "" || p.Offset < int64(headerSize) {
		return Position{}, false
	}
	return p, true
}

// consumePosition reads the hint and removes it, so that whatever this process does to the log
// from here on is never described by a hint written before it. Removing a file that is not
// there is fine: there was no hint.
func consumePosition(dir string) (Position, bool) {
	p, ok := readPosition(dir)
	if err := os.Remove(filepath.Join(dir, positionFile)); err != nil && !errors.Is(err, os.ErrNotExist) {
		// The hint could not be removed, so it could outlive this run and describe a log
		// that has moved past it. A hint that names an offset the log has passed is still
		// checked at that offset by the next Open (the record there must carry the next
		// sequence, and it will), so this is a slower next boot and not a wrong one; but
		// it is not what was meant, and it is said.
		log().Warn().Err(err).Str("path", dir).Msg("journal: the position hint could not be removed after reading it")
	}
	return p, ok
}

// ReadPosition is readPosition for the callers outside this package that report on a
// directory without opening it (Inspect's callers, the survey). It consumes nothing.
func ReadPosition(dir string) (Position, bool) { return readPosition(dir) }

// scanSegmentFrom is scanSegment starting at a hint: the header is read and checked exactly as
// scanSegment checks it, then the file is read from offset on. trusted reports whether the
// hint described this file: true when offset is the end of the file, or when the record at
// offset is intact and carries seq+1. When it is false, nothing about the return values may be
// used; the caller scans from the top instead.
//
// The check is deliberately at the boundary and not before it. Everything before the offset
// was checksummed when it was written and fsynced before the Close that wrote the hint; the
// one thing a hint can be wrong about is whether the file still ends where it said, and the
// bytes at the offset are exactly where that shows.
func scanSegmentFrom(path string, offset int64, seq uint64, fn func(engine.Command) error) (lastSeq uint64, end int64, trusted bool, err error) {
	f, err := os.Open(path)
	if err != nil {
		return 0, 0, false, fmt.Errorf("journal: opening %s: %w", path, err)
	}
	defer f.Close()
	header := make([]byte, headerSize)
	if _, err := io.ReadFull(f, header); err != nil {
		return 0, 0, false, fmt.Errorf("journal: %s has no header: %w", path, err)
	}
	if string(header[:len(magic)]) != magic {
		return 0, 0, false, fmt.Errorf("journal: %s is not a journal segment", path)
	}
	version := header[len(magic)]
	if version < minFormatVersion || version > formatVersion {
		return 0, 0, false, fmt.Errorf("journal: %s has format version %d, this build speaks %d to %d",
			path, version, minFormatVersion, formatVersion)
	}
	if bv := binary.LittleEndian.Uint32(header[len(magic)+1:]); bv != engine.BehaviourVersion {
		return 0, 0, false, fmt.Errorf(
			"%w: %s was written by engine behaviour version %d and this build is %d, so "+
				"replaying it would rebuild a state that engine never produced. Start from a "+
				"snapshot taken at the version boundary instead",
			ErrBehaviourMismatch, path, bv, engine.BehaviourVersion)
	}
	fi, err := f.Stat()
	if err != nil {
		return 0, 0, false, err
	}
	if offset > fi.Size() {
		return 0, 0, false, nil // the file is shorter than the hint: not this file's hint
	}
	if _, err := f.Seek(offset, io.SeekStart); err != nil {
		return 0, 0, false, fmt.Errorf("journal: seeking %s: %w", path, err)
	}
	r := bufio.NewReaderSize(f, 1<<20)
	lastSeq, end = seq, offset

	var frame [8]byte
	payload := make([]byte, 0, 1024)
	first := true
	for {
		if _, err := io.ReadFull(r, frame[:]); err != nil {
			if first && end != fi.Size() {
				return 0, 0, false, nil // bytes at the offset that are not a record
			}
			return lastSeq, end, true, nil
		}
		n := binary.LittleEndian.Uint32(frame[0:4])
		sum := binary.LittleEndian.Uint32(frame[4:8])
		if n == 0 || int64(n) > maxRecord {
			if first {
				return 0, 0, false, nil
			}
			return lastSeq, end, true, nil
		}
		var ok bool
		if payload, ok = readPayload(r, payload, n); !ok {
			if first {
				return 0, 0, false, nil
			}
			return lastSeq, end, true, nil
		}
		if crc32.Checksum(payload, crcTable) != sum {
			if first {
				return 0, 0, false, nil
			}
			return lastSeq, end, true, nil
		}
		cmd, err := decodeCommandAt(version, payload)
		if err != nil {
			if first {
				return 0, 0, false, nil
			}
			return lastSeq, end, true, fmt.Errorf("journal: %s at offset %d: %w", path, end, err)
		}
		if first && cmd.Seq != seq+1 {
			return 0, 0, false, nil // a record, but not the one after the hint's
		}
		first = false
		if fn != nil {
			if err := fn(cmd); err != nil {
				return lastSeq, end, true, err
			}
		}
		lastSeq = cmd.Seq
		end += int64(len(frame) + len(payload))
	}
}

// openTail is the tail read Open does: the hint's short read when a hint describes the last
// segment, the full scan otherwise. It reports what it did, for the open routine's line.
func openTail(dir, last string) (seq uint64, end int64, how string, err error) {
	hint, ok := consumePosition(dir)
	if ok && hint.Segment == filepath.Base(last) {
		seq, end, trusted, err := scanSegmentFrom(last, hint.Offset, hint.Seq, nil)
		if err != nil {
			return 0, 0, "", err
		}
		if trusted {
			return seq, end, "hint", nil
		}
		log().Warn().Str("segment", hint.Segment).Int64("offset", hint.Offset).Uint64("seq", hint.Seq).
			Msg("journal: the position hint does not describe the tail segment, scanning it instead")
		how = "hint-refused"
	} else if ok {
		how = "hint-stale"
	} else {
		how = "scan"
	}
	seq, end, err = scanSegment(last, nil)
	return seq, end, how, err
}

// inspectTail is Inspect's read of the last segment: the hint when it says the file ends where
// the file ends (a stat, no read), the loose scan otherwise. It consumes nothing: Inspect is a
// report, and the Open that follows is the one that decides.
func inspectTail(dir, last string) (seq uint64, end int64, err error) {
	if hint, ok := readPosition(dir); ok && hint.Segment == filepath.Base(last) {
		if fi, serr := os.Stat(last); serr == nil && fi.Size() == hint.Offset {
			return hint.Seq, hint.Offset, nil
		}
	}
	return scanSegmentLoose(last)
}
