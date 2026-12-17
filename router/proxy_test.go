package router

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/clobberhq/clobber/controlplane/routing"
	"github.com/clobberhq/clobber/errors"
)

// TestProxiesForBuildsASizedTransport covers both branches of Proxies.For: with a non-nil
// tlsConfig (the mTLS path to a real cell) and with nil (the plain-HTTP path tests and
// clobberd -all-in-one use). Both must get a private *http.Transport sized per buildTransport,
// never the process-wide http.DefaultTransport, because the shared transport's
// MaxIdleConnsPerHost falls back to Go's DefaultMaxIdleConnsPerHost of 2 (CLO-172).
func TestProxiesForBuildsASizedTransport(t *testing.T) {
	cell := routing.Cell{ID: "cell-1", RouterURL: "https://cell.example:8443"}

	t.Run("tls branch", func(t *testing.T) {
		p := NewProxies(&tls.Config{})
		rp, err := p.For(cell)
		if err != nil {
			t.Fatalf("For: %v", err)
		}
		tr, ok := rp.Transport.(*http.Transport)
		if !ok {
			t.Fatalf("Transport is %T, want *http.Transport", rp.Transport)
		}
		if tr == http.DefaultTransport {
			t.Fatal("Transport is the shared http.DefaultTransport, must be a private clone")
		}
		if tr.MaxIdleConnsPerHost != maxIdleConnsPerHost {
			t.Errorf("MaxIdleConnsPerHost = %d, want %d", tr.MaxIdleConnsPerHost, maxIdleConnsPerHost)
		}
		if tr.MaxIdleConns != maxIdleConns {
			t.Errorf("MaxIdleConns = %d, want %d", tr.MaxIdleConns, maxIdleConns)
		}
		if tr.TLSClientConfig == nil {
			t.Error("TLSClientConfig not set on the tls branch")
		}
	})

	t.Run("plain http branch", func(t *testing.T) {
		p := NewProxies(nil)
		rp, err := p.For(cell)
		if err != nil {
			t.Fatalf("For: %v", err)
		}
		tr, ok := rp.Transport.(*http.Transport)
		if !ok {
			t.Fatalf("Transport is %T, want *http.Transport", rp.Transport)
		}
		if tr == http.DefaultTransport {
			t.Fatal("Transport is the shared http.DefaultTransport, must be a private clone")
		}
		if tr.MaxIdleConnsPerHost != maxIdleConnsPerHost {
			t.Errorf("MaxIdleConnsPerHost = %d, want %d", tr.MaxIdleConnsPerHost, maxIdleConnsPerHost)
		}
		if tr.MaxIdleConns != maxIdleConns {
			t.Errorf("MaxIdleConns = %d, want %d", tr.MaxIdleConns, maxIdleConns)
		}
	})
}

// TestProxiesReusesConnectionsAboveTheDefaultIdlePool is the regression case for CLO-172: through
// the router at 100 req/s, a client saw p50 75 ms while the cell's own ack p99 in the same window
// was 25 ms, with an empty ingress queue and the box at 0.35 load, a flat ~50-65 ms of pure
// per-request setup on every endpoint regardless of whether it touched disk (a journaled
// POST /v1/orders: 73.6 ms p50; a disk-free GET of an order book: 65.7 ms p50). The cause was
// http.DefaultTransport's MaxIdleConnsPerHost of 2: with more than 2 requests in flight to one
// cell, every connection past the first two was torn down and rebuilt (a fresh TCP connect plus
// a full mutual TLS handshake, since the cell's listener requires and verifies a client cert) on
// every single request.
//
// This test drives sequential requests through one Proxies at concurrency above 2 and asserts the
// number of distinct connections opened stays near the concurrency rather than growing with the
// request count. Run against the old code path (transport left at http.DefaultTransport, which
// has MaxIdleConnsPerHost effectively 2 via Go's DefaultMaxIdleConnsPerHost), this test fails:
// connection count keeps climbing with every batch of requests instead of leveling off once the
// pool fills.
func TestProxiesReusesConnectionsAboveTheDefaultIdlePool(t *testing.T) {
	var opened int64
	// httptest.Server exposes its underlying http.Server via .Config, whose ConnState hook fires
	// on every connection state transition; StateNew fires exactly once per newly accepted TCP
	// connection, so counting those gives the number of distinct connections the client opened.
	backend := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	backend.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateNew {
			atomic.AddInt64(&opened, 1)
		}
	}
	backend.Start()
	defer backend.Close()

	target, err := url.Parse(backend.URL)
	if err != nil {
		t.Fatalf("parsing backend URL: %v", err)
	}

	p := NewProxies(nil)
	cell := routing.Cell{ID: "cell-1", RouterURL: target.String()}
	rp, err := p.For(cell)
	if err != nil {
		t.Fatalf("For: %v", err)
	}

	const concurrency = 20
	const totalRequests = 400

	var wg sync.WaitGroup
	sem := make(chan struct{}, concurrency)
	for i := 0; i < totalRequests; i++ {
		wg.Add(1)
		sem <- struct{}{}
		go func() {
			defer wg.Done()
			defer func() { <-sem }()
			req := httptest.NewRequest(http.MethodGet, "/v1/markets", nil)
			req.RequestURI = ""
			rec := httptest.NewRecorder()
			rp.ServeHTTP(rec, req)
			if rec.Code != http.StatusOK {
				t.Errorf("unexpected status %d", rec.Code)
			}
		}()
	}
	wg.Wait()

	// Give any straggler connection close/reopen a moment to settle before reading the counter.
	time.Sleep(50 * time.Millisecond)

	got := atomic.LoadInt64(&opened)
	// With a pool that can hold `concurrency` idle connections, the number of connections ever
	// opened should stay close to the concurrency level, not grow toward the request count. Allow
	// generous slack (4x concurrency) for scheduling noise, while still being far below
	// totalRequests / 2, which is what the old MaxIdleConnsPerHost=2 default produces.
	if got > concurrency*4 {
		t.Errorf("opened %d connections for %d requests at concurrency %d, want close to %d (pool not being reused); this is exactly the CLO-172 regression", got, totalRequests, concurrency, concurrency)
	}
}

// deadOnWriteConn is a connection that has already been closed by the peer while the client has
// not noticed: reads block or return nothing, and the first write fails with NOTHING WRITTEN.
//
// That is the production race and it is narrower than "the peer closed the socket". A peer that
// closes cleanly is usually spotted by the transport's read loop, which marks the connection
// broken and quietly dials another; nobody sees an error. What costs a request is the instant
// between the close and the client finding out, when the transport hands out a connection it
// still believes in and the write fails on the way. This conn is that instant, held still.
type deadOnWriteConn struct {
	net.Conn
	dead *atomic.Bool
}

func (c *deadOnWriteConn) Write(b []byte) (int, error) {
	if c.dead.Load() {
		return 0, syscall.EPIPE
	}
	return c.Conn.Write(b)
}

// TestAPooledConnectionThatDiedIsRetriedNotReportedAsAFailure is CLO-187's regression: a gateway
// handoff retires a slot the router holds pooled connections to, Shutdown closes the idle ones
// at once, and a router that writes to one before finding out loses the request. Measured on
// sandbox-1 on 2026-09-06, that cost 1 failed client request at 333 req/s and 20 at 600, every
// one a 502 for a request the cell never received.
//
// The retry is the standard library's and its rule is nothingWrittenError: the connection failed
// before a byte of the request reached the wire, so the cell cannot have journaled it and
// replaying it is the FIRST attempt, not a second one. What the router adds is the GetBody
// without which the transport refuses to apply that rule to a proxied POST.
func TestAPooledConnectionThatDiedIsRetriedNotReportedAsAFailure(t *testing.T) {
	var seen atomic.Int64
	var lastBody atomic.Value
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen.Add(1)
		b, _ := io.ReadAll(r.Body)
		lastBody.Store(string(b))
		w.WriteHeader(http.StatusCreated)
		w.Write([]byte(`{"ok":true}`))
	}))
	defer upstream.Close()

	// first names the connection the pool will hand out again; killing it is what the retiring
	// slot's Shutdown does, from the client's point of view.
	first := &atomic.Bool{}
	var dialed atomic.Int64
	transport := buildTransport(nil)
	transport.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		c, err := (&net.Dialer{}).DialContext(ctx, network, addr)
		if err != nil {
			return nil, err
		}
		if dialed.Add(1) == 1 {
			return &deadOnWriteConn{Conn: c, dead: first}, nil
		}
		return c, nil
	}

	target, err := url.Parse(upstream.URL)
	if err != nil {
		t.Fatal(err)
	}
	rp := newReverseProxy(target, transport)

	const payload = `{"market":"RAIN-BA","side":"buy","qty":"5"}`
	post := func() *httptest.ResponseRecorder {
		t.Helper()
		w := httptest.NewRecorder()
		// A request shaped the way one arrives at a server: no GetBody. httptest.NewRequest
		// does not set one either, which is what makes it a fair stand-in here.
		r := httptest.NewRequest("POST", "/v1/orders", strings.NewReader(payload))
		r.Header.Set("Content-Type", "application/json")
		rp.ServeHTTP(w, r)
		return w
	}

	if w := post(); w.Code != http.StatusCreated {
		t.Fatalf("the first request: %d %s", w.Code, w.Body.String())
	}
	if dialed.Load() != 1 {
		t.Fatalf("dialed %d times for one request", dialed.Load())
	}

	// The slot goes. The connection is pooled and the transport does not know yet.
	first.Store(true)

	w := post()
	if w.Code != http.StatusCreated {
		t.Fatalf("a request written to a connection that had already died: %d %s\n"+
			"want 201: the cell never saw the first attempt, so the transport must replay it",
			w.Code, w.Body.String())
	}
	if dialed.Load() != 2 {
		t.Fatalf("dialed %d times, want 2: the replay has to go out on a new connection", dialed.Load())
	}
	if seen.Load() != 2 {
		t.Fatalf("the cell saw %d requests, want 2", seen.Load())
	}
	// The replayed body arrived intact, which is what a GetBody returning the wrong bytes would
	// get wrong silently.
	if got := lastBody.Load(); got != payload {
		t.Fatalf("the replayed body reached the cell as %q, want %q", got, payload)
	}
}

// TestAnUnreachableCellIsCellUnavailableNotABadGateway: what is left after the retry, a cell that
// genuinely is not answering, is the code the contract publishes for it. 502 is not in the error
// catalog and tells a client nothing about whether retrying helps.
func TestAnUnreachableCellIsCellUnavailableNotABadGateway(t *testing.T) {
	// A listener that is closed at once: dialing it is refused, which no retry can fix.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	ln.Close()

	target, err := url.Parse("http://" + addr)
	if err != nil {
		t.Fatal(err)
	}
	rp := newReverseProxy(target, buildTransport(nil))

	w := httptest.NewRecorder()
	r := httptest.NewRequest("POST", "/v1/orders", strings.NewReader(`{"qty":"5"}`))
	rp.ServeHTTP(w, r)

	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("an unreachable cell: %d %s, want 503", w.Code, w.Body.String())
	}
	var body errorBody
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("decoding %q: %v", w.Body.String(), err)
	}
	if body.Error.Code != errors.CodeCellUnavailable {
		t.Fatalf("code %q, want %q", body.Error.Code, errors.CodeCellUnavailable)
	}
	if body.Error.RequestID == "" {
		t.Fatal("the error carries no request_id")
	}
}

// TestABodyOverTheLimitIsPassedThroughWhole: the bound exists so a router cannot be made to hold
// a request in memory, and the cost of exceeding it is losing the retry, never losing bytes.
func TestABodyOverTheLimitIsPassedThroughWhole(t *testing.T) {
	big := strings.Repeat("x", rewindableBodyLimit+1024)
	var got atomic.Int64
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n, _ := io.Copy(io.Discard, r.Body)
		got.Store(n)
		w.WriteHeader(http.StatusCreated)
	}))
	defer upstream.Close()

	target, _ := url.Parse(upstream.URL)
	rp := newReverseProxy(target, buildTransport(nil))

	w := httptest.NewRecorder()
	r := httptest.NewRequest("POST", "/v1/orders/batch", strings.NewReader(big))
	rp.ServeHTTP(w, r)

	if w.Code != http.StatusCreated {
		t.Fatalf("an oversize body: %d %s", w.Code, w.Body.String())
	}
	if int(got.Load()) != len(big) {
		t.Fatalf("the cell received %d bytes, want %d: the bound must cost the retry, not the body",
			got.Load(), len(big))
	}
}
