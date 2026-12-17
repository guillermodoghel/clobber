package boundary

import (
	"encoding/binary"
	stderrors "errors"
	"fmt"
	"io"

	"github.com/clobberhq/clobber/engine"
	"github.com/clobberhq/clobber/errors"
	"github.com/clobberhq/clobber/internal/wire"
	"github.com/clobberhq/clobber/journal"
)

// The records. Tags are forever; a new record gets the next number, a retired one keeps its
// number and is never reused. Within a record, fields are appended at the end and never
// reordered or removed, which is what lets a newer writer talk to an older reader for as long
// as the field it added is one the reader can ignore.
const (
	tagHello    = 1 // both ways, first record on the connection and never again
	tagCommand  = 2 // up: one journaled command, with its seq
	tagQuery    = 3 // up: one typed read, with a correlation id
	tagEvent    = 4 // down: one of a command's events, tagged with the command's seq
	tagAck      = 5 // down: the command is applied; how many events preceded this, and any refusal
	tagResponse = 6 // down: one query's answer, or its error
)

// MaxFrame bounds one record on the wire. It is the journal's own record ceiling, because the
// largest thing that crosses here is a journaled command, and a tenant merge carries a whole
// tenant snapshot inside one of those.
const MaxFrame = journal.MaxRecord

const frameHeader = 4

// record is every record's fields in one place; which of them a tag uses is in decodeRecord.
type record struct {
	tag     uint64
	hello   Hello
	seq     uint64 // command, event, ack
	id      uint64 // query, response
	kind    QueryKind
	payload []byte // command, query, event, response
	count   uint64 // ack: the events that preceded it
	err     error  // ack: the refusal; response: the failure
}

// frame builds one complete frame: four bytes of big endian length, then the body fn wrote. One
// slice, so a writer puts a record on the wire with one Write and no other writer's bytes can
// land between its header and its body.
func frame(fn func(e *wire.Encoder)) []byte {
	e := wire.Encoder{B: make([]byte, frameHeader, 64)}
	fn(&e)
	binary.BigEndian.PutUint32(e.B[:frameHeader], uint32(len(e.B)-frameHeader))
	return e.B
}

// readFrame reads one frame's body. It is the only place the socket is read, and it reads with
// io.ReadFull, so any chunking the transport produces (a byte at a time included) is fine.
func readFrame(r io.Reader) ([]byte, error) {
	var hdr [frameHeader]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return nil, err
	}
	n := binary.BigEndian.Uint32(hdr[:])
	if n == 0 || int64(n) > MaxFrame {
		return nil, fmt.Errorf("%w: frame length %d", ErrProtocol, n)
	}
	body := make([]byte, n)
	if _, err := io.ReadFull(r, body); err != nil {
		if err == io.EOF {
			err = io.ErrUnexpectedEOF
		}
		return nil, err
	}
	return body, nil
}

func helloFrame(h Hello) []byte {
	return frame(func(e *wire.Encoder) {
		e.Uint(tagHello)
		e.Str(magic)
		e.Uint(h.Protocol)
		e.Uint(uint64(h.Behaviour))
		e.Str(h.Role)
		e.Bool(h.Accepted)
		e.Str(h.Reason)
	})
}

func commandFrame(seq uint64, payload []byte) []byte {
	return frame(func(e *wire.Encoder) {
		e.Uint(tagCommand)
		e.Uint(seq)
		putBytes(e, payload)
	})
}

func queryFrame(id uint64, kind QueryKind, payload []byte) []byte {
	return frame(func(e *wire.Encoder) {
		e.Uint(tagQuery)
		e.Uint(id)
		e.Uint(uint64(kind))
		putBytes(e, payload)
	})
}

func eventFrame(seq uint64, payload []byte) []byte {
	return frame(func(e *wire.Encoder) {
		e.Uint(tagEvent)
		e.Uint(seq)
		putBytes(e, payload)
	})
}

func ackFrame(seq, count uint64, refusal error) []byte {
	return frame(func(e *wire.Encoder) {
		e.Uint(tagAck)
		e.Uint(seq)
		e.Uint(count)
		putError(e, refusal)
	})
}

func responseFrame(id uint64, payload []byte, failure error) []byte {
	return frame(func(e *wire.Encoder) {
		e.Uint(tagResponse)
		e.Uint(id)
		putBytes(e, payload)
		putError(e, failure)
	})
}

// decodeRecord reads one frame body back. Slice mode: the body is whole, so the format's own
// guards (a count larger than the bytes left, bytes left after the last field) apply to each
// record on its own.
func decodeRecord(body []byte) (record, error) {
	d := wire.Decoder{B: body}
	var r record
	r.tag = d.Uint()
	switch r.tag {
	case tagHello:
		if m := d.Str(); d.Err == nil && m != magic {
			return r, fmt.Errorf("%w: the peer is not a clobber boundary (%q)", ErrProtocol, m)
		}
		r.hello.Protocol = d.Uint()
		r.hello.Behaviour = uint32(d.Uint())
		r.hello.Role = d.Str()
		r.hello.Accepted = d.Bool()
		r.hello.Reason = d.Str()
	case tagCommand:
		r.seq = d.Uint()
		r.payload = takeBytes(&d)
	case tagQuery:
		r.id = d.Uint()
		r.kind = QueryKind(d.Uint())
		r.payload = takeBytes(&d)
	case tagEvent:
		r.seq = d.Uint()
		r.payload = takeBytes(&d)
	case tagAck:
		r.seq = d.Uint()
		r.count = d.Uint()
		r.err = takeError(&d)
	case tagResponse:
		r.id = d.Uint()
		r.payload = takeBytes(&d)
		r.err = takeError(&d)
	default:
		if d.Err != nil {
			return r, fmt.Errorf("%w: %v", ErrProtocol, d.Err)
		}
		return r, fmt.Errorf("%w: unknown record tag %d", ErrProtocol, r.tag)
	}
	if err := d.Done(); err != nil {
		return r, fmt.Errorf("%w: record %d: %v", ErrProtocol, r.tag, err)
	}
	return r, nil
}

// putBytes writes an opaque payload: its length, then the bytes as they are. A command or an
// event crosses in exactly the encoding its own codec produced.
func putBytes(e *wire.Encoder, b []byte) {
	e.Uint(uint64(len(b)))
	e.B = append(e.B, b...)
}

func takeBytes(d *wire.Decoder) []byte {
	n := d.Uint()
	if d.Err != nil {
		return nil
	}
	if n > uint64(len(d.B)) {
		d.Err = wire.ErrShort
		return nil
	}
	return d.Raw(int(n))
}

// The engine's sentinels: errors that are not refusals but signals the gateway matches with
// errors.Is, and that therefore have to come back as the very same values. Numbered forever,
// like tags.
const (
	sentinelNone           = 0
	sentinelIdemReplay     = 1 // engine.ErrIdemReplay: the events on the ack are the stored ones
	sentinelIdemReplayCold = 2 // engine.ErrIdemReplayCold: the stored events are past the hot window
)

func sentinelOf(err error) uint64 {
	switch {
	case stderrors.Is(err, engine.ErrIdemReplay):
		return sentinelIdemReplay
	case stderrors.Is(err, engine.ErrIdemReplayCold):
		return sentinelIdemReplayCold
	}
	return sentinelNone
}

// putError writes a refusal or a failure: present or not, then the three fields of
// errors.Error, which is the one error type that crosses package boundaries in Clobber, then
// which engine sentinel it is, if any. An error with no code and no sentinel (an internal
// fault) crosses with an empty code and its text, and comes back as the plain error it was, so
// the gateway still answers it as a 500.
func putError(e *wire.Encoder, err error) {
	e.Bool(err != nil)
	var code, message, param string
	if err != nil {
		var ce *errors.Error
		if stderrors.As(err, &ce) {
			code, message, param = string(ce.Code), ce.Message, ce.Param
		} else {
			message = err.Error()
		}
	}
	e.Str(code)
	e.Str(message)
	e.Str(param)
	e.Uint(sentinelOf(err))
}

func takeError(d *wire.Decoder) error {
	present := d.Bool()
	code := d.Str()
	message := d.Str()
	param := d.Str()
	sentinel := d.Uint()
	if d.Err != nil || !present {
		return nil
	}
	switch sentinel {
	case sentinelIdemReplay:
		return engine.ErrIdemReplay
	case sentinelIdemReplayCold:
		return engine.ErrIdemReplayCold
	}
	if code == "" {
		return stderrors.New(message)
	}
	return &errors.Error{Code: errors.Code(code), Message: message, Param: param}
}
