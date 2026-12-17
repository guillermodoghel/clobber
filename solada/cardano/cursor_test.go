package cardano

import (
	"strings"
	"testing"

	"github.com/clobberhq/clobber/solada"
)

func decodeState(t *testing.T, cur solada.Cursor) cursorState {
	t.Helper()
	s, err := decodeCursor(cur)
	if err != nil {
		t.Fatalf("decode cursor %q: %v", cur, err)
	}
	return s
}

func cursorPos(t *testing.T, cur solada.Cursor, addr string) position {
	t.Helper()
	s := decodeState(t, cur)
	p, ok := s.Addrs[addr]
	if !ok {
		t.Fatalf("cursor has no position for %s: %+v", addr, s.Addrs)
	}
	return p
}

func TestCursorRoundTrip(t *testing.T) {
	in := newCursorState()
	in.Addrs[addrA] = position{Height: 986}
	in.Addrs[addrB] = position{Height: 940, TxIndex: 4}

	enc, err := in.encode()
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	out := decodeState(t, enc)
	if len(out.Addrs) != 2 {
		t.Fatalf("decoded %d addresses, want 2", len(out.Addrs))
	}
	if got := out.Addrs[addrA]; got != (position{Height: 986}) {
		t.Fatalf("addrA position = %+v", got)
	}
	if got := out.Addrs[addrB]; got != (position{Height: 940, TxIndex: 4}) {
		t.Fatalf("addrB position = %+v", got)
	}

	// Re-encoding the decoded state gives the same bytes, so a caller diffing
	// stored cursors sees real progress and not encoding noise.
	again, err := out.encode()
	if err != nil {
		t.Fatalf("re-encode: %v", err)
	}
	if string(again) != string(enc) {
		t.Fatalf("cursor encoding is not stable:\n%s\n%s", enc, again)
	}
}

func TestCursorEmptyIsFresh(t *testing.T) {
	for _, cur := range []solada.Cursor{nil, {}, solada.Cursor("")} {
		s, err := decodeCursor(cur)
		if err != nil {
			t.Fatalf("decode empty cursor: %v", err)
		}
		if len(s.Addrs) != 0 {
			t.Fatalf("empty cursor decoded %d addresses", len(s.Addrs))
		}
		if s.Version != cursorVersion || s.Chain != cursorChain {
			t.Fatalf("empty cursor decoded as %+v", s)
		}
	}
}

// A cursor that cannot be trusted is rejected. Misreading one either rescans
// (harmless) or skips (a lost deposit), and there is no way to tell which.
func TestCursorRejectsWrongShape(t *testing.T) {
	cases := map[string]string{
		"garbage":       "not json at all",
		"wrong version": `{"v":99,"chain":"cardano","addrs":{}}`,
		"other chain":   `{"v":1,"chain":"solana","addrs":{}}`,
		"no chain":      `{"v":1,"addrs":{}}`,
		"wrong types":   `{"v":1,"chain":"cardano","addrs":{"a":"nope"}}`,
	}
	for name, raw := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := decodeCursor(solada.Cursor(raw)); err == nil {
				t.Fatalf("decoded %s without an error", raw)
			}
		})
	}
}

func TestCursorCarriesChainAndVersion(t *testing.T) {
	enc, err := newCursorState().encode()
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	s := string(enc)
	if !strings.Contains(s, `"chain":"cardano"`) || !strings.Contains(s, `"v":1`) {
		t.Fatalf("cursor is missing its provenance: %s", s)
	}
}

func TestPositionAtLeast(t *testing.T) {
	p := position{Height: 940, TxIndex: 3}
	cases := []struct {
		tx   AddressTx
		want bool
	}{
		{AddressTx{BlockHeight: 939, TxIndex: 99}, false},
		{AddressTx{BlockHeight: 940, TxIndex: 2}, false},
		{AddressTx{BlockHeight: 940, TxIndex: 3}, true},
		{AddressTx{BlockHeight: 940, TxIndex: 4}, true},
		{AddressTx{BlockHeight: 941, TxIndex: 0}, true},
	}
	for _, c := range cases {
		if got := p.atLeast(c.tx); got != c.want {
			t.Fatalf("position %+v atLeast %+v = %v, want %v", p, c.tx, got, c.want)
		}
	}
}
