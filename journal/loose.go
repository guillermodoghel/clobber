package journal

import (
	"bufio"
	"encoding/binary"
	"fmt"
	"hash/crc32"
	"io"
	"os"
)

// looseReader walks a segment's frames with the same framing rules scanSegment applies (length,
// CRC32C, the torn tail conventions) but without the behaviour check and without decoding on
// its own. Two callers need exactly that: LastSeqAnyBehaviour, which reads positions across
// versions, and the shipper, which cuts tail chunks at the last complete record and has no
// business decoding anything.
type looseReader struct {
	r       *bufio.Reader
	path    string
	version byte
	end     int64 // where the last committed record ends

	pending int64 // size of the frame handed out by next, not yet committed
	payload []byte
}

func newLooseReader(f *os.File) *looseReader {
	return &looseReader{r: bufio.NewReaderSize(f, 1<<20), path: f.Name()}
}

// header consumes and validates the segment header. Any format version this build can parse is
// accepted; the behaviour field is deliberately not judged here.
func (lr *looseReader) header() error {
	header := make([]byte, headerSize)
	if _, err := io.ReadFull(lr.r, header); err != nil {
		return fmt.Errorf("journal: %s has no header: %w", lr.path, err)
	}
	if string(header[:len(magic)]) != magic {
		return fmt.Errorf("journal: %s is not a journal segment", lr.path)
	}
	lr.version = header[len(magic)]
	if lr.version < minFormatVersion || lr.version > formatVersion {
		return fmt.Errorf("journal: %s has format version %d, this build speaks %d to %d",
			lr.path, lr.version, minFormatVersion, formatVersion)
	}
	lr.end = int64(headerSize)
	return nil
}

// next returns the next intact record's payload, or ok false at the torn tail or the end. The
// payload is valid until the following call. commit advances the end marker past it.
func (lr *looseReader) next() ([]byte, bool) {
	var frame [8]byte
	if _, err := io.ReadFull(lr.r, frame[:]); err != nil {
		return nil, false
	}
	n := binary.LittleEndian.Uint32(frame[0:4])
	sum := binary.LittleEndian.Uint32(frame[4:8])
	if n == 0 || int64(n) > maxRecord {
		return nil, false
	}
	var ok bool
	if lr.payload, ok = readPayload(lr.r, lr.payload, n); !ok {
		return nil, false
	}
	if crc32.Checksum(lr.payload, crcTable) != sum {
		return nil, false
	}
	lr.pending = int64(len(frame)) + int64(n)
	return lr.payload, true
}

func (lr *looseReader) commit() {
	lr.end += lr.pending
	lr.pending = 0
}

// SafeLen reports how many bytes of one segment are header plus complete records: the exact
// prefix that is safe to copy elsewhere and later concatenate into a valid journal. The length
// prefix and checksum make the cut exact; a record still being written simply is not counted
// yet and joins the next cut.
func SafeLen(path string) (int64, error) {
	f, err := os.Open(path)
	if err != nil {
		return 0, fmt.Errorf("journal: opening %s: %w", path, err)
	}
	defer f.Close()
	lr := newLooseReader(f)
	if err := lr.header(); err != nil {
		return 0, err
	}
	for {
		if _, ok := lr.next(); !ok {
			return lr.end, nil
		}
		lr.commit()
	}
}
