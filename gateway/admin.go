package gateway

import (
	"context"
	"crypto/subtle"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"net/http/pprof"
	"strings"

	"github.com/go-chi/chi/v5"

	"github.com/clobberhq/clobber/engine"
	"github.com/clobberhq/clobber/errors"
	"github.com/clobberhq/clobber/journal"
	"github.com/clobberhq/clobber/journal/tape"
)

// AdminServer is the runtime admin surface: create tenants, mint and revoke keys. It is the seam
// the control plane will call, previewed with an operator bearer token where the mTLS mesh (M5.2)
// will eventually sit. It serves a SEPARATE listener, never the public hostname; clobberd refuses
// to start it without a token, so an unauthenticated admin surface cannot exist.
//
// Everything it does rides the same journaled command path as the rest of the system: a tenant is
// created by minting its first admin key, a revoke is a command, and a restart replays all of it.
// The responses speak the house envelope with request ids, same as the public listener.
type AdminServer struct {
	cell *Gateway
	mux  *chi.Mux
	// tokenHash is all the server keeps of the operator token: the comparison hashes the
	// presented token and compares digests, constant time over fixed length, so neither the
	// token's length nor a prefix match ever leaks through timing.
	tokenHash [32]byte
	// tape is the journal's read side; nil answers the journal routes with 501.
	tape *tape.Tape
	// attest is the cell attestation signer (Solada v2); nil means no key is configured and the
	// attestation routes are simply not served, so v2 is off with zero behaviour change.
	attest *AttestSigner
	// projectionHealth reads a wired projection's lag; nil means no projection is wired, and
	// quiesce answers null for both lag fields. It is a plain func rather than store.ProjectionHealth
	// itself because store imports gateway (webhooks.go, reads.go), so gateway importing store
	// back would be a cycle; ProjectionLag is the seam.
	projectionHealth func() ProjectionLag
	// webhookHandover reassigns this cell's pending webhook deliveries for one tenant to
	// another cell; nil means no projection is wired, and the route answers zero rows because
	// a cell without a projection has no queue to hand over. A plain func for the same reason
	// projectionHealth is one: store imports gateway, so gateway cannot import store back.
	// store.Store.HandOverDeliveries is what a caller is expected to wire it to.
	webhookHandover func(ctx context.Context, tenant engine.TenantID, to string) (int64, error)
}

// ProjectionLag is what the admin surface needs from a wired projection: the sequence lag
// against the journal and the age, in seconds, of the last durably projected command. See
// store.ProjectionHealth.LagSeq and store.ProjectionHealth.LagSeconds, which is what a caller
// wiring WithProjectionHealth is expected to compute this from.
type ProjectionLag struct {
	Seq     uint64
	Seconds float64
}

// AdminOption configures an AdminServer at construction.
type AdminOption func(*AdminServer)

// WithTape mounts the journal read side on the admin surface.
func WithTape(t *tape.Tape) AdminOption {
	return func(a *AdminServer) { a.tape = t }
}

// WithAttestation mounts the cell attestation signer on the admin surface. Given only when a cell
// signing key is configured; without it the attestation routes do not exist.
func WithAttestation(s *AttestSigner) AdminOption {
	return func(a *AdminServer) { a.attest = s }
}

// WithProjectionHealth wires the quiesce route to a live projection's lag. Without it, quiesce
// answers null for projection_lag_seq and projection_lag_seconds: a cell with no projection is a
// valid deployment, not an error.
func WithProjectionHealth(fn func() ProjectionLag) AdminOption {
	return func(a *AdminServer) { a.projectionHealth = fn }
}

// WithWebhookHandover wires POST .../webhooks/handover to the projection's delivery queue, so a
// migration can move a tenant's pending deliveries to the cell that is about to own the tenant.
// Without it the route answers zero: no projection means no queue.
func WithWebhookHandover(fn func(ctx context.Context, tenant engine.TenantID, to string) (int64, error)) AdminOption {
	return func(a *AdminServer) { a.webhookHandover = fn }
}

// NewAdminServer wires the admin surface. An empty token is a construction error, not a default:
// the caller must refuse to start instead, and this error is the backstop that makes forgetting
// that check loud.
func NewAdminServer(c *Gateway, token string, health http.HandlerFunc, opts ...AdminOption) (*AdminServer, error) {
	if token == "" {
		return nil, fmt.Errorf("gateway: an admin server without an operator token is an unauthenticated admin surface; refusing")
	}
	a := &AdminServer{
		cell:      c,
		mux:       chi.NewRouter(),
		tokenHash: HashKey(token),
	}
	for _, o := range opts {
		o(a)
	}
	a.mux.Use(withRequestID)
	a.mux.NotFound(func(w http.ResponseWriter, r *http.Request) {
		WriteError(w, r, errors.New(errors.CodeNotFound, "No such endpoint."))
	})
	a.mux.Get("/healthz", health)
	// The metrics live on the admin listener behind the same token: an unauthenticated
	// operator surface must be impossible, and Prometheus speaks bearer auth natively.
	a.mux.With(a.withOperatorToken).Get("/metrics", c.MetricsHandler())
	a.mountProfiles()
	a.mux.Route("/admin/v1", func(r chi.Router) {
		r.Use(a.withOperatorToken)
		r.Get("/tenants", a.listTenants)
		r.Post("/tenants", a.createTenant)
		r.Post("/tenants/{tenant}/keys", a.mintKey)
		r.Get("/tenants/{tenant}/keys", a.listKeys)
		r.Delete("/tenants/{tenant}/keys/{key}", a.revokeKey)
		r.Post("/tenants/{tenant}/publishable_keys", a.mintPublishableKey)
		r.Put("/tenants/{tenant}/limits", a.setLimits)
		// The migration runbook's halt, quiesce and resume steps (DECISIONS 2026-08-16): halt and
		// resume are the breaker's own journaled UpdateMarket path (gateway/breaker.go), and
		// quiesce is a read of the scheduler, the engine's applied position and, when wired, a
		// projection's lag.
		r.Post("/tenants/{tenant}/halt", a.haltTenant)
		r.Post("/tenants/{tenant}/resume", a.resumeTenant)
		r.Get("/tenants/{tenant}/quiesce", a.quiesceTenant)
		// The migration verbs, in runbook order: extract, verify, merge, evict. Every one is
		// operator-only, and the merge and eviction are journaled commands, so a replayed cell
		// reproduces the move.
		r.Get("/tenants/{tenant}/snapshot", a.snapshotTenant)
		r.Get("/tenants/{tenant}/hash", a.tenantHash)
		r.Post("/tenants/{tenant}/merge", a.mergeTenant)
		// Between the merge and the evict: the tenant's pending webhook deliveries change
		// hands, because the evict is what would otherwise cancel them (CLO-38).
		r.Post("/tenants/{tenant}/webhooks/handover", a.handOverWebhooks)
		r.Delete("/tenants/{tenant}", a.evictTenant)
		// The tape: the journal as pages of JSON, read from the disk and the bucket, never
		// through the engine. See tape_admin.go.
		r.Get("/journal", a.journalHead)
		r.Get("/journal/commands", a.journalCommands)
		// The warm handover (CLO-142): move this gateway's stream to another engine slot on
		// this box. See handover.go.
		r.Post("/engine/handover", a.handoverEngine)
		// The cell attestation signer (Solada v2), mounted only when a cell key is configured.
		// Off the ack path: it reads the projection and signs, submitting no command. See
		// attestation.go.
		if a.attest != nil {
			r.Post("/attestations", a.attest.signAttestation)
			r.Get("/attestation_key", a.attest.attestationKey)
		}
	})
	return a, nil
}

// mountProfiles serves the Go runtime's own profiles on the admin listener, behind the same
// operator token as everything else here. Same listener, same auth, nothing new exposed: this is
// 127.0.0.1 on the cell, reached the way an operator already reaches /metrics.
//
// It exists because on 2026-08-28 a cell sat with both cores pinned and the answer to "doing
// what" took an hour: no pprof, so the diagnosis went through installing perf on the box over
// SSM and reading Go frames out of a kernel profiler. The answer took thirty seconds once the
// stacks were legible (the collector's mark phase, wall to wall). A binary that can be asked
// what it is doing turns that hour into a curl.
//
// Importing net/http/pprof also registers these on http.DefaultServeMux, which is a real trap in
// general and is inert here: nothing in this process ever serves DefaultServeMux, every listener
// is built with an explicit handler.
func (a *AdminServer) mountProfiles() {
	a.mux.Route("/debug/pprof", func(r chi.Router) {
		r.Use(a.withOperatorToken)
		// The chi router matches on the full path here (Route, not Mount), which is what
		// pprof.Index needs: it reads the profile's name off the end of r.URL.Path and
		// serves the index itself when there is none.
		r.HandleFunc("/", pprof.Index)
		r.HandleFunc("/cmdline", pprof.Cmdline)
		r.HandleFunc("/profile", pprof.Profile)
		r.HandleFunc("/symbol", pprof.Symbol)
		r.HandleFunc("/trace", pprof.Trace)
		// heap, goroutine, allocs, block, mutex, threadcreate: all of them are named
		// profiles that pprof.Index serves by name.
		r.HandleFunc("/{profile}", pprof.Index)
	})
}

func (a *AdminServer) ServeHTTP(w http.ResponseWriter, r *http.Request) { a.mux.ServeHTTP(w, r) }

// withOperatorToken gates the admin routes on the operator bearer token. Missing, malformed and
// wrong all produce the public listener's own 401 shape: one code, one message, nothing learned.
func (a *AdminServer) withOperatorToken(next http.Handler) http.Handler {
	unauthorized := errors.New(errors.CodeInvalidAPIKey,
		"Provide the operator token as a bearer token: Authorization: Bearer ...")
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		if !ok {
			WriteError(w, r, unauthorized)
			return
		}
		presented := HashKey(raw)
		if subtle.ConstantTimeCompare(presented[:], a.tokenHash[:]) != 1 {
			WriteError(w, r, unauthorized)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// keyBody is the wire shape of freshly minted key material, the only response that ever carries
// the secret: shown once, stored nowhere.
type keyBody struct {
	ID     string `json:"id"`
	Secret string `json:"secret"`
	Role   string `json:"role"`
	Kind   string `json:"kind"`
}

func keyBodyOf(k KeyMaterial) keyBody {
	kind := "test"
	if k.Live {
		kind = "live"
	}
	return keyBody{
		ID:     string(k.ID),
		Secret: k.Secret,
		Role:   k.Role.String(),
		Kind:   kind,
	}
}

// POST /admin/v1/tenants: create a tenant by minting its first admin key, the same path the
// bootstrap flag uses. A tenant that already holds keys answers 409 already_exists.
func (a *AdminServer) createTenant(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ID string `json:"id"`
	}
	if _, ok := decode(w, r, &req); !ok {
		return
	}
	if req.ID == "" {
		WriteError(w, r, errors.New(errors.CodeInvalidRequest, "tenant id is required").WithParam("id"))
		return
	}
	key, err := a.cell.CreateTenant(r.Context(), engine.TenantID(req.ID))
	if err != nil {
		WriteError(w, r, err)
		return
	}
	WriteJSON(w, http.StatusCreated, struct {
		Tenant string  `json:"tenant"`
		Key    keyBody `json:"key"`
	}{Tenant: req.ID, Key: keyBodyOf(key)})
}

// POST /admin/v1/tenants/{tenant}/keys: mint one key. Role is required; kind defaults to test,
// because a live key should always be an explicit ask.
func (a *AdminServer) mintKey(w http.ResponseWriter, r *http.Request) {
	tenant := chi.URLParam(r, "tenant")
	var req struct {
		Role string `json:"role"`
		Kind string `json:"kind"`
	}
	if _, ok := decode(w, r, &req); !ok {
		return
	}
	role, ok := ParseRole(req.Role)
	if !ok {
		WriteError(w, r, errors.New(errors.CodeInvalidRequest,
			"role must be admin, trading or read_only").WithParam("role"))
		return
	}
	var live bool
	switch req.Kind {
	case "", "test":
		live = false
	case "live":
		live = true
	default:
		WriteError(w, r, errors.New(errors.CodeInvalidRequest,
			"kind must be test or live").WithParam("kind"))
		return
	}
	key, err := a.cell.MintKey(r.Context(), engine.TenantID(tenant), role, live)
	if err != nil {
		WriteError(w, r, err)
		return
	}
	WriteJSON(w, http.StatusCreated, struct {
		Tenant string  `json:"tenant"`
		Key    keyBody `json:"key"`
	}{Tenant: tenant, Key: keyBodyOf(key)})
}

// adminKeyRow is one row of GET /admin/v1/tenants/{tenant}/keys: id, sha256 hash hex, role, live
// flag and revoked flag, straight from the key view (W9-C5). No plaintext exists anywhere on a
// running cell to leak, so the response carries none.
type adminKeyRow struct {
	ID      string `json:"id"`
	Hash    string `json:"hash"`
	Role    string `json:"role"`
	Live    bool   `json:"live"`
	Revoked bool   `json:"revoked"`
}

// GET /admin/v1/tenants/{tenant}/keys: W9-C5's backfill source. Every key minted before the
// control plane existed is unknown to its routing table; this is what a reconcile call reads to
// fill the gap, one cell and one tenant at a time.
func (a *AdminServer) listKeys(w http.ResponseWriter, r *http.Request) {
	tenant := chi.URLParam(r, "tenant")
	recs := a.cell.ListKeys(engine.TenantID(tenant))
	rows := make([]adminKeyRow, len(recs))
	for i, k := range recs {
		rows[i] = adminKeyRow{
			ID:      string(k.ID),
			Hash:    hex.EncodeToString(k.Hash[:]),
			Role:    k.Role.String(),
			Live:    k.Live,
			Revoked: k.Revoked,
		}
	}
	WriteJSON(w, http.StatusOK, struct {
		Tenant string        `json:"tenant"`
		Keys   []adminKeyRow `json:"keys"`
	}{Tenant: tenant, Keys: rows})
}

// limitsBody is the wire shape of a tenant's admission caps; zero means no limit, the engine's
// own reading.
type limitsBody struct {
	MaxMarkets             int `json:"max_markets"`
	MaxAccounts            int `json:"max_accounts"`
	MaxOpenOrders          int `json:"max_open_orders"`
	MaxOpenOrdersPerMarket int `json:"max_open_orders_per_market"`
}

func limitsBodyOf(l engine.Limits) limitsBody {
	return limitsBody{
		MaxMarkets:             l.MaxMarkets,
		MaxAccounts:            l.MaxAccounts,
		MaxOpenOrders:          l.MaxOpenOrders,
		MaxOpenOrdersPerMarket: l.MaxOpenOrdersPerMarket,
	}
}

// GET /admin/v1/tenants: enumerate what this cell holds, with each tenant's caps. The control
// plane reconciles against this; before it existed, finding an orphaned tenant meant running
// strings over the journal, which happened, once, and was enough.
func (a *AdminServer) listTenants(w http.ResponseWriter, r *http.Request) {
	type row struct {
		ID     string     `json:"id"`
		Limits limitsBody `json:"limits"`
	}
	got, err := a.adminReads().ListTenants(ListTenantsReq{})
	if err != nil {
		WriteError(w, r, err)
		return
	}
	rows := []row{}
	for _, t := range got.Tenants {
		rows = append(rows, row{ID: string(t.ID), Limits: limitsBodyOf(t.Limits)})
	}
	WriteJSON(w, http.StatusOK, struct {
		Data []row `json:"data"`
	}{rows})
}

// POST /admin/v1/tenants/{tenant}/publishable_keys: mint a pk_. Its own route rather than a role
// on the keys one, because a publishable key is a shape, not a role (DECISIONS 2026-08-07): the
// response reuses the key envelope, and the secret is world-readable by design, so "shown once"
// is a convention here, not a protection.
func (a *AdminServer) mintPublishableKey(w http.ResponseWriter, r *http.Request) {
	tenant := chi.URLParam(r, "tenant")
	var req struct {
		Kind string `json:"kind"`
	}
	if _, ok := decode(w, r, &req); !ok {
		return
	}
	var live bool
	switch req.Kind {
	case "", "test":
		live = false
	case "live":
		live = true
	default:
		WriteError(w, r, errors.New(errors.CodeInvalidRequest,
			"kind must be test or live").WithParam("kind"))
		return
	}
	key, err := a.cell.MintPublishableKey(r.Context(), engine.TenantID(tenant), live)
	if err != nil {
		WriteError(w, r, err)
		return
	}
	WriteJSON(w, http.StatusCreated, struct {
		Tenant string  `json:"tenant"`
		Key    keyBody `json:"key"`
	}{Tenant: tenant, Key: keyBodyOf(key)})
}

// PUT /admin/v1/tenants/{tenant}/limits: emit the already-journaled SetLimits command. Accepts a
// named preset or the four explicit caps, never both: a preset is a policy the repo versions, an
// explicit set is an operator decision, and mixing them would leave nobody sure which won.
func (a *AdminServer) setLimits(w http.ResponseWriter, r *http.Request) {
	tenant := chi.URLParam(r, "tenant")
	var req struct {
		Preset                 string `json:"preset"`
		MaxMarkets             *int   `json:"max_markets"`
		MaxAccounts            *int   `json:"max_accounts"`
		MaxOpenOrders          *int   `json:"max_open_orders"`
		MaxOpenOrdersPerMarket *int   `json:"max_open_orders_per_market"`
	}
	if _, ok := decode(w, r, &req); !ok {
		return
	}
	explicit := req.MaxMarkets != nil || req.MaxAccounts != nil ||
		req.MaxOpenOrders != nil || req.MaxOpenOrdersPerMarket != nil
	var limits engine.Limits
	switch {
	case req.Preset != "" && explicit:
		WriteError(w, r, errors.New(errors.CodeInvalidRequest,
			"send a preset or explicit caps, not both").WithParam("preset"))
		return
	case req.Preset != "":
		// engine.LimitsForPreset holds the whole preset vocabulary, the current names and the
		// pre 2026-09-06 aliases, in one place. The aliases are accepted forever and never
		// emitted: a preset arrives from an operator's hand or a runbook step, and a name that
		// worked last week and 400s today is a surprise in the middle of an incident.
		preset, ok := engine.LimitsForPreset(req.Preset)
		if !ok {
			WriteError(w, r, errors.New(errors.CodeInvalidRequest,
				"preset must be %s or %s (%s and %s are still accepted, as the former names of %s and %s)",
				strings.Join(engine.PresetNames[:2], ", "), engine.PresetPro,
				engine.PresetLegacyBasic, engine.PresetLegacyPro,
				engine.PresetBasic, engine.PresetPro).WithParam("preset"))
			return
		}
		limits = preset
	case explicit:
		if req.MaxMarkets == nil || req.MaxAccounts == nil ||
			req.MaxOpenOrders == nil || req.MaxOpenOrdersPerMarket == nil {
			WriteError(w, r, errors.New(errors.CodeInvalidRequest,
				"explicit caps set all four: max_markets, max_accounts, max_open_orders, max_open_orders_per_market"))
			return
		}
		limits = engine.Limits{
			MaxMarkets:             *req.MaxMarkets,
			MaxAccounts:            *req.MaxAccounts,
			MaxOpenOrders:          *req.MaxOpenOrders,
			MaxOpenOrdersPerMarket: *req.MaxOpenOrdersPerMarket,
		}
	default:
		WriteError(w, r, errors.New(errors.CodeInvalidRequest,
			"send a preset or the four explicit caps"))
		return
	}

	events, err := a.cell.Submit(r.Context(), engine.Command{
		Tenant: engine.TenantID(tenant),
		Body:   engine.SetLimits{Limits: limits},
	})
	if err != nil {
		WriteError(w, r, err)
		return
	}
	// A preset means caps and nothing else. The ingress scheduler's budget for this tenant is
	// the plan the router carries on each request (fairness.go PlanHeader), which the control
	// plane derives from the environment's kind and tier; a preset that disagrees with it changes
	// the caps and leaves the rate alone (CLO-182).
	for _, ev := range events {
		if changed, ok := ev.Body.(engine.LimitsChanged); ok {
			WriteJSON(w, http.StatusOK, struct {
				Tenant string     `json:"tenant"`
				Limits limitsBody `json:"limits"`
			}{Tenant: tenant, Limits: limitsBodyOf(changed.Limits)})
			return
		}
	}
	WriteError(w, r, errors.New(errors.CodeInternal, "the engine emitted no limits change"))
}

// DELETE /admin/v1/tenants/{tenant}/keys/{key}: revoke, journaled. The public listener refuses
// the key from the next request on; a second revoke answers not_found, the engine's reading.
func (a *AdminServer) revokeKey(w http.ResponseWriter, r *http.Request) {
	tenant := chi.URLParam(r, "tenant")
	id := chi.URLParam(r, "key")
	if err := a.cell.RevokeKey(r.Context(), engine.TenantID(tenant), engine.KeyID(id)); err != nil {
		WriteError(w, r, err)
		return
	}
	WriteJSON(w, http.StatusOK, struct {
		ID      string `json:"id"`
		Revoked bool   `json:"revoked"`
	}{ID: id, Revoked: true})
}

// POST /admin/v1/tenants/{tenant}/halt: halt every open market of this tenant through the
// breaker's own journaled path (gateway/breaker.go), an UpdateMarket setting status halted and
// HaltReason. Reason is required and non-empty, an operator halt always says why. Answers the
// markets this call halted; an already halted or closed market is skipped, not an error, and a
// market that is not this tenant's is never seen in the first place because Markets(tenant)
// only ever lists this tenant's own.
func (a *AdminServer) haltTenant(w http.ResponseWriter, r *http.Request) {
	tenant := engine.TenantID(chi.URLParam(r, "tenant"))
	var req struct {
		Reason string `json:"reason"`
	}
	if _, ok := decode(w, r, &req); !ok {
		return
	}
	if req.Reason == "" {
		WriteError(w, r, errors.New(errors.CodeInvalidRequest, "reason is required").WithParam("reason"))
		return
	}
	open, err := a.adminReads().OpenMarkets(OpenMarketsReq{Tenant: tenant})
	if err != nil {
		WriteError(w, r, err)
		return
	}
	halted := []string{}
	for _, m := range open.Markets {
		status := engine.MarketStatusHalted
		if _, err := a.cell.Submit(r.Context(), engine.Command{
			Tenant: tenant,
			Body: engine.UpdateMarket{
				Market:     m.ID,
				Status:     &status,
				HaltReason: req.Reason,
			},
		}); err != nil {
			WriteError(w, r, err)
			return
		}
		halted = append(halted, m.Symbol)
	}
	WriteJSON(w, http.StatusOK, struct {
		Halted []string `json:"halted"`
	}{halted})
}

// POST /admin/v1/tenants/{tenant}/resume: reopen exactly the markets named, the same list halt
// handed back. A symbol that does not belong to this tenant, is not halted, or does not exist is
// skipped, not an error, matching the not_found posture the rest of the admin surface already
// takes on a cross-tenant reference. Reopening submits the breaker's own UpdateMarket path back
// to open, which clears HaltReason and fires the existing market.opened webhook exactly as any
// other open transition does.
func (a *AdminServer) resumeTenant(w http.ResponseWriter, r *http.Request) {
	tenant := engine.TenantID(chi.URLParam(r, "tenant"))
	var req struct {
		Markets []string `json:"markets"`
	}
	if _, ok := decode(w, r, &req); !ok {
		return
	}
	resumed := []string{}
	for _, symbol := range req.Markets {
		got, err := a.adminReads().MarketStatus(MarketStatusReq{Tenant: tenant, Symbol: symbol})
		if err != nil {
			WriteError(w, r, err)
			return
		}
		if !got.Found || got.Status != engine.MarketStatusHalted {
			continue
		}
		status := engine.MarketStatusOpen
		if _, err := a.cell.Submit(r.Context(), engine.Command{
			Tenant: tenant,
			Body: engine.UpdateMarket{
				Market: got.Market,
				Status: &status,
			},
		}); err != nil {
			WriteError(w, r, err)
			return
		}
		resumed = append(resumed, symbol)
	}
	WriteJSON(w, http.StatusOK, struct {
		Resumed []string `json:"resumed"`
	}{resumed})
}

// GET /admin/v1/tenants/{tenant}/quiesce: the runbook's second step, read only. Queued is the
// ingress scheduler's depth for this tenant, applied_seq is the engine's own position
// (Cell.Applied), and the projection lag fields are null until a projection is wired
// (WithProjectionHealth), because a cell with no projection is a perfectly ordinary deployment.
func (a *AdminServer) quiesceTenant(w http.ResponseWriter, r *http.Request) {
	tenant := engine.TenantID(chi.URLParam(r, "tenant"))
	applied, err := a.cell.Applied()
	if err != nil {
		WriteError(w, r, err)
		return
	}
	queued := a.cell.scheduler.Depth(tenant)
	var (
		lagSeq     *uint64
		lagSeconds *float64
	)
	if a.projectionHealth != nil {
		lag := a.projectionHealth()
		seq, seconds := lag.Seq, lag.Seconds
		lagSeq, lagSeconds = &seq, &seconds
	}
	WriteJSON(w, http.StatusOK, struct {
		Queued               int      `json:"queued"`
		AppliedSeq           uint64   `json:"applied_seq"`
		ProjectionLagSeq     *uint64  `json:"projection_lag_seq"`
		ProjectionLagSeconds *float64 `json:"projection_lag_seconds"`
	}{queued, applied, lagSeq, lagSeconds})
}

// snapshotTenant streams one tenant as a snapshot, stamped with the last applied sequence. The
// tenant hash rides a header so the verify step needs no second call.
func (a *AdminServer) snapshotTenant(w http.ResponseWriter, r *http.Request) {
	tenant := engine.TenantID(chi.URLParam(r, "tenant"))
	snap, err := a.adminReads().SnapshotTenant(SnapshotTenantReq{Tenant: tenant})
	if err != nil {
		WriteError(w, r, err)
		return
	}
	if !snap.Seen {
		WriteError(w, r, errors.New(errors.CodeNotFound,
			"no such tenant: %s", tenant).WithParam("tenant"))
		return
	}
	if snap.Failure != "" {
		WriteError(w, r, errors.New(errors.CodeInternal, "snapshotting: %s", snap.Failure))
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Clobber-Tenant-Hash", hex.EncodeToString(snap.Hash[:]))
	w.Write(snap.Snapshot)
}

// tenantHash answers the verify step: the tenant's ledger fingerprint, compared byte for byte
// across the move before the routing flip.
func (a *AdminServer) tenantHash(w http.ResponseWriter, r *http.Request) {
	tenant := engine.TenantID(chi.URLParam(r, "tenant"))
	got, err := a.adminReads().TenantHash(TenantHashReq{Tenant: tenant})
	if err != nil {
		WriteError(w, r, err)
		return
	}
	WriteJSON(w, http.StatusOK, struct {
		Tenant string `json:"tenant"`
		Hash   string `json:"hash"`
	}{string(tenant), hex.EncodeToString(got.Hash[:])})
}

// mergeTenant journals the arrival: the request body is the snapshot the source produced.
//
// The body becomes one journal record (engine.MergeTenant carries the whole snapshot), so the
// one size this handler enforces is the journal's own record bound, journal.MaxRecord, named
// here rather than restated. It used to read the body through a 64 MiB limit of its own, which
// silently truncated a 242 MB tenant into a snapshot that journaled, failed to restore, and left
// the migration to die at its hash step (docs/DECISIONS.md, 2026-09-01). A body the journal could
// not hold is now refused before anything is journaled: by Content-Length when the client
// declares one, so nothing is read; by the count when it does not; and by the journal's own
// refusal as the backstop, since the command envelope adds a few bytes to the body and the
// journal, not this handler, is the authority on what fits. That last refusal writes nothing
// and consumes no sequence (journal.ErrRecordTooLarge), so the cell is exactly as it was.
func (a *AdminServer) mergeTenant(w http.ResponseWriter, r *http.Request) {
	tenant := engine.TenantID(chi.URLParam(r, "tenant"))
	if r.ContentLength > journal.MaxRecord {
		WriteError(w, r, errSnapshotTooLarge(fmt.Sprintf("%d bytes", r.ContentLength)))
		return
	}
	snap, err := io.ReadAll(io.LimitReader(r.Body, journal.MaxRecord+1))
	if err != nil || len(snap) == 0 {
		WriteError(w, r, errors.New(errors.CodeInvalidRequest,
			"the request body is the tenant snapshot").WithParam("snapshot"))
		return
	}
	if len(snap) > journal.MaxRecord {
		WriteError(w, r, errSnapshotTooLarge(fmt.Sprintf("more than %d bytes", journal.MaxRecord)))
		return
	}
	// Decode here, on this goroutine, not on the engine's: a tenant of tens of megabytes
	// takes hundreds of milliseconds to restore, and every other tenant of this cell would
	// wait for it. The journal carries the bytes and a replay decodes them itself into the
	// identical state (engine.MergeTenant.Prepared); a snapshot that does not restore is
	// refused before anything is journaled.
	prepared, err := engine.PrepareTenantSnapshot(snap)
	if err != nil {
		WriteError(w, r, err)
		return
	}
	if _, err := a.cell.Submit(r.Context(), engine.Command{
		Tenant: tenant,
		Body:   engine.MergeTenant{Snapshot: snap, Prepared: prepared},
	}); err != nil {
		if stdIs(err, journal.ErrRecordTooLarge) {
			// The journal's message carries the encoded size and the bound it refused at.
			err = errors.New(errors.CodeInvalidRequest,
				"the tenant snapshot does not fit one journal record: %v", err).WithParam("snapshot")
		}
		WriteError(w, r, err)
		return
	}
	got, err := a.adminReads().TenantHash(TenantHashReq{Tenant: tenant})
	if err != nil {
		WriteError(w, r, err)
		return
	}
	WriteJSON(w, http.StatusOK, struct {
		Tenant string `json:"tenant"`
		Hash   string `json:"hash"`
	}{string(tenant), hex.EncodeToString(got.Hash[:])})
}

// errSnapshotTooLarge is the catalog's refusal for a merge body the journal cannot hold as one
// record. invalid_request with param snapshot rather than a code of its own: the catalog has no
// request-too-large row and nothing outside errors/ may invent one; the message carries the
// size, the bound and the bound's name, which is what an operator reading the migration's failed
// step needs.
func errSnapshotTooLarge(size string) error {
	return errors.New(errors.CodeInvalidRequest,
		"the tenant snapshot is %s and a merge is one journal record: the record bound is %d bytes (journal.MaxRecord)",
		size, int64(journal.MaxRecord)).WithParam("snapshot")
}

// handOverWebhooks reassigns this cell's pending webhook deliveries for one tenant to the cell
// named in the body. It is the migration step between merge and evict: the evict is what makes
// the source's dispatcher cancel every row still in backoff (it rechecks the registration
// against engine state the evict has just removed), and the target cannot re-enqueue them
// because those events happened before the merge and are not in its log.
//
// Not a journaled command, on purpose: the delivery queue is the query side, rebuilt from the
// event stream, and which cell owns a pending row is not engine state. A cell with no projection
// answers zero rather than 501, because that answer is the truth: with no projection there is no
// queue on this cell to hand over.
func (a *AdminServer) handOverWebhooks(w http.ResponseWriter, r *http.Request) {
	tenant := engine.TenantID(chi.URLParam(r, "tenant"))
	var req struct {
		ToCell string `json:"to_cell"`
	}
	if _, ok := decode(w, r, &req); !ok {
		return
	}
	if req.ToCell == "" {
		WriteError(w, r, errors.New(errors.CodeInvalidRequest, "to_cell is required").WithParam("to_cell"))
		return
	}
	var moved int64
	if a.webhookHandover != nil {
		n, err := a.webhookHandover(r.Context(), tenant, req.ToCell)
		if err != nil {
			WriteError(w, r, errors.New(errors.CodeInternal,
				"handing over the webhook queue: %v", err))
			return
		}
		moved = n
	}
	WriteJSON(w, http.StatusOK, struct {
		HandedOver int64 `json:"handed_over"`
	}{moved})
}

// evictTenant journals the departure. Destructive, so the tenant's own name confirms it: the
// same convention the dashboard's resolve dialog uses.
func (a *AdminServer) evictTenant(w http.ResponseWriter, r *http.Request) {
	tenant := engine.TenantID(chi.URLParam(r, "tenant"))
	if r.URL.Query().Get("confirm") != string(tenant) {
		WriteError(w, r, errors.New(errors.CodeInvalidRequest,
			"evicting a tenant removes its state from this cell; confirm with ?confirm=%s", tenant).
			WithParam("confirm"))
		return
	}
	if _, err := a.cell.Submit(r.Context(), engine.Command{
		Tenant: tenant,
		Body:   engine.EvictTenant{Tenant: tenant},
	}); err != nil {
		WriteError(w, r, err)
		return
	}
	WriteJSON(w, http.StatusOK, struct {
		Tenant  string `json:"tenant"`
		Evicted bool   `json:"evicted"`
	}{string(tenant), true})
}
