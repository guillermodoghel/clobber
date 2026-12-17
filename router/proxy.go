package router

import (
	"bytes"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	stderrors "errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"sync"
	"time"

	"github.com/clobberhq/clobber/controlplane/routing"
	"github.com/clobberhq/clobber/engine"
	"github.com/clobberhq/clobber/errors"
	"github.com/clobberhq/clobber/gateway"
	"github.com/clobberhq/clobber/internal/clog"
	"github.com/clobberhq/clobber/internal/ratelimit"
)

// hopHeaders are stripped from every proxied request: they describe the client's connection to
// the router, not anything the cell should see or repeat to its own upstream.
var hopHeaders = []string{
	"Connection",
	"Keep-Alive",
	"Proxy-Authenticate",
	"Proxy-Authorization",
	"Te",
	"Trailers",
	"Transfer-Encoding",
	"Upgrade",
}

// ClientTLS builds the mTLS client config a Proxies dials cells with, from a client certificate,
// its key and the CA that signed the cells' server certificates. All three empty is the
// documented escape hatch for tests and clobberd -all-in-one, where the proxy dials plain HTTP;
// ClientTLS then returns a nil config and no error.
func ClientTLS(certFile, keyFile, caFile string) (*tls.Config, error) {
	if certFile == "" && keyFile == "" && caFile == "" {
		return nil, nil
	}
	if certFile == "" || keyFile == "" || caFile == "" {
		return nil, fmt.Errorf("router: -client-cert, -client-key and -ca must all be set, or all be empty")
	}
	cert, err := tls.LoadX509KeyPair(certFile, keyFile)
	if err != nil {
		return nil, fmt.Errorf("router: loading client cert/key: %w", err)
	}
	caPEM, err := os.ReadFile(caFile)
	if err != nil {
		return nil, fmt.Errorf("router: reading CA: %w", err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(caPEM) {
		return nil, fmt.Errorf("router: %s contains no usable certificates", caFile)
	}
	return &tls.Config{
		Certificates: []tls.Certificate{cert},
		RootCAs:      pool,
	}, nil
}

// maxIdleConnsPerHost bounds the idle pool the router keeps open to one cell. It is sized from
// offered concurrency, not taste: concurrency is offered rate times latency, and at 20,000 req/s
// against a 5 ms cell response that is 100 connections in flight to one cell. 256 gives headroom
// above that without the pool growing unbounded. An idle connection is cheap to hold (a file
// descriptor and a TLS session) and reclaimed automatically after idleConnTimeout (the inherited
// http.DefaultTransport value of 90s), while every connection the pool fails to retain costs a
// fresh TCP connect plus a full mutual TLS handshake on the next request, because the cell's
// listener requires and verifies a client certificate. The previous code left this at zero, which
// falls back to Go's DefaultMaxIdleConnsPerHost of 2, so at any offered concurrency above 2 nearly
// every request paid that handshake: see CLO-172, and the router/proxy p50 numbers in
// docs/measurements.
const maxIdleConnsPerHost = 256

// maxIdleConns is the total idle pool across all cells a Proxies dials, sized as
// maxIdleConnsPerHost times a small multi-cell factor so a router talking to a handful of cells
// does not have its total pool capped below what each cell alone could use.
const maxIdleConns = maxIdleConnsPerHost * 8

// buildTransport clones http.DefaultTransport and sizes its idle connection pool for proxying to
// one cell (see maxIdleConnsPerHost). tlsConfig is nil for the plain-HTTP branch used by tests and
// clobberd -all-in-one; when non-nil it is the mTLS client config from ClientTLS.
//
// MaxConnsPerHost is deliberately left at zero (unbounded): capping it would turn a burst above
// the cap into queueing at the router, and during a burst the router's job is the hold queue
// (MigrationHold), not backpressure nothing has asked it to apply.
//
// HTTP/2 is deliberately left off. The cell's router listener never negotiates h2: cmd/clobberd's
// main.go wraps the listener with tls.NewListener and calls Serve directly, which skips Go's h2
// setup entirely. Turning h2 on here would be a separate decision in any case, because the same
// port also serves /v1/feed, and WebSocket over h2 needs RFC 8441 extended CONNECT, which Go's h2
// server does not implement.
func buildTransport(tlsConfig *tls.Config) *http.Transport {
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.MaxIdleConnsPerHost = maxIdleConnsPerHost
	t.MaxIdleConns = maxIdleConns
	if tlsConfig != nil {
		t.TLSClientConfig = tlsConfig
	}
	return t
}

// Proxies is an httputil.ReverseProxy per cell, built lazily and cached by RouterURL. One Proxies
// serves every request a router handles: cells are dialed over the private network with the mTLS
// client built from ClientTLS, or plain HTTP when tlsConfig is nil (tests, -all-in-one).
type Proxies struct {
	tlsConfig *tls.Config

	mu     sync.Mutex
	cached map[string]*httputil.ReverseProxy
}

// NewProxies returns a Proxies dialing cells with tlsConfig, or plain HTTP if tlsConfig is nil.
func NewProxies(tlsConfig *tls.Config) *Proxies {
	return &Proxies{tlsConfig: tlsConfig, cached: make(map[string]*httputil.ReverseProxy)}
}

// For returns the reverse proxy for cell, building and caching it on first use.
func (p *Proxies) For(cell routing.Cell) (*httputil.ReverseProxy, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if rp, ok := p.cached[cell.RouterURL]; ok {
		return rp, nil
	}
	target, err := url.Parse(cell.RouterURL)
	if err != nil {
		return nil, fmt.Errorf("router: cell %s has an invalid router_url %q: %w", cell.ID, cell.RouterURL, err)
	}
	transport := buildTransport(p.tlsConfig)
	rp := newReverseProxy(target, transport)
	p.cached[cell.RouterURL] = rp
	return rp, nil
}

// newReverseProxy builds the proxy for one cell target. Its Director rewrites the request onto
// the target, strips hop by hop headers, and injects Clobber-Request-Id when the client did not
// send one; a client-supplied id is forwarded untouched, and so is Authorization, because the
// cell still runs its own full auth stack on every request it receives.
//
// The router sets exactly two headers of its own for the cell. Clobber-Request-Id, here, and
// Clobber-Plan (gateway.PlanHeader), which Handler.ServeHTTP sets once the tenant is known:
// the tenant's plan from the routing table, always overwriting whatever the client sent under
// that name, so the cell's ingress scheduler budgets the tenant at the same plan the router
// just metered it at (CLO-182). The cell trusts both only on its router-fed listener.
func newReverseProxy(target *url.URL, transport http.RoundTripper) *httputil.ReverseProxy {
	return &httputil.ReverseProxy{
		Transport: transport,
		Director: func(req *http.Request) {
			req.URL.Scheme = target.Scheme
			req.URL.Host = target.Host
			req.Host = target.Host
			for _, h := range hopHeaders {
				req.Header.Del(h)
			}
			if req.Header.Get("Clobber-Request-Id") == "" {
				req.Header.Set("Clobber-Request-Id", mintRequestID())
			}
			makeRewindable(req)
		},
		// A cell that could not be reached is cell_unavailable (503), the code the contract
		// already publishes for "no cell right now, retry shortly", and not the 502 the
		// default ErrorHandler writes. 502 is not in the error catalog, says nothing about
		// whether retrying helps, and is what a client saw at every gateway handoff
		// (CLO-187). Everything reaching here has already survived makeRewindable's retry,
		// so it is a cell that is genuinely not answering rather than a connection that
		// happened to close.
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			// A client that went away is not a cell that failed, and writing to it is
			// pointless. This mirrors what the default handler does with a cancelled
			// context, without the 502.
			if r.Context().Err() != nil {
				return
			}
			writeError(w, r, errors.New(errors.CodeCellUnavailable,
				"The cell serving this environment did not answer. Retry shortly."))
		},
	}
}

// rewindableBodyLimit bounds what makeRewindable will hold in memory per in-flight request.
//
// Sized against the largest body this API can legitimately produce, which is a hundred entry
// batch: an order with every field set is a few hundred bytes, so a full batch is around thirty
// kilobytes and this leaves roughly eight times that. It is deliberately not larger. The bytes
// are held for the life of the request, so the ceiling a router can be pushed to is this times
// its in-flight count, and a limit of a megabyte would have made that number eight times worse
// for no request anyone sends.
const rewindableBodyLimit = 256 << 10 // 256 KiB

// makeRewindable buffers a bounded request body and gives the outbound request a GetBody, which
// is what lets net/http's transport retry it when the connection it picked from the pool turns
// out to be dead.
//
// This is the fix for CLO-187, and it is worth being precise about why it is SAFE, because
// "the proxy retries writes" sounds like exactly what a proxy must never do.
//
// The transport retries on nothingWrittenError only: the connection failed with not one byte of
// the request written to it. The cell therefore never saw the request, cannot have journaled it,
// and cannot have matched anything from it. Replaying it is not a second attempt at an operation
// that might have happened, it is the first attempt at one that provably did not. That is a
// different thing from retrying after a timeout or a 5xx, which the router still never does.
//
// The transport already had this rule and could not use it: a request that arrives at a server
// has no GetBody (the standard library only sets one for bodies it created itself), so
// shouldRetryRequest refused every proxied POST. Buffering the body is the whole change; the
// retry logic is the standard library's and was always correct.
//
// Why it matters here: a gateway handoff retires a slot whose sockets the router holds pooled
// connections to. Shutdown closes the idle ones at once, and a router that picks one in that
// instant gets EOF before writing. Measured on sandbox-1 on 2026-09-06: 1 such failure at
// 333 req/s and 20 at 600, every one of them a 502 at the client for a request the cell never
// received. The retiring slot narrows the window (it stops advertising keep-alive before
// draining, CLO-193) but cannot close it: a connection that went idle before that point never
// gets another response to carry the notice.
//
// A body over the limit is left streaming and simply is not retryable, which is the behaviour
// every request had before this existed.
func makeRewindable(req *http.Request) {
	if req.Body == nil || req.Body == http.NoBody || req.GetBody != nil {
		return
	}
	buf, err := io.ReadAll(io.LimitReader(req.Body, rewindableBodyLimit+1))
	if err != nil {
		// Leave the body as it is: the read that failed here would have failed on the wire,
		// and the transport reports it the same way.
		req.Body = io.NopCloser(io.MultiReader(bytes.NewReader(buf), req.Body))
		return
	}
	if len(buf) > rewindableBodyLimit {
		// Too big to hold. Put back what was read so the request is unchanged, and leave it
		// without a GetBody, exactly as it was before.
		body := req.Body
		req.Body = readCloser{
			Reader: io.MultiReader(bytes.NewReader(buf), body),
			Closer: body,
		}
		return
	}
	req.Body.Close()
	req.ContentLength = int64(len(buf))
	req.Body = io.NopCloser(bytes.NewReader(buf))
	req.GetBody = func() (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader(buf)), nil
	}
}

// readCloser reads from one place and closes another: what a body needs when the bytes already
// read have to go back in front of the ones that have not.
type readCloser struct {
	io.Reader
	io.Closer
}

// mintRequestID mints an id in the same req_ + hex shape the gateway uses (gateway/http.go
// newRequestID), so a proxied request and the cell's own response carry indistinguishable ids.
func mintRequestID() string {
	var b [9]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic("router: entropy unavailable: " + err.Error())
	}
	return "req_" + hex.EncodeToString(b[:])
}

// Handler is the router's whole request path: authenticate against the current table, then hand
// off to that tenant's cell proxy. It implements http.Handler directly, so cmd/clobber-router
// only has to wire it to a listener.
type Handler struct {
	Holder              *Holder
	Proxies             *Proxies
	DedicatedHostSuffix string

	// Limiter is the edge rate limiter (W7-C3, docs/MILESTONES.md M5.2: "edge rate limiting...
	// moves here"). Nil disables it entirely. It is the same internal/ratelimit.Limiter type
	// gateway's public listener uses, so a bucket at the same state produces byte-identical
	// headers and a byte-identical 429 body wherever it refuses. It is checked only for requests
	// that authenticated with a ck_ secret key, the only path that yields the key hash the
	// bucket is keyed by; a request with no such hash (a pk_ publishable key, or the Dedicated
	// hostname path) carries no bucket to charge, mirroring gateway's own withRateLimit skipping
	// an unauthenticated request.
	Limiter *ratelimit.Limiter

	// Now is the clock the Limiter is charged against. Nil means time.Now. It exists for tests
	// that count requests to a bucket's exact burst (router/ratelimit_test.go): a plan bucket
	// refills continuously, and two thousand proxied requests take long enough on a laptop for
	// the refill to move the count.
	Now func() time.Time

	// InFlight, when set, is incremented for the duration of every proxied request, keyed by
	// tenant: the migration flip's (router/flip.go) per tenant in-flight counter, letting it wait
	// for requests already dispatched to a source cell to finish before treating the drain as
	// done. Nil disables tracking entirely.
	InFlight *InFlightTracker

	// Hold, when set, parks a migrating tenant's requests until the routing table says the move
	// is over (MigrationHold, router/flip.go), so a migration costs the tenant latency rather
	// than errors. Nil proxies straight through, which is what the router did before CLO-71.
	Hold *MigrationHold

	// FallbackCellID is W9-C5's escape hatch (see Authenticate): empty disables it. Logger
	// receives one unknown_key_fallback line per request that takes this path; it defaults to
	// clog.Nop() if the zero value.
	FallbackCellID routing.CellID
	Logger         clog.Logger
}

// now is the Limiter's clock: Handler.Now, or the wall clock.
func (h *Handler) now() time.Time {
	if h.Now != nil {
		return h.Now()
	}
	return time.Now()
}

// PlanForTenant is the plan the current table names for tenant, in the current vocabulary and
// routing.PlanBasic when it names none (a table from before CLO-177, or a tenant the router does
// not know). It is what the REST proxy and the WS relay put on ratelimit.Identity.Plan.
//
// Table.TenantPlan does the folding, so a router still holding a table published before the
// 2026-09-06 rename meters and forwards the new names for it (CLO-207).
func (h *Holder) PlanForTenant(tenant engine.TenantID) string {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return h.table.TenantPlan(tenant)
}

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	// The hold comes before authentication on purpose: the table that releases a held request
	// is the one its cell must be resolved from, and while the move is announced but not yet
	// flipped the tenant has no reachable cell at all (routing.Migration.To empty), which
	// Authenticate would refuse. Everything after this line is what the router did before the
	// hold existed; the hold changes when a request runs, never what it does.
	if h.Hold != nil {
		if tenant, _, _, ok := tenantOf(h.Holder, r, h.DedicatedHostSuffix); ok {
			h.Hold.Wait(r.Context(), h.Holder, tenant)
		}
	}
	auth, err := Authenticate(h.Holder, r, h.DedicatedHostSuffix, h.FallbackCellID, h.Logger)
	if err != nil {
		writeError(w, r, err)
		return
	}
	// The plan is read once, from the routing table (CLO-177), basic when it names none,
	// and used twice: to pick which tenant-scope rate the request is charged at here (CLO-180),
	// and to tell the cell, on the request itself, what plan to budget this tenant at in its
	// ingress scheduler (CLO-182). Set, not Add, so a client cannot smuggle a plan past the
	// router: the header the cell sees is always the table's word.
	plan := h.Holder.PlanForTenant(auth.Tenant)
	r.Header.Set(gateway.PlanHeader, plan)
	if h.Limiter != nil && auth.HasKeyHash {
		id := ratelimit.Identity{
			Key:     auth.KeyHash,
			Tenant:  string(auth.Tenant),
			Account: r.Header.Get("Clobber-Account"),
			Plan:    plan,
		}
		// ratelimit.Classify is the one function both gateway and router classify a request
		// with (CLO-76): the router sees this raw URL, never a parsed chi route, so a
		// path-based classifier is the only thing that can agree with gateway's exactly.
		class := ratelimit.Classify(r.Method, r.URL.Path)
		if allowed, _ := h.Limiter.Check(w, id, class, h.now()); !allowed {
			writeError(w, r, errors.New(errors.CodeRateLimited, ratelimit.Message))
			return
		}
	}
	proxy, err := h.Proxies.For(auth.Cell)
	if err != nil {
		writeError(w, r, errors.New(errors.CodeCellUnavailable, "%v", err))
		return
	}
	if h.InFlight != nil {
		h.InFlight.Inc(auth.Tenant)
		defer h.InFlight.Dec(auth.Tenant)
	}
	proxy.ServeHTTP(w, r)
}

// errorBody mirrors gateway's wire envelope (gateway/http.go errorBody): the router is not the
// cell, but a caller must not be able to tell the two apart from the shape of a failure.
type errorBody struct {
	Error struct {
		Code      errors.Code `json:"code"`
		Message   string      `json:"message"`
		Param     string      `json:"param,omitempty"`
		RequestID string      `json:"request_id"`
	} `json:"error"`
}

func writeError(w http.ResponseWriter, r *http.Request, err error) {
	code := errors.CodeOf(err)
	if code == "" {
		code = errors.CodeInternal
	}
	id := r.Header.Get("Clobber-Request-Id")
	if id == "" {
		id = mintRequestID()
	}
	var body errorBody
	body.Error.Code = code
	body.Error.RequestID = id
	var e *errors.Error
	if ok := stderrors.As(err, &e); ok {
		body.Error.Message = e.Message
		body.Error.Param = e.Param
	} else {
		body.Error.Message = "Something went wrong on our side. Safe to retry with an idempotency key."
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Clobber-Request-Id", id)
	w.WriteHeader(errors.Status(code))
	json.NewEncoder(w).Encode(body)
}
