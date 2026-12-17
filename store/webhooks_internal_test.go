package store

import (
	"errors"
	"net/url"
	"strings"
	"testing"
)

// sanitizeBody handles bytes we did not write: whatever a customer's server put on the wire ends
// up in a text column and then on a screen. Postgres text cannot hold a NUL at all, so this is
// not cosmetic, it is the difference between recording the answer and failing the UPDATE that
// records it.
func TestSanitizeBodyMakesSomebodyElsesBytesStorable(t *testing.T) {
	cases := []struct {
		name string
		in   []byte
		want string
	}{
		{"plain text survives", []byte(`{"error":"boom"}`), `{"error":"boom"}`},
		{"a NUL is dropped, not stored", []byte("ok\x00ay"), "okay"},
		{"newlines and tabs are text and stay", []byte("line\n\tindented"), "line\n\tindented"},
		{"other control characters go", []byte("bel\x07esc\x1b"), "belesc"},
		{"surrounding whitespace is trimmed", []byte("  \n 502 Bad Gateway \n\n"), "502 Bad Gateway"},
		{"an empty body is empty, not a quoted nothing", nil, ""},
		// The cap cuts at a byte count, so the last rune can arrive in pieces. A replacement
		// character in its place would be us inventing a character their server never sent.
		{"a rune cut in half is dropped whole", []byte("caf\xc3\xa9 \xe2\x98"), "café"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := sanitizeBody(c.in); got != c.want {
				t.Fatalf("sanitizeBody(%q) = %q, want %q", c.in, got, c.want)
			}
		})
	}
}

// errText is what a customer reads when nothing answered, so it says what failed and not where
// we sent it: http.Client wraps every failure in a *url.Error that quotes the whole request URL,
// path and query included, and the row already names the endpoint.
func TestErrTextDropsTheURLTheClientQuotesBack(t *testing.T) {
	wrapped := &url.Error{
		Op:  "Post",
		URL: "https://customer.test/hooks?token=secret",
		Err: errors.New("dial tcp 127.0.0.1:1: connect: connection refused"),
	}
	got := errText(wrapped)
	if got != "dial tcp 127.0.0.1:1: connect: connection refused" {
		t.Fatalf("errText reads %q", got)
	}
	if strings.Contains(got, "customer.test") {
		t.Fatalf("errText quoted the URL back: %q", got)
	}
	if got := errText(errors.New("something else")); got != "something else" {
		t.Fatalf("a plain error reads %q", got)
	}
}
