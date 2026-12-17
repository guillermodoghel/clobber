package router

// WebSocket proxying (docs/MILESTONES.md "M5.2 Routing layer", docs/BACKLOG.md W7-C2). The
// router resolves the tenant from the connection the same way the cell's feed does, then dials
// that tenant's cell feed and pipes frames both directions, byte for byte, until either side
// closes. The router never inspects a frame past the first: everything after that is opaque
// payload it forwards without understanding.
//
// Two ways to identify the tenant, mirroring feed/conn.go exactly:
//
//  1. The Dedicated per-environment hostname (checked first, before any frame is read, exactly
//     as the cell's conn.go does it: a host-identified connection needs no auth frame at all).
//  2. The first frame, read with the same deadline the cell itself would give a connection
//     (feed.DefaultAuthTimeout): an "auth" op carrying a ck_/pk_ key or an ft_ feed token.
//
// A tenant that cannot be resolved either way is closed 4001, the cell's own code and reason for
// the same failure mode, so a probing client learns nothing from which layer answered. A
// resolved tenant whose cell cannot be reached is closed 1013 "cell_unavailable": a different
// code because it is a different failure, ours to report honestly rather than dress up as the
// cell's own 4001.

import (
	"context"
	"crypto/tls"
	"encoding/json"
	stderrors "errors"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"

	"github.com/clobberhq/clobber/engine"
	"github.com/clobberhq/clobber/feed"
	"github.com/clobberhq/clobber/gateway"
	"github.com/clobberhq/clobber/internal/ratelimit"
)

// wsAuthTimeout is how long the router waits for a connection's first frame before giving up,
// matched to the cell's own window so a client faces one deadline, not two racing ones.
const wsAuthTimeout = feed.DefaultAuthTimeout

// Close codes the router itself issues. wsCloseAuthFailed reuses the cell's own 4001, the code
// for every way a connection fails to identify its environment (see feed/protocol.go
// closeAuthFailed): a probing client cannot tell whether the router or the cell answered.
// wsCloseCellUnavailable is 1013 "try again later", the WebSocket analogue of the REST proxy's
// 503 cell_unavailable: a different failure, so a different code, never dressed up as the cell's
// own 4001.
const (
	wsCloseAuthFailed      websocket.StatusCode = 4001
	wsCloseCellUnavailable                      = websocket.StatusTryAgainLater
	// wsCloseMigrating mirrors feed/protocol.go's closeMigrating: the migration flip (router/
	// flip.go) closes every open WebSocket of a migrating tenant with this code so the client
	// reconnects and lands on the target through the same Holder.
	wsCloseMigrating websocket.StatusCode = 4040
)

const wsUnavailableReason = "cell_unavailable"

// wsMigratingReason is the close reason the migration flip sends with wsCloseMigrating, the same
// text feed/protocol.go documents for closeMigrating.
const wsMigratingReason = "migrating, reconnect"

// WSRegistry tracks the WebSocket connections a WSHandler is currently relaying, keyed by the
// tenant each connection resolved to, so the migration flip (router/flip.go) can close every
// live connection of a tenant from outside the goroutine relaying it. A nil *WSRegistry is valid
// everywhere it is used: WSHandler and Flipper both treat it as "tracking disabled".
type WSRegistry struct {
	mu   sync.Mutex
	byID map[engine.TenantID]map[*websocket.Conn]struct{}
}

// NewWSRegistry returns an empty WSRegistry.
func NewWSRegistry() *WSRegistry {
	return &WSRegistry{byID: make(map[engine.TenantID]map[*websocket.Conn]struct{})}
}

func (r *WSRegistry) add(tenant engine.TenantID, conn *websocket.Conn) {
	r.mu.Lock()
	defer r.mu.Unlock()
	set, ok := r.byID[tenant]
	if !ok {
		set = make(map[*websocket.Conn]struct{})
		r.byID[tenant] = set
	}
	set[conn] = struct{}{}
}

func (r *WSRegistry) remove(tenant engine.TenantID, conn *websocket.Conn) {
	r.mu.Lock()
	defer r.mu.Unlock()
	set, ok := r.byID[tenant]
	if !ok {
		return
	}
	delete(set, conn)
	if len(set) == 0 {
		delete(r.byID, tenant)
	}
}

// CloseTenant closes every connection currently registered for tenant with code and reason: the
// close frame goes out to the client, and the closed client-side Read unblocks the relay
// goroutine, which tears down the cell side in turn (router/ws.go's relay). It returns the
// number of connections closed.
func (r *WSRegistry) CloseTenant(tenant engine.TenantID, code websocket.StatusCode, reason string) int {
	r.mu.Lock()
	set := r.byID[tenant]
	conns := make([]*websocket.Conn, 0, len(set))
	for c := range set {
		conns = append(conns, c)
	}
	r.mu.Unlock()
	for _, c := range conns {
		c.Close(code, reason)
	}
	return len(conns)
}

// wsAuthFrame is the subset of clientOp (feed/protocol.go) the router needs to resolve a tenant
// from a connection's first frame. Nothing past these fields is read.
type wsAuthFrame struct {
	Op        string `json:"op"`
	Key       string `json:"key,omitempty"`
	FeedToken string `json:"feed_token,omitempty"`
}

// WSHandler proxies WebSocket feed connections. It implements http.Handler; cmd/clobber-router
// mounts it on the feed's own listener, the router's counterpart to the cell's separate feed
// hostname.
type WSHandler struct {
	Holder              *Holder
	DedicatedHostSuffix string

	// AuthTimeout overrides how long the router waits for a connection's first frame before
	// closing it 4001. Zero means wsAuthTimeout (feed.DefaultAuthTimeout): tests use this to
	// avoid a ten second wait; production leaves it at the cell's own window.
	AuthTimeout time.Duration

	// Limiter is the same edge rate limiter the REST proxy checks (W7-C3). A WS upgrade counts
	// as one request against the bucket, nothing more: once the connection resolves a ck_ secret
	// key (the only path yielding the hash the bucket is keyed by, same as router/proxy.go), one
	// token is drawn and the connection proceeds regardless of the result. There is no HTTP
	// response left to carry a 429 or the documented headers once the WebSocket upgrade has
	// already answered the handshake, so this only meters, it never refuses.
	Limiter *ratelimit.Limiter

	// Registry, when set, is told about every connection this handler is relaying, keyed by
	// tenant, so the migration flip (router/flip.go) can close them from outside. Nil disables
	// tracking entirely: a connection is simply never registered.
	Registry *WSRegistry

	// dialer is built once, from the same TLS client config the REST proxy dials cells with.
	dialer func(ctx context.Context, url, host string) (*websocket.Conn, *http.Response, error)
}

// NewWSHandler builds a WSHandler dialing cells' feeds with tlsConfig (nil for plain ws, as
// ClientTLS documents for tests and clobberd -all-in-one: the same config the REST proxy uses).
func NewWSHandler(holder *Holder, tlsConfig *tls.Config, dedicatedHostSuffix string) *WSHandler {
	var httpClient *http.Client
	if tlsConfig != nil {
		t := http.DefaultTransport.(*http.Transport).Clone()
		t.TLSClientConfig = tlsConfig
		httpClient = &http.Client{Transport: t}
	}
	return &WSHandler{
		Holder:              holder,
		DedicatedHostSuffix: dedicatedHostSuffix,
		dialer: func(ctx context.Context, url, host string) (*websocket.Conn, *http.Response, error) {
			return websocket.Dial(ctx, url, &websocket.DialOptions{HTTPClient: httpClient, Host: host})
		},
	}
}

func (h *WSHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	server, err := websocket.Accept(w, r, &websocket.AcceptOptions{
		InsecureSkipVerify: true, // origin policy, like the cell's, is enforced at auth, not here
	})
	if err != nil {
		return // Accept already answered the HTTP side
	}
	defer server.CloseNow()

	ctx := r.Context()

	// Path 1: the Dedicated hostname, checked before any frame, exactly as feed/conn.go does it,
	// and only for a hostname whose label the table knows as a tenant (dedicatedTenant): the
	// shared feed hostname sits under the same suffix and must fall through to the first frame.
	tenant, ok := dedicatedTenant(h.Holder, r.Host, h.DedicatedHostSuffix)

	var firstType websocket.MessageType
	var firstFrame []byte
	haveFirst := false

	if !ok {
		// Path 2: the first frame, within the cell's own auth window. The deadline runs on its
		// own timer rather than as a Read context, mirroring feed/conn.go's own comment on this
		// exact hazard: coder/websocket treats a cancelled Read as fatal to the whole connection,
		// which would poison the socket before the 4001 close frame ever got a chance to go out.
		// Timing out closes the connection directly instead; that Close is itself what unblocks
		// the pending Read below.
		timeout := h.AuthTimeout
		if timeout == 0 {
			timeout = wsAuthTimeout
		}
		timer := time.AfterFunc(timeout, func() {
			server.Close(wsCloseAuthFailed, "identify your environment first")
		})
		typ, data, rerr := server.Read(ctx)
		if !timer.Stop() {
			// The timer already fired and closed the connection; Read's error is that close,
			// already reported with the right code and reason. Nothing more to do.
			return
		}
		if rerr != nil {
			server.Close(wsCloseAuthFailed, "identify your environment first")
			return
		}
		firstType, firstFrame, haveFirst = typ, data, true

		var hash [32]byte
		var hasHash bool
		tenant, hash, hasHash, ok = tenantFromWSAuthFrame(h.Holder, data)
		if !ok {
			server.Close(wsCloseAuthFailed, wsAuthFailReason(data))
			return
		}
		if h.Limiter != nil && hasHash {
			// An upgrade names no account, so it charges the key and the tenant only. It is
			// charged at all so that a flood of upgrades cannot dodge the tenant ceiling by
			// never sending a REST request. Concurrent CONNECTION caps are a different
			// mechanism and live in feed/ (DECISIONS L2317). A WS upgrade is not the order
			// write path (CLO-76), so it draws from the "other" class, same as every other
			// non-order request.
			h.Limiter.Take(ratelimit.Identity{
				Key:    hash,
				Tenant: string(tenant),
				Plan:   h.Holder.PlanForTenant(tenant),
			}, ratelimit.ClassOther, time.Now())
		}
	}

	cell, ok := h.Holder.CellForTenant(tenant)
	if !ok {
		server.Close(wsCloseCellUnavailable, wsUnavailableReason)
		return
	}

	// The client's own Host travels to the cell exactly as it would on a direct connection: a
	// Dedicated cell's own hostname identification (feed.WithHostTenant) matches against the
	// same external hostname whether the client reached it through the router or straight, so
	// the router is not the one deciding whether that path fires. It is a no-op for a shared
	// cell, which never configures a hostTenant.
	upstream, _, err := h.dialer(ctx, cell.FeedURL, r.Host)
	if err != nil {
		server.Close(wsCloseCellUnavailable, wsUnavailableReason)
		return
	}
	defer upstream.CloseNow()

	// Registered only once the connection is actually relaying against a cell, and unregistered
	// as soon as pipeWS returns: the window the migration flip can reach this connection through
	// CloseTenant.
	if h.Registry != nil {
		h.Registry.add(tenant, server)
		defer h.Registry.remove(tenant, server)
	}

	if haveFirst {
		if err := upstream.Write(ctx, firstType, firstFrame); err != nil {
			server.Close(wsCloseCellUnavailable, wsUnavailableReason)
			return
		}
	}

	pipeWS(ctx, server, upstream)
}

// tenantFromWSAuthFrame parses one first frame as an auth op and resolves its credential to a
// tenant, in the same order feed/credential.go tries them: an ft_ feed token needs no secret
// here (gateway.FeedTokenTenant is a routing hint, not a verification), ck_ through the table's
// key hashes, pk_ through its publishable keys. hash and hasHash carry the ck_ hash, when there
// is one, for the edge rate limiter (W7-C3): a feed token or a pk_ key charges no bucket, same
// as the REST proxy.
func tenantFromWSAuthFrame(h *Holder, data []byte) (tenant engine.TenantID, hash [32]byte, hasHash, ok bool) {
	var f wsAuthFrame
	if err := json.Unmarshal(data, &f); err != nil || f.Op != "auth" {
		return "", hash, false, false
	}
	switch {
	case f.FeedToken != "":
		tenant, ok = gateway.FeedTokenTenant(f.FeedToken)
		return tenant, hash, false, ok
	case strings.HasPrefix(f.Key, "ck_"):
		hash = gateway.HashKey(f.Key)
		tenant, ok = h.TenantByKeyHash(hash)
		return tenant, hash, ok, ok
	case strings.HasPrefix(f.Key, "pk_"):
		tenant, ok = h.TenantByPublishableKey(f.Key)
		return tenant, hash, false, ok
	}
	return "", hash, false, false
}

// wsAuthFailReason mirrors the cell's own close reason for the two ways a first frame fails to
// resolve a tenant: not an auth frame at all reads the same as never having identified;
// well-formed but unrecognized names the failure the way feed/credential.go's resolveAuth does.
func wsAuthFailReason(data []byte) string {
	var f wsAuthFrame
	if err := json.Unmarshal(data, &f); err != nil || f.Op != "auth" {
		return "identify your environment first"
	}
	return "authentication failed"
}

// pipeWS forwards frames both directions until either side closes, then propagates that side's
// close code and reason to the other, verbatim. Message type is preserved; pings and pongs are
// handled by the library on each side and never reach here.
func pipeWS(ctx context.Context, client, upstream *websocket.Conn) {
	done := make(chan struct{})
	go func() {
		defer close(done)
		relay(ctx, upstream, client) // cell -> client
	}()
	relay(ctx, client, upstream) // client -> cell
	<-done
}

// relay reads frames from src and writes them to dst until src errors. A normal WebSocket close
// on src carries its code and reason over to dst's close; anything else (a dropped connection,
// context cancellation) closes dst with a generic internal error, since there is no close frame
// to propagate.
//
// A write failure to dst is not this goroutine's story to tell: dst is closing or gone, and the
// mirror relay goroutine, the one reading FROM dst in the other direction, is the one that will
// see why and close src with the right code. This goroutine just stops; closing src itself here
// would race that real close and can overwrite it (observed: a slow-consumer 4009 from the cell
// losing the race to a close this branch fabricated). If nothing else is ever going to close src
// (a one-sided failure with no mirror read to notice it) src's own Read eventually errors on its
// own dead connection and this goroutine's peer, if any, unwinds the same way; the request
// context unblocks everything on the outer handler's return regardless.
func relay(ctx context.Context, src, dst *websocket.Conn) {
	for {
		typ, data, err := src.Read(ctx)
		if err != nil {
			code, reason, ok := closeErrorOf(err)
			if !ok {
				code, reason = websocket.StatusInternalError, "connection lost"
			}
			dst.Close(code, reason)
			return
		}
		if err := dst.Write(ctx, typ, data); err != nil {
			return
		}
	}
}

// closeErrorOf extracts the code and reason from a WebSocket close error, if err is one.
func closeErrorOf(err error) (websocket.StatusCode, string, bool) {
	var ce websocket.CloseError
	if stderrors.As(err, &ce) {
		return ce.Code, ce.Reason, true
	}
	return 0, "", false
}

// isWebSocketUpgrade reports whether r is a WebSocket handshake, per RFC 6455: an Upgrade header
// naming websocket, and a Connection header carrying the "upgrade" token (browsers and proxies
// send it as a list, "keep-alive, Upgrade", so it is matched token by token rather than whole).
func isWebSocketUpgrade(r *http.Request) bool {
	if !strings.EqualFold(strings.TrimSpace(r.Header.Get("Upgrade")), "websocket") {
		return false
	}
	for _, token := range strings.Split(r.Header.Get("Connection"), ",") {
		if strings.EqualFold(strings.TrimSpace(token), "upgrade") {
			return true
		}
	}
	return false
}

// upgradeSplit sends WebSocket handshakes to Feed and everything else to REST.
//
// It exists because the feed's documented endpoint is the HOST ROOT (docs/api-contract.md, "WS
// wss://feed.clobberhq.com", and the environments table's wss://feed-sandbox.clobberhq.com), not
// a path. The cell's own feed listener has always accepted the upgrade wherever it arrived,
// because the tunnel gave that listener a hostname of its own. The router serves both hostnames
// on one listener, so when the tunnel moved (CLO-22) every browser upgrade at "/" fell into the
// REST handler and came back 401 invalid_api_key: the public feed was down for fifteen hours and
// nothing noticed (CLO-117).
//
// Path cannot decide this, and neither can the Host without teaching the router a deployment's
// hostnames. The upgrade headers can: a REST client never sends them, and a feed client always
// does. /v1/feed stays mounted separately, so a client using it keeps working unchanged.
type upgradeSplit struct {
	Feed http.Handler
	REST http.Handler
}

func (s upgradeSplit) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if isWebSocketUpgrade(r) {
		s.Feed.ServeHTTP(w, r)
		return
	}
	s.REST.ServeHTTP(w, r)
}
