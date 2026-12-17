package feed

// The WebSocket server. One Server per cell, one handler for every connection; the per
// connection machinery lives in conn.go.
//
// Threading model, fixed by the coder/websocket semantics pinned in
// websocket_semantics_test.go: three goroutines per connection. The READER (the HTTP handler
// goroutine) parses client ops and is also what processes incoming pongs; the WRITER is the only
// goroutine that ever writes a data frame; the HEARTBEAT pings on the contract's cadence and
// closes 4008 after three misses. A fourth, the RENDERER, owns all subscription state and turns
// engine events into frames; it exists so the reader never touches state the event path is
// using. Ping and Close are control frames and are safe alongside the writer.
//
// The engine is protected by construction: the fanout's non-blocking send means a connection
// that stops draining its subscription is dropped by the fanout (and closed 4009 here), and
// everything else this package does happens on connection goroutines the engine has never heard
// of.

import (
	"context"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"

	"github.com/clobberhq/clobber/engine"
	"github.com/clobberhq/clobber/gateway"
)

// Defaults, each overridable by an Option.
const (
	defaultHeartbeat   = 15 * time.Second // the contract's cadence
	heartbeatMisses    = 3                // the contract's "three missed pongs"
	defaultAuthTimeout = 10 * time.Second // a connection must identify itself within this

	// DefaultAuthTimeout is defaultAuthTimeout, exported so a router proxying this feed can wait
	// no longer for a client's first frame than the cell itself would (docs/BACKLOG.md W7-C2):
	// one deadline the client experiences, not two racing ones.
	DefaultAuthTimeout   = defaultAuthTimeout
	defaultConnCap       = 8                // concurrent connections per credential, then 4029
	defaultConnPerMinute = 60               // connection attempts per credential per minute
	defaultMaxQueued     = 1024             // outbound frames queued before 4009
	defaultMaxQueuedByte = 16 << 20         // outbound bytes queued before 4009
	defaultWriteTimeout  = 30 * time.Second // one frame's write deadline before 4009
	defaultDerivedEvery  = time.Second      // ticker and candle throttle, the contract's cadence
)

// Server serves the feed for one cell. It is an http.Handler; mount it on its own listener (the
// documented deployment gives the feed its own hostname) or a dedicated path.
type Server struct {
	cell *gateway.Gateway
	keys gateway.KeyView

	heartbeat    time.Duration
	authTimeout  time.Duration
	connCap      int
	connCapFor   map[engine.TenantID]int
	connPerMin   int
	maxQueued    int
	maxQueuedB   int64
	writeTimeout time.Duration
	derivedEvery time.Duration
	history      gateway.History // nil on a cell without a projection

	ftSecret    []byte
	hostTenant  func(host string) (engine.TenantID, bool)
	originAllow func(tenant engine.TenantID, origin string) bool

	// Connection accounting per credential: a concurrency cap and an attempt rate, both
	// answering 4029. This is the feed-layer home of connection caps (DECISIONS 2026-08-07,
	// "WS connection caps live in the feed layer, not SetLimits") and the publishable key's
	// hard edge limit from day one.
	mu    sync.Mutex
	conns map[[32]byte]int
	rate  map[[32]byte]*bucket
	// live is every connection being served right now, for CloseMigrating.
	live map[*conn]struct{}
}

// Connections reports how many identified connections the feed currently serves, summed over
// credentials. The cell's metrics gauge reads it at scrape time.
func (s *Server) Connections() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	total := 0
	for _, n := range s.conns {
		total += n
	}
	return total
}

// bucket is a token bucket refilled continuously; small and per credential.
type bucket struct {
	tokens float64
	last   time.Time
}

// Option configures a Server.
type Option func(*Server)

// WithHeartbeat overrides the ping cadence. Tests use it; production keeps the contract's 15s.
func WithHeartbeat(d time.Duration) Option { return func(s *Server) { s.heartbeat = d } }

// WithAuthTimeout overrides how long a connection may stay unidentified.
func WithAuthTimeout(d time.Duration) Option { return func(s *Server) { s.authTimeout = d } }

// WithConnCap sets the concurrent connections allowed per credential before 4029.
func WithConnCap(n int) Option { return func(s *Server) { s.connCap = n } }

// WithConnCapFor raises (or lowers) that cap for named tenants, leaving every other tenant on
// the default. The counting stays per credential either way: what a tenant buys is how many
// connections ONE of its credentials may hold, so a runaway key is still contained.
//
// This exists because the cap is a defence of the box the engine runs on, and the box turns out
// to hold far more than the default: sandbox-1 carried 504 feed WebSockets through a deploy
// while serving 600 req/s of writes (docs/measurements/2026-09-06-deploy-safe-sandbox.md). The
// default stays low for tenants nobody has measured; a tenant we run ourselves, like the public
// demo, gets a number chosen against that measurement.
func WithConnCapFor(caps map[engine.TenantID]int) Option {
	return func(s *Server) {
		if len(caps) == 0 {
			return
		}
		s.connCapFor = make(map[engine.TenantID]int, len(caps))
		for t, n := range caps {
			s.connCapFor[t] = n
		}
	}
}

// ParseConnCaps reads the `tenant=N,other=M` spec the cell is configured with. It refuses
// anything it does not understand rather than dropping it: a cap that silently did not apply is
// a cap nobody can reason about, and the failure belongs at boot where a person is watching.
func ParseConnCaps(spec string) (map[engine.TenantID]int, error) {
	spec = strings.TrimSpace(spec)
	if spec == "" {
		return nil, nil
	}
	out := map[engine.TenantID]int{}
	for _, pair := range strings.Split(spec, ",") {
		pair = strings.TrimSpace(pair)
		if pair == "" {
			continue
		}
		tenant, value, ok := strings.Cut(pair, "=")
		tenant, value = strings.TrimSpace(tenant), strings.TrimSpace(value)
		if !ok || tenant == "" || value == "" {
			return nil, fmt.Errorf("feed conn cap %q is not tenant=N", pair)
		}
		n, err := strconv.Atoi(value)
		if err != nil || n < 1 {
			return nil, fmt.Errorf("feed conn cap for %s is %q, want a positive number", tenant, value)
		}
		out[engine.TenantID(tenant)] = n
	}
	return out, nil
}

// capFor is the concurrent cap this tenant's credentials are held to.
func (s *Server) capFor(tenant engine.TenantID) int {
	if n, ok := s.connCapFor[tenant]; ok {
		return n
	}
	return s.connCap
}

// WithConnRate sets connection attempts allowed per credential per minute before 4029.
func WithConnRate(perMinute int) Option { return func(s *Server) { s.connPerMin = perMinute } }

// WithSlowConsumer sets the outbound queue thresholds: frames, bytes and the per write deadline.
// Any of them exceeded closes the connection with 4009.
func WithSlowConsumer(frames int, bytes int64, writeTimeout time.Duration) Option {
	return func(s *Server) {
		s.maxQueued, s.maxQueuedB, s.writeTimeout = frames, bytes, writeTimeout
	}
}

// WithHistory attaches the projection's reads, the base under the derived channels: volume_24h
// on ticker, the forming bucket on candles.{interval}. Without it the ticker serves what the
// engine alone can answer and the candle channels are not accepted at all.
func WithHistory(h gateway.History) Option { return func(s *Server) { s.history = h } }

// WithDerivedCadence overrides the derived-channel throttle. Tests use it; production keeps the
// contract's once per second.
func WithDerivedCadence(d time.Duration) Option { return func(s *Server) { s.derivedEvery = d } }

// WithFeedTokenSecret enables ft_ verification. Without it feed tokens fail auth.
func WithFeedTokenSecret(secret []byte) Option { return func(s *Server) { s.ftSecret = secret } }

// WithHostTenant enables per-environment hostname identification: a connection arriving on a
// recognised host is identified without an auth frame, exactly as the contract allows.
func WithHostTenant(fn func(host string) (engine.TenantID, bool)) Option {
	return func(s *Server) { s.hostTenant = fn }
}

// WithOriginPolicy restricts the origins a publishable key accepts browser connections from.
// nil (the default) allows every origin; the policy sees only pk_ connections that sent an
// Origin header, which is what "browser connections" means.
func WithOriginPolicy(fn func(tenant engine.TenantID, origin string) bool) Option {
	return func(s *Server) { s.originAllow = fn }
}

// NewServer builds the feed server for one cell.
func NewServer(cell *gateway.Gateway, keys gateway.KeyView, opts ...Option) *Server {
	s := &Server{
		cell:         cell,
		keys:         keys,
		heartbeat:    defaultHeartbeat,
		authTimeout:  defaultAuthTimeout,
		connCap:      defaultConnCap,
		connPerMin:   defaultConnPerMinute,
		maxQueued:    defaultMaxQueued,
		maxQueuedB:   defaultMaxQueuedByte,
		writeTimeout: defaultWriteTimeout,
		derivedEvery: defaultDerivedEvery,
		conns:        make(map[[32]byte]int),
		rate:         make(map[[32]byte]*bucket),
		live:         make(map[*conn]struct{}),
	}
	for _, opt := range opts {
		opt(s)
	}
	return s
}

// ServeHTTP upgrades and hands the socket to a conn. Origin is not checked at the upgrade: the
// feed is a public API for browsers by design (a publishable key is made to be published), and
// per-key origin policy is enforced at auth where the credential is known.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	ws, err := websocket.Accept(w, r, &websocket.AcceptOptions{
		InsecureSkipVerify: true, // origin policy is per credential, see above
	})
	if err != nil {
		return // Accept already answered the HTTP side
	}
	c := &conn{
		s:      s,
		ws:     ws,
		origin: r.Header.Get("Origin"),
		host:   r.Host,
	}
	// The context before the conn is live, so CloseMigrating can cut a connection at any point
	// of its life through cancel, with no window in which a live conn has none.
	c.ctx, c.cancel = context.WithCancel(r.Context())
	s.mu.Lock()
	s.live[c] = struct{}{}
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		delete(s.live, c)
		s.mu.Unlock()
	}()
	c.run(r.Context())
}

// closeMigratingBudget is how long CloseMigrating gives the close frames to be written before
// it cuts every connection, answered or not. It is the time to WRITE 504 frames, not the time
// to hear back from anybody: nothing on the writer's path needs a subscriber's reply, ever.
// The 4040 frame is a courtesy that costs microseconds on a healthy socket (the client learns
// it should reconnect and resync rather than wait, the same code the router sends when it
// moves a tenant); the peer's answer to it is the WebSocket close handshake, which
// coder/websocket waits up to 5 s for, per connection, and which CloseMigrating used to wait
// for one subscriber after another. On sandbox-1 (2026-09-06 02:50, CLO-186) closing 504
// subscribers that way held every write of the cell for 16.9 s while the standby was already
// accepting on the same sockets: the POST /v1/orders path paid for the feed's goodbye. On a
// laptop, 24 subscribers whose processes were stopped cost 54.6 s and the standby stood down.
// The cut has to happen before the journal is released (a subscriber left on the retiring slot
// would stop receiving deltas without knowing), and that is the only thing about it that has
// to happen at all.
const closeMigratingBudget = 20 * time.Millisecond

// CloseMigrating closes every open connection with the migrating close code (4040, "migrating,
// reconnect"): the same answer a tenant's WebSockets get when the router moves the tenant, and
// what a gateway slot sends on its way out of a writer handoff (CLO-157), so a client resyncs
// against the slot that took over instead of finding the connection gone with the process.
// It reports how many it closed. Every close runs at once, the call is bounded by
// closeMigratingBudget, and past it every connection is cut whether or not the peer answered:
// a healthy one has its 4040 in its receive buffer already, and a frozen one gets EOF, which
// a client treats the same way (reconnect, resync).
func (s *Server) CloseMigrating(reason string) int {
	s.mu.Lock()
	conns := make([]*conn, 0, len(s.live))
	for c := range s.live {
		conns = append(conns, c)
	}
	s.mu.Unlock()
	if len(conns) == 0 {
		return 0
	}
	var wg sync.WaitGroup
	for _, c := range conns {
		wg.Add(1)
		go func(c *conn) {
			defer wg.Done()
			c.close(closeMigrating, reason)
		}(c)
	}
	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(closeMigratingBudget):
		for _, c := range conns {
			c.cut()
		}
		// The cuts unblock the handshakes waiting on their peers; give them the same budget
		// again to return rather than waiting without a bound on the library's own goroutines.
		// A close still not back after that runs on in the background: nothing on the
		// writer's path depends on it.
		select {
		case <-done:
		case <-time.After(closeMigratingBudget):
		}
	}
	return len(conns)
}

// admit charges one connection attempt and one concurrent slot to a credential. The bool is
// whether the connection may proceed; false is the caller's 4029.
func (s *Server) admit(cred [32]byte, tenant engine.TenantID) bool {
	now := time.Now()
	s.mu.Lock()
	defer s.mu.Unlock()

	b := s.rate[cred]
	if b == nil {
		b = &bucket{tokens: float64(s.connPerMin), last: now}
		s.rate[cred] = b
	}
	b.tokens += now.Sub(b.last).Minutes() * float64(s.connPerMin)
	if max := float64(s.connPerMin); b.tokens > max {
		b.tokens = max
	}
	b.last = now
	if b.tokens < 1 {
		return false
	}
	if s.conns[cred] >= s.capFor(tenant) {
		return false
	}
	b.tokens--
	s.conns[cred]++
	return true
}

// release returns a concurrent slot.
func (s *Server) release(cred [32]byte) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.conns[cred] > 1 {
		s.conns[cred]--
	} else {
		delete(s.conns, cred)
	}
}
