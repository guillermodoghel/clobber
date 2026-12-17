package gateway

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	stderrors "errors"
	"net/http"
	"strings"

	"github.com/go-chi/chi/v5"

	"github.com/clobberhq/clobber/errors"
	"github.com/clobberhq/clobber/internal/otlp"
	"github.com/clobberhq/clobber/internal/ratelimit"
)

func stdAs(err error, target any) bool { return stderrors.As(err, target) }
func stdIs(err, target error) bool     { return stderrors.Is(err, target) }

func ctxWith(ctx context.Context, k ctxKey, v any) context.Context {
	return context.WithValue(ctx, k, v)
}

// Role is an API key role, per the contract's key roles table. Roles are a ladder: admin can do
// everything trading can, trading everything read_only can.
type Role int

const (
	RoleReadOnly Role = iota
	RoleTrading
	RoleAdmin
)

// ParseRole maps the wire spelling to a Role.
func ParseRole(s string) (Role, bool) {
	switch s {
	case "read_only":
		return RoleReadOnly, true
	case "trading":
		return RoleTrading, true
	case "admin":
		return RoleAdmin, true
	}
	return 0, false
}

func (r Role) String() string {
	switch r {
	case RoleAdmin:
		return "admin"
	case RoleTrading:
		return "trading"
	}
	return "read_only"
}

// Key is what the gateway knows about one API key: never the key itself, only its hash. The
// TenantID is what scopes every downstream operation; a request authenticated with this key is
// physically unable to name another tenant, because handlers only ever receive this value.
type Key struct {
	TenantID string
	Role     Role
	Live     bool // ck_live_ as opposed to ck_test_
	Revoked  bool
}

// KeyView answers "whose key is this" from a hash. It is a read model fed by key events from the
// engine; the gateway never reads engine state per request. Implementations must be safe for
// concurrent use.
type KeyView interface {
	// Lookup returns the key for this hash. Revoked keys are returned with Revoked set, so the
	// caller can refuse them; missing keys return ok false. The two produce the same response,
	// one code for all failure modes, so a probe learns nothing.
	Lookup(hash [32]byte) (Key, bool)
}

// HashKey is the one place a key string becomes a stored hash. SHA-256 of the exact wire string:
// keys are 208 bits of entropy, so no salt or slow hash is needed, and a fast hash keeps auth off
// the latency budget.
func HashKey(s string) [32]byte {
	return sha256.Sum256([]byte(s))
}

// NewKeyString mints a fresh key string for the given kind. Only callers on the admin path use
// this; the plaintext is shown once and only the hash is stored.
func NewKeyString(live bool) string {
	prefix := "ck_test_"
	if live {
		prefix = "ck_live_"
	}
	return prefix + keyEntropy()
}

// keyEntropy is the secret part every credential string shares: 26 characters over a 62 symbol
// alphabet, about 155 bits.
func keyEntropy() string {
	const alphabet = "0123456789abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ"
	var raw [26]byte
	if _, err := rand.Read(raw[:]); err != nil {
		panic("gateway: entropy unavailable: " + err.Error())
	}
	for i, b := range raw {
		raw[i] = alphabet[int(b)%len(alphabet)]
	}
	return string(raw[:])
}

// requestIDKey and authKeyKey are context keys, unexported types so nothing outside can collide.
type ctxKey int

const (
	ctxRequestID ctxKey = iota
	ctxAuthKey
	// ctxAuthHash carries the authenticated key's hash, which is the identity the edge rate
	// limiter meters. The plaintext key is never stored anywhere, context included.
	ctxAuthHash
	// ctxPlan carries the tenant's plan as the router put it on the request (PlanHeader). Only
	// withTrustedPlan sets it, and only a router-fed Server installs that middleware, so a value
	// here is always the router's word and never a client's.
	ctxPlan
)

// routedPlan is the plan the router carried on this request, or "" when the request did not
// come through a router-fed listener (the public or admin listener, or the gateway's own
// internal commands). Gateway.Submit puts it on the scheduler request; see Request.Plan.
func routedPlan(ctx context.Context) string {
	plan, _ := ctx.Value(ctxPlan).(string)
	return plan
}

// RequestID returns the id minted for this request, for handlers and logs.
func RequestID(r *http.Request) string {
	id, _ := r.Context().Value(ctxRequestID).(string)
	return id
}

// AuthedKey returns the authenticated key for this request. Handlers derive the tenant from this
// and from nothing else.
func AuthedKey(r *http.Request) Key {
	k, _ := r.Context().Value(ctxAuthKey).(Key)
	return k
}

// AuthedHash returns the authenticated key's hash: the identity a feed token binds its life to.
func AuthedHash(r *http.Request) [32]byte {
	h, _ := r.Context().Value(ctxAuthHash).([32]byte)
	return h
}

// newRequestID mints req_ plus 9 bytes of entropy, hex encoded: short enough to read over the
// phone, long enough to never collide within a support conversation.
func newRequestID() string {
	var b [9]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic("gateway: entropy unavailable: " + err.Error())
	}
	return "req_" + hex.EncodeToString(b[:])
}

// errorBody is the exact wire shape of the contract's error envelope.
type errorBody struct {
	Error struct {
		Code      errors.Code `json:"code"`
		Message   string      `json:"message"`
		Param     string      `json:"param,omitempty"`
		RequestID string      `json:"request_id"`
	} `json:"error"`
}

// WriteError serialises err in the documented envelope with the documented status. An error that
// is not from the catalog is an internal fault: it becomes a generic 500 and its text is never
// shown to the caller.
func WriteError(w http.ResponseWriter, r *http.Request, err error) {
	code := errors.CodeOf(err)
	var body errorBody
	if code == "" {
		code = errors.CodeInternal
		body.Error.Message = "Something went wrong on our side. Safe to retry with an idempotency key."
	} else {
		var e *errors.Error
		if ok := stdAs(err, &e); ok {
			body.Error.Message = e.Message
			body.Error.Param = e.Param
		}
	}
	body.Error.Code = code
	body.Error.RequestID = RequestID(r)
	w.Header().Set("Content-Type", "application/json")
	if code == errors.CodeRateLimited && w.Header().Get("Retry-After") == "" {
		// The edge rate limiter (ratelimit.go) already sets a precise value before it gets here;
		// this only covers the other sources of rate_limited, chiefly a tenant's ingress queue
		// filling (Scheduler.Submit, fairness.go). One second is honest: the queue is drained
		// continuously, not on a fixed boundary, so there is no sharper number to give.
		w.Header().Set("Retry-After", "1")
	}
	w.WriteHeader(errors.Status(code))
	json.NewEncoder(w).Encode(body)
}

// WriteJSON serialises a success payload with the given status.
func WriteJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}

// Server is the REST edge. It owns routing, auth and the error envelope; handlers arrive as the
// endpoints get built and everything unrouted answers the documented 501.
type Server struct {
	keys    KeyView
	mux     *chi.Mux
	v1      chi.Router
	limiter *ratelimit.Limiter
	// tracer is nil unless WithTracer was given; then every request draws a sample at the edge.
	tracer *otlp.Tracer
	// metrics is nil unless WithMetrics was given; then every request counts against
	// clobber_http_requests_total and clobber_http_status_total.
	metrics *Metrics
	// routerFed is true for a Server built with WithRouterFed: the router-fed mTLS listener
	// (W6-A5, docs/DECISIONS.md "The cell has two front doors"). It trusts an incoming
	// Clobber-Request-Id instead of minting one, and never rate limits: the router already
	// authenticated the connection with a client certificate, and W7-C3 moves edge rate
	// limiting to the router itself.
	routerFed bool
}

// ServerOption configures a Server at construction.
type ServerOption func(*Server)

// WithRateLimit sets one rate on the key AND the tenant bucket, with the account bucket off. It
// is the shorthand, kept because most callers want exactly this and because it is what every
// existing call site meant: for a tenant with one key the behaviour is identical to the per-key
// limiter this replaced. Zero or negative perSecond disables edge limiting, the Dedicated
// "unmetered" row. WithRateLimits takes the full shape.
func WithRateLimit(perSecond, burst int) ServerOption {
	return func(s *Server) { s.limiter = newRateLimiter(ratelimit.SameKeyAndTenant(perSecond, burst)) }
}

// WithRateLimits sets both classes' three scopes explicitly. This is the seam the control plane's
// per-plan rates plug into: a plan names a tenant rate per class, and the key and account buckets
// are backstops around it rather than the thing being sold.
func WithRateLimits(r ratelimit.ClassRates) ServerOption {
	return func(s *Server) { s.limiter = newRateLimiter(r) }
}

// WithRouterFed marks a Server as serving the router-fed mTLS listener rather than the public
// direct one. Three differences from the default, all because the router already did the work
// the public listener's edge stack exists to do: the server trusts the router's
// Clobber-Request-Id (router/proxy.go's Director sets one on every request, minting it only if
// the original client did not) instead of minting its own; it trusts the router's Clobber-Plan
// (PlanHeader, set by router/proxy.go's Handler from the routing table) as the tenant's plan for
// the ingress scheduler's budget, where the public listener ignores that header entirely; and it
// never rate limits, overriding whatever WithRateLimit was also given. Every other piece of
// auth, the API key, roles, idempotency, runs unchanged: this option touches only the
// router-specific seams.
func WithRouterFed() ServerOption {
	return func(s *Server) { s.routerFed = true }
}

// NewServer builds the router with every middleware in place. Endpoints register on it as their
// slices land; until then every documented path answers not_implemented, which is the M3 rule
// applied from the first day the gateway exists. The catch-all is a registered route rather than
// a NotFound handler on purpose: chi only runs middleware for matched routes, and auth must run
// for unimplemented paths too, or a probe could map the surface without a key.
func NewServer(keys KeyView, opts ...ServerOption) *Server {
	s := &Server{
		keys:    keys,
		mux:     chi.NewRouter(),
		limiter: newRateLimiter(ratelimit.SameKeyAndTenant(defaultRatePerSecond, defaultRateBurst)),
	}
	for _, opt := range opts {
		opt(s)
	}
	if s.routerFed {
		// Overrides whatever WithRateLimit set, regardless of option order: a router-fed
		// listener never limits at the edge (see WithRouterFed).
		s.limiter = nil
		s.mux.Use(withTrustedRequestID, withTrustedPlan)
	} else {
		s.mux.Use(withRequestID)
	}
	if s.metrics != nil {
		s.mux.Use(s.withMetrics)
	}
	if s.tracer != nil {
		s.mux.Use(s.withTrace)
	}
	s.mux.NotFound(func(w http.ResponseWriter, r *http.Request) {
		WriteError(w, r, errors.New(errors.CodeNotFound, "No such endpoint."))
	})
	s.mux.Route("/v1", func(v1 chi.Router) {
		v1.Use(s.withAuth, s.withRateLimit)
		v1.HandleFunc("/*", func(w http.ResponseWriter, r *http.Request) {
			WriteError(w, r, errors.New(errors.CodeNotImplemented,
				"This endpoint is documented and not implemented yet."))
		})
		s.v1 = v1
	})
	return s
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) { s.mux.ServeHTTP(w, r) }

// Mount registers routes under /v1 behind auth. Endpoint slices call this before the server
// starts serving; chi routes explicit paths ahead of the catch-all.
func (s *Server) Mount(register func(chi.Router)) {
	register(s.v1)
}

// HandleHealth registers GET /healthz outside /v1, so it answers without a key: it is a health
// check, and a load balancer does not authenticate. The handler decides what it says; the public
// listener's contract is booleans and an uptime, nothing more.
func (s *Server) HandleHealth(h http.HandlerFunc) {
	s.mux.Get("/healthz", h)
}

// withRequestID mints the id and stamps the header on every response, success and failure alike.
// Package-level because both listeners use it: the public server and the admin server speak the
// same envelope, so their responses carry the same id discipline.
func withRequestID(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := newRequestID()
		w.Header().Set("Clobber-Request-Id", id)
		next.ServeHTTP(w, r.WithContext(ctxWith(r.Context(), ctxRequestID, id)))
	})
}

// withTrustedRequestID is withRequestID's router-fed counterpart: it trusts an incoming
// Clobber-Request-Id header instead of always minting one, because the request already carries
// one by the time it reaches a router-fed listener (router/proxy.go's Director mints one for the
// router itself when the original client did not send one). A request that somehow arrives
// without the header, direct test traffic against the router-fed listener included, still gets a
// freshly minted id, so the invariant "every response carries Clobber-Request-Id" holds on both
// listeners.
func withTrustedRequestID(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := r.Header.Get("Clobber-Request-Id")
		if id == "" {
			id = newRequestID()
		}
		w.Header().Set("Clobber-Request-Id", id)
		next.ServeHTTP(w, r.WithContext(ctxWith(r.Context(), ctxRequestID, id)))
	})
}

// withTrustedPlan reads the plan the router put on the request (PlanHeader) onto the context, on
// the router-fed listener only: the router sets the header on every request it proxies, from
// the routing table, and overwrites anything the client sent under that name. A request with no
// header (direct test traffic against the router-fed listener, or a router from before
// CLO-182) or an unknown value is basic, the same default the router applies to a tenant its
// table names no plan for, so the two layers agree even when the header is missing.
//
// The allowlist carries both vocabularies, the current names and the pre 2026-09-06 ones, and it
// has to: the header's value comes from whatever routing table the proxying router holds, and the
// live table still says "production" and "dedicated". Recognising only the new names would flatten
// every Pro tenant to the basic budget for as long as a router runs on an older table, which is a
// fairness regression with no error to see it by. rateForPlan folds the two spellings together.
func withTrustedPlan(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		plan := r.Header.Get(PlanHeader)
		switch plan {
		case "sandbox", "basic", "pro", "production", "dedicated":
		default:
			plan = "basic"
		}
		next.ServeHTTP(w, r.WithContext(ctxWith(r.Context(), ctxPlan, plan)))
	})
}

// withAuth resolves the bearer token against the key view. Missing, malformed, unknown and
// revoked all produce the same 401 with the same code: a probe learns nothing about which keys
// exist. Role enforcement happens per endpoint via RequireRole, not here.
func (s *Server) withAuth(next http.Handler) http.Handler {
	unauthorized := errors.New(errors.CodeInvalidAPIKey,
		"Provide a valid API key as a bearer token: Authorization: Bearer ck_test_...")
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		if !ok || !validKeyShape(raw) {
			WriteError(w, r, unauthorized)
			return
		}
		hash := HashKey(raw)
		key, found := s.keys.Lookup(hash)
		if !found || key.Revoked {
			WriteError(w, r, unauthorized)
			return
		}
		// The tenant is known here and nowhere earlier; a traced request gets it on its root.
		SpanOf(r.Context()).Set(otlp.String("tenant", key.TenantID))
		ctx := ctxWith(ctxWith(r.Context(), ctxAuthKey, key), ctxAuthHash, hash)
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

// validKeyShape refuses anything that is not one of our prefixes before touching the hash, so a
// stray password in the header never reaches a lookup. Constant time on the prefix out of habit,
// not necessity: the prefixes are public.
func validKeyShape(s string) bool {
	if len(s) < 12 {
		return false
	}
	test := subtle.ConstantTimeCompare([]byte(s[:8]), []byte("ck_test_")) == 1
	live := subtle.ConstantTimeCompare([]byte(s[:8]), []byte("ck_live_")) == 1
	return test || live
}

// RequireRole wraps a handler with the role floor for that endpoint. The message names the
// required role; the key's own role is deliberately not echoed.
func RequireRole(min Role, h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if AuthedKey(r).Role < min {
			WriteError(w, r, errors.New(errors.CodeInsufficientRole,
				"This operation requires the %s role.", min))
			return
		}
		h(w, r)
	}
}
