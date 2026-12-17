package itch

// Hand built binary fixtures. Every message is constructed byte by byte against the ITCH 5.0
// field layouts, which is the point: the parser is tested against the specification, not against
// itself.

import (
	"bytes"
	"encoding/binary"
)

func hdr(t byte, locate uint16, ts uint64) []byte {
	b := make([]byte, 0, 48)
	b = append(b, t)
	b = binary.BigEndian.AppendUint16(b, locate)
	b = binary.BigEndian.AppendUint16(b, 0) // tracking number, unused by the harness
	b = append(b, byte(ts>>40), byte(ts>>32), byte(ts>>24), byte(ts>>16), byte(ts>>8), byte(ts))
	return b
}

// stock8 space pads a symbol to the eight byte field the wire uses.
func stock8(s string) []byte {
	b := []byte(s)
	for len(b) < 8 {
		b = append(b, ' ')
	}
	return b[:8]
}

func msgS(locate uint16, ts uint64, code byte) []byte {
	return append(hdr('S', locate, ts), code)
}

func msgR(locate uint16, ts uint64, stock string) []byte {
	b := append(hdr('R', locate, ts), stock8(stock)...)
	b = append(b, 'Q', 'N')                   // market category, financial status
	b = binary.BigEndian.AppendUint32(b, 100) // round lot size
	b = append(b, 'N', 'C')                   // round lots only, issue classification
	b = append(b, 'C', ' ')                   // issue subtype
	b = append(b, 'P', 'N', 'N', '1', 'N')    // authenticity through ETP flag
	b = binary.BigEndian.AppendUint32(b, 0)   // ETP leverage factor
	return append(b, 'N')                     // inverse indicator
}

func msgH(locate uint16, ts uint64, stock string, state byte) []byte {
	b := append(hdr('H', locate, ts), stock8(stock)...)
	b = append(b, state, ' ')            // trading state, reserved
	return append(b, ' ', ' ', ' ', ' ') // reason
}

func msgA(locate uint16, ts, ref uint64, side byte, shares uint32, stock string, price uint32) []byte {
	b := hdr('A', locate, ts)
	b = binary.BigEndian.AppendUint64(b, ref)
	b = append(b, side)
	b = binary.BigEndian.AppendUint32(b, shares)
	b = append(b, stock8(stock)...)
	return binary.BigEndian.AppendUint32(b, price)
}

func msgF(locate uint16, ts, ref uint64, side byte, shares uint32, stock string, price uint32) []byte {
	b := msgA(locate, ts, ref, side, shares, stock, price)
	b[0] = 'F'
	return append(b, 'M', 'P', 'I', 'D') // attribution
}

func msgE(locate uint16, ts, ref uint64, shares uint32, match uint64) []byte {
	b := hdr('E', locate, ts)
	b = binary.BigEndian.AppendUint64(b, ref)
	b = binary.BigEndian.AppendUint32(b, shares)
	return binary.BigEndian.AppendUint64(b, match)
}

func msgC(locate uint16, ts, ref uint64, shares uint32, match uint64, printable byte, execPrice uint32) []byte {
	b := msgE(locate, ts, ref, shares, match)
	b[0] = 'C'
	b = append(b, printable)
	return binary.BigEndian.AppendUint32(b, execPrice)
}

func msgX(locate uint16, ts, ref uint64, shares uint32) []byte {
	b := hdr('X', locate, ts)
	b = binary.BigEndian.AppendUint64(b, ref)
	return binary.BigEndian.AppendUint32(b, shares)
}

func msgD(locate uint16, ts, ref uint64) []byte {
	return binary.BigEndian.AppendUint64(hdr('D', locate, ts), ref)
}

func msgU(locate uint16, ts, oldRef, newRef uint64, shares uint32, price uint32) []byte {
	b := hdr('U', locate, ts)
	b = binary.BigEndian.AppendUint64(b, oldRef)
	b = binary.BigEndian.AppendUint64(b, newRef)
	b = binary.BigEndian.AppendUint32(b, shares)
	return binary.BigEndian.AppendUint32(b, price)
}

func msgP(locate uint16, ts, ref uint64, side byte, shares uint32, stock string, price uint32, match uint64) []byte {
	b := hdr('P', locate, ts)
	b = binary.BigEndian.AppendUint64(b, ref)
	b = append(b, side)
	b = binary.BigEndian.AppendUint32(b, shares)
	b = append(b, stock8(stock)...)
	b = binary.BigEndian.AppendUint32(b, price)
	return binary.BigEndian.AppendUint64(b, match)
}

func msgQ(locate uint16, ts, crossShares uint64, stock string, price uint32, match uint64, crossType byte) []byte {
	b := hdr('Q', locate, ts)
	b = binary.BigEndian.AppendUint64(b, crossShares)
	b = append(b, stock8(stock)...)
	b = binary.BigEndian.AppendUint32(b, price)
	b = binary.BigEndian.AppendUint64(b, match)
	return append(b, crossType)
}

func msgB(locate uint16, ts, match uint64) []byte {
	return binary.BigEndian.AppendUint64(hdr('B', locate, ts), match)
}

// frame writes messages in the wire framing: two byte big endian length, then the message.
func frame(w *bytes.Buffer, msgs ...[]byte) {
	for _, m := range msgs {
		var l [2]byte
		binary.BigEndian.PutUint16(l[:], uint16(len(m)))
		w.Write(l[:])
		w.Write(m)
	}
}

// scriptedDay is the tiny day the translator and reference book tests replay. Three symbols:
//
//   - TST exercises the happy paths: adds on both sides, one execution the oracle must match,
//     a partial cancel (the X approximation), a replace and a delete.
//   - MIS sets up an oracle mismatch on purpose: ITCH executes the worse of two bids, so the
//     engine's price priority must pick the other one and the harness must call it wrong maker.
//   - CEX exercises the C approximation: an execution at a non displayed price reduces the
//     displayed shares without matching.
//
// The three adds of TST share one ITCH second so the peak rate tracker has something to find.
func scriptedDay() *bytes.Buffer {
	var day bytes.Buffer
	sec := uint64(1_000_000_000)
	frame(&day,
		msgS(0, 1*sec, 'O'),
		msgR(7, 2*sec, "TST"),
		msgR(8, 3*sec, "MIS"),
		msgR(9, 4*sec, "CEX"),

		msgA(7, 100*sec, 1, 'B', 100, "TST", 500000),
		msgF(7, 100*sec+1, 2, 'S', 50, "TST", 510000),
		msgA(7, 100*sec+2, 3, 'B', 30, "TST", 495000),
		msgE(7, 101*sec, 1, 40, 900),
		msgX(7, 102*sec, 3, 10),
		msgU(7, 103*sec, 2, 4, 60, 505000),
		msgA(7, 104*sec, 5, 'S', 10, "TST", 520000),
		msgD(7, 105*sec, 5),
		msgH(7, 106*sec, "TST", 'T'),
		msgP(7, 107*sec, 0, 'B', 25, "TST", 500100, 901),
		msgQ(7, 108*sec, 1000, "TST", 500000, 902, 'O'),
		msgB(7, 109*sec, 902),

		msgA(8, 110*sec, 10, 'B', 100, "MIS", 510000),
		msgA(8, 111*sec, 11, 'B', 100, "MIS", 500000),
		msgE(8, 112*sec, 11, 50, 903),

		msgA(9, 113*sec, 20, 'B', 100, "CEX", 400000),
		msgC(9, 114*sec, 20, 25, 904, 'Y', 399000),
	)
	// One message of a type this harness does not decode, to prove unknown types are skipped by
	// length and counted rather than derailing the stream.
	frame(&day, append(hdr('Z', 7, 115*sec), 1, 2, 3, 4))
	return &day
}
