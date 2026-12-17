// Package wire holds the primitives both persistent formats are built from: the journal's command
// records and the engine's snapshots.
//
// They are deliberately dull. Varints for everything, zigzag for signed values so the negatives
// that show up constantly (rebates, short positions, refunds) stay one byte, length prefixed
// strings, and maps written with their keys sorted. No reflection: what is written is what you can
// read in the call site, which is the property that matters for a format that has to stay readable
// for years.
package wire

import (
	"encoding/binary"
	"errors"
	"hash/crc32"
	"io"
	"math"
	"sort"
)

// ErrShort means the input ended in the middle of a value. On the tail of a journal segment that
// is a crash; anywhere else it is corruption.
var ErrShort = errors.New("wire: truncated")

// ErrRange means a value did not fit the type it was being read into.
var ErrRange = errors.New("wire: value out of range")

// Encoder appends values to a byte slice. Append only, no seeking.
type Encoder struct{ B []byte }

func (e *Encoder) Uint(v uint64) {
	var tmp [binary.MaxVarintLen64]byte
	e.B = append(e.B, tmp[:binary.PutUvarint(tmp[:], v)]...)
}

func (e *Encoder) Int(v int64) {
	var tmp [binary.MaxVarintLen64]byte
	e.B = append(e.B, tmp[:binary.PutVarint(tmp[:], v)]...)
}

func (e *Encoder) Str(s string) {
	e.Uint(uint64(len(s)))
	e.B = append(e.B, s...)
}

func (e *Encoder) Bool(v bool) {
	if v {
		e.B = append(e.B, 1)
		return
	}
	e.B = append(e.B, 0)
}

// OptInt writes a pointer field: presence, then the value. Partial updates depend on telling
// "leave this alone" apart from "set it to zero".
func (e *Encoder) OptInt(v *int64) {
	if v == nil {
		e.Bool(false)
		return
	}
	e.Bool(true)
	e.Int(*v)
}

func (e *Encoder) OptInt32(v *int32) {
	if v == nil {
		e.Bool(false)
		return
	}
	e.Bool(true)
	e.Int(int64(*v))
}

// StrMap writes a map with its keys sorted, which is what keeps two encodings of the same value
// byte identical. Every map that reaches either format goes through here.
func (e *Encoder) StrMap(m map[string]string) {
	e.Uint(uint64(len(m)))
	if len(m) == 0 {
		return
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		e.Str(k)
		e.Str(m[k])
	}
}

// Decoder reads values back. It never panics: every read is checked, and the first failure sticks
// so a caller can check once at the end instead of after every field.
//
// It has two modes. Slice mode (the zero value, B holds everything) is what the journal and the
// event codec use. Stream mode (NewStreamDecoder) refills B from an io.Reader through a bounded
// window, so a reader of an arbitrarily large input, which is what a snapshot is, never holds
// more than the window plus the value in hand. The call sites cannot tell the modes apart, which
// is the point: one decode path serves both.
type Decoder struct {
	B   []byte
	Err error

	r   io.Reader // nil in slice mode
	win []byte    // the window fill last produced; B is its unconsumed tail
	eof bool

	capturing bool
	capBuf    []byte

	// A running CRC over consumed bytes, accumulated a window at a time rather than a value at
	// a time. Stream mode only: the v13 snapshot carries its checksum as a trailer, so the
	// reader has to compute it while decoding instead of before.
	crcOn  bool
	crc    uint32
	crcTab *crc32.Table
}

// streamWindow is how much a stream decoder holds buffered. Values larger than the window
// (long strings) are consumed in window-sized pieces, so the bound holds regardless of input.
const streamWindow = 64 << 10

// NewStreamDecoder returns a decoder that pulls from r as it decodes, holding at most the
// window. The slice guards that need to know "bytes remaining" (Count's cap, Done's trailing
// check) adapt: Count cannot bound against a length nobody knows, so preallocation moves to
// PreallocClamp at the call sites, and Done asks the reader whether anything is left.
func NewStreamDecoder(r io.Reader) *Decoder {
	return &Decoder{r: r, win: make([]byte, 0, streamWindow)}
}

// fill makes len(B) >= n when the input has the bytes, best effort otherwise. It is also where
// the running CRC eats the consumed part of the old window, before the shift throws it away.
func (d *Decoder) fill(n int) {
	if d.r == nil || d.Err != nil || len(d.B) >= n {
		return
	}
	if d.crcOn {
		d.crc = crc32.Update(d.crc, d.crcTab, d.win[:len(d.win)-len(d.B)])
	}
	if cap(d.win) < n {
		want := n
		if want < streamWindow {
			want = streamWindow
		}
		grown := make([]byte, 0, want)
		d.win = append(grown, d.B...)
	} else {
		kept := d.win[:0]
		kept = append(kept, d.B...)
		d.win = kept
	}
	for len(d.win) < n && !d.eof {
		m, err := d.r.Read(d.win[len(d.win):cap(d.win)])
		d.win = d.win[:len(d.win)+m]
		if err == io.EOF {
			d.eof = true
			break
		}
		if err != nil {
			d.Err = err
			break
		}
	}
	d.B = d.win
}

// take consumes n bytes already present in B. Capture sees every consumed byte, which is how a
// caller gets the exact encoding of a sub-span (the idempotency records) in either mode.
func (d *Decoder) take(n int) []byte {
	b := d.B[:n]
	d.B = d.B[n:]
	if d.capturing {
		d.capBuf = append(d.capBuf, b...)
	}
	return b
}

// BeginCapture starts recording every consumed byte. EndCapture stops and returns a copy, so
// the span never pins the decoder's buffer.
func (d *Decoder) BeginCapture() {
	d.capturing = true
	d.capBuf = d.capBuf[:0]
}

func (d *Decoder) EndCapture() []byte {
	d.capturing = false
	return append([]byte(nil), d.capBuf...)
}

// BeginCRC starts accumulating a CRC over consumed bytes. Stream mode only.
func (d *Decoder) BeginCRC(tab *crc32.Table) {
	d.crcOn = true
	d.crc = 0
	d.crcTab = tab
}

// EndCRC flushes the bytes consumed since the last window shift and reports the sum, ending
// accumulation, so what follows (the checksum's own bytes) does not checksum itself.
func (d *Decoder) EndCRC() uint32 {
	if d.crcOn {
		d.crc = crc32.Update(d.crc, d.crcTab, d.win[:len(d.win)-len(d.B)])
		d.win = d.B
		d.crcOn = false
	}
	return d.crc
}

// Raw consumes exactly n bytes with no length prefix: the fixed-size trailers (a ledger hash, a
// checksum) that frame a snapshot.
func (d *Decoder) Raw(n int) []byte {
	if d.Err != nil {
		return nil
	}
	if d.r == nil {
		if n > len(d.B) {
			d.Err = ErrShort
			return nil
		}
		return append([]byte(nil), d.take(n)...)
	}
	return d.bytesN(uint64(n))
}

// bytesN consumes n bytes through the window, growing the result only as bytes actually arrive:
// a corrupt length cannot turn into an allocation, only into ErrShort.
func (d *Decoder) bytesN(n uint64) []byte {
	out := make([]byte, 0, minU(n, streamWindow))
	for n > 0 && d.Err == nil {
		if len(d.B) == 0 {
			d.fill(1)
			if len(d.B) == 0 {
				if d.Err == nil {
					d.Err = ErrShort
				}
				return nil
			}
		}
		c := int(minU(n, uint64(len(d.B))))
		out = append(out, d.take(c)...)
		n -= uint64(c)
	}
	if d.Err != nil {
		return nil
	}
	return out
}

func minU(a, b uint64) uint64 {
	if a < b {
		return a
	}
	return b
}

// PreallocClamp bounds a make() capacity taken from a decoded count. In stream mode Count
// cannot check the count against bytes nobody has read yet, so the guard the slice mode gets
// for free moves here: allocate modestly, let append grow with the bytes that actually arrive.
func PreallocClamp(n uint64) int {
	const most = 1 << 12
	if n > most {
		return most
	}
	return int(n)
}

func (d *Decoder) Uint() uint64 {
	if d.Err != nil {
		return 0
	}
	if d.r != nil {
		d.fill(binary.MaxVarintLen64)
	}
	v, n := binary.Uvarint(d.B)
	if n <= 0 {
		d.Err = ErrShort
		return 0
	}
	d.take(n)
	return v
}

func (d *Decoder) Int() int64 {
	if d.Err != nil {
		return 0
	}
	if d.r != nil {
		d.fill(binary.MaxVarintLen64)
	}
	v, n := binary.Varint(d.B)
	if n <= 0 {
		d.Err = ErrShort
		return 0
	}
	d.take(n)
	return v
}

func (d *Decoder) Str() string {
	n := d.Uint()
	if d.Err != nil {
		return ""
	}
	if d.r != nil {
		return string(d.bytesN(n))
	}
	if n > uint64(len(d.B)) {
		d.Err = ErrShort
		return ""
	}
	return string(d.take(int(n)))
}

func (d *Decoder) Bool() bool {
	if d.Err != nil {
		return false
	}
	if d.r != nil {
		d.fill(1)
	}
	if len(d.B) == 0 {
		d.Err = ErrShort
		return false
	}
	return d.take(1)[0] == 1
}

func (d *Decoder) OptInt() *int64 {
	if !d.Bool() {
		return nil
	}
	v := d.Int()
	return &v
}

// OptInt32 refuses a value that does not fit, the way Byte does, rather than truncating it.
//
// This Encoder cannot produce one: it only ever widens an int32 on the way out. So a value too
// large to fit means the bytes came from somewhere else, a corrupt record that happened to pass its
// checksum or a future format read by an older binary, and both of those are cases where a silently
// truncated fee is worse than a refusal. Every one of these fields is a fee in basis points.
func (d *Decoder) OptInt32() *int32 {
	if !d.Bool() {
		return nil
	}
	wide := d.Int()
	if d.Err != nil {
		return nil
	}
	if wide > math.MaxInt32 || wide < math.MinInt32 {
		d.Err = ErrRange
		return nil
	}
	v := int32(wide)
	return &v
}

func (d *Decoder) StrMap() map[string]string {
	n := d.Count()
	if d.Err != nil || n == 0 {
		return nil
	}
	m := make(map[string]string, PreallocClamp(n))
	for i := uint64(0); i < n; i++ {
		k := d.Str()
		m[k] = d.Str()
	}
	return m
}

// Count reads the length prefix of a collection and refuses one that cannot possibly be real.
//
// Every element of every collection in these formats costs at least one byte, so a count larger
// than the bytes remaining is either corruption or an attempt to turn a few bytes of input into a
// gigabyte of allocation. Reading it as a plain integer and handing it to make() is how a corrupt
// snapshot stops being an error and becomes a hang, which is worse: the data is fine and the
// process will not come back.
//
// Found by fuzzing the snapshot reader, which hung rather than failing. Every count in both formats
// goes through here.
func (d *Decoder) Count() uint64 {
	n := d.Uint()
	if d.Err != nil {
		return 0
	}
	// In stream mode nobody knows how many bytes remain, so this bound cannot exist; the
	// allocation half of the guard lives in PreallocClamp at every make() that takes a count,
	// and the hang half never existed here (the element loops fail on the first short read).
	if d.r == nil && n > uint64(len(d.B)) {
		d.Err = ErrShort
		return 0
	}
	return n
}

// Byte reads a value that has to fit in a byte, which is how every small enum is stored.
func (d *Decoder) Byte() uint8 {
	v := d.Uint()
	if v > math.MaxUint8 {
		d.Err = ErrRange
		return 0
	}
	return uint8(v)
}

// Done reports the first error, and complains about anything left over: trailing bytes mean the
// reader and the writer disagree about the format, which is worth failing on rather than ignoring.
func (d *Decoder) Done() error {
	if d.Err != nil {
		return d.Err
	}
	if d.r != nil {
		d.fill(1)
		if d.Err != nil {
			return d.Err
		}
	}
	if len(d.B) != 0 {
		return errors.New("wire: trailing bytes after the last field")
	}
	return nil
}
