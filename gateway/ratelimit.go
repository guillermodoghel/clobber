package gateway

import (
	"net/http"
	"time"

	"github.com/clobberhq/clobber/errors"
	"github.com/clobberhq/clobber/internal/ratelimit"
)

// The per-key rate limit at the HTTP edge, per the contract's Rate limits section: token bucket,
// continuous refill, Clobber-RateLimit-Limit / -Remaining / -Reset on every response, and a 429
// with rate_limited plus Retry-After when the bucket is empty.
//
// The bucket itself lives in internal/ratelimit, shared with router (W7-C3,
// docs/MILESTONES.md M5.2: "edge rate limiting... moves here") so the two produce byte-identical
// headers and 429 bodies for the same bucket state. This server's public listener still limits,
// for the Dedicated direct path; its router-fed listener never does (WithRouterFed), because the
// router already limited before proxying.
//
// This is deliberately not the per-tenant ingress queueing in fairness.go. That decides whose
// journaled command the engine serves next; this refuses excess requests before they cost anything,
// keyed by API key, which is the unit the contract's table meters. The real plan rates arrive with
// the control plane; until then one configurable rate covers every key on the server, set by
// WithRateLimit.
//
// Header semantics, since the contract names the headers without defining their values (recorded
// as an ambiguity reading): Limit is the bucket capacity (the burst), Remaining is how many
// requests the bucket can serve right now, Reset is whole seconds until the bucket is full again
// (0 when it already is). Retry-After is whole seconds until at least one request is affordable,
// at least 1, as the contract's "in seconds" requires.

// defaultRatePerSecond and defaultRateBurst mirror internal/ratelimit's defaults: 100 sustained
// requests per second with a burst of 200 per key. A placeholder founder call pending the control
// plane's per-plan rates; the contract's table (20 to 1000 other REST requests per second
// depending on plan) brackets it.
const (
	defaultRatePerSecond = ratelimit.DefaultRatePerSecond
	defaultRateBurst     = ratelimit.DefaultRateBurst
)

// newRateLimiter builds a limiter, or nil when every scope of every class is disabled, which
// disables edge limiting entirely (the Dedicated "unmetered" row).
func newRateLimiter(r ratelimit.ClassRates) *ratelimit.Limiter {
	return ratelimit.New(r)
}

// withRateLimit charges the key, account and tenant buckets, on the request's class (CLO-76:
// ratelimit.Classify, the same function router uses, so the two never charge a request to
// different buckets), and stamps the documented headers on every response that has a key to
// meter. It runs after auth on purpose: an unauthenticated request has no identity to charge
// (recorded as an ambiguity reading; the 401 path carries no rate limit headers).
func (s *Server) withRateLimit(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if s.limiter == nil {
			next.ServeHTTP(w, r)
			return
		}
		hash, ok := r.Context().Value(ctxAuthHash).([32]byte)
		if !ok {
			next.ServeHTTP(w, r)
			return
		}
		// The account is whatever the request named, and most requests name none: the account
		// bucket is charged only when there is an account to charge, which is the limiter's own
		// rule. Clobber-Account is the same header the order endpoints read.
		id := ratelimit.Identity{
			Key:     hash,
			Tenant:  string(AuthedKey(r).TenantID),
			Account: r.Header.Get("Clobber-Account"),
		}
		class := ratelimit.Classify(r.Method, r.URL.Path)
		if allowed, _ := s.limiter.Check(w, id, class, time.Now()); !allowed {
			WriteError(w, r, errors.New(errors.CodeRateLimited, ratelimit.Message))
			return
		}
		next.ServeHTTP(w, r)
	})
}
