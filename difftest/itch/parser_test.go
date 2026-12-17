package itch

import (
	"bytes"
	"io"
	"testing"
)

// parseOne runs a single framed message through the parser.
func parseOne(t *testing.T, raw []byte) (*Parser, Msg) {
	t.Helper()
	var buf bytes.Buffer
	frame(&buf, raw)
	p := NewParser(&buf)
	var m Msg
	if err := p.Next(&m); err != nil {
		t.Fatalf("parse %q message: %v", raw[0], err)
	}
	return p, m
}

// checkHeader verifies the common fields every decoded message must carry.
func checkHeader(t *testing.T, m Msg, typ byte, locate uint16, ts uint64) {
	t.Helper()
	if !m.Known {
		t.Fatalf("%q message parsed as unknown", typ)
	}
	if m.Type != typ || m.Locate != locate || m.Timestamp != ts {
		t.Fatalf("%q header: got type %q locate %d ts %d, want %q %d %d",
			typ, m.Type, m.Locate, m.Timestamp, typ, locate, ts)
	}
}

// The timestamp below spans all six bytes, so an endianness or offset mistake cannot cancel out.
const ts6 = uint64(0x0102_0304_0506)

func TestParserSystemEvent(t *testing.T) {
	_, m := parseOne(t, msgS(1, ts6, 'Q'))
	checkHeader(t, m, 'S', 1, ts6)
	if m.EventCode != 'Q' {
		t.Errorf("event code: got %q", m.EventCode)
	}
}

func TestParserStockDirectory(t *testing.T) {
	_, m := parseOne(t, msgR(42, ts6, "AAPL"))
	checkHeader(t, m, 'R', 42, ts6)
	if got := m.StockString(); got != "AAPL" {
		t.Errorf("stock: got %q, want AAPL", got)
	}
}

func TestParserTradingAction(t *testing.T) {
	_, m := parseOne(t, msgH(42, ts6, "AAPL", 'H'))
	checkHeader(t, m, 'H', 42, ts6)
	if m.StockString() != "AAPL" || m.TradingState != 'H' {
		t.Errorf("got stock %q state %q", m.StockString(), m.TradingState)
	}
}

func TestParserAddOrder(t *testing.T) {
	_, m := parseOne(t, msgA(42, ts6, 12345678901234, 'B', 500, "AAPL", 1893400))
	checkHeader(t, m, 'A', 42, ts6)
	if m.OrderRef != 12345678901234 || m.Side != 'B' || m.Shares != 500 ||
		m.StockString() != "AAPL" || m.Price != 1893400 {
		t.Errorf("add fields: %+v", m)
	}
}

func TestParserAddOrderMPID(t *testing.T) {
	_, m := parseOne(t, msgF(42, ts6, 99, 'S', 200, "BRK A", 3400000))
	checkHeader(t, m, 'F', 42, ts6)
	if m.OrderRef != 99 || m.Side != 'S' || m.Shares != 200 ||
		m.StockString() != "BRK A" || m.Price != 3400000 {
		t.Errorf("add with MPID fields: %+v", m)
	}
}

func TestParserOrderExecuted(t *testing.T) {
	_, m := parseOne(t, msgE(42, ts6, 99, 150, 777))
	checkHeader(t, m, 'E', 42, ts6)
	if m.OrderRef != 99 || m.Shares != 150 || m.MatchNumber != 777 {
		t.Errorf("executed fields: %+v", m)
	}
}

func TestParserOrderExecutedWithPrice(t *testing.T) {
	_, m := parseOne(t, msgC(42, ts6, 99, 150, 777, 'N', 1890000))
	checkHeader(t, m, 'C', 42, ts6)
	if m.OrderRef != 99 || m.Shares != 150 || m.MatchNumber != 777 ||
		m.Printable != 'N' || m.ExecPrice != 1890000 {
		t.Errorf("executed with price fields: %+v", m)
	}
}

func TestParserOrderCancel(t *testing.T) {
	_, m := parseOne(t, msgX(42, ts6, 99, 25))
	checkHeader(t, m, 'X', 42, ts6)
	if m.OrderRef != 99 || m.Shares != 25 {
		t.Errorf("cancel fields: %+v", m)
	}
}

func TestParserOrderDelete(t *testing.T) {
	_, m := parseOne(t, msgD(42, ts6, 99))
	checkHeader(t, m, 'D', 42, ts6)
	if m.OrderRef != 99 {
		t.Errorf("delete fields: %+v", m)
	}
}

func TestParserOrderReplace(t *testing.T) {
	_, m := parseOne(t, msgU(42, ts6, 99, 100, 300, 1892000))
	checkHeader(t, m, 'U', 42, ts6)
	if m.OrderRef != 99 || m.NewOrderRef != 100 || m.Shares != 300 || m.Price != 1892000 {
		t.Errorf("replace fields: %+v", m)
	}
}

func TestParserTrade(t *testing.T) {
	_, m := parseOne(t, msgP(42, ts6, 0, 'B', 80, "AAPL", 1893400, 555))
	checkHeader(t, m, 'P', 42, ts6)
	if m.OrderRef != 0 || m.Side != 'B' || m.Shares != 80 ||
		m.StockString() != "AAPL" || m.Price != 1893400 || m.MatchNumber != 555 {
		t.Errorf("trade fields: %+v", m)
	}
}

func TestParserCrossTrade(t *testing.T) {
	_, m := parseOne(t, msgQ(42, ts6, 5_000_000_000, "AAPL", 1893400, 556, 'C'))
	checkHeader(t, m, 'Q', 42, ts6)
	if m.CrossShares != 5_000_000_000 || m.StockString() != "AAPL" ||
		m.Price != 1893400 || m.MatchNumber != 556 || m.CrossType != 'C' {
		t.Errorf("cross trade fields: %+v", m)
	}
}

func TestParserBrokenTrade(t *testing.T) {
	_, m := parseOne(t, msgB(42, ts6, 556))
	checkHeader(t, m, 'B', 42, ts6)
	if m.MatchNumber != 556 {
		t.Errorf("broken trade fields: %+v", m)
	}
}

func TestParserSkipsUnknownTypes(t *testing.T) {
	var buf bytes.Buffer
	frame(&buf,
		append(hdr('Z', 1, ts6), 0xDE, 0xAD),
		msgD(1, ts6, 7),
	)
	p := NewParser(&buf)
	var m Msg
	if err := p.Next(&m); err != nil {
		t.Fatalf("unknown type: %v", err)
	}
	if m.Known || m.Type != 'Z' {
		t.Errorf("unknown message: got known=%v type=%q", m.Known, m.Type)
	}
	if p.Unknown != 1 {
		t.Errorf("unknown count: got %d, want 1", p.Unknown)
	}
	// The stream continues past the unknown frame.
	if err := p.Next(&m); err != nil || !m.Known || m.Type != 'D' || m.OrderRef != 7 {
		t.Errorf("message after unknown: err=%v msg=%+v", err, m)
	}
}

func TestParserCountsShortKnownMessages(t *testing.T) {
	var buf bytes.Buffer
	frame(&buf, hdr('D', 1, ts6)) // a delete with no order reference field at all
	p := NewParser(&buf)
	var m Msg
	if err := p.Next(&m); err != nil {
		t.Fatalf("short message: %v", err)
	}
	if m.Known {
		t.Error("short message parsed as known")
	}
	if p.Malformed != 1 {
		t.Errorf("malformed count: got %d, want 1", p.Malformed)
	}
}

func TestParserReportsTruncation(t *testing.T) {
	var buf bytes.Buffer
	frame(&buf, msgD(1, ts6, 7))
	whole := buf.Bytes()
	p := NewParser(bytes.NewReader(whole[:len(whole)-3]))
	var m Msg
	err := p.Next(&m)
	if err == nil || err == io.EOF {
		t.Fatalf("truncated frame: got err=%v, want a mid frame error", err)
	}
}

func TestParserCleanEOF(t *testing.T) {
	p := NewParser(bytes.NewReader(nil))
	var m Msg
	if err := p.Next(&m); err != io.EOF {
		t.Fatalf("empty stream: got %v, want io.EOF", err)
	}
}
