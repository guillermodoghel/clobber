package controlplane

// The cell-wide hold (CLO-144): the router's migration hold, published for every tenant of a
// cell at once, so a restart of the cell's gateway costs its clients latency and not errors.
//
// router.MigrationHold parks a tenant's REST, GET and POST alike, while the routing table
// carries Migrating{From: cell, To: ""} for it, and releases the queue on the publish that
// removes the entry (router/flip.go). announceMigration publishes that shape for one tenant
// before a move; this file publishes it for every tenant whose Tenants entry points at a cell,
// in one table version, and clears exactly those entries again in one more. The deploy script
// (deploy/sandbox/stage-unit.sh) calls the two around clobber-gateway's restart, with a trap
// that releases on any exit path. On top of that the control plane lets a hold nobody released
// expire at twice its own deadline, on the migration scheduler's tick: a cell must never stay
// parked behind a script that died between the two calls.
//
// The engine's restart needs none of this: the gateway holds a submit itself while it dials
// the next engine (gateway/link.go, engineHold). The gateway IS the door, so its hold has to
// live in front of it, and the router already is.

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"sort"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/clobberhq/clobber/controlplane/routing"
	"github.com/clobberhq/clobber/engine"
	"github.com/clobberhq/clobber/errors"
)

// defaultHoldDeadlineMS is the bound a hold carries when the request names none: the same
// 15 s CLOBBER_DEPLOY_HOLD_MS gives a migration in deploy-bluegreen.sh, an order of magnitude
// over the measured gateway restart (docs/measurements/2026-09-04-split-cell-on-the-box.md,
// run 4: about 0.6 s of door).
const defaultHoldDeadlineMS = 15000

// cellHold is what the server remembers about one cell's hold: which tenants it parked, so
// the release removes those and not a migration's own announce (which reads the same
// {From: cell, To: ""} until its flip names the target), and when it expires on its own. A
// released hold leaves an empty record behind (no tenants, zero expiry), which is how a
// repeated DELETE knows there is nothing of its own left to remove.
type cellHold struct {
	tenants   map[engine.TenantID]struct{}
	expiresAt time.Time
}

type postHoldRequest struct {
	HoldDeadlineMs int `json:"hold_deadline_ms"`
}

// holdDTO is the answer to both routes: the version that carries the change and the tenants
// it touched (held on POST, released on DELETE). An empty list with an unchanged version is
// the idempotent second call.
type holdDTO struct {
	Cell           string   `json:"cell"`
	Version        uint64   `json:"version"`
	Tenants        []string `json:"tenants"`
	HoldDeadlineMs int      `json:"hold_deadline_ms,omitempty"`
	ExpiresAt      string   `json:"expires_at,omitempty"`
}

// postCellHold implements POST /cp/v1/cells/{id}/hold.
func (s *Server) postCellHold(w http.ResponseWriter, r *http.Request) {
	id := routing.CellID(chi.URLParam(r, "id"))
	ctx := r.Context()
	var req postHoldRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil && err != io.EOF {
		writeError(w, r, errors.New(errors.CodeInvalidRequest, "malformed JSON body"))
		return
	}
	if req.HoldDeadlineMs < 0 || req.HoldDeadlineMs > maxHoldDeadlineMS {
		writeError(w, r, errors.New(errors.CodeInvalidRequest,
			"hold_deadline_ms must be between 0 and %d", maxHoldDeadlineMS).WithParam("hold_deadline_ms"))
		return
	}
	if req.HoldDeadlineMs == 0 {
		req.HoldDeadlineMs = defaultHoldDeadlineMS
	}
	if !s.cellExists(w, r, id) {
		return
	}
	version, held, expiresAt, err := s.holdCell(ctx, id, req.HoldDeadlineMs)
	if err != nil {
		writeError(w, r, errors.New(errors.CodeInternal, "publishing the hold: %v", err))
		return
	}
	writeJSON(w, http.StatusOK, holdDTO{
		Cell:           string(id),
		Version:        version,
		Tenants:        tenantStrings(held),
		HoldDeadlineMs: req.HoldDeadlineMs,
		ExpiresAt:      expiresAt.UTC().Format(time.RFC3339),
	})
}

// deleteCellHold implements DELETE /cp/v1/cells/{id}/hold.
func (s *Server) deleteCellHold(w http.ResponseWriter, r *http.Request) {
	id := routing.CellID(chi.URLParam(r, "id"))
	if !s.cellExists(w, r, id) {
		return
	}
	version, released, err := s.releaseCell(r.Context(), id)
	if err != nil {
		writeError(w, r, errors.New(errors.CodeInternal, "publishing the release: %v", err))
		return
	}
	writeJSON(w, http.StatusOK, holdDTO{Cell: string(id), Version: version, Tenants: tenantStrings(released)})
}

// cellExists answers the cell's existence and writes the error when it does not, the same
// two answers deleteCell gives.
func (s *Server) cellExists(w http.ResponseWriter, r *http.Request, id routing.CellID) bool {
	if _, err := s.store.Cell(r.Context(), id); err == ErrNotFound {
		writeError(w, r, errors.New(errors.CodeNotFound, "no such cell"))
		return false
	} else if err != nil {
		writeError(w, r, errors.New(errors.CodeInternal, "reading cell: %v", err))
		return false
	}
	return true
}

// holdCell is the one publish: Migrating{From: cell, To: ""} for every tenant the table pins
// to the cell and that is not already migrating (an in-flight migration owns its entry),
// Tenants untouched. It answers the version that carries the entries; when nothing needed
// adding, the current version and no publish, which is what makes a second POST harmless.
// The expiry is set from this call either way, so a repeated POST extends the hold.
func (s *Server) holdCell(ctx context.Context, cell routing.CellID, holdDeadlineMS int) (version uint64, held []engine.TenantID, expiresAt time.Time, err error) {
	version, held, err = s.announceHold(ctx, cell, holdDeadlineMS, func(prev routing.Table) []engine.TenantID {
		var picked []engine.TenantID
		for tenant, on := range prev.Tenants {
			if on != cell {
				continue
			}
			if _, migrating := prev.Migrating[tenant]; migrating {
				continue
			}
			picked = append(picked, tenant)
		}
		sortTenants(picked)
		return picked
	})
	if err != nil {
		return 0, nil, time.Time{}, err
	}
	expiresAt = s.migrationClock().Add(2 * time.Duration(holdDeadlineMS) * time.Millisecond)
	s.holdMu.Lock()
	h := s.holds[cell]
	if h.tenants == nil {
		h.tenants = make(map[engine.TenantID]struct{}, len(held))
	}
	for _, t := range held {
		h.tenants[t] = struct{}{}
	}
	h.expiresAt = expiresAt
	s.holds[cell] = h
	s.holdMu.Unlock()
	return version, held, expiresAt, nil
}

// releaseCell is the one publish that clears a hold: every Migrating entry reading
// {From: cell, To: ""} that this server's hold added. With no record of the hold (the control
// plane restarted between the two calls, or another instance placed it) it is every entry of
// that shape on the cell, since nothing in the table tells a hold's entry from a migration's
// announce; that is the documented fallback, and the reason the record is kept at all. When
// nothing needed removing, the current version and no publish.
func (s *Server) releaseCell(ctx context.Context, cell routing.CellID) (version uint64, released []engine.TenantID, err error) {
	s.holdMu.Lock()
	h, known := s.holds[cell]
	// The record stays, emptied, rather than going: a second DELETE, or one after the tick
	// already expired the hold, then removes nothing, instead of falling back to the shape
	// rule and taking a migration's announce with it.
	s.holds[cell] = cellHold{tenants: map[engine.TenantID]struct{}{}}
	s.holdMu.Unlock()
	version, released, err = s.retractHold(ctx, func(prev routing.Table) []engine.TenantID {
		var picked []engine.TenantID
		for tenant, m := range prev.Migrating {
			if m.From != cell || m.To != "" {
				continue
			}
			if _, mine := h.tenants[tenant]; known && !mine {
				continue
			}
			picked = append(picked, tenant)
		}
		sortTenants(picked)
		return picked
	})
	if err != nil && known {
		// The publish failed, so the routers still hold: put the record back, so the expiry
		// clears it even if nobody calls again.
		s.holdMu.Lock()
		if cur := s.holds[cell]; len(cur.tenants) == 0 && cur.expiresAt.IsZero() {
			s.holds[cell] = h
		}
		s.holdMu.Unlock()
	}
	return version, released, err
}

// expireHolds releases every cell hold past its expiry, with the same publish DELETE makes.
// The migration scheduler's tick calls it (RunScheduledMigrationsOnce), so a hold outlives the
// script that placed it by at most twice its deadline plus one tick.
func (s *Server) expireHolds(ctx context.Context) {
	now := s.migrationClock()
	s.holdMu.Lock()
	var due []routing.CellID
	for cell, h := range s.holds {
		// A zero expiry is a released hold's empty record, not a live hold.
		if !h.expiresAt.IsZero() && !now.Before(h.expiresAt) {
			due = append(due, cell)
		}
	}
	s.holdMu.Unlock()
	for _, cell := range due {
		if _, released, err := s.releaseCell(ctx, cell); err != nil {
			log().Warn().Err(err).Str("cell", string(cell)).Msg("hold: the expiry's publish failed; the routers still hold, and the next tick tries again")
		} else if len(released) > 0 {
			log().Warn().Str("cell", string(cell)).Int("tenants", len(released)).
				Msg("hold: expired and released by the control plane, not by the script that placed it")
		}
	}
}

func sortTenants(ts []engine.TenantID) {
	sort.Slice(ts, func(i, j int) bool { return ts[i] < ts[j] })
}

func tenantStrings(ts []engine.TenantID) []string {
	out := make([]string, len(ts))
	for i, t := range ts {
		out[i] = string(t)
	}
	return out
}
