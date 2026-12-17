package main

import (
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"
)

// The listener half of CLO-156: under systemd socket activation the router serves a socket it
// did not open, so that a restart of the unit costs the queued connections latency instead of a
// refused connect. Nothing here starts systemd; what is testable in process is the two answers
// routerListener can give and the round trip through net.FileListener that the activated one is.

// A descriptor that is already a listening socket, handed over, serves the same address. This is
// exactly the shape systemd passes on fd 3, produced here by a listener this test opened itself.
func TestListenerFromFileServesTheSocketItWasGiven(t *testing.T) {
	t.Parallel()

	first, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("opening the socket to hand over: %v", err)
	}
	defer first.Close()
	addr := first.Addr().String()

	// TCPListener.File returns a DUP of the descriptor, which is what makes it safe to keep
	// serving through `first` (or, on the box, through systemd) after handing it over.
	f, err := first.(*net.TCPListener).File()
	if err != nil {
		t.Fatalf("taking the descriptor: %v", err)
	}
	inherited, err := listenerFromFile(f)
	if err != nil {
		t.Fatalf("listenerFromFile: %v", err)
	}
	defer inherited.Close()

	if got := inherited.Addr().String(); got != addr {
		t.Fatalf("the inherited listener answers on %s, want the socket's own %s", got, addr)
	}

	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintln(w, "ok")
	})}
	go srv.Serve(inherited)
	defer srv.Close()

	body, code := get(t, "http://"+addr+"/healthz")
	if code != http.StatusOK || strings.TrimSpace(body) != "ok" {
		t.Fatalf("the inherited socket answered %d %q, want 200 ok", code, body)
	}
}

// No LISTEN_FDS is the laptop, the tests and clobberd -all-in-one: bind the flag, and say so
// without the systemd note.
func TestRouterListenerWithoutSystemdBindsTheFlag(t *testing.T) {
	t.Parallel()

	empty := func(string) string { return "" }
	listeners, where, err := routerListeners("127.0.0.1:0", empty, os.Getpid())
	if err != nil {
		t.Fatalf("routerListeners: %v", err)
	}
	if len(listeners) != 1 {
		t.Fatalf("routerListeners returned %d listeners, want 1", len(listeners))
	}
	ln := listeners[0]
	defer ln.Close()

	if where != "127.0.0.1:0" {
		t.Fatalf("the start line says %q, want the -listen flag verbatim", where)
	}
	if strings.Contains(where, "systemd") {
		t.Fatalf("the start line claims a systemd socket it did not get: %q", where)
	}
	if _, err := net.DialTimeout("tcp", ln.Addr().String(), 2*time.Second); err != nil {
		t.Fatalf("dialling the listener it bound: %v", err)
	}
}

// listenFDs is sd_listen_fds(3) reduced to a count. The cases that matter are the ones that
// decide whether fd 3 is a socket at all: variables inherited by a CHILD of an activated service
// name the parent in LISTEN_PID and carry no descriptors. Since CLO-158 a unit with two
// ListenStream lines is honoured, not refused: the router takes every inherited socket.
func TestListenFDsCountsOnlyThisProcessActivation(t *testing.T) {
	t.Parallel()

	const pid = 4242
	env := func(pairs map[string]string) func(string) string {
		return func(k string) string { return pairs[k] }
	}
	cases := []struct {
		name    string
		vars    map[string]string
		want    int
		wantErr bool
	}{
		{name: "nothing set", vars: map[string]string{}, want: 0},
		{name: "activated", vars: map[string]string{"LISTEN_FDS": "1", "LISTEN_PID": "4242"}, want: 1},
		{name: "no LISTEN_PID at all", vars: map[string]string{"LISTEN_FDS": "1"}, want: 1},
		{name: "inherited by a child", vars: map[string]string{"LISTEN_FDS": "1", "LISTEN_PID": "17"}, want: 0},
		{name: "two sockets", vars: map[string]string{"LISTEN_FDS": "2", "LISTEN_PID": "4242"}, want: 2},
		{name: "not a number", vars: map[string]string{"LISTEN_FDS": "yes", "LISTEN_PID": "4242"}, wantErr: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			n, err := listenFDs(env(tc.vars), pid)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("listenFDs answered %d and no error, want an error", n)
				}
				return
			}
			if err != nil {
				t.Fatalf("listenFDs: %v", err)
			}
			if n != tc.want {
				t.Fatalf("listenFDs answered %d, want %d", n, tc.want)
			}
		})
	}
}

// CLO-158: two inherited sockets (the deploy-safe load campaign's private IP alongside the
// tunnel's loopback address) are both taken and both serve the same mux. listenersFromFiles is
// what routerListeners calls once it has turned LISTEN_FDS into a slice of *os.File at fd 3, 4,
// ...; this test exercises it directly with real files instead of needing fd 3 itself to be
// free in the test process.
func TestListenersFromFilesServeTheSameMuxOnBoth(t *testing.T) {
	t.Parallel()

	first, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("opening the first socket to hand over: %v", err)
	}
	defer first.Close()
	second, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("opening the second socket to hand over: %v", err)
	}
	defer second.Close()

	firstFile, err := first.(*net.TCPListener).File()
	if err != nil {
		t.Fatalf("taking the first descriptor: %v", err)
	}
	secondFile, err := second.(*net.TCPListener).File()
	if err != nil {
		t.Fatalf("taking the second descriptor: %v", err)
	}

	listeners, err := listenersFromFiles([]*os.File{firstFile, secondFile})
	if err != nil {
		t.Fatalf("listenersFromFiles: %v", err)
	}
	if len(listeners) != 2 {
		t.Fatalf("listenersFromFiles returned %d listeners, want 2", len(listeners))
	}
	for _, ln := range listeners {
		defer ln.Close()
	}
	if got := listeners[0].Addr().String(); got != first.Addr().String() {
		t.Fatalf("the first listener answers on %s, want the first socket's own %s", got, first.Addr().String())
	}
	if got := listeners[1].Addr().String(); got != second.Addr().String() {
		t.Fatalf("the second listener answers on %s, want the second socket's own %s", got, second.Addr().String())
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) { fmt.Fprintln(w, "ok") })
	srv := &http.Server{Handler: mux}
	for _, ln := range listeners {
		go srv.Serve(ln)
	}
	defer srv.Close()

	for _, ln := range listeners {
		body, code := get(t, "http://"+ln.Addr().String()+"/healthz")
		if code != http.StatusOK || strings.TrimSpace(body) != "ok" {
			t.Fatalf("listener %s answered %d %q, want 200 ok", ln.Addr(), code, body)
		}
	}
}

func get(t *testing.T, url string) (string, int) {
	t.Helper()
	var lastErr error
	for i := 0; i < 50; i++ {
		resp, err := http.Get(url)
		if err != nil {
			lastErr = err
			time.Sleep(10 * time.Millisecond)
			continue
		}
		defer resp.Body.Close()
		body, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatalf("reading the body: %v", err)
		}
		return string(body), resp.StatusCode
	}
	t.Fatalf("GET %s never answered: %v", url, lastErr)
	return "", 0
}
