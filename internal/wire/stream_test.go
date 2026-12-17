package wire

import (
	"bytes"
	"hash/crc32"
	"io"
	"testing"
)

// A reader that returns one byte per call: the worst legal io.Reader. If the stream decoder
// works against this, it works against any chunking a file or socket produces.
type oneByte struct {
	data []byte
	off  int
}

func (r *oneByte) Read(p []byte) (int, error) {
	if r.off >= len(r.data) {
		return 0, io.EOF
	}
	p[0] = r.data[r.off]
	r.off++
	return 1, nil
}

func encodeSample() []byte {
	e := Encoder{}
	e.Uint(42)
	e.Int(-7)
	e.Str("hello")
	e.Bool(true)
	e.Bool(false)
	e.Uint(uint64(3))
	e.Str(string(bytes.Repeat([]byte{0xEE}, 3*streamWindow))) // longer than the window
	e.StrMap(map[string]string{"b": "2", "a": "1"})
	return e.B
}

// The two modes must read identical values from identical bytes, whatever the read chunking.
func TestStreamDecoderMatchesSliceDecoder(t *testing.T) {
	raw := encodeSample()

	check := func(t *testing.T, d *Decoder) {
		t.Helper()
		if v := d.Uint(); v != 42 {
			t.Errorf("Uint = %d", v)
		}
		if v := d.Int(); v != -7 {
			t.Errorf("Int = %d", v)
		}
		if v := d.Str(); v != "hello" {
			t.Errorf("Str = %q", v)
		}
		if !d.Bool() || d.Bool() {
			t.Error("Bool pair came back wrong")
		}
		if v := d.Count(); v != 3 {
			t.Errorf("Count = %d", v)
		}
		if v := d.Str(); len(v) != 3*streamWindow {
			t.Errorf("long Str = %d bytes, want %d", len(v), 3*streamWindow)
		}
		m := d.StrMap()
		if m["a"] != "1" || m["b"] != "2" || len(m) != 2 {
			t.Errorf("StrMap = %v", m)
		}
		if err := d.Done(); err != nil {
			t.Errorf("Done: %v", err)
		}
	}

	t.Run("slice", func(t *testing.T) { check(t, &Decoder{B: raw}) })
	t.Run("stream", func(t *testing.T) { check(t, NewStreamDecoder(bytes.NewReader(raw))) })
	t.Run("stream one byte at a time", func(t *testing.T) {
		check(t, NewStreamDecoder(&oneByte{data: raw}))
	})
}

// Truncated input has to fail with ErrShort in stream mode exactly as it does in slice mode,
// never hang, and never allocate what the corrupt length claims.
func TestStreamDecoderTruncation(t *testing.T) {
	raw := encodeSample()
	for _, cut := range []int{0, 1, 5, len(raw) / 2, len(raw) - 1} {
		d := NewStreamDecoder(bytes.NewReader(raw[:cut]))
		for i := 0; i < 32 && d.Err == nil; i++ {
			d.Str()
		}
		if d.Err == nil {
			t.Errorf("cut at %d: the decoder read values past the end", cut)
		}
	}

	// A length prefix claiming a huge string with two bytes behind it: the failure must arrive
	// without the allocation.
	e := Encoder{}
	e.Uint(1 << 40)
	e.B = append(e.B, 0xAA, 0xBB)
	d := NewStreamDecoder(bytes.NewReader(e.B))
	if d.Str(); d.Err == nil {
		t.Error("a huge claimed length decoded without complaint")
	}
}

// Capture must return exactly the consumed span, in both modes, across window refills.
func TestDecoderCapture(t *testing.T) {
	e := Encoder{}
	e.Uint(9)
	mark := len(e.B)
	e.Str(string(bytes.Repeat([]byte{0x11}, streamWindow))) // crosses a refill
	e.Int(-5)
	span := append([]byte(nil), e.B[mark:]...)
	e.Str("after")

	for name, d := range map[string]*Decoder{
		"slice":  {B: e.B},
		"stream": NewStreamDecoder(&oneByte{data: e.B}),
	} {
		t.Run(name, func(t *testing.T) {
			d.Uint()
			d.BeginCapture()
			d.Str()
			d.Int()
			got := d.EndCapture()
			if !bytes.Equal(got, span) {
				t.Errorf("captured %d bytes, want %d", len(got), len(span))
			}
			if v := d.Str(); v != "after" {
				t.Errorf("decoding after capture read %q", v)
			}
		})
	}
}

// The running CRC over consumed bytes must equal the CRC of those bytes, stop exactly where
// EndCRC is called, and survive window refills.
func TestStreamDecoderCRC(t *testing.T) {
	table := crc32.MakeTable(crc32.Castagnoli)
	e := Encoder{}
	e.Uint(7)
	e.Str(string(bytes.Repeat([]byte{0x22}, 2*streamWindow)))
	body := append([]byte(nil), e.B...)
	e.Str("trailer")

	d := NewStreamDecoder(&oneByte{data: e.B})
	d.BeginCRC(table)
	d.Uint()
	d.Str()
	if got, want := d.EndCRC(), crc32.Checksum(body, table); got != want {
		t.Errorf("running CRC = %08x, want %08x", got, want)
	}
	// What follows EndCRC is readable and does not disturb the reported sum.
	if v := d.Str(); v != "trailer" {
		t.Errorf("post-CRC read = %q", v)
	}
	if err := d.Done(); err != nil {
		t.Errorf("Done: %v", err)
	}
}
