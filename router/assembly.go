package router

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"fmt"
	"github.com/clobberhq/clobber/internal/ratelimit"
	"net/http"

	"github.com/clobberhq/clobber/controlplane/routing"
	"github.com/clobberhq/clobber/gateway"
	"github.com/clobberhq/clobber/internal/clog"
)

// Config assembles a router the same way cmd/clobber-router does: a live long-poll Client
// against the control plane, or a StaticTable installed once, feeding a Holder that backs a
// Handler with mTLS-capable (or, with every TLS field empty, plain HTTP) proxies. New is the one
// place that assembly lives; cmd/clobber-router and clobberd -all-in-one (W8-B8) both call it
// rather than each building their own copy.
type Config struct {
	// CPURL is the control plane base URL. Required unless StaticTable is set.
	CPURL string
	// CPToken is the bearer token for the control plane's router audience.
	CPToken string
	// Pubkey is the ed25519 public key routing tables are verified against. Always required.
	Pubkey ed25519.PublicKey
	// StaticTable, when its Bytes field is non-nil, is installed once instead of starting the
	// live Client: cmd/clobber-router's -static-table, for tests.
	StaticTable routing.Signed

	// ClientCert, ClientKey and CA configure the mTLS dial to cells (ClientTLS); all three empty
	// dials plain HTTP, the documented escape hatch for tests and -all-in-one.
	ClientCert string
	ClientKey  string
	CA         string

	DedicatedHostSuffix string

	// Build is what this binary was built from, published on /healthz. The router is the public
	// door: since CLO-22 api-sandbox enters through it, so it is the process a client actually
	// talks to and the one whose version an incident asks about first. Before CLO-100 the only
	// way to know what it ran was to read the file the deployer itself had written, which is the
	// deployer marking its own homework. It is gateway.Build and not a router-specific shape so
	// that the cell and the door answer the same question the same way.
	Build gateway.Build

	// FallbackCellID is W9-C5's escape hatch, cmd/clobber-router's -fallback-cell: while a
	// fleet cell's tenants and keys are still being backfilled into the control plane, a ck_ or
	// pk_ credential the table does not recognize is sent to this cell instead of being
	// refused. Empty (the default) disables it. See router.Authenticate.
	FallbackCellID routing.CellID

	// Limiter is the edge rate limiter the Handler applies per key hash (W7-C3). Nil disables
	// it, which only -all-in-one and tests should do. New puts the contract's per-plan rates on
	// it (ratelimit.ContractPlanRates, CLO-180): the rates it was built with become the key
	// scope and the fallback for a tenant whose plan the routing table does not name.
	Limiter *ratelimit.Limiter

	// Logger receives the Client's refresh warnings and routing.Diff lines. Defaults to
	// clog.Nop().
	Logger clog.Logger
}

// Assembly is what New builds: the Holder every accepted table lands in, the live Client (nil
// when Config.StaticTable was used instead), and the Handler ready to serve, with /healthz ahead
// of it on the same mux.
type Assembly struct {
	Holder  *Holder
	Client  *Client
	Handler http.Handler
	// Hold is the migration hold the Handler waits on (router/flip.go), exposed for its counters.
	Hold *MigrationHold
}

// Ready returns a channel that closes once the assembly has a table to serve with: immediately
// for a static table, or Client.Ready() for the live case.
func (a *Assembly) Ready() <-chan struct{} {
	if a.Client != nil {
		return a.Client.Ready()
	}
	ch := make(chan struct{})
	close(ch)
	return ch
}

// New builds a router Assembly per cfg. ctx governs the live Client's Run loop (New starts it in
// a goroutine and returns immediately; callers that need the first table before serving wait on
// Assembly.Ready). It does not itself listen on anything: callers wrap Handler in an
// *http.Server.
func New(ctx context.Context, cfg Config) (*Assembly, error) {
	if len(cfg.Pubkey) != ed25519.PublicKeySize {
		return nil, fmt.Errorf("router: New: Pubkey is %d bytes, want %d", len(cfg.Pubkey), ed25519.PublicKeySize)
	}

	holder := NewHolder()
	// The migration flip (flip.go): registered before any table is installed, so it sees every
	// Set this process makes, the static table included. It shares the in-flight tracker and
	// the WS registry with the handlers below.
	inFlight := NewInFlightTracker()
	wsRegistry := NewWSRegistry()
	holder.OnSet(NewFlipper(inFlight, wsRegistry).Handle)
	// The migration hold (flip.go, CLO-71), released by the same publishes the flip reacts to.
	hold := NewMigrationHold()
	holder.OnSet(hold.Handle)
	// The router is the only place the contract's per-plan rates have to be right (the cell's
	// own limiter is nil when router-fed), so the assembly is where they go on: the tenant scope
	// of every tenant whose plan the table names is charged the contract's table, and the
	// flag-built rates cfg.Limiter came with stay as the key scope and as the fallback for a
	// tenant without a plan (CLO-180). A nil Limiter stays nil: the operator turned the edge
	// limiter off, plans included.
	//
	// Built HERE, above the first Set, and not with the handlers below, because the per-tenant
	// ceilings that come next are read off the table: their observer has to be registered before
	// any table is installed, exactly like the flip's and the hold's, or a router started on a
	// static table would serve it with every exception in it ignored (CLO-227).
	limiter := cfg.Limiter.WithPlans(ratelimit.ContractPlanRates())
	InstallTenantRates(limiter, holder)
	var client *Client
	if cfg.StaticTable.Bytes != nil {
		table, err := routing.Verify(cfg.Pubkey, cfg.StaticTable)
		if err != nil {
			return nil, fmt.Errorf("router: verifying the static routing table: %w", err)
		}
		if err := holder.Set(table); err != nil {
			return nil, fmt.Errorf("router: installing the static routing table: %w", err)
		}
	} else {
		if cfg.CPURL == "" {
			return nil, fmt.Errorf("router: New: one of StaticTable or CPURL is required")
		}
		var err error
		client, err = NewClient(ClientConfig{
			CPURL:   cfg.CPURL,
			CPToken: cfg.CPToken,
			Pubkey:  cfg.Pubkey,
			Holder:  holder,
			Logger:  cfg.Logger,
		})
		if err != nil {
			return nil, fmt.Errorf("router: building the routing table client: %w", err)
		}
		go client.Run(ctx)
	}

	tlsConfig, err := ClientTLS(cfg.ClientCert, cfg.ClientKey, cfg.CA)
	if err != nil {
		return nil, err
	}

	// The feed, proxied by WSHandler (ws.go): it resolves the tenant from the connection itself
	// (Dedicated host, or the first auth frame) rather than an Authorization header, since a
	// WebSocket client authenticates post-upgrade, and dials the cell's FeedURL directly instead
	// of going through Proxies (an httputil.ReverseProxy does not speak the WebSocket upgrade the
	// way ws.go's own relay does).
	wsHandler := NewWSHandler(holder, tlsConfig, cfg.DedicatedHostSuffix)
	wsHandler.Registry = wsRegistry
	wsHandler.Limiter = limiter
	rest := &Handler{
		Holder:              holder,
		Proxies:             NewProxies(tlsConfig),
		DedicatedHostSuffix: cfg.DedicatedHostSuffix,
		Limiter:             limiter,
		InFlight:            inFlight,
		Hold:                hold,
		FallbackCellID:      cfg.FallbackCellID,
		Logger:              cfg.Logger,
	}

	return &Assembly{
		Holder:  holder,
		Client:  client,
		Handler: newMux(wsHandler, rest, healthzHandler(holder, client, cfg.Build)),
		Hold:    hold,
	}, nil
}

// newMux is the router's routing table for ITSELF: which of its two handlers answers a request.
//
// "/" carries both surfaces, because the tunnel gives the API hostname and the feed hostname to
// the same listener and the feed's documented endpoint is the host root, not a path. So a request
// at "/" is the feed when it is a WebSocket handshake and REST otherwise (upgradeSplit, ws.go).
// "/v1/feed" stays mounted on its own for clients that address the feed by path.
//
// Split out of New so a test can drive the wiring with stub handlers: the fifteen hour outage of
// CLO-117 was in these four lines, not in either handler.
func newMux(ws, rest http.Handler, healthz http.HandlerFunc) *http.ServeMux {
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", healthz)
	mux.Handle("/v1/feed", ws)
	mux.Handle("/", upgradeSplit{Feed: ws, REST: rest})
	return mux
}

// healthzBody is the router's own health: the table version and cell count it is currently
// serving with, plus the live client's gauges when the live client is running (nil in
// StaticTable mode, since nothing there ever refreshes). It carries no tenant data, so it is
// safe unauthenticated.
type healthzBody struct {
	Version               uint64  `json:"version"`
	CellCount             int     `json:"cell_count"`
	Migrating             int     `json:"migrating"`
	LastRefreshAgeSeconds float64 `json:"last_refresh_age_seconds,omitempty"`
	ConsecutiveFailures   int     `json:"consecutive_failures,omitempty"`

	// Build names the code this process is running, the same object and the same field names the
	// cell publishes. Additive: everything above keeps its meaning and its place.
	Build gateway.Build `json:"build"`
}

func healthzHandler(h *Holder, client *Client, build gateway.Build) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		body := healthzBody{Version: h.Version(), CellCount: h.CellCount(), Migrating: h.MigratingCount(),
			Build: build}
		if client != nil {
			body.LastRefreshAgeSeconds = client.LastRefreshAge().Seconds()
			body.ConsecutiveFailures = client.ConsecutiveFailures()
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(body)
	}
}
