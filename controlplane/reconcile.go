package controlplane

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/url"

	"github.com/go-chi/chi/v5"

	"github.com/clobberhq/clobber/controlplane/routing"
	"github.com/clobberhq/clobber/engine"
	"github.com/clobberhq/clobber/errors"
)

// reconcile.go implements W9-C5: every key minted before the control plane existed (env_demo,
// env_solada, every self-serve sandbox key on sandbox-1) is unknown to the routing table, so
// putting a router in front of a cell that predates the control plane would answer 401 to all of
// them. POST /cp/v1/cells/{id}/reconcile walks that cell's own admin API, the source of truth for
// what tenants and keys it actually holds, and fills the store with whatever this package's index
// is missing, then publishes once. It never removes anything: a tenant or key the store already
// knows about but the cell does not is a different problem (an orphan, or a tenant mid-migration
// away), out of this card's scope.

// reconcileTenantRow mirrors gateway/admin.go's listTenants row: only ID is read here, so Limits
// is left off rather than decoded and discarded.
type reconcileTenantRow struct {
	ID string `json:"id"`
}

// reconcileKeyRow mirrors gateway/admin.go's adminKeyRow (W9-C5's GET
// /admin/v1/tenants/{tenant}/keys): id, hex sha256 hash, role and live flag, no plaintext.
type reconcileKeyRow struct {
	ID   string `json:"id"`
	Hash string `json:"hash"`
	Live bool   `json:"live"`
}

// reconcileResponse is the wire shape of a successful POST /cp/v1/cells/{id}/reconcile: how many
// rows this call actually added, so an operator can tell a no-op reconcile (already caught up)
// from one that just backfilled a cell's worth of history.
type reconcileResponse struct {
	CellID       string `json:"cell_id"`
	TenantsAdded int    `json:"tenants_added"`
	KeysAdded    int    `json:"keys_added"`
}

// postReconcile implements POST /cp/v1/cells/{id}/reconcile.
func (s *Server) postReconcile(w http.ResponseWriter, r *http.Request) {
	id := routing.CellID(chi.URLParam(r, "id"))
	ctx := r.Context()

	cell, err := s.store.Cell(ctx, id)
	if err == ErrNotFound {
		writeError(w, r, errors.New(errors.CodeNotFound, "no such cell"))
		return
	}
	if err != nil {
		writeError(w, r, errors.New(errors.CodeInternal, "reading cell %s: %v", id, err))
		return
	}

	cellTenants, cerr := s.cellListTenants(ctx, cell)
	if cerr != nil {
		writeError(w, r, cerr)
		return
	}

	knownTenants, err := s.store.Tenants(ctx)
	if err != nil {
		writeError(w, r, errors.New(errors.CodeInternal, "listing tenants: %v", err))
		return
	}
	haveTenant := make(map[engine.TenantID]bool, len(knownTenants))
	for _, t := range knownTenants {
		haveTenant[t.ID] = true
	}

	tenantsAdded := 0
	for _, tid := range cellTenants {
		tenant := engine.TenantID(tid)
		if haveTenant[tenant] {
			continue
		}
		t := Tenant{
			ID:     tenant,
			Cell:   cell.Cell.ID,
			Kind:   TenantSandbox,
			Tier:   TierShared,
			Region: cell.Cell.Region,
		}
		if err := s.store.PutTenant(ctx, t); err != nil {
			writeError(w, r, errors.New(errors.CodeInternal, "storing tenant %s: %v", tid, err))
			return
		}
		haveTenant[tenant] = true
		tenantsAdded++
	}

	knownKeys, err := s.store.Keys(ctx)
	if err != nil {
		writeError(w, r, errors.New(errors.CodeInternal, "listing keys: %v", err))
		return
	}

	keysAdded := 0
	for _, tid := range cellTenants {
		keys, cerr := s.cellListKeys(ctx, cell, tid)
		if cerr != nil {
			writeError(w, r, cerr)
			return
		}
		for _, k := range keys {
			raw, err := hex.DecodeString(k.Hash)
			if err != nil || len(raw) != 32 {
				writeError(w, r, errors.New(errors.CodeInternal,
					"cell %s returned a malformed key hash for %s/%s: %q", id, tid, k.ID, k.Hash))
				return
			}
			var hash [32]byte
			copy(hash[:], raw)
			if _, ok := knownKeys[hash]; ok {
				continue
			}
			if err := s.store.PutKey(ctx, hash, k.ID, engine.TenantID(tid)); err != nil {
				writeError(w, r, errors.New(errors.CodeInternal,
					"storing key %s for tenant %s: %v", k.ID, tid, err))
				return
			}
			knownKeys[hash] = engine.TenantID(tid)
			keysAdded++
		}
	}

	if _, err := s.publishTenantsAndKeys(ctx); err != nil {
		writeError(w, r, errors.New(errors.CodeInternal, "publishing routing table: %v", err))
		return
	}

	writeJSON(w, http.StatusOK, reconcileResponse{
		CellID:       string(id),
		TenantsAdded: tenantsAdded,
		KeysAdded:    keysAdded,
	})
}

// cellListTenants calls GET {AdminURL}/admin/v1/tenants on cell, the same request
// gateway/admin.go's listTenants handles, and returns just the tenant ids.
func (s *Server) cellListTenants(ctx context.Context, cell CellRecord) ([]string, *errors.Error) {
	status, body, cerr := s.cellRequest(ctx, cell, http.MethodGet, "/admin/v1/tenants", nil)
	if cerr != nil {
		return nil, cerr
	}
	if status != http.StatusOK {
		return nil, errors.New(errors.CodeInternal,
			"cell %s refused to list tenants: status %d: %s", cell.Cell.ID, status, string(body))
	}
	var parsed struct {
		Data []reconcileTenantRow `json:"data"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return nil, errors.New(errors.CodeInternal, "decoding tenants response: %v", err)
	}
	out := make([]string, len(parsed.Data))
	for i, t := range parsed.Data {
		out[i] = t.ID
	}
	return out, nil
}

// cellListKeys calls GET {AdminURL}/admin/v1/tenants/{tenant}/keys on cell (W9-C5's gateway
// half), and returns the tenant's key rows.
func (s *Server) cellListKeys(ctx context.Context, cell CellRecord, tenant string) ([]reconcileKeyRow, *errors.Error) {
	status, body, cerr := s.cellRequest(ctx, cell, http.MethodGet,
		"/admin/v1/tenants/"+url.PathEscape(tenant)+"/keys", nil)
	if cerr != nil {
		return nil, cerr
	}
	if status != http.StatusOK {
		return nil, errors.New(errors.CodeInternal,
			"cell %s refused to list keys for %s: status %d: %s", cell.Cell.ID, tenant, status, string(body))
	}
	var parsed struct {
		Keys []reconcileKeyRow `json:"keys"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return nil, errors.New(errors.CodeInternal, "decoding keys response: %v", err)
	}
	return parsed.Keys, nil
}
