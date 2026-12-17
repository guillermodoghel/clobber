// Package itch replays one full exchange day, in the ITCH 5.0 wire format, through the engine.
//
// Why a real day when flow.go already generates market shaped traffic: the generator produces the
// shapes somebody thought to generate, and a day of a large US equities venue is hundreds of millions of messages of
// shapes nobody did. Two things make the data valuable beyond volume. First, ITCH order executed
// messages name the resting order that traded, so the exchange's own matching engine becomes an oracle:
// drive our engine to the same book, synthesize the invisible aggressor, and the engine must pick
// the same maker. Second, the displayed book that the add, cancel, delete and replace messages
// describe can be rebuilt by plain arithmetic with no matching at all, which gives an independent
// end of day reference to compare the engine's resting book against.
//
// The parser in this file knows only the wire format: two byte big endian length framing, then a
// message whose first byte is the type. It decodes the types the harness consumes and skips
// anything else by its framing length, counting rather than failing, because a feed format grows
// message types and a replay tool that dies on a new one is useless the day the format moves.
package itch

import (
	"bufio"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
)

// Msg is one decoded ITCH message. A single instance is reused for the whole stream: the file
// holds hundreds of millions of messages, so the parser must not allocate per message, and the
// fields a given type does not carry are simply zero.
type Msg struct {
	// Known is false for message types this parser does not decode. Only Type is valid then.
	Known bool
	Type  byte

	// The common header every ITCH 5.0 message carries.
	Locate    uint16
	Tracking  uint16
	Timestamp uint64 // nanoseconds since midnight

	OrderRef     uint64
	NewOrderRef  uint64
	Side         byte // 'B' or 'S'
	Shares       uint32
	Stock        [8]byte // space padded, as on the wire
	Price        uint32  // units of 1/10000 dollar
	MatchNumber  uint64
	Printable    byte
	ExecPrice    uint32
	EventCode    byte
	TradingState byte
	CrossShares  uint64
	CrossType    byte
}

// StockString returns the symbol with the trailing space padding removed. It allocates, so the
// hot path keeps the fixed array and only calls this when a symbol is first seen.
func (m *Msg) StockString() string {
	end := len(m.Stock)
	for end > 0 && m.Stock[end-1] == ' ' {
		end--
	}
	return string(m.Stock[:end])
}

// itchLen is the exact on wire length of each message type we decode, per the ITCH 5.0
// specification. Zero means the type is unknown to this parser and is skipped by framing length.
var itchLen = [256]uint8{
	'S': 12, // system event
	'R': 39, // stock directory
	'H': 25, // stock trading action
	'A': 36, // add order, no MPID
	'F': 40, // add order with MPID attribution
	'E': 31, // order executed
	'C': 36, // order executed with price
	'X': 23, // order cancel, partial
	'D': 19, // order delete
	'U': 35, // order replace
	'P': 44, // trade, non cross
	'Q': 40, // cross trade
	'B': 19, // broken trade
}

// Parser reads the length framed message stream. It buffers its input itself, because the loop
// does two small reads per message and an unbuffered gzip reader would pay a call per read.
type Parser struct {
	r    *bufio.Reader
	buf  []byte
	lenb [2]byte

	// Unknown counts messages of types this parser does not decode. Skipped, never fatal: the
	// count is what tells a reader of the report how much of the day the harness did not see.
	Unknown uint64
	// Malformed counts messages of a known type that arrived shorter than the specification
	// says. Also skipped and counted: one damaged frame should not throw away the day.
	Malformed uint64
}

// NewParser wraps a reader of raw (already decompressed) ITCH bytes.
func NewParser(r io.Reader) *Parser {
	return &Parser{r: bufio.NewReaderSize(r, 1<<20), buf: make([]byte, 64)}
}

// Next reads one message into m. It returns io.EOF at a clean end of stream; any other error
// means the stream broke mid frame, which is what a truncated download looks like.
func (p *Parser) Next(m *Msg) error {
	if _, err := io.ReadFull(p.r, p.lenb[:]); err != nil {
		if err == io.EOF {
			return io.EOF
		}
		return fmt.Errorf("itch: reading frame length: %w", err)
	}
	n := int(binary.BigEndian.Uint16(p.lenb[:]))
	if n == 0 {
		return errors.New("itch: zero length frame")
	}
	if cap(p.buf) < n {
		p.buf = make([]byte, n)
	}
	b := p.buf[:n]
	if _, err := io.ReadFull(p.r, b); err != nil {
		return fmt.Errorf("itch: message truncated mid frame: %w", err)
	}
	p.decode(b, m)
	return nil
}

func (p *Parser) decode(b []byte, m *Msg) {
	*m = Msg{Type: b[0]}
	want := int(itchLen[m.Type])
	if want == 0 {
		p.Unknown++
		return
	}
	if len(b) < want {
		p.Malformed++
		return
	}
	m.Known = true
	m.Locate = binary.BigEndian.Uint16(b[1:3])
	m.Tracking = binary.BigEndian.Uint16(b[3:5])
	// The timestamp is six bytes of nanoseconds since midnight: two high bytes, four low.
	m.Timestamp = uint64(binary.BigEndian.Uint16(b[5:7]))<<32 | uint64(binary.BigEndian.Uint32(b[7:11]))

	switch m.Type {
	case 'S':
		m.EventCode = b[11]
	case 'R':
		// The directory carries lot sizes, issue classification and more; the harness only
		// needs the symbol, so the rest is deliberately not decoded.
		copy(m.Stock[:], b[11:19])
	case 'H':
		copy(m.Stock[:], b[11:19])
		m.TradingState = b[19]
	case 'A', 'F':
		m.OrderRef = binary.BigEndian.Uint64(b[11:19])
		m.Side = b[19]
		m.Shares = binary.BigEndian.Uint32(b[20:24])
		copy(m.Stock[:], b[24:32])
		m.Price = binary.BigEndian.Uint32(b[32:36])
	case 'E':
		m.OrderRef = binary.BigEndian.Uint64(b[11:19])
		m.Shares = binary.BigEndian.Uint32(b[19:23])
		m.MatchNumber = binary.BigEndian.Uint64(b[23:31])
	case 'C':
		m.OrderRef = binary.BigEndian.Uint64(b[11:19])
		m.Shares = binary.BigEndian.Uint32(b[19:23])
		m.MatchNumber = binary.BigEndian.Uint64(b[23:31])
		m.Printable = b[31]
		m.ExecPrice = binary.BigEndian.Uint32(b[32:36])
	case 'X':
		m.OrderRef = binary.BigEndian.Uint64(b[11:19])
		m.Shares = binary.BigEndian.Uint32(b[19:23])
	case 'D':
		m.OrderRef = binary.BigEndian.Uint64(b[11:19])
	case 'U':
		m.OrderRef = binary.BigEndian.Uint64(b[11:19])
		m.NewOrderRef = binary.BigEndian.Uint64(b[19:27])
		m.Shares = binary.BigEndian.Uint32(b[27:31])
		m.Price = binary.BigEndian.Uint32(b[31:35])
	case 'P':
		m.OrderRef = binary.BigEndian.Uint64(b[11:19])
		m.Side = b[19]
		m.Shares = binary.BigEndian.Uint32(b[20:24])
		copy(m.Stock[:], b[24:32])
		m.Price = binary.BigEndian.Uint32(b[32:36])
		m.MatchNumber = binary.BigEndian.Uint64(b[36:44])
	case 'Q':
		m.CrossShares = binary.BigEndian.Uint64(b[11:19])
		copy(m.Stock[:], b[19:27])
		m.Price = binary.BigEndian.Uint32(b[27:31])
		m.MatchNumber = binary.BigEndian.Uint64(b[31:39])
		m.CrossType = b[39]
	case 'B':
		m.MatchNumber = binary.BigEndian.Uint64(b[11:19])
	}
}
