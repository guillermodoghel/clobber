package controlplane

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/clobberhq/clobber/controlplane/routing"
	"github.com/clobberhq/clobber/engine"
	"github.com/clobberhq/clobber/errors"
)

// longPollTimeout bounds GET /cp/v1/routing?after=V (P4: HTTP long-poll on the versioned
// snapshot endpoint, 30s, falling back to the spec's 5s poll TTL client side).
const longPollTimeout = 30 * time.Second

// defaultPollInterval is how often the long-poll handler rechecks Store.Current while waiting,
// for a publish made by another control plane process against the same store. A publish made by
// this process wakes every waiter at once (Server.wakeRouters), which is what lets a router hold
// a migrating tenant's requests from the announce rather than from up to 200 ms after it
// (CLO-71); the poll is the fallback, small enough to notice a foreign publish quickly, large
// enough not to hammer the store.
const defaultPollInterval = 200 * time.Millisecond

// Server is the control plane's HTTP surface: chi on /cp/v1, bearer auth with two audiences
// (dashboard, router), the signed routing table read path. Everything else in the card list
// (cells, tenants, keys CRUD over HTTP) is out of this card's scope; Server exposes Publish so a
// later card's write endpoints, and this package's own tests, can drive it.
type Server struct {
	store Store
	mux   *chi.Mux

	dashboardHash [32]byte
	routerHash    [32]byte

	priv ed25519.PrivateKey
	pub  ed25519.PublicKey

	pollInterval time.Duration
	// build is what healthz reports about this binary; nil until WithBuild, which is how a
	// test server answers.
	build       *Build
	pollTimeout time.Duration

	// published is closed and replaced on every Publish through this Server, so a long poll
	// waiting in routing can wake the moment a table lands instead of on its next recheck.
	publishedMu sync.Mutex
	published   chan struct{}

	scraper *Scraper
	// resolveToken turns a CellRecord.AdminTokenRef into a live admin bearer token, same
	// signature and default (ResolveAdminToken) as the Scraper uses; placement.go's calls into a
	// cell's admin API go through this field rather than the package func directly so tests can
	// substitute a stub, same pattern as withScraper.
	resolveToken func(ref string) (string, error)

	// migrate.go's timing knobs: the quiesce step's cap and poll interval (withMigrationTiming
	// shrinks both for tests instead of waiting on the real 30s cap), and the clock the scheduler
	// loop reads "now" from for maintenance-window checks (withMigrationClock substitutes a fake
	// one).
	migrationQuiesceCap    time.Duration
	migrationQuiescePoll   time.Duration
	migrationAnnounceGrace time.Duration
	migrationClock         func() time.Time
	// holds is what the server remembers of each cell-wide hold (hold.go): the tenants it
	// parked and when it expires. Memory only: a control plane that restarts between a
	// hold's POST and its DELETE releases by shape instead, which hold.go documents.
	holdMu sync.Mutex
	holds  map[routing.CellID]cellHold

	// rebalance.go's knobs (W8-B7): rebalanceMode gates execution (RebalanceShadow by default,
	// wired from -cp-rebalance / CLOBBER_CP_REBALANCE via WithRebalanceMode); rebalanceInterval
	// and rebalanceClock are the loop's tick and "now" source, shrunk and swapped by tests the
	// same way migrationQuiescePoll and migrationClock are; rebalanceMigrateFn is what an
	// executed proposal calls to create a migration (s.CreateMigration by default), overridable
	// so a test can wrap it with a counter and prove shadow mode never calls it.
	rebalanceMode      RebalanceMode
	rebalanceInterval  time.Duration
	rebalanceClock     func() time.Time
	rebalanceMigrateFn func(ctx context.Context, env string, targetCell routing.CellID, when string) (Migration, *errors.Error)
}

// ServerOption configures a Server at construction.
type ServerOption func(*Server)

// Build is what the control plane answers on /cp/v1/healthz about the binary it runs: the same
// three fields the cell publishes (gateway.Build), stamped by the linker, plus the engine
// behaviour version this binary links. The deploy's control plane step reads it to know that
// the process it just restarted is the one it shipped, which the previous {"ok":true} could
// not say (2026-09-02, when a migration ran on the previous build's five second timeout).
type Build struct {
	SHA              string `json:"sha"`
	BuiltAt          string `json:"built_at"`
	Dirty            bool   `json:"dirty"`
	BehaviourVersion uint32 `json:"behaviour_version"`
}

// WithBuild sets what /cp/v1/healthz reports as the running build. Empty fields read "unknown",
// never a sha the binary might not be: an unstamped build says so.
func WithBuild(b Build) ServerOption {
	return func(s *Server) {
		if b.SHA == "" {
			b.SHA = "unknown"
		}
		if b.BuiltAt == "" {
			b.BuiltAt = "unknown"
		}
		b.BehaviourVersion = engine.BehaviourVersion
		s.build = &b
	}
}

// withPollTiming overrides the long-poll interval and timeout; tests use this to avoid a real
// 30s wait for the timeout case.
func withPollTiming(interval, timeout time.Duration) ServerOption {
	return func(s *Server) {
		s.pollInterval = interval
		s.pollTimeout = timeout
	}
}

// withScraper replaces the server's default Scraper (built with ResolveAdminToken and a 5s
// interval) with one already configured, so tests can substitute a stub token resolver and a
// short interval without touching the real environment or clock.
func withScraper(sc *Scraper) ServerOption {
	return func(s *Server) { s.scraper = sc }
}

// withResolveToken replaces the server's default admin-token resolver (ResolveAdminToken) with a
// stub; placement_test.go uses this so its fake cells never need a real env var or file.
func withResolveToken(fn func(ref string) (string, error)) ServerOption {
	return func(s *Server) { s.resolveToken = fn }
}

// NewServer wires the control plane HTTP surface. dashboardToken and routerToken must both be
// non-empty and different tokens: an admin surface that starts without an auth token would be an
// unauthenticated control plane, the same refusal gateway.NewAdminServer makes for a cell's admin
// listener. signingKey is the ed25519 seed the control plane signs every published routing table
// with; the matching public key is what GET /cp/v1/routing/pubkey hands out.
func NewServer(store Store, dashboardToken, routerToken string, signingKey ed25519.PrivateKey, opts ...ServerOption) (*Server, error) {
	if dashboardToken == "" {
		return nil, fmt.Errorf("controlplane: a server without a dashboard token is an unauthenticated control plane; refusing")
	}
	if routerToken == "" {
		return nil, fmt.Errorf("controlplane: a server without a router token is an unauthenticated control plane; refusing")
	}
	if dashboardToken == routerToken {
		return nil, fmt.Errorf("controlplane: the dashboard and router tokens must differ")
	}
	if len(signingKey) != ed25519.PrivateKeySize {
		return nil, fmt.Errorf("controlplane: signing key is %d bytes, want %d", len(signingKey), ed25519.PrivateKeySize)
	}

	s := &Server{
		store:         store,
		mux:           chi.NewRouter(),
		dashboardHash: hashToken(dashboardToken),
		routerHash:    hashToken(routerToken),
		priv:          signingKey,
		pub:           signingKey.Public().(ed25519.PublicKey),
		pollInterval:  defaultPollInterval,
		pollTimeout:   longPollTimeout,
		published:     make(chan struct{}),

		migrationQuiesceCap:    defaultMigrationQuiesceCap,
		migrationQuiescePoll:   defaultMigrationQuiescePoll,
		migrationAnnounceGrace: defaultMigrationAnnounceGrace,
		migrationClock:         time.Now,
		holds:                  map[routing.CellID]cellHold{},

		rebalanceMode:     RebalanceShadow,
		rebalanceInterval: rebalanceInterval,
		rebalanceClock:    time.Now,
	}
	for _, o := range opts {
		o(s)
	}
	if s.resolveToken == nil {
		s.resolveToken = ResolveAdminToken
	}
	if s.scraper == nil {
		s.scraper = NewScraper(store, s.resolveToken)
	}
	if s.rebalanceMigrateFn == nil {
		s.rebalanceMigrateFn = s.CreateMigration
	}

	s.mux.Use(withRequestID)
	s.mux.NotFound(func(w http.ResponseWriter, r *http.Request) {
		writeError(w, r, errors.New(errors.CodeNotFound, "No such endpoint."))
	})
	s.mux.Route("/cp/v1", func(r chi.Router) {
		r.Get("/healthz", s.healthz)
		r.Group(func(r chi.Router) {
			// Both audiences read routing: the router audience exists to hold nothing but this
			// (P4), the dashboard audience can reach everything (its own future write endpoints
			// included).
			r.Use(s.withBearer(s.dashboardHash, s.routerHash))
			r.Get("/routing", s.getRouting)
			r.Get("/routing/pubkey", s.getPubkey)
		})
		r.Group(func(r chi.Router) {
			// Cells, and everything that reads them, are dashboard-only: a cell's AdminURL and
			// AdminTokenRef (W6-B2) must never reach a router, and the router audience has no
			// business creating or deleting cells.
			r.Use(s.withBearer(s.dashboardHash))
			r.Post("/cells", s.postCell)
			r.Get("/cells", s.getCells)
			r.Get("/cells/{id}", s.getCell)
			r.Delete("/cells/{id}", s.deleteCell)
			r.Get("/fleet", s.getFleet)
			// W9-C5: backfill this cell's tenants and keys into the store from its own admin
			// API, for a cell whose credentials predate the control plane.
			r.Post("/cells/{id}/reconcile", s.postReconcile)
			// The other direction (limitsreconcile.go): read each tenant's PLAN from the store
			// and correct the caps the cell enforces. Dry by default, ?apply=true writes. It
			// exists because every environment created before 2026-09-14 never had a SetLimits
			// issued at all, so it sits on the engine's default, which is Basic.
			r.Post("/cells/{id}/limits-reconcile", s.postLimitsReconcile)
			// The cell-wide hold (CLO-144, hold.go): every tenant of the cell parked at the
			// routers for a gateway restart, and released. Dashboard-only, same as the cell.
			r.Post("/cells/{id}/hold", s.postCellHold)
			r.Delete("/cells/{id}/hold", s.deleteCellHold)
			// Environment placement (W6-B3): choosing a cell, creating the tenant on it through
			// its admin API and recording the placement all involve the cell's admin bearer, so
			// this is dashboard-only, same as cells above.
			r.Post("/environments", s.postEnvironment)
			r.Get("/environments/{env}", s.getEnvironment)
			r.Delete("/environments/{env}", s.deleteEnvironment)
			// The key index (W6-B4): every mint and revoke goes through here rather than
			// straight to a cell's admin listener (P3), so the control plane can keep
			// sha256(plaintext) -> tenant and pk_ -> tenant in step with what each cell holds.
			r.Post("/environments/{env}/keys", s.postKey)
			r.Delete("/environments/{env}/keys/{id}", s.deleteKey)
			r.Post("/environments/{env}/publishable_keys", s.postPublishableKey)
			r.Post("/environments/{env}/publishable_keys/adopt", s.postAdoptPublishableKey)
			r.Put("/environments/{env}/limits", s.putLimits)
			r.Put("/environments/{env}/rate-limit", s.putRateLimit)
			r.Delete("/environments/{env}/rate-limit", s.deleteRateLimit)
			// Usage aggregation (W6-B5): dashboard-only, same as the rest of this group, and
			// deliberately not priced (P1, docs/BACKLOG.md); T40 (which meter the invoice reads)
			// stays open.
			r.Get("/environments/{env}/usage", s.getUsage)
			// Tenant migration (W7-B6, migrate.go): dashboard-only, same as the rest of this
			// group, since running it drives two cells' admin APIs.
			r.Post("/migrations", s.postMigrations)
			r.Get("/migrations", s.getMigrations)
			r.Get("/migrations/{id}", s.getMigration)
			// The rebalancer (W8-B7, rebalance.go): dashboard-only, same as the rest of this
			// group. Proposals are always visible and dismissable, in either mode; execute runs
			// one right away, an operator approving it by hand.
			r.Get("/rebalance/proposals", s.getRebalanceProposals)
			r.Post("/rebalance/proposals/{id}/dismiss", s.postRebalanceProposalDismiss)
			r.Post("/rebalance/proposals/{id}/execute", s.postRebalanceProposalExecute)
		})
	})
	return s, nil
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) { s.mux.ServeHTTP(w, r) }

// StartScraper launches the health-scrape goroutine in the background; it returns immediately and
// the goroutine runs until ctx is done. Call once, from the process that owns this Server
// (cmd/clobberd's -mode controlplane); tests instead drive s.scraper.ScrapeOnce directly for a
// deterministic single pass.
func (s *Server) StartScraper(ctx context.Context) {
	go s.scraper.Run(ctx)
}

// Publish signs and stores the next routing table version, using this server's signing key.
// build receives the previous table (the zero Table if nothing has been published yet) and
// returns the next one; Publish (via the Store) assigns the next Version.
func (s *Server) Publish(ctx context.Context, build func(prev routing.Table) routing.Table) (routing.Signed, error) {
	signed, err := s.store.Publish(ctx, build, func(t routing.Table) (routing.Signed, error) {
		return routing.Sign(s.priv, t)
	})
	if err == nil {
		s.wakeRouters()
	}
	return signed, err
}

// wakeRouters releases every long poll waiting in routing: the current published channel is
// closed and a fresh one takes its place for the next publish.
func (s *Server) wakeRouters() {
	s.publishedMu.Lock()
	close(s.published)
	s.published = make(chan struct{})
	s.publishedMu.Unlock()
}

// publishedChan returns the channel the next Publish will close. A waiter takes it before
// reading Store.Current, so a publish that lands between the read and the wait is not missed.
func (s *Server) publishedChan() <-chan struct{} {
	s.publishedMu.Lock()
	defer s.publishedMu.Unlock()
	return s.published
}

// hashToken is the one place a control plane bearer token becomes a stored hash, same discipline
// as gateway.HashKey: SHA-256 of the exact wire string.
func hashToken(s string) [32]byte {
	return sha256.Sum256([]byte(s))
}

func (s *Server) healthz(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, struct {
		OK    bool   `json:"ok"`
		Build *Build `json:"build,omitempty"`
	}{true, s.build})
}

// withBearer gates a route group on any one of the given token hashes. Missing, malformed and
// wrong all produce the same 401 shape as gateway/admin.go's operator token check: one code, one
// message, nothing learned about which of the two audiences (or neither) was tried.
func (s *Server) withBearer(allowed ...[32]byte) func(http.Handler) http.Handler {
	unauthorized := errors.New(errors.CodeInvalidAPIKey,
		"Provide a control plane token as a bearer token: Authorization: Bearer ...")
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			raw, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
			if !ok {
				writeError(w, r, unauthorized)
				return
			}
			presented := sha256.Sum256([]byte(raw))
			for _, a := range allowed {
				if subtle.ConstantTimeCompare(presented[:], a[:]) == 1 {
					next.ServeHTTP(w, r)
					return
				}
			}
			writeError(w, r, unauthorized)
		})
	}
}

// routingResponse is the wire shape of GET /cp/v1/routing: the current signed table, base64
// encoded so it survives JSON untouched.
type routingResponse struct {
	Version      uint64 `json:"version"`
	TableB64     string `json:"table_b64"`
	SignatureB64 string `json:"signature_b64"`
}

// getRouting answers the current signed table, or long-polls when ?after=V is given: it blocks
// up to s.pollTimeout for a version greater than V to exist, answering it as soon as one does,
// and 304 with no body if the timeout passes first (P4).
func (s *Server) getRouting(w http.ResponseWriter, r *http.Request) {
	afterParam := r.URL.Query().Get("after")
	if afterParam == "" {
		signed, ok, err := s.store.Current(r.Context())
		if err != nil {
			writeError(w, r, errors.New(errors.CodeInternal, "reading the routing table: %v", err))
			return
		}
		if !ok {
			writeError(w, r, errors.New(errors.CodeNotFound, "no routing table has been published yet"))
			return
		}
		s.writeRouting(w, r, signed)
		return
	}

	after, err := strconv.ParseUint(afterParam, 10, 64)
	if err != nil {
		writeError(w, r, errors.New(errors.CodeInvalidRequest, "after must be a version number").WithParam("after"))
		return
	}

	deadline := time.Now().Add(s.pollTimeout)
	for {
		wake := s.publishedChan()
		signed, ok, err := s.store.Current(r.Context())
		if err != nil {
			writeError(w, r, errors.New(errors.CodeInternal, "reading the routing table: %v", err))
			return
		}
		if ok {
			t, err := routing.Decode(signed.Bytes)
			if err != nil {
				writeError(w, r, errors.New(errors.CodeInternal, "decoding the routing table: %v", err))
				return
			}
			if t.Version > after {
				s.writeRouting(w, r, signed)
				return
			}
		}
		if !time.Now().Before(deadline) {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		select {
		case <-r.Context().Done():
			return
		case <-wake:
		case <-time.After(s.pollInterval):
		}
	}
}

func (s *Server) writeRouting(w http.ResponseWriter, r *http.Request, signed routing.Signed) {
	t, err := routing.Decode(signed.Bytes)
	if err != nil {
		writeError(w, r, errors.New(errors.CodeInternal, "decoding the routing table: %v", err))
		return
	}
	writeJSON(w, http.StatusOK, routingResponse{
		Version:      t.Version,
		TableB64:     base64.StdEncoding.EncodeToString(signed.Bytes),
		SignatureB64: base64.StdEncoding.EncodeToString(signed.Signature),
	})
}

// getPubkey answers the control plane's ed25519 public key, hex encoded: what a router verifies
// every signed table against.
func (s *Server) getPubkey(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, struct {
		PublicKey string `json:"public_key"`
	}{hex.EncodeToString(s.pub)})
}

// --- request id and the error envelope, same shape as gateway/http.go's, kept local so this
// package has no dependency on the gateway package. ---

type ctxKey int

const ctxRequestID ctxKey = iota

func withRequestID(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := newRequestID()
		w.Header().Set("Clobber-Request-Id", id)
		ctx := context.WithValue(r.Context(), ctxRequestID, id)
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

func requestIDOf(r *http.Request) string {
	id, _ := r.Context().Value(ctxRequestID).(string)
	return id
}

func newRequestID() string {
	var b [9]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic("controlplane: entropy unavailable: " + err.Error())
	}
	return "req_" + hex.EncodeToString(b[:])
}

type errorBody struct {
	Error struct {
		Code      errors.Code `json:"code"`
		Message   string      `json:"message"`
		Param     string      `json:"param,omitempty"`
		RequestID string      `json:"request_id"`
	} `json:"error"`
}

// writeError serialises err in the documented envelope with the documented status, exactly the
// shape gateway/admin.go's WriteError produces. An error that is not from the catalog becomes a
// generic 500 and its text is never shown to the caller.
func writeError(w http.ResponseWriter, r *http.Request, err error) {
	code := errors.CodeOf(err)
	var body errorBody
	if code == "" {
		code = errors.CodeInternal
		body.Error.Message = "Something went wrong on our side. Safe to retry."
	} else if e, ok := err.(*errors.Error); ok {
		body.Error.Message = e.Message
		body.Error.Param = e.Param
	}
	body.Error.Code = code
	body.Error.RequestID = requestIDOf(r)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(errors.Status(code))
	json.NewEncoder(w).Encode(body)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}
