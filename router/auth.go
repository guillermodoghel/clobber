package router

import (
	"net/http"
	"strings"

	"github.com/clobberhq/clobber/controlplane/routing"
	"github.com/clobberhq/clobber/engine"
	"github.com/clobberhq/clobber/errors"
	"github.com/clobberhq/clobber/gateway"
	"github.com/clobberhq/clobber/internal/clog"
)

// unauthorized is the exact message the gateway gives for the same failure mode: a probing
// caller learns nothing from the difference between the router and the cell.
var unauthorized = errors.New(errors.CodeInvalidAPIKey,
	"Provide a valid API key as a bearer token: Authorization: Bearer ck_test_...")

// Authenticated is the result of resolving a request to a tenant and, from the current table,
// the cell that tenant lives on.
type Authenticated struct {
	Tenant engine.TenantID
	Cell   routing.Cell
	// KeyHash is the sha256 of the ck_ secret key that identified the request, valid only when
	// HasKeyHash is true. It is the identity the edge rate limiter (W7-C3) meters on, the same
	// hash gateway's own withAuth computes for the exact same bucket. Neither a pk_ publishable
	// key nor the Dedicated hostname path carries a secret key to hash, so those requests carry
	// no bucket to charge, exactly like an unauthenticated request at the gateway's own limiter.
	KeyHash    [32]byte
	HasKeyHash bool
}

// Authenticate resolves r to a tenant and a cell using h, the router's current routing table.
// Three paths, tried in order:
//
//  1. Authorization: Bearer ck_... -> sha256 -> tenant via the key index.
//  2. Authorization: Bearer pk_... -> tenant via the publishable key index.
//  3. dedicatedHostSuffix is non-empty and r.Host ends with it -> the tenant is the environment
//     id named by the first label of the host (the Dedicated per-environment hostname path,
//     e.g. env_abc123.clobberhq.com). The cell still runs its full auth stack on this path
//     (docs/MILESTONES.md M5.2); the router only needs the tenant to pick a cell.
//
// An unknown key or an unrecognized host answers invalid_api_key (401): one code for every way
// a caller fails to identify a tenant, so a probe learns nothing about which keys or
// environments exist. A recognized tenant with no cell, or whose cell is mid-migration away with
// no target chosen yet, answers cell_unavailable (503).
//
// fallbackCellID is W9-C5's escape hatch: while a fleet cell's tenants and keys are still being
// backfilled into the control plane (see controlplane/reconcile.go), a ck_ or pk_ credential the
// table does not recognize is sent to this cell instead of being refused, on the theory that the
// cell itself already knows the credential and will authenticate it. Empty disables the fallback
// entirely, the same as if it were never configured. Every request that takes this path is
// logged as event unknown_key_fallback, so an operator watching the fleet's logs can tell when
// the count has reached zero, the signal that every key has been reconciled and the flag can be
// dropped.
func Authenticate(h *Holder, r *http.Request, dedicatedHostSuffix string, fallbackCellID routing.CellID, log clog.Logger) (Authenticated, error) {
	tenant, hash, hasHash, ok := tenantOf(h, r, dedicatedHostSuffix)
	if !ok {
		if fallbackCellID != "" && hasUnrecognizedCredential(r) {
			if cell, cok := h.Cell(fallbackCellID); cok {
				log.Warn().Str("event", "unknown_key_fallback").Str("cell_id", string(fallbackCellID)).
					Str("path", r.URL.Path).Msg("routing a credential the table does not know to the fallback cell")
				return Authenticated{Cell: cell}, nil
			}
		}
		return Authenticated{}, unauthorized
	}
	cell, ok := h.CellForTenant(tenant)
	if !ok {
		return Authenticated{}, errors.New(errors.CodeCellUnavailable,
			"No cell is currently available for this tenant. Retry shortly.")
	}
	return Authenticated{Tenant: tenant, Cell: cell, KeyHash: hash, HasKeyHash: hasHash}, nil
}

// hasUnrecognizedCredential reports whether r carries a ck_ or pk_ bearer credential at all: the
// fallback only ever applies to a credential the table failed to resolve, never to a request
// that presented no credential (or an unrecognized Dedicated host) in the first place, which
// stays a plain 401.
func hasUnrecognizedCredential(r *http.Request) bool {
	raw, cut := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !cut {
		return false
	}
	return strings.HasPrefix(raw, "ck_") || strings.HasPrefix(raw, "pk_")
}

func tenantOf(h *Holder, r *http.Request, dedicatedHostSuffix string) (tenant engine.TenantID, hash [32]byte, hasHash, ok bool) {
	if raw, cut := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer "); cut {
		switch {
		case strings.HasPrefix(raw, "ck_"):
			hash = gateway.HashKey(raw)
			tenant, ok = h.TenantByKeyHash(hash)
			return tenant, hash, ok, ok
		case strings.HasPrefix(raw, "pk_"):
			tenant, ok = h.TenantByPublishableKey(raw)
			return tenant, hash, false, ok
		}
	}
	if dedicatedHostSuffix == "" {
		return "", hash, false, false
	}
	tenant, ok = dedicatedTenant(h, r.Host, dedicatedHostSuffix)
	return tenant, hash, false, ok
}

// dedicatedTenant resolves a Dedicated hostname to a tenant the table actually knows: placed
// (Tenants) or mid-migration (Migrating). The shared hostnames live under the same suffix
// (api-sandbox.clobberhq.com, feed-sandbox.clobberhq.com next to env_abc123.clobberhq.com), so
// the first label alone is not enough: on 2026-09-01 the tunnel's first move onto the router
// answered every unauthenticated request 503 cell_unavailable, because "api-sandbox" parsed as
// a tenant with no cell, and the feed would have closed every connection 1013 for the same
// reason. A label the table does not know is not a tenant, and the caller falls through to
// the credential (REST: 401; WS: the first frame), which is what identifies the environment.
func dedicatedTenant(h *Holder, host, suffix string) (engine.TenantID, bool) {
	tenant, ok := tenantFromHost(host, suffix)
	if !ok {
		return "", false
	}
	if _, placed := h.CellIDForTenant(tenant); placed {
		return tenant, true
	}
	if _, migrating := h.Migration(tenant); migrating {
		return tenant, true
	}
	return "", false
}

// tenantFromHost extracts the environment id from a Dedicated hostname: the first label, with
// suffix trimmed off. host may carry a port (net/http does not strip it); that is trimmed first.
func tenantFromHost(host, suffix string) (engine.TenantID, bool) {
	if h, _, ok := strings.Cut(host, ":"); ok {
		host = h
	}
	if !strings.HasSuffix(host, suffix) {
		return "", false
	}
	label := strings.TrimSuffix(host, suffix)
	label = strings.TrimSuffix(label, ".")
	if label == "" || strings.Contains(label, ".") {
		return "", false
	}
	return engine.TenantID(label), true
}
