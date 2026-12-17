package gateway

import (
	"net/http/httptest"
	"testing"

	"github.com/clobberhq/clobber/errors"
)

func TestParseLimit(t *testing.T) {
	cases := []struct {
		query string
		want  int
		fails bool
	}{
		{"", pageLimitDefault, false},
		{"limit=1", 1, false},
		{"limit=200", 200, false},
		{"limit=500", pageLimitMax, false}, // above the max clamps, per the contract's "max 200"
		{"limit=0", 0, true},
		{"limit=-3", 0, true},
		{"limit=ten", 0, true},
	}
	for _, c := range cases {
		r := httptest.NewRequest("GET", "/v1/markets?"+c.query, nil)
		got, err := parseLimit(r)
		if c.fails {
			if err == nil {
				t.Errorf("%q: no error, want invalid_request", c.query)
			} else if errors.CodeOf(err) != errors.CodeInvalidRequest {
				t.Errorf("%q: code %q, want invalid_request", c.query, errors.CodeOf(err))
			}
			continue
		}
		if err != nil || got != c.want {
			t.Errorf("%q: got %d err %v, want %d", c.query, got, err, c.want)
		}
	}
}

func TestCursorRoundTripAndRefusal(t *testing.T) {
	key := "WILL-IT-RAIN-BA"
	r := httptest.NewRequest("GET", "/v1/markets?cursor="+encodeCursor(key), nil)
	got, err := parseCursor(r)
	if err != nil || got != key {
		t.Fatalf("round trip: got %q err %v, want %q", got, err, key)
	}
	for _, bad := range []string{"nope", "cur_@@@", "MTQ4MjEx"} {
		r := httptest.NewRequest("GET", "/v1/markets?cursor="+bad, nil)
		if _, err := parseCursor(r); errors.CodeOf(err) != errors.CodeInvalidRequest {
			t.Errorf("cursor %q: err %v, want invalid_request", bad, err)
		}
	}
	if got, err := parseCursor(httptest.NewRequest("GET", "/v1/markets", nil)); err != nil || got != "" {
		t.Fatalf("absent cursor: got %q err %v, want empty", got, err)
	}
}

func TestPaginateWalksToExhaustionAndStaysStable(t *testing.T) {
	items := []string{"a", "b", "c", "d", "e", "f", "g"}
	keyOf := func(s string) string { return s }

	page1, next1 := paginate(items, keyOf, "", 3)
	if len(page1) != 3 || page1[0] != "a" || page1[2] != "c" || next1 == "" {
		t.Fatalf("page 1 = %v next %q", page1, next1)
	}

	// A row inserted before the cursor between pages must neither reappear nor shift the window:
	// that is the stability offsets could not give.
	grown := []string{"a", "aa", "b", "c", "d", "e", "f", "g"}
	cursorKey := "c" // what next1 wraps
	page2, next2 := paginate(grown, keyOf, cursorKey, 3)
	if len(page2) != 3 || page2[0] != "d" || page2[2] != "f" || next2 == "" {
		t.Fatalf("page 2 = %v next %q", page2, next2)
	}
	page3, next3 := paginate(grown, keyOf, "f", 3)
	if len(page3) != 1 || page3[0] != "g" || next3 != "" {
		t.Fatalf("page 3 = %v next %q, want [g] and no cursor", page3, next3)
	}

	// An exact boundary ends without a dangling cursor pointing at an empty page.
	_, next := paginate(items[:6], keyOf, "c", 3)
	if next != "" {
		t.Fatalf("exact boundary produced cursor %q, want none", next)
	}
}
