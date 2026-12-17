package wire

import (
	"math"
	"testing"
)

// These primitives had no test package of their own until 2026-08-03. They were covered
// transitively, through the journal's command records and the engine's snapshots and through the
// three fuzz targets that read both, which is real coverage of the paths those two callers happen
// to take. What it is not is coverage of the primitives at their edges: nothing anywhere drove a
// varint at math.MinInt64, and nothing asserted that two encodings of the same map come out byte
// identical, which is the property the whole determinism argument rests on.
//
// That matters more here than almost anywhere else in the repo, because of the failure mode
// docs/ARCHITECTURE.md names: "a field written one way and read back another produces a perfectly
// intact file that decodes into different money". A checksum does not catch that and neither does
// the snapshot's ledger hash, which notices only after the wrong state already exists.

// boundaries is every value where a varint changes length or a sign convention flips, plus the
// ordinary cases. A codec that is wrong is usually wrong exactly here.
var (
	uintBoundaries = []uint64{
		0, 1, 2,
		126, 127, 128, 129, // one byte to two
		16383, 16384, // two to three
		2097151, 2097152, // three to four
		math.MaxUint32 - 1, math.MaxUint32, math.MaxUint32 + 1,
		math.MaxInt64 - 1, math.MaxInt64, math.MaxInt64 + 1,
		math.MaxUint64 - 1, math.MaxUint64,
	}
	intBoundaries = []int64{
		0, 1, -1, 2, -2,
		63, 64, -64, -65, // zigzag's one byte edge
		8191, 8192, -8192, -8193,
		math.MaxInt32, math.MinInt32,
		math.MaxInt32 + 1, math.MinInt32 - 1,
		math.MaxInt64 - 1, math.MaxInt64,
		math.MinInt64 + 1, math.MinInt64, // the one that is not -MaxInt64
	}
)

func TestUintRoundTrip(t *testing.T) {
	for _, v := range uintBoundaries {
		var e Encoder
		e.Uint(v)
		d := Decoder{B: e.B}
		got := d.Uint()
		if err := d.Done(); err != nil {
			t.Fatalf("Uint(%d): %v", v, err)
		}
		if got != v {
			t.Fatalf("Uint(%d) round tripped to %d", v, got)
		}
	}
}

func TestIntRoundTrip(t *testing.T) {
	for _, v := range intBoundaries {
		var e Encoder
		e.Int(v)
		d := Decoder{B: e.B}
		got := d.Int()
		if err := d.Done(); err != nil {
			t.Fatalf("Int(%d): %v", v, err)
		}
		if got != v {
			t.Fatalf("Int(%d) round tripped to %d", v, got)
		}
	}
}

// math.MinInt64 is called out on its own because it is the value that breaks a codec written with
// negation in it: there is no positive int64 equal to -math.MinInt64, so any implementation that
// reaches for one wraps. Amounts are int64 minor units and a refund is a negative amount, so this
// is a value the ledger can actually produce.
func TestIntMinInt64SurvivesEncoding(t *testing.T) {
	var e Encoder
	e.Int(math.MinInt64)
	d := Decoder{B: e.B}
	if got := d.Int(); got != math.MinInt64 {
		t.Fatalf("MinInt64 round tripped to %d", got)
	}
	if err := d.Done(); err != nil {
		t.Fatal(err)
	}
}

func TestStrRoundTrip(t *testing.T) {
	cases := []string{
		"",
		"a",
		"ord_01HX2K3M4N5P6Q7R8S9T",
		"a string with spaces and, punctuation.",
		"\x00\x01\xff",             // not valid UTF-8, and must survive anyway
		"acción, año, ñandú",       // multi byte
		string(make([]byte, 1024)), // long enough to need a multi byte length prefix
	}
	for _, s := range cases {
		var e Encoder
		e.Str(s)
		d := Decoder{B: e.B}
		got := d.Str()
		if err := d.Done(); err != nil {
			t.Fatalf("Str(%q): %v", s, err)
		}
		if got != s {
			t.Fatalf("Str(%q) round tripped to %q", s, got)
		}
	}
}

func TestBoolRoundTrip(t *testing.T) {
	for _, v := range []bool{true, false} {
		var e Encoder
		e.Bool(v)
		d := Decoder{B: e.B}
		got := d.Bool()
		if err := d.Done(); err != nil {
			t.Fatalf("Bool(%v): %v", v, err)
		}
		if got != v {
			t.Fatalf("Bool(%v) round tripped to %v", v, got)
		}
	}
}

// The whole point of the optional encoding is telling "leave this alone" apart from "set it to
// zero". A codec that collapses those two is how a partial update silently resets a field, so nil
// and a pointer to zero are tested as different values rather than as one case.
func TestOptIntDistinguishesNilFromZero(t *testing.T) {
	zero := int64(0)
	for _, v := range []*int64{nil, &zero} {
		var e Encoder
		e.OptInt(v)
		d := Decoder{B: e.B}
		got := d.OptInt()
		if err := d.Done(); err != nil {
			t.Fatalf("OptInt(%v): %v", v, err)
		}
		switch {
		case v == nil && got != nil:
			t.Fatalf("OptInt(nil) round tripped to a pointer at %d", *got)
		case v != nil && got == nil:
			t.Fatal("OptInt(&0) round tripped to nil, so absent and zero are the same value")
		case v != nil && *got != *v:
			t.Fatalf("OptInt(%d) round tripped to %d", *v, *got)
		}
	}
}

func TestOptIntRoundTripsBoundaries(t *testing.T) {
	for _, v := range intBoundaries {
		v := v
		var e Encoder
		e.OptInt(&v)
		d := Decoder{B: e.B}
		got := d.OptInt()
		if err := d.Done(); err != nil {
			t.Fatalf("OptInt(%d): %v", v, err)
		}
		if got == nil || *got != v {
			t.Fatalf("OptInt(%d) round tripped to %v", v, got)
		}
	}
}

func TestOptInt32RoundTrip(t *testing.T) {
	zero := int32(0)
	var e Encoder
	e.OptInt32(nil)
	e.OptInt32(&zero)
	for _, v := range []int32{1, -1, math.MaxInt32, math.MinInt32} {
		v := v
		e.OptInt32(&v)
	}

	d := Decoder{B: e.B}
	if got := d.OptInt32(); got != nil {
		t.Fatalf("OptInt32(nil) round tripped to %d", *got)
	}
	if got := d.OptInt32(); got == nil || *got != 0 {
		t.Fatalf("OptInt32(&0) round tripped to %v", got)
	}
	for _, want := range []int32{1, -1, math.MaxInt32, math.MinInt32} {
		if got := d.OptInt32(); got == nil || *got != want {
			t.Fatalf("OptInt32(%d) round tripped to %v", want, got)
		}
	}
	if err := d.Done(); err != nil {
		t.Fatal(err)
	}
}

// A value that does not fit an int32 is refused rather than silently truncated. It cannot come out
// of this Encoder, which only ever widens an int32, so it means the bytes were produced by
// something else: a corrupt file that happened to pass its checksum, or a future format read by an
// older binary. Truncating would turn either into a plausible wrong fee, which is the failure this
// package exists to make impossible. Byte() has always refused out of range values for the same
// reason, and this makes the two consistent.
func TestOptInt32RefusesAValueTooLargeForInt32(t *testing.T) {
	for _, v := range []int64{math.MaxInt32 + 1, math.MinInt32 - 1, math.MaxInt64, math.MinInt64} {
		var e Encoder
		e.Bool(true) // present
		e.Int(v)     // but too wide for the field it claims to be

		d := Decoder{B: e.B}
		d.OptInt32()
		if d.Err != ErrRange {
			t.Fatalf("OptInt32 read %d without complaining, err = %v", v, d.Err)
		}
	}
}

func TestStrMapRoundTrip(t *testing.T) {
	cases := []map[string]string{
		nil,
		{},
		{"": ""},
		{"category": "sports", "league": "nfl", "season": "2026"},
	}
	for _, m := range cases {
		var e Encoder
		e.StrMap(m)
		d := Decoder{B: e.B}
		got := d.StrMap()
		if err := d.Done(); err != nil {
			t.Fatalf("StrMap(%v): %v", m, err)
		}
		if len(got) != len(m) {
			t.Fatalf("StrMap(%v) round tripped to %v", m, got)
		}
		for k, v := range m {
			if got[k] != v {
				t.Fatalf("StrMap(%v) round tripped to %v", m, got)
			}
		}
	}
}

// The canonical encoding property, which is the one this package owes the rest of the system. Go
// randomises map iteration on purpose, so a codec that wrote keys in range order would produce a
// different snapshot every time it ran and the state hash would be worthless: a standby could not
// prove it matches its primary, and a migration could not prove the target is the source.
//
// Encoding the same map many times and requiring one distinct result is the direct test of that.
func TestStrMapEncodesCanonically(t *testing.T) {
	m := map[string]string{
		"zeta": "1", "alpha": "2", "mu": "3", "beta": "4",
		"omega": "5", "kappa": "6", "delta": "7", "sigma": "8",
	}
	var first []byte
	for i := 0; i < 200; i++ {
		var e Encoder
		e.StrMap(m)
		if i == 0 {
			first = e.B
			continue
		}
		if string(e.B) != string(first) {
			t.Fatalf("two encodings of the same map differ:\n %x\n %x", first, e.B)
		}
	}

	// And a map built in a different insertion order is the same value, so it has to encode the
	// same way too. Insertion order is not part of a map's identity and must not reach the bytes.
	reordered := make(map[string]string, len(m))
	keys := []string{"sigma", "delta", "kappa", "omega", "beta", "mu", "alpha", "zeta"}
	for _, k := range keys {
		reordered[k] = m[k]
	}
	var e Encoder
	e.StrMap(reordered)
	if string(e.B) != string(first) {
		t.Fatalf("insertion order reached the encoding:\n %x\n %x", first, e.B)
	}
}

// Every prefix of a valid encoding is what a torn write at the tail of a journal segment looks
// like, and it is read on exactly the path where a cell is already coming back from a crash. It
// has to be an error, never a panic and never a plausible value.
func TestEveryTruncationIsAnError(t *testing.T) {
	one := int64(-4242)
	full := func() []byte {
		var e Encoder
		e.Uint(math.MaxUint64)
		e.Int(math.MinInt64)
		e.Str("ord_01HX2K3M4N5P6Q7R8S9T")
		e.Bool(true)
		e.OptInt(&one)
		e.OptInt32(nil)
		e.StrMap(map[string]string{"a": "1", "b": "2"})
		return e.B
	}()

	read := func(d *Decoder) {
		d.Uint()
		d.Int()
		d.Str()
		d.Bool()
		d.OptInt()
		d.OptInt32()
		d.StrMap()
	}

	// The whole thing decodes, which is what makes the truncations below meaningful.
	d := Decoder{B: full}
	read(&d)
	if err := d.Done(); err != nil {
		t.Fatalf("the untruncated encoding failed: %v", err)
	}

	for n := 0; n < len(full); n++ {
		n := n
		func() {
			defer func() {
				if r := recover(); r != nil {
					t.Fatalf("truncating to %d of %d bytes panicked: %v", n, len(full), r)
				}
			}()
			d := Decoder{B: full[:n]}
			read(&d)
			if err := d.Done(); err == nil {
				t.Fatalf("truncating to %d of %d bytes decoded cleanly", n, len(full))
			}
		}()
	}
}

// Trailing bytes mean the reader and the writer disagree about the format. That is exactly the
// shape of the bug this package's doc comment warns about, so it is an error rather than something
// to ignore.
func TestDoneRefusesTrailingBytes(t *testing.T) {
	var e Encoder
	e.Uint(7)
	e.B = append(e.B, 0x00)

	d := Decoder{B: e.B}
	d.Uint()
	if err := d.Done(); err == nil {
		t.Fatal("a trailing byte decoded cleanly")
	}
}

func TestByteRefusesOutOfRange(t *testing.T) {
	for _, v := range []uint64{math.MaxUint8 + 1, math.MaxUint16, math.MaxUint64} {
		var e Encoder
		e.Uint(v)
		d := Decoder{B: e.B}
		d.Byte()
		if d.Err != ErrRange {
			t.Fatalf("Byte() read %d, err = %v", v, d.Err)
		}
	}
	// And accepts the whole range that does fit, including both ends.
	for _, v := range []uint64{0, 1, math.MaxUint8} {
		var e Encoder
		e.Uint(v)
		d := Decoder{B: e.B}
		if got := d.Byte(); uint64(got) != v || d.Err != nil {
			t.Fatalf("Byte() turned %d into %d, err = %v", v, got, d.Err)
		}
	}
}

// Count is the guard that turned a hang into an error when the snapshot reader was fuzzed. A count
// larger than the bytes left cannot be real, because every element costs at least one byte, and
// handing it to make() is how a few bytes of corruption become a gigabyte of allocation.
func TestCountRefusesMoreElementsThanBytes(t *testing.T) {
	var e Encoder
	e.Uint(1 << 40)

	d := Decoder{B: e.B}
	if got := d.Count(); got != 0 || d.Err != ErrShort {
		t.Fatalf("Count() accepted %d elements from %d bytes, err = %v", got, len(e.B), d.Err)
	}
}

// A decoder that has already failed stays failed and keeps returning zero values, so a caller can
// check once at the end instead of after every field. If the first error did not stick, every
// decode site in the journal and the snapshot would need its own check and one of them would
// eventually be missing.
func TestTheFirstErrorSticks(t *testing.T) {
	d := Decoder{B: nil}
	d.Uint()
	if d.Err == nil {
		t.Fatal("reading from an empty decoder succeeded")
	}
	first := d.Err

	var e Encoder
	e.Str("this would decode fine on its own")
	d.B = e.B
	if got := d.Str(); got != "" {
		t.Fatalf("a failed decoder returned %q", got)
	}
	if d.Err != first {
		t.Fatalf("the first error was replaced: %v then %v", first, d.Err)
	}
}

// The round trip as a property rather than as a table: whatever the fuzzer builds, encoding it and
// decoding it has to give it back. Cheap to run and it explores lengths and byte patterns no hand
// written case would think of.
func FuzzRoundTrip(f *testing.F) {
	f.Add(uint64(0), int64(0), "", true, uint64(0))
	f.Add(uint64(math.MaxUint64), int64(math.MinInt64), "ord_1", false, uint64(127))
	f.Add(uint64(128), int64(-1), "\x00\xff", true, uint64(16384))

	f.Fuzz(func(t *testing.T, u uint64, i int64, s string, b bool, k uint64) {
		var e Encoder
		e.Uint(u)
		e.Int(i)
		e.Str(s)
		e.Bool(b)
		e.OptInt(&i)
		e.StrMap(map[string]string{s: s, "k": s})
		e.Uint(k)

		d := Decoder{B: e.B}
		if got := d.Uint(); got != u {
			t.Fatalf("Uint: %d became %d", u, got)
		}
		if got := d.Int(); got != i {
			t.Fatalf("Int: %d became %d", i, got)
		}
		if got := d.Str(); got != s {
			t.Fatalf("Str: %q became %q", s, got)
		}
		if got := d.Bool(); got != b {
			t.Fatalf("Bool: %v became %v", b, got)
		}
		if got := d.OptInt(); got == nil || *got != i {
			t.Fatalf("OptInt: %d became %v", i, got)
		}
		m := d.StrMap()
		if m[s] != s || m["k"] != s {
			t.Fatalf("StrMap: %q became %v", s, m)
		}
		if got := d.Uint(); got != k {
			t.Fatalf("Uint: %d became %d", k, got)
		}
		if err := d.Done(); err != nil {
			t.Fatalf("Done: %v", err)
		}
	})
}
