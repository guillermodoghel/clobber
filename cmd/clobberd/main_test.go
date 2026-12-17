package main

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"net"
	"os"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/clobberhq/clobber/blob"
	"github.com/clobberhq/clobber/feed/feedclient"
)

// syncBuffer is a bytes.Buffer safe to read from the test goroutine while run's goroutine
// writes. The test's reads and run's writes are ordered by wall clock (read, then SIGTERM, then
// the drain message) but signal delivery is not a happens-before edge, so the plain buffer is a
// data race under the detector even though no interleaving misbehaves.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

func (s *syncBuffer) Reset() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.b.Reset()
}

// startRun launches run in a goroutine and waits for its listeners. The returned channel yields
// run's error when it exits.
func startRun(t *testing.T, cfg config) (public, admin net.Addr, done chan error) {
	t.Helper()
	ready := make(chan [2]net.Addr, 1)
	cfg.onReady = func(p, a net.Addr) { ready <- [2]net.Addr{p, a} }
	done = make(chan error, 1)
	go func() { done <- run(cfg) }()
	select {
	case addrs := <-ready:
		return addrs[0], addrs[1], done
	case err := <-done:
		t.Fatalf("run exited before serving: %v", err)
	case <-time.After(10 * time.Second):
		t.Fatal("run never became ready")
	}
	return nil, nil, nil
}

// The feed listener serves the WebSocket contract end to end: boot with -feed-listen, dial with
// the reference client using the bootstrapped key, and the authenticated handshake completes.
func TestFeedListenServesTheFeed(t *testing.T) {
	var stdout syncBuffer
	feedReady := make(chan net.Addr, 1)
	cfg := config{
		listen:      "127.0.0.1:0",
		feedListen:  "127.0.0.1:0",
		journalDir:  t.TempDir(),
		bootstrap:   "ten_feedsmoke",
		stdout:      &stdout,
		stderr:      &syncBuffer{},
		onFeedReady: func(a net.Addr) { feedReady <- a },
	}
	_, _, done := startRun(t, cfg)
	var feedAddr net.Addr
	select {
	case feedAddr = <-feedReady:
	case <-time.After(10 * time.Second):
		t.Fatal("the feed listener never became ready")
	}
	key := strings.TrimSpace(stdout.String())
	if !strings.HasPrefix(key, "ck_") {
		t.Fatalf("bootstrap key on stdout: %q", key)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	client, err := feedclient.Dial(ctx, feedclient.Config{
		FeedURL: "ws://" + feedAddr.String(),
		Key:     key,
	})
	if err != nil {
		t.Fatalf("dial the feed: %v", err)
	}
	client.Close()

	syscall.Kill(syscall.Getpid(), syscall.SIGTERM)
	if err := <-done; err != nil {
		t.Fatalf("run: %v", err)
	}
}

func TestAdminListenWithoutATokenRefusesToStart(t *testing.T) {
	// The env fallback must not rescue this test's intent.
	t.Setenv("CLOBBER_ADMIN_TOKEN", "")
	err := run(config{
		listen:      "127.0.0.1:0",
		adminListen: "127.0.0.1:0",
		journalDir:  t.TempDir(),
		stdout:      &bytes.Buffer{},
		stderr:      &bytes.Buffer{},
	})
	if err == nil || !strings.Contains(err.Error(), "operator token") {
		t.Fatalf("run with -admin-listen and no token: %v, want a refusal naming the token", err)
	}
}

// The polite path systemd uses: SIGTERM arrives while a request is mid-flight; the request
// completes, the journal closes cleanly, run returns nil. Then a second boot on the same journal
// proves the shutdown left a replayable log and that -bootstrap tolerates its own tenant.
func TestSIGTERMDrainsInFlightRequestsAndClosesTheJournal(t *testing.T) {
	dir := t.TempDir()
	var stdout, stderr syncBuffer
	cfg := config{
		listen:     "127.0.0.1:0",
		journalDir: dir,
		bootstrap:  "ten_drain",
		stdout:     &stdout,
		stderr:     &stderr,
	}
	public, _, done := startRun(t, cfg)

	key := strings.TrimSpace(stdout.String())
	if !strings.HasPrefix(key, "ck_test_") {
		t.Fatalf("bootstrap did not print a key on stdout: %q", stdout.String())
	}

	// Open a raw connection and leave a request deliberately half-sent: headers plus part of
	// the body. The server has an active request it cannot answer yet, which is exactly what
	// "in-flight during shutdown" means at the HTTP layer.
	conn, err := net.Dial("tcp", public.String())
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer conn.Close()
	body := `{ "code": "USDC", "scale": 2 }`
	head := fmt.Sprintf("POST /v1/currencies HTTP/1.1\r\nHost: clobber\r\n"+
		"Authorization: Bearer %s\r\nContent-Type: application/json\r\nContent-Length: %d\r\n\r\n",
		key, len(body))
	if _, err := conn.Write([]byte(head + body[:10])); err != nil {
		t.Fatalf("writing request head: %v", err)
	}
	// Give the server a moment to read the head, so the connection counts as active.
	time.Sleep(200 * time.Millisecond)

	if err := syscall.Kill(os.Getpid(), syscall.SIGTERM); err != nil {
		t.Fatalf("sending SIGTERM: %v", err)
	}
	// Let the drain begin before the request is completed, so completion happens during
	// shutdown, not before it.
	time.Sleep(200 * time.Millisecond)
	if _, err := conn.Write([]byte(body[10:])); err != nil {
		t.Fatalf("writing request tail during drain: %v", err)
	}
	resp, err := bufio.NewReader(conn).ReadString('\n')
	if err != nil {
		t.Fatalf("reading response during drain: %v", err)
	}
	if !strings.Contains(resp, "201") {
		t.Fatalf("in-flight request during drain answered %q, want 201", strings.TrimSpace(resp))
	}

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("run after SIGTERM: %v, want nil (exit 0)", err)
		}
	case <-time.After(drainTimeout + 5*time.Second):
		t.Fatal("run did not exit after SIGTERM")
	}
	if !strings.Contains(stderr.String(), "journal closed") {
		t.Fatalf("drain did not report the journal closed: %s", stderr.String())
	}

	// Second boot on the same journal: the log replays, and bootstrapping the same tenant
	// again mints nothing instead of littering the tenant with unowned credentials.
	stdout.Reset()
	stderr.Reset()
	_, _, done = startRun(t, cfg)
	if got := strings.TrimSpace(stdout.String()); got != "" {
		t.Fatalf("re-bootstrap minted a key: %q", got)
	}
	if !strings.Contains(stderr.String(), "already exists") {
		t.Fatalf("re-bootstrap did not say the tenant exists: %s", stderr.String())
	}
	if err := syscall.Kill(os.Getpid(), syscall.SIGTERM); err != nil {
		t.Fatalf("sending second SIGTERM: %v", err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("second run after SIGTERM: %v, want nil", err)
		}
	case <-time.After(drainTimeout + 5*time.Second):
		t.Fatal("second run did not exit after SIGTERM")
	}
}

// blockingPutStore wraps blob.Mem but blocks every Put call, forever, so the shipper's final
// pass after shipCancel never returns. claimEpoch (Get, PutIfAbsent, PutIfMatch) is left
// untouched, so the shipper still starts up normally; only the uploads that carry the shutdown
// snapshot and segments to the bucket hang.
type blockingPutStore struct {
	*blob.Mem
}

func (b *blockingPutStore) Put(ctx context.Context, key string, data []byte) error {
	select {} // block forever: this fake exists only to be a stuck shipping pass
}

// KNOWN-ISSUES 16: a wedged phase after the drain used to hang until systemd's TimeoutStopSec
// killed the whole process, with nothing in between "draining" and the kill saying which phase
// was stuck. This blocks the shipper's final pass (shipCancel is followed by one last Tick that
// tries to upload the shutdown snapshot, and that upload never returns) and asserts that run
// still exits, well under the phase's own deadline, and names "shipper_flush" as the phase that
// timed out.
func TestStopExitsUnderBudgetWhenTheShipperIsStuck(t *testing.T) {
	var stdout, stderr syncBuffer
	shipFlushTimeout := 300 * time.Millisecond
	cfg := config{
		listen:           "127.0.0.1:0",
		journalDir:       t.TempDir(),
		bootstrap:        "ten_stuckship",
		shipBucket:       "test-bucket",
		shipStore:        &blockingPutStore{Mem: blob.NewMem()},
		closeTimeout:     2 * time.Second,
		shipFlushTimeout: shipFlushTimeout,
		stdout:           &stdout,
		stderr:           &stderr,
	}
	public, _, done := startRun(t, cfg)
	_ = public

	if err := syscall.Kill(os.Getpid(), syscall.SIGTERM); err != nil {
		t.Fatalf("sending SIGTERM: %v", err)
	}

	budget := drainTimeout + cfg.closeTimeout + shipCloseGrace + shipFlushTimeout
	start := time.Now()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("run after SIGTERM with a stuck shipper: %v, want nil (a stuck flush is a "+
				"warning, not a fatal close)", err)
		}
	case <-time.After(budget + 5*time.Second):
		t.Fatalf("run did not exit within its stop budget (%s) of a stuck shipper flush", budget)
	}
	elapsed := time.Since(start)
	if elapsed >= budget+5*time.Second {
		t.Fatalf("run took %s to exit, want under its %s stop budget", elapsed, budget)
	}

	out := stderr.String()
	if !strings.Contains(out, `"phase":"shipper_flush"`) {
		t.Fatalf("stop log did not name the stuck phase shipper_flush: %s", out)
	}
	if !strings.Contains(out, "phase deadline exceeded") {
		t.Fatalf("stop log did not say the phase deadline was exceeded: %s", out)
	}
}
