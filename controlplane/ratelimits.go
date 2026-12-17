package controlplane

import (
	"encoding/json"
	"net/http"

	"github.com/clobberhq/clobber/controlplane/routing"
	"github.com/clobberhq/clobber/errors"
	"github.com/go-chi/chi/v5"
)

// The per-tenant rate ceiling (CLO-227): PUT and DELETE on
// /cp/v1/environments/{env}/rate-limit, the exception a tenant carries instead of the row its
// plan sells. It is an OPERATOR route, not a customer one: raising a ceiling puts load on a box
// somebody else's tenant may share, so the number is chosen against what that box is measured to
// hold, never asked for by the tenant that benefits.
//
// This is deliberately not the same thing as PUT /environments/{env}/limits (keys.go), which
// proxies the ENGINE's object limits (how many markets, accounts and open orders a tenant may
// have) to the cell. Those bound what a tenant may hold; this bounds how fast it may ask.

// rateLimitDTO is the wire shape of the ceiling: sustained requests per second per class, the
// same two classes and the same units as the plan table in internal/ratelimit.
//
// Both fields are POINTERS so that an omitted field is a request error rather than a silent
// zero: 0 is a real value here, "no ceiling on this class", and a caller that meant to raise the
// other class and forgot this one must not switch a bucket off by omission.
type rateLimitDTO struct {
	OrdersPerSecond *int `json:"orders_per_second"`
	OtherPerSecond  *int `json:"other_per_second"`
}

// putRateLimit implements PUT /cp/v1/environments/{env}/rate-limit: record the exception on the
// tenant row and publish, so the routers pick it up on the next table.
func (s *Server) putRateLimit(w http.ResponseWriter, r *http.Request) {
	env := chi.URLParam(r, "env")
	ctx := r.Context()

	var d rateLimitDTO
	if err := json.NewDecoder(r.Body).Decode(&d); err != nil {
		writeError(w, r, errors.New(errors.CodeInvalidRequest, "malformed JSON body: %v", err))
		return
	}
	if d.OrdersPerSecond == nil {
		writeError(w, r, errors.New(errors.CodeInvalidRequest,
			"orders_per_second is required (0 means no ceiling on that class; to go back to the plan's rate, DELETE this route)").
			WithParam("orders_per_second"))
		return
	}
	if d.OtherPerSecond == nil {
		writeError(w, r, errors.New(errors.CodeInvalidRequest,
			"other_per_second is required (0 means no ceiling on that class; to go back to the plan's rate, DELETE this route)").
			WithParam("other_per_second"))
		return
	}
	if *d.OrdersPerSecond < 0 {
		writeError(w, r, errors.New(errors.CodeInvalidRequest, "orders_per_second must not be negative").
			WithParam("orders_per_second"))
		return
	}
	if *d.OtherPerSecond < 0 {
		writeError(w, r, errors.New(errors.CodeInvalidRequest, "other_per_second must not be negative").
			WithParam("other_per_second"))
		return
	}

	t, err := s.findTenant(ctx, env)
	if err == ErrNotFound {
		writeError(w, r, errors.New(errors.CodeNotFound, "no such environment"))
		return
	}
	if err != nil {
		writeError(w, r, errors.New(errors.CodeInternal, "listing tenants: %v", err))
		return
	}

	t.RateLimit = &routing.RateLimit{
		OrdersPerSecond: *d.OrdersPerSecond,
		OtherPerSecond:  *d.OtherPerSecond,
	}
	if err := s.store.PutTenant(ctx, t); err != nil {
		writeError(w, r, errors.New(errors.CodeInternal, "storing tenant: %v", err))
		return
	}
	if _, err := s.publishTenants(ctx); err != nil {
		writeError(w, r, errors.New(errors.CodeInternal, "publishing routing table: %v", err))
		return
	}
	writeJSON(w, http.StatusOK, rateLimitDTO{
		OrdersPerSecond: d.OrdersPerSecond,
		OtherPerSecond:  d.OtherPerSecond,
	})
}

// deleteRateLimit implements DELETE /cp/v1/environments/{env}/rate-limit: drop the exception, so
// the tenant goes back to the row its plan sells, and publish.
//
// Idempotent: a tenant that has no exception is already in the state this asks for, so it
// answers 204 rather than 404. Only a missing ENVIRONMENT is a 404. It still publishes in that
// case, which costs one table version and keeps the rule that every tenant write moves the
// version, rather than making callers reason about which no-ops skip it.
func (s *Server) deleteRateLimit(w http.ResponseWriter, r *http.Request) {
	env := chi.URLParam(r, "env")
	ctx := r.Context()

	t, err := s.findTenant(ctx, env)
	if err == ErrNotFound {
		writeError(w, r, errors.New(errors.CodeNotFound, "no such environment"))
		return
	}
	if err != nil {
		writeError(w, r, errors.New(errors.CodeInternal, "listing tenants: %v", err))
		return
	}

	t.RateLimit = nil
	if err := s.store.PutTenant(ctx, t); err != nil {
		writeError(w, r, errors.New(errors.CodeInternal, "storing tenant: %v", err))
		return
	}
	if _, err := s.publishTenants(ctx); err != nil {
		writeError(w, r, errors.New(errors.CodeInternal, "publishing routing table: %v", err))
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
