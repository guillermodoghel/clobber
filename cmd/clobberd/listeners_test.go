package main

import (
	"bufio"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// The listener half of CLO-157: under systemd socket activation the gateway serves four sockets
// it did not open, so that a restart of the unit costs the connections that arrive during it
// latency instead of a refused connect. Nothing here starts systemd; what is testable in
// process is the count sd_listen_fds reduces to, and the property the whole thing exists for:
// two run()s on the same four sockets, one after the other, and a connection made between them
// answered by the second.

// inheritedListenFDs is sd_listen_fds(3) reduced to four files. The cases that matter are the
// ones that decide whether fds 3 to 6 are sockets at all: variables inherited by a CHILD of an
// activated service name the parent in LISTEN_PID and carry no descriptors, and a unit with the
// wrong number of ListenStream lines is a misconfiguration rather than a reason to bind the
// flags underneath the sockets systemd holds.
func TestInheritedListenFDsCountsOnlyThisProcessActivation(t *testing.T) {
	t.Parallel()
	const pid = 4242
	env := func(pairs map[string]string) func(string) string {
		return func(k string) string { return pairs[k] }
	}
	cases := []struct {
		name    string
		vars    map[string]string
		want    int
		wantErr string
	}{
		{name: "nothing set", vars: map[string]string{}, want: 0},
		{name: "activated", vars: map[string]string{"LISTEN_FDS": "4", "LISTEN_PID": "4242"}, want: 4},
		{name: "no LISTEN_PID at all", vars: map[string]string{"LISTEN_FDS": "4"}, want: 4},
		{name: "inherited by a child", vars: map[string]string{"LISTEN_FDS": "4", "LISTEN_PID": "17"}, want: 0},
		{name: "one socket", vars: map[string]string{"LISTEN_FDS": "1", "LISTEN_PID": "4242"}, wantErr: "exactly 4"},
		{name: "five sockets", vars: map[string]string{"LISTEN_FDS": "5", "LISTEN_PID": "4242"}, wantErr: "exactly 4"},
		{name: "not a number", vars: map[string]string{"LISTEN_FDS": "yes", "LISTEN_PID": "4242"}, wantErr: "not a number"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// The COUNT is every decision this makes, and it is asked for on its own
			// rather than through inheritedListenFDs, which would wrap real descriptors:
			// os.NewFile owns what it wraps and its finalizer closes it at some later
			// collection, so calling it here closed fds 3 to 6 of the test binary whether
			// or not anyone called Close, and fd 3 there is the runtime's kqueue. That is
			// CLO-193: the package died with "kevent on fd 3 failed with 9" on the second
			// run, and in CI, where each package runs once, it surfaced as a different
			// test failing each time.
			n, err := inheritedListenCount(env(tc.vars), pid)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("inheritedListenCount answered %d and %v, want an error saying %q", n, err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("inheritedListenCount: %v", err)
			}
			if n != tc.want {
				t.Fatalf("inheritedListenCount answered %d, want %d", n, tc.want)
			}
		})
	}
}

// Under activation a socket whose surface is off has nobody to accept on it, and the answer is
// a refusal naming the flag, not a socket systemd holds for a listener that never opens.
func TestInheritedListenersNeedEveryFlag(t *testing.T) {
	t.Parallel()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	f, _ := ln.(*net.TCPListener).File()
	defer f.Close()
	ls := gatewayListeners{files: []*os.File{f, f, f, f}}
	if _, _, err := ls.listen(roleFeed, ""); err == nil || !strings.Contains(err.Error(), "feed") {
		t.Fatalf("an inherited feed socket with -feed-listen off: %v, want a refusal naming feed", err)
	}
	got, where, err := ls.listen(rolePublic, ":8080")
	if err != nil {
		t.Fatalf("taking the public socket: %v", err)
	}
	defer got.Close()
	if got.Addr().String() != ln.Addr().String() || !strings.Contains(where, "inherited from systemd") {
		t.Fatalf("the inherited public listener is %s described as %q, want %s inherited", got.Addr(), where, ln.Addr())
	}
	bound := gatewayListeners{}
	got2, where2, err := bound.listen(rolePublic, "127.0.0.1:0")
	if err != nil {
		t.Fatalf("binding the flag: %v", err)
	}
	defer got2.Close()
	if strings.Contains(where2, "systemd") {
		t.Fatalf("a bound listener claims a systemd socket it did not get: %q", where2)
	}
}

// heldSockets is what clobber-gateway.socket is to the two processes of a restart: four
// listening sockets that outlive both. files hands out fresh duplicates, the way systemd hands
// each new process its own descriptors.
type heldSockets struct {
	ln [4]net.Listener
}

func holdSockets(t *testing.T) *heldSockets {
	t.Helper()
	h := &heldSockets{}
	for i := range h.ln {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("holding socket %d: %v", i, err)
		}
		h.ln[i] = ln
		t.Cleanup(func() { ln.Close() })
	}
	return h
}

func (h *heldSockets) files(t *testing.T) []*os.File {
	t.Helper()
	out := make([]*os.File, len(h.ln))
	for i, ln := range h.ln {
		f, err := ln.(*net.TCPListener).File()
		if err != nil {
			t.Fatalf("duplicating socket %d: %v", i, err)
		}
		out[i] = f
	}
	return out
}

// TestInheritedSocketsCarryAConnectionAcrossARestart is the property the socket unit buys: the
// four sockets are held outside the process, run() serves them, stops, and a connection that
// arrives while no process holds them waits in the backlog and is answered by the next run().
// The state crosses too: the journal closed cleanly by the first run reopens in the second
// (from its position hint), and the tenant the first created answers the second's requests.
func TestInheritedSocketsCarryAConnectionAcrossARestart(t *testing.T) {
	held := holdSockets(t)
	certsDir := t.TempDir()
	if err := genCellCA(certsDir, nil, io.Discard); err != nil {
		t.Fatalf("genCellCA: %v", err)
	}
	dir := t.TempDir()
	const token = "operator-token-under-test"
	var stdout syncBuffer
	boot := func(stop chan struct{}, stderr *syncBuffer) (public, admin net.Addr, done chan error) {
		return startRun(t, config{
			// The addresses below are what the flags say on the box; under activation they
			// only say that the surface is on, the sockets decide the address.
			listen:       ":8080",
			adminListen:  "127.0.0.1:9090",
			feedListen:   "127.0.0.1:8081",
			routerListen: "127.0.0.1:8443",
			certsDir:     certsDir,
			adminToken:   token,
			journalDir:   dir,
			bootstrap:    "ten_sockets",
			cellID:       "sockets-under-test",
			stdout:       &stdout,
			stderr:       stderr,
			extStop:      stop,
			listenFiles:  held.files(t),
		})
	}

	// The first process: it serves the held sockets, not the flags' addresses.
	stop1 := make(chan struct{})
	var stderr1 syncBuffer
	public, admin, done1 := boot(stop1, &stderr1)
	if public.String() != held.ln[rolePublic].Addr().String() || admin.String() != held.ln[roleAdmin].Addr().String() {
		t.Fatalf("run serves %s and %s, want the held sockets %s and %s", public, admin, held.ln[rolePublic].Addr(), held.ln[roleAdmin].Addr())
	}
	key := strings.TrimSpace(stdout.String())
	if !strings.HasPrefix(key, "ck_") {
		t.Fatalf("bootstrap key on stdout: %q", key)
	}
	aioCall(t, public.String(), "POST", "/v1/currencies", key, "", "", `{ "code": "USDC", "scale": 2 }`, http.StatusCreated, nil)
	if !strings.Contains(stderr1.String(), `"inherited":true`) {
		t.Fatalf("the boot line does not say the listeners were inherited:\n%s", stderr1.String())
	}

	// The restart: the first process drains and exits. The sockets stay open here, the way
	// they stay open in systemd, so a client that dials now is not refused: its connection
	// completes into the backlog, its request sits in the kernel, and it waits.
	close(stop1)
	if err := <-done1; err != nil {
		t.Fatalf("the first run's stop: %v", err)
	}
	conn, err := net.DialTimeout("tcp", public.String(), 2*time.Second)
	if err != nil {
		t.Fatalf("a dial with no process behind the socket was refused: %v", err)
	}
	defer conn.Close()
	fmt.Fprintf(conn, "GET /healthz HTTP/1.1\r\nHost: cell\r\nConnection: close\r\n\r\n")
	answered := make(chan *http.Response, 1)
	go func() {
		resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
		if err != nil {
			answered <- nil
			return
		}
		answered <- resp
	}()
	select {
	case resp := <-answered:
		t.Fatalf("the queued request was answered with nobody serving: %v", resp)
	case <-time.After(200 * time.Millisecond):
	}

	// The second process takes the same sockets and answers what was waiting.
	stop2 := make(chan struct{})
	var stderr2 syncBuffer
	public2, _, done2 := boot(stop2, &stderr2)
	if public2.String() != public.String() {
		t.Fatalf("the second run serves %s, want the same socket %s", public2, public)
	}
	select {
	case resp := <-answered:
		if resp == nil {
			t.Fatal("the queued request got no readable response")
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), `"engine":true`) {
			t.Fatalf("the queued request was answered %d %s", resp.StatusCode, body)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the queued request was never answered by the second run")
	}
	// The second boot stood on the first's clean close.
	if !strings.Contains(stderr2.String(), `"tail":"hint"`) {
		t.Fatalf("the second run did not open the journal from the position hint:\n%s", stderr2.String())
	}
	// And the state crossed: the key still authenticates, the currency is still there.
	var currencies struct {
		Data []struct {
			Code string `json:"code"`
		} `json:"data"`
	}
	aioCall(t, public2.String(), "GET", "/v1/currencies", key, "", "", "", http.StatusOK, &currencies)
	if len(currencies.Data) != 1 || currencies.Data[0].Code != "USDC" {
		t.Fatalf("currencies after the restart: %+v", currencies)
	}

	// The router's mTLS socket was inherited too: TLS wraps the inherited fd the same way.
	caPEM, _ := os.ReadFile(filepath.Join(certsDir, "ca.crt"))
	pool := x509.NewCertPool()
	pool.AppendCertsFromPEM(caPEM)
	cert, err := tls.LoadX509KeyPair(filepath.Join(certsDir, "router.crt"), filepath.Join(certsDir, "router.key"))
	if err != nil {
		t.Fatal(err)
	}
	client := &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{
		RootCAs: pool, Certificates: []tls.Certificate{cert}, ServerName: "localhost",
	}}, Timeout: 5 * time.Second}
	resp, err := client.Get("https://" + held.ln[roleRouter].Addr().String() + "/healthz")
	if err != nil {
		t.Fatalf("GET /healthz over the inherited router socket: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("the inherited router socket answered %d", resp.StatusCode)
	}
	// The feed socket answers too (an HTTP GET on the feed is a refused upgrade, not a
	// refused connect).
	if resp, err := http.Get("http://" + held.ln[roleFeed].Addr().String() + "/"); err != nil {
		t.Fatalf("GET on the inherited feed socket: %v", err)
	} else {
		resp.Body.Close()
	}

	close(stop2)
	if err := <-done2; err != nil {
		t.Fatalf("the second run's stop: %v", err)
	}
}
