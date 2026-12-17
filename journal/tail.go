package journal

import (
	"bufio"
	"encoding/binary"
	"fmt"
	"hash/crc32"
	"io"
	"os"

	"github.com/clobberhq/clobber/engine"
)

// Tail is the stateful reader a live follower uses. Replay(from) is the right shape for a rebuild
// (walk everything once) and the wrong shape for a poll loop: it starts every call at the top of
// a segment, so a follower polling four times a second would decode the day's whole tail segment
// four times a second. A Tail remembers its byte offset instead, and each Next is one record.
//
// The contract at the tail: an incomplete record (short frame, short payload, checksum mismatch)
// is not an error, it is the writer's buffered bytes catching up with us, and the missing bytes
// will land at exactly the offset where the record started (a torn tail from a crash is truncated
// to that same offset by the writer's next Open before anything new is appended). So Next reports
// end-of-log-for-now, keeps its position, and retries the same offset on the next call. The one
// exception: a segment with a successor was complete before the successor was created, so an
// unreadable record there is real corruption and Next says so instead of waiting forever.
type Tail struct {
	j        *Journal
	expected uint64 // the sequence the next delivered command must carry
	skipTo   uint64 // records at or below this are silently skipped (the caller's from)

	f        *os.File
	r        *bufio.Reader
	version  byte
	offset   int64 // start of the next unread record; only advances past intact records
	needSeek bool  // the last read stopped mid-record: re-position before reading again
	payload  []byte
}

// Tail returns a reader positioned after sequence from, so the first command it delivers is
// from + 1. Opening is lazy: a journal with nothing past from yields a Tail whose Next reports
// end-for-now until the writer appends more.
func (j *Journal) Tail(from uint64) *Tail {
	return &Tail{j: j, expected: from + 1, skipTo: from}
}

// Next returns the next command, or ok == false when the durable log holds nothing more right
// now; call again later, the Tail keeps its position. An error means the log itself is broken
// (a hole, corruption in a sealed segment, an undecodable record) and retrying will not help.
func (t *Tail) Next() (cmd engine.Command, ok bool, err error) {
	for {
		if t.f == nil {
			opened, err := t.open()
			if err != nil || !opened {
				return engine.Command{}, false, err
			}
		}
		if t.needSeek {
			if _, err := t.f.Seek(t.offset, io.SeekStart); err != nil {
				return engine.Command{}, false, fmt.Errorf("journal: seeking %s: %w", t.f.Name(), err)
			}
			t.r.Reset(t.f)
			t.needSeek = false
		}

		var frame [8]byte
		short := false
		if _, err := io.ReadFull(t.r, frame[:]); err != nil {
			short = true
		}
		var n, sum uint32
		if !short {
			n = binary.LittleEndian.Uint32(frame[0:4])
			sum = binary.LittleEndian.Uint32(frame[4:8])
			if n == 0 || int64(n) > maxRecord {
				short = true
			}
		}
		if !short {
			var ok bool
			if t.payload, ok = readPayload(t.r, t.payload, n); !ok {
				short = true
			} else if crc32.Checksum(t.payload, crcTable) != sum {
				short = true
			}
		}
		if short {
			switched, err := t.stall()
			if err != nil {
				return engine.Command{}, false, err
			}
			if switched {
				continue
			}
			return engine.Command{}, false, nil
		}

		cmd, err := decodeCommandAt(t.version, t.payload)
		if err != nil {
			return engine.Command{}, false, fmt.Errorf(
				"journal: %s at offset %d: %w", t.f.Name(), t.offset, err)
		}
		t.offset += int64(len(frame) + len(t.payload))
		if cmd.Seq <= t.skipTo {
			continue
		}
		if cmd.Seq != t.expected {
			return engine.Command{}, false, fmt.Errorf(
				"journal: %s jumps from sequence %d to %d, so the log is missing commands "+
					"and this state cannot be rebuilt from it", t.f.Name(), t.expected-1, cmd.Seq)
		}
		t.expected++
		return cmd, true, nil
	}
}

// stall handles a record that could not be read whole. In the last segment that is the live tail
// and the answer is "nothing more for now, same offset next time". A cleanly finished segment
// also lands here (EOF at a record boundary): the successor starting exactly at the next expected
// sequence tells the two apart, and stall switches to it so Next can keep reading. A successor
// starting anywhere else means the sealed segment lost records, which is corruption.
func (t *Tail) stall() (switched bool, err error) {
	t.needSeek = true
	segments, err := t.j.segments()
	if err != nil {
		return false, err
	}
	var successor string
	for _, s := range segments {
		if segmentFirstSeq(s) >= t.expected && s != t.f.Name() {
			successor = s
			break
		}
	}
	if successor == "" {
		return false, nil
	}
	if first := segmentFirstSeq(successor); first != t.expected {
		return false, fmt.Errorf(
			"journal: %s ends before sequence %d and %s starts at %d: the log has a hole",
			t.f.Name(), t.expected, successor, first)
	}
	if err := t.f.Close(); err != nil {
		return false, err
	}
	t.f = nil
	return t.openSegment(successor)
}

// open picks the segment holding the expected sequence: the last one whose declared first is at
// or below it. No segments, or none old enough, means there is nothing to read yet.
func (t *Tail) open() (bool, error) {
	segments, err := t.j.segments()
	if err != nil {
		return false, err
	}
	var pick string
	for _, s := range segments {
		if segmentFirstSeq(s) <= t.expected {
			pick = s
		}
	}
	if pick == "" {
		if len(segments) > 0 {
			return false, fmt.Errorf(
				"journal: the log starts at sequence %d, past the requested %d: it has been "+
					"truncated or shipped away and this position cannot be read from it",
				segmentFirstSeq(segments[0]), t.expected)
		}
		return false, nil
	}
	return t.openSegment(pick)
}

// openSegment opens one segment and validates its header. A header still too short to read is
// the freshly rotated tail mid-write: not an error, just nothing to read yet (opened false).
func (t *Tail) openSegment(path string) (bool, error) {
	f, err := os.Open(path)
	if err != nil {
		return false, fmt.Errorf("journal: opening %s: %w", path, err)
	}
	header := make([]byte, headerSize)
	if _, err := io.ReadFull(f, header); err != nil {
		f.Close()
		return false, nil
	}
	if string(header[:len(magic)]) != magic {
		f.Close()
		return false, fmt.Errorf("journal: %s is not a journal segment", path)
	}
	version := header[len(magic)]
	if version < minFormatVersion || version > formatVersion {
		f.Close()
		return false, fmt.Errorf("journal: %s has format version %d, this build speaks %d to %d",
			path, version, minFormatVersion, formatVersion)
	}
	if bv := binary.LittleEndian.Uint32(header[len(magic)+1:]); bv != engine.BehaviourVersion {
		f.Close()
		return false, fmt.Errorf(
			"%w: %s was written by engine behaviour version %d and this build is %d, so "+
				"replaying it would rebuild a state that engine never produced. Start from a "+
				"snapshot taken at the version boundary instead",
			ErrBehaviourMismatch, path, bv, engine.BehaviourVersion)
	}
	t.f = f
	t.version = version
	t.offset = int64(headerSize)
	t.needSeek = false
	if t.r == nil {
		t.r = bufio.NewReaderSize(f, 1<<20)
	} else {
		t.r.Reset(f)
	}
	return true, nil
}

// Delivered is the sequence of the last command Next returned, or the starting position if none
// has been. It is the follower's own low-water mark, always current, never touching the disk.
func (t *Tail) Delivered() uint64 {
	return t.expected - 1
}

// Close releases the open segment. The Tail can not be used afterwards.
func (t *Tail) Close() error {
	if t.f == nil {
		return nil
	}
	err := t.f.Close()
	t.f = nil
	return err
}
