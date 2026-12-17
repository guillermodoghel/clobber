package router

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

// The router's own routing: which of its two surfaces answers a request. CLO-117 is here, in four
// lines of wiring rather than in either handler. The feed's documented endpoint is the host root
// (docs/api-contract.md, "WS wss://feed.clobberhq.com"); the router mounted the feed at /v1/feed
// only, so when the tunnel moved both hostnames onto this listener every browser upgrade at "/"
// landed in the REST handler and came back 401 invalid_api_key. The public demo's book was dead
// for fifteen hours.

func stub(name string, seen *string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		*seen = name
		w.WriteHeader(http.StatusNoContent)
	}
}

func upgradeRequest(target string) *http.Request {
	r := httptest.NewRequest(http.MethodGet, target, nil)
	r.Header.Set("Upgrade", "websocket")
	r.Header.Set("Connection", "Upgrade")
	r.Header.Set("Sec-WebSocket-Version", "13")
	r.Header.Set("Sec-WebSocket-Key", "dGhlIHNhbXBsZSBub25jZQ==")
	return r
}

func TestMuxSendsAnUpgradeAtTheRootToTheFeed(t *testing.T) {
	var seen string
	mux := newMux(stub("feed", &seen), stub("rest", &seen), stub("healthz", &seen))

	cases := []struct {
		name   string
		req    *http.Request
		want   string
		status int
	}{
		{"upgrade at the root", upgradeRequest("/"), "feed", http.StatusNoContent},
		{"upgrade at the feed path", upgradeRequest("/v1/feed"), "feed", http.StatusNoContent},
		{"plain request at the root", httptest.NewRequest(http.MethodGet, "/", nil), "rest", http.StatusNoContent},
		{"a REST call", httptest.NewRequest(http.MethodPost, "/v1/orders", nil), "rest", http.StatusNoContent},
		{"health", httptest.NewRequest(http.MethodGet, "/healthz", nil), "healthz", http.StatusNoContent},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			seen = ""
			rec := httptest.NewRecorder()
			mux.ServeHTTP(rec, tc.req)
			if seen != tc.want {
				t.Errorf("%s %s reached %q, want %q", tc.req.Method, tc.req.URL.Path, seen, tc.want)
			}
			if rec.Code != tc.status {
				t.Errorf("status %d, want %d", rec.Code, tc.status)
			}
		})
	}
}

func TestIsWebSocketUpgradeReadsTheHeadersTheWayClientsSendThem(t *testing.T) {
	cases := []struct {
		name       string
		upgrade    string
		connection string
		want       bool
	}{
		{"the plain pair", "websocket", "Upgrade", true},
		// What a browser behind a proxy actually sends: a list, and any case.
		{"a connection list", "websocket", "keep-alive, Upgrade", true},
		{"lowercase", "WebSocket", "upgrade", true},
		{"spaces around the token", " websocket ", " keep-alive ,  upgrade ", true},
		{"no headers at all", "", "", false},
		{"connection without the token", "websocket", "keep-alive", false},
		// h2c and other upgrades are not the feed, and must not be handed to it.
		{"a different protocol", "h2c", "Upgrade", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodGet, "/", nil)
			if tc.upgrade != "" {
				r.Header.Set("Upgrade", tc.upgrade)
			}
			if tc.connection != "" {
				r.Header.Set("Connection", tc.connection)
			}
			if got := isWebSocketUpgrade(r); got != tc.want {
				t.Errorf("Upgrade %q Connection %q: got %v, want %v",
					tc.upgrade, tc.connection, got, tc.want)
			}
		})
	}
}
