package journal

import (
	"bufio"
	"encoding/binary"
	"fmt"
	"hash/crc32"
	"io"
	"path"
	"strconv"
	"strings"

	"github.com/clobberhq/clobber/engine"
	"github.com/clobberhq/clobber/internal/wire"
)

// SegmentReader decodes one segment's records from any byte stream: a local file, a ranged read
// of a shipped segment, a chain of tail chunks. It is the offset-aware, read-only primitive the
// tape viewer stands on. Tail and scanSegment keep their own loops on purpose: theirs enforce the
// gap and behaviour rules a replay needs, this one only reports what the bytes say, because a
// viewer must be able to show a segment written by an older engine rather than refuse it.
//
// The torn-tail convention is the same as everywhere else in this package: a frame that ends
// early, or fails its checksum, is the end of the readable data, not an error.
type SegmentReader struct {
	r         *bufio.Reader
	version   byte
	behaviour uint32
	first     uint64
	offset    int64
	payload   []byte
}

// HeaderSize is the byte length of a segment header; the first record starts there.
const HeaderSize int64 = int64(headerSize)

// NewSegmentReader reads and validates the header, then positions at the first record. The
// format version must be one this build reads; the behaviour version is reported, not judged.
func NewSegmentReader(r io.Reader) (*SegmentReader, error) {
	br := bufio.NewReaderSize(r, 1<<20)
	header := make([]byte, headerSize)
	if _, err := io.ReadFull(br, header); err != nil {
		return nil, fmt.Errorf("journal: segment has no header: %w", err)
	}
	if string(header[:len(magic)]) != magic {
		return nil, fmt.Errorf("journal: not a journal segment")
	}
	version := header[len(magic)]
	if version < minFormatVersion || version > formatVersion {
		return nil, fmt.Errorf("journal: segment has format version %d, this build speaks %d to %d",
			version, minFormatVersion, formatVersion)
	}
	return &SegmentReader{
		r:         br,
		version:   version,
		behaviour: binary.LittleEndian.Uint32(header[len(magic)+1:]),
		first:     binary.LittleEndian.Uint64(header[len(magic)+5:]),
		offset:    int64(headerSize),
	}, nil
}

// ResumeSegmentReader continues a segment from a known record boundary: r must start exactly at
// byte offset off of the segment, and version is what its header declared (a cursor carries
// both). Nothing is validated here, because the header is not in the stream.
func ResumeSegmentReader(r io.Reader, version byte, off int64) *SegmentReader {
	return &SegmentReader{r: bufio.NewReaderSize(r, 1<<20), version: version, offset: off}
}

// Next returns the next intact record, or ok == false at the end of the readable data.
func (s *SegmentReader) Next() (cmd engine.Command, ok bool, err error) {
	var frame [8]byte
	if _, err := io.ReadFull(s.r, frame[:]); err != nil {
		return engine.Command{}, false, nil
	}
	n := binary.LittleEndian.Uint32(frame[0:4])
	sum := binary.LittleEndian.Uint32(frame[4:8])
	if n == 0 || int64(n) > maxRecord {
		return engine.Command{}, false, nil
	}
	if s.payload, ok = readPayload(s.r, s.payload, n); !ok {
		return engine.Command{}, false, nil
	}
	if crc32.Checksum(s.payload, crcTable) != sum {
		return engine.Command{}, false, nil
	}
	cmd, err = decodeCommandAt(s.version, s.payload)
	if err != nil {
		return engine.Command{}, false, fmt.Errorf("journal: record at offset %d: %w", s.offset, err)
	}
	s.offset += int64(len(frame) + len(s.payload))
	return cmd, true, nil
}

// NextSeq reads the next intact record but decodes only its sequence: the checksum and one
// varint. It is what an index pass costs, against the whole body for Next, and a viewer
// building checkpoints over a 64 MiB segment feels the difference.
func (s *SegmentReader) NextSeq() (seq uint64, ok bool, err error) {
	var frame [8]byte
	if _, err := io.ReadFull(s.r, frame[:]); err != nil {
		return 0, false, nil
	}
	n := binary.LittleEndian.Uint32(frame[0:4])
	sum := binary.LittleEndian.Uint32(frame[4:8])
	if n == 0 || int64(n) > maxRecord {
		return 0, false, nil
	}
	if s.payload, ok = readPayload(s.r, s.payload, n); !ok {
		return 0, false, nil
	}
	if crc32.Checksum(s.payload, crcTable) != sum {
		return 0, false, nil
	}
	d := wire.Decoder{B: s.payload}
	seq = d.Uint()
	if d.Err != nil {
		return 0, false, fmt.Errorf("journal: record at offset %d: %w", s.offset, d.Err)
	}
	s.offset += int64(len(frame) + len(s.payload))
	return seq, true, nil
}

// NextHeader reads the next intact record and decodes only its header fields: sequence and
// IssuedAt. What a time index costs, against the whole body for Next.
func (s *SegmentReader) NextHeader() (seq uint64, issuedAt int64, ok bool, err error) {
	var frame [8]byte
	if _, err := io.ReadFull(s.r, frame[:]); err != nil {
		return 0, 0, false, nil
	}
	n := binary.LittleEndian.Uint32(frame[0:4])
	sum := binary.LittleEndian.Uint32(frame[4:8])
	if n == 0 || int64(n) > maxRecord {
		return 0, 0, false, nil
	}
	if s.payload, ok = readPayload(s.r, s.payload, n); !ok {
		return 0, 0, false, nil
	}
	if crc32.Checksum(s.payload, crcTable) != sum {
		return 0, 0, false, nil
	}
	d := wire.Decoder{B: s.payload}
	seq = d.Uint()
	d.Str() // tenant
	issuedAt = d.Int()
	if d.Err != nil {
		return 0, 0, false, fmt.Errorf("journal: record at offset %d: %w", s.offset, d.Err)
	}
	s.offset += int64(len(frame) + len(s.payload))
	return seq, issuedAt, true, nil
}

// Offset is the byte offset of the next unread record.
func (s *SegmentReader) Offset() int64 { return s.offset }

// Version is the segment's format version, what a cursor must carry to resume it.
func (s *SegmentReader) Version() byte { return s.version }

// Behaviour is the engine behaviour version the segment was written under (zero when resumed).
func (s *SegmentReader) Behaviour() uint32 { return s.behaviour }

// FirstSeq is the sequence the header declares the segment starts at (zero when resumed).
func (s *SegmentReader) FirstSeq() uint64 { return s.first }

// SegmentSeq reads the first sequence out of a segment's name, local path or bucket key alike.
// Zero for anything that is not a segment name.
func SegmentSeq(name string) uint64 {
	base := strings.TrimSuffix(path.Base(name), segmentExt)
	v, _ := strconv.ParseUint(base, 10, 64)
	return v
}
