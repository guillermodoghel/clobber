package controlplane

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/clobberhq/clobber/controlplane/routing"
	"github.com/clobberhq/clobber/engine"
	"github.com/clobberhq/clobber/errors"
)

// adminCallTimeout bounds one call this package makes to a cell's admin API (create or evict a
// tenant, and the halt, resume, quiesce and hash verbs of a migration), same discipline as the
// scraper's scrapeTimeout: one wedged cell must never hang a placement request forever. It is
// for the verbs whose cost does not depend on the tenant's size; the two calls that move the
// tenant's state are bounded by stateMoveTimeout instead.
const adminCallTimeout = 5 * time.Second

// adminHTTPClient is the client every cellCreateTenant and cellEvictTenant call uses. A package
// var, not a Server field: these calls carry no state beyond the timeout, and every test cell in
// placement_test.go is a plain httptest server on loopback.
var adminHTTPClient = &http.Client{Timeout: adminCallTimeout}

// stateMoveTimeout bounds the two calls that move a tenant's whole state between cells: the
// snapshot read on the source and the merge write on the target (migrate.go, cellSnapshot and
// cellMerge). A state move is proportional to the tenant's size, so it cannot share
// adminCallTimeout: the first real run carried a 242 MB tenant and spent the 5 s before the body
// was through (docs/deploying.md, 2026-09-01). The 5 s stays for the verbs that are not
// proportional to anything. The bound is a context deadline the choreography sets over both
// calls together, because the two are one pipe (the source's response body is the target's
// request body), not a Client.Timeout, which would cap each call on its own.
const stateMoveTimeout = 10 * time.Minute

// stateMoveHTTPClient is the client cellSnapshot and cellMerge use: no Client.Timeout (the
// context deadline is the bound, see stateMoveTimeout) and no connection reuse, because a
// streamed request body cannot be replayed the way a bytes.Reader can, so it must never ride an
// idle connection the target may have closed in the meantime.
var stateMoveHTTPClient = &http.Client{Transport: stateMoveTransport()}

func stateMoveTransport() *http.Transport {
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.DisableKeepAlives = true
	return t
}

// adminKeyDTO mirrors gateway/admin.go's keyBody: the shape of the admin key material a cell
// hands back from POST /admin/v1/tenants. Kept local (this package has no dependency on gateway,
// per server.go's own doc note) rather than imported.
type adminKeyDTO struct {
	ID     string `json:"id"`
	Secret string `json:"secret"`
	Role   string `json:"role"`
	Kind   string `json:"kind"`
}

// createEnvironmentRequest is the wire shape of POST /cp/v1/environments. Kind is the environment
// kind CLAUDE.md's object model defines (sandbox|production|staging); Tier is the cell class
// placement actually decides on (shared|dedicated), independent of Kind, and defaults to shared
// when omitted.
type createEnvironmentRequest struct {
	EnvID             string `json:"env_id"`
	Kind              string `json:"kind"`
	Tier              string `json:"tier,omitempty"`
	Region            string `json:"region"`
	MaintenanceWindow string `json:"maintenance_window,omitempty"`
}

// createEnvironmentResponse is the wire shape of a successful POST /cp/v1/environments: the
// cell's own admin key material, shown once, verbatim.
type createEnvironmentResponse struct {
	EnvID  string      `json:"env_id"`
	CellID string      `json:"cell_id"`
	Region string      `json:"region"`
	Key    adminKeyDTO `json:"key"`
}

// environmentDTO is the wire shape of GET /cp/v1/environments/{env}: the tenant row (both kind
// and tier), without the key material (that is shown once, at creation, never again).
type environmentDTO struct {
	EnvID             string `json:"env_id"`
	CellID            string `json:"cell_id"`
	Region            string `json:"region"`
	Kind              string `json:"kind"`
	Tier              string `json:"tier"`
	MaintenanceWindow string `json:"maintenance_window,omitempty"`
	// RateLimit is the tenant's own ceiling when it carries one (CLO-227), and absent when it
	// is metered at its plan's rate, which is the normal case. Reading it back is how an
	// operator checks an exception without decoding a signed routing table.
	RateLimit *rateLimitDTO `json:"rate_limit,omitempty"`
}

// validateCreateEnvironmentRequest checks the fields the card requires: kind is CLAUDE.md's
// environment kind list, tier is the cell class (defaulted to shared when empty, since the card
// makes tier optional).
func validateCreateEnvironmentRequest(req createEnvironmentRequest) *errors.Error {
	switch {
	case req.EnvID == "":
		return errors.New(errors.CodeInvalidRequest, "env_id is required").WithParam("env_id")
	case req.Kind != string(TenantSandbox) && req.Kind != string(TenantProduction) && req.Kind != string(TenantStaging):
		return errors.New(errors.CodeInvalidRequest, "kind must be \"sandbox\", \"production\" or \"staging\"").WithParam("kind")
	case req.Tier != "" && req.Tier != string(TierShared) && req.Tier != string(TierDedicated):
		return errors.New(errors.CodeInvalidRequest, "tier must be \"shared\" or \"dedicated\"").WithParam("tier")
	case req.Region == "":
		return errors.New(errors.CodeInvalidRequest, "region is required").WithParam("region")
	}
	return nil
}

// tierOf returns req.Tier as a Tier, defaulting to TierShared when the request left it empty.
func tierOf(req createEnvironmentRequest) Tier {
	if req.Tier == "" {
		return TierShared
	}
	return Tier(req.Tier)
}

// postEnvironment implements POST /cp/v1/environments (W6-B3): choose a cell, create the tenant
// on it through the cell's admin API, put its plan's caps on it, record the placement, publish,
// answer with the cell's key material shown once. On a store write failure after the cell call
// succeeded, it evicts the half-made tenant on the cell before answering 500: INVENTORY's
// 2026-08-06 orphans are the reason a tenant must never exist on a cell with no row for it here.
func (s *Server) postEnvironment(w http.ResponseWriter, r *http.Request) {
	var req createEnvironmentRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, r, errors.New(errors.CodeInvalidRequest, "malformed JSON body"))
		return
	}
	if verr := validateCreateEnvironmentRequest(req); verr != nil {
		writeError(w, r, verr)
		return
	}
	ctx := r.Context()
	tier := tierOf(req)

	cell, cerr := s.chooseCell(ctx, tier, req.Region)
	if cerr != nil {
		writeError(w, r, cerr)
		return
	}

	key, cerr := s.cellCreateTenant(ctx, cell, req.EnvID)
	if cerr != nil {
		writeError(w, r, cerr)
		return
	}

	// The caps this environment is admitted against, applied here because nothing else does.
	// A tenant nobody configures sits on the engine's defaultLimits, which is Basic
	// (engine/limits.go): a ceiling sized for a box with ONE tenant on it. Self-serve signup
	// creates sandbox environments that share a cell, so until this call every stranger's
	// sandbox could rest 500,000 orders next to a paying neighbour instead of the free tier's
	// 5,000, and the dashboard read the mismatch back as a "custom" plan.
	//
	// The preset is the same derivation the routing table publishes for the RATE (tenantEntries,
	// routing.PlanFor), and the preset vocabulary is the plan vocabulary (engine.LimitsForPreset
	// takes sandbox, basic and pro), so the two halves of a plan, rate at the router and caps at
	// the engine, cannot be set from different facts and disagree.
	if cerr := s.cellSetLimitsPreset(ctx, cell, req.EnvID, routing.PlanFor(req.Kind, string(tier))); cerr != nil {
		// Same rule as the store write below: an environment must never exist on caps nobody
		// chose, so the half-made tenant goes rather than being left on Basic silently.
		s.cellEvictTenant(ctx, cell, req.EnvID)
		writeError(w, r, cerr)
		return
	}

	tenant := Tenant{
		ID:                engine.TenantID(req.EnvID),
		Cell:              cell.Cell.ID,
		Kind:              TenantKind(req.Kind),
		Tier:              tier,
		Region:            req.Region,
		MaintenanceWindow: req.MaintenanceWindow,
	}
	if err := s.store.PutTenant(ctx, tenant); err != nil {
		// The cell already holds this tenant; undo it rather than leave an orphan.
		s.cellEvictTenant(ctx, cell, req.EnvID)
		writeError(w, r, errors.New(errors.CodeInternal, "storing tenant: %v", err))
		return
	}

	// The cell's first admin key is the one credential the control plane sees in the clear
	// exactly once; index its hash now, or the router answers 401 to the key the dashboard just
	// handed the customer (found on sandbox-1, 2026-08-30).
	if key.Secret != "" {
		hash := sha256.Sum256([]byte(key.Secret))
		if err := s.store.PutKey(ctx, hash, key.ID, tenant.ID); err != nil {
			s.cellEvictTenant(ctx, cell, req.EnvID)
			writeError(w, r, errors.New(errors.CodeInternal, "storing key index: %v", err))
			return
		}
	}

	if _, err := s.publishTenantsAndKeys(ctx); err != nil {
		writeError(w, r, errors.New(errors.CodeInternal, "publishing routing table: %v", err))
		return
	}

	writeJSON(w, http.StatusCreated, createEnvironmentResponse{
		EnvID:  req.EnvID,
		CellID: string(cell.Cell.ID),
		Region: cell.Cell.Region,
		Key:    key,
	})
}

// getEnvironment implements GET /cp/v1/environments/{env}: the tenant row, or 404.
func (s *Server) getEnvironment(w http.ResponseWriter, r *http.Request) {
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
	dto := environmentDTO{
		EnvID:             string(t.ID),
		CellID:            string(t.Cell),
		Region:            t.Region,
		Kind:              string(t.Kind),
		Tier:              string(t.Tier),
		MaintenanceWindow: t.MaintenanceWindow,
	}
	if t.RateLimit != nil {
		orders, other := t.RateLimit.OrdersPerSecond, t.RateLimit.OtherPerSecond
		dto.RateLimit = &rateLimitDTO{OrdersPerSecond: &orders, OtherPerSecond: &other}
	}
	writeJSON(w, http.StatusOK, dto)
}

// deleteEnvironment implements DELETE /cp/v1/environments/{env}: evict on the cell, remove the
// row, publish.
func (s *Server) deleteEnvironment(w http.ResponseWriter, r *http.Request) {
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

	cell, err := s.store.Cell(ctx, t.Cell)
	if err != nil {
		writeError(w, r, errors.New(errors.CodeInternal, "reading cell %s: %v", t.Cell, err))
		return
	}

	// Idempotent by design: a cell that no longer holds the tenant is exactly the state the
	// eviction wanted, so the row and the routing entry still go.
	if cerr := s.cellEvictTenant(ctx, cell, env); cerr != nil && cerr.Code != errors.CodeNotFound {
		writeError(w, r, cerr)
		return
	}
	if err := s.store.DeleteTenant(ctx, t.ID); err != nil {
		writeError(w, r, errors.New(errors.CodeInternal, "deleting tenant: %v", err))
		return
	}
	if _, err := s.publishTenants(ctx); err != nil {
		writeError(w, r, errors.New(errors.CodeInternal, "publishing routing table: %v", err))
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// findTenant looks up one tenant row by env id, ErrNotFound if there is none. Store has no
// single-item tenant read (only Tenants, the list), so this walks it; the tenant count is small
// enough (one row per environment) that this is not worth adding a new Store method for.
func (s *Server) findTenant(ctx context.Context, env string) (Tenant, error) {
	tenants, err := s.store.Tenants(ctx)
	if err != nil {
		return Tenant{}, err
	}
	for _, t := range tenants {
		if string(t.ID) == env {
			return t, nil
		}
	}
	return Tenant{}, ErrNotFound
}

// chooseCell implements the card's placement rule, keyed on tier (never on the environment kind):
// a dedicated tier takes a registered dedicated cell in the region with zero tenants, else 409
// no_capacity; a shared tier takes the shared cell in the region with the largest latest-scrape
// memory_headroom_bytes, skipping cells never scraped or unreachable, else 409 no_capacity. Ties
// break on CellID so the choice is deterministic.
//
// A shared cell is also skipped once it holds its ceiling of tenants (CLO-258, TenantCeiling).
// Self-serve signup means strangers create tenants, and memory headroom is a poor stop: it
// arrives when the box is already in trouble, as a failed sign-up rather than as a decision
// somebody took. The ceiling is the decision, taken in advance.
func (s *Server) chooseCell(ctx context.Context, tier Tier, region string) (CellRecord, *errors.Error) {
	cells, err := s.store.Cells(ctx)
	if err != nil {
		return CellRecord{}, errors.New(errors.CodeInternal, "listing cells: %v", err)
	}
	tenants, err := s.store.Tenants(ctx)
	if err != nil {
		return CellRecord{}, errors.New(errors.CodeInternal, "listing tenants: %v", err)
	}
	counts := make(map[routing.CellID]int, len(tenants))
	for _, t := range tenants {
		counts[t.Cell]++
	}

	if tier == TierDedicated {
		var candidates []CellRecord
		for _, c := range cells {
			if c.Cell.Kind == routing.CellDedicated && c.Cell.Region == region && counts[c.Cell.ID] == 0 {
				candidates = append(candidates, c)
			}
		}
		if len(candidates) == 0 {
			return CellRecord{}, errors.New(errors.CodeNoCapacity,
				"no free dedicated cell in region %s", region)
		}
		sort.Slice(candidates, func(i, j int) bool { return candidates[i].Cell.ID < candidates[j].Cell.ID })
		return candidates[0], nil
	}

	var best CellRecord
	var bestHeadroom int64
	found := false
	// A cell at its tenant ceiling is remembered separately from a cell that is unreachable or
	// out of memory, because the two are different sentences: one is a policy we wrote down and
	// can raise in a POST, the other is a machine in trouble. The refusal says which.
	ceilinged := 0
	for _, c := range cells {
		if c.Cell.Kind != routing.CellShared || c.Cell.Region != region {
			continue
		}
		if limit, unlimited := TenantCeiling(c.MaxTenants); !unlimited && counts[c.Cell.ID] >= limit {
			ceilinged++
			continue
		}
		result, ok := s.scraper.Latest(c.Cell.ID)
		if !ok || !result.Reachable || result.Capacity == nil {
			continue
		}
		headroom := result.Capacity.MemoryHeadroomBytes
		if !found || headroom > bestHeadroom || (headroom == bestHeadroom && c.Cell.ID < best.Cell.ID) {
			best = c
			bestHeadroom = headroom
			found = true
		}
	}
	if !found {
		if ceilinged > 0 {
			return CellRecord{}, errors.New(errors.CodeNoCapacity,
				"every shared cell in region %s is at its tenant ceiling", region)
		}
		return CellRecord{}, errors.New(errors.CodeNoCapacity,
			"no shared cell with capacity in region %s", region)
	}
	return best, nil
}

// cellCreateTenant calls POST {AdminURL}/admin/v1/tenants on cell, the same request
// gateway/admin.go's createTenant handles, and returns the key material it hands back.
func (s *Server) cellCreateTenant(ctx context.Context, cell CellRecord, envID string) (adminKeyDTO, *errors.Error) {
	token, err := s.resolveToken(cell.AdminTokenRef)
	if err != nil {
		return adminKeyDTO{}, errors.New(errors.CodeInternal,
			"resolving admin token for cell %s: %v", cell.Cell.ID, err)
	}

	body, err := json.Marshal(struct {
		ID string `json:"id"`
	}{ID: envID})
	if err != nil {
		return adminKeyDTO{}, errors.New(errors.CodeInternal, "encoding create-tenant request: %v", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		strings.TrimRight(cell.AdminURL, "/")+"/admin/v1/tenants", bytes.NewReader(body))
	if err != nil {
		return adminKeyDTO{}, errors.New(errors.CodeInternal, "building create-tenant request: %v", err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")

	resp, err := adminHTTPClient.Do(req)
	if err != nil {
		return adminKeyDTO{}, errors.New(errors.CodeInternal,
			"calling cell %s to create tenant: %v", cell.Cell.ID, err)
	}
	defer resp.Body.Close()
	respBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return adminKeyDTO{}, errors.New(errors.CodeInternal, "reading create-tenant response: %v", err)
	}
	if resp.StatusCode != http.StatusCreated {
		return adminKeyDTO{}, errors.New(errors.CodeInternal,
			"cell %s refused to create tenant: status %d: %s", cell.Cell.ID, resp.StatusCode, string(respBody))
	}

	var parsed struct {
		Tenant string      `json:"tenant"`
		Key    adminKeyDTO `json:"key"`
	}
	if err := json.Unmarshal(respBody, &parsed); err != nil {
		return adminKeyDTO{}, errors.New(errors.CodeInternal, "decoding create-tenant response: %v", err)
	}
	return parsed.Key, nil
}

// cellSetLimitsPreset puts a named preset on a tenant through the cell's own admin API, the same
// PUT /admin/v1/tenants/{tenant}/limits an operator calls (gateway/admin.go, setLimits), which
// emits the journaled SetLimits command. Called once, at creation: the caps then live in engine
// state and travel with the tenant's snapshot, so a migration does not need this again.
//
// A non-200 is an error here rather than something forwarded verbatim: the caller is not
// proxying an operator's request, it is finishing a creation, and the only honest answer to
// "the caps were not applied" is that the environment was not created.
func (s *Server) cellSetLimitsPreset(ctx context.Context, cell CellRecord, envID, preset string) *errors.Error {
	body, err := json.Marshal(struct {
		Preset string `json:"preset"`
	}{Preset: preset})
	if err != nil {
		return errors.New(errors.CodeInternal, "encoding set-limits request: %v", err)
	}
	status, respBody, cerr := s.cellRequest(ctx, cell, http.MethodPut,
		"/admin/v1/tenants/"+url.PathEscape(envID)+"/limits", body)
	if cerr != nil {
		return cerr
	}
	if status != http.StatusOK {
		return errors.New(errors.CodeInternal,
			"cell %s refused the %s preset for tenant %s: status %d: %s",
			cell.Cell.ID, preset, envID, status, string(respBody))
	}
	return nil
}

// cellEvictTenant calls DELETE {AdminURL}/admin/v1/tenants/{envID}?confirm={envID} on cell, the
// same request gateway/admin.go's evictTenant handles. Used both by the orphan-cleanup path in
// postEnvironment and by deleteEnvironment.
func (s *Server) cellEvictTenant(ctx context.Context, cell CellRecord, envID string) *errors.Error {
	token, err := s.resolveToken(cell.AdminTokenRef)
	if err != nil {
		return errors.New(errors.CodeInternal,
			"resolving admin token for cell %s: %v", cell.Cell.ID, err)
	}

	u := strings.TrimRight(cell.AdminURL, "/") + "/admin/v1/tenants/" + url.PathEscape(envID) +
		"?confirm=" + url.QueryEscape(envID)
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, u, nil)
	if err != nil {
		return errors.New(errors.CodeInternal, "building evict-tenant request: %v", err)
	}
	req.Header.Set("Authorization", "Bearer "+token)

	resp, err := adminHTTPClient.Do(req)
	if err != nil {
		return errors.New(errors.CodeInternal,
			"calling cell %s to evict tenant: %v", cell.Cell.ID, err)
	}
	defer resp.Body.Close()
	respBody, _ := io.ReadAll(resp.Body)
	if resp.StatusCode == http.StatusNotFound {
		// The cell does not hold the tenant. For a deletion that is the state eviction wanted
		// (an operator may have evicted by hand, as happened with env_load on 2026-09-02);
		// for a migration's evict step it is worth a note in the row. The code says which.
		return errors.New(errors.CodeNotFound,
			"cell %s does not hold tenant %s: %s", cell.Cell.ID, envID, strings.TrimSpace(string(respBody)))
	}
	if resp.StatusCode != http.StatusOK {
		return errors.New(errors.CodeInternal,
			"cell %s refused to evict tenant: status %d: %s", cell.Cell.ID, resp.StatusCode, string(respBody))
	}
	return nil
}

// publishTenants bumps the routing version with the store's current tenant list projected into
// Table.Tenants, same "rebuild the whole projection" pattern as cells.go's publishCells: every
// tenant write (place, evict) must move the version, per the card.
// publishTenantsAndKeys is publishTenants plus the key index in the same version, for the
// placement path, which adds a tenant and its first key together.
func (s *Server) publishTenantsAndKeys(ctx context.Context) (routing.Signed, error) {
	tenants, err := s.store.Tenants(ctx)
	if err != nil {
		return routing.Signed{}, err
	}
	keys, err := s.store.Keys(ctx)
	if err != nil {
		return routing.Signed{}, err
	}
	cells, plans, rates := tenantEntries(tenants)
	return s.Publish(ctx, func(prev routing.Table) routing.Table {
		next := prev
		next.Tenants = cells
		next.Plans = plans
		next.RateLimits = rates
		next.Keys = keys
		return next
	})
}

func (s *Server) publishTenants(ctx context.Context) (routing.Signed, error) {
	tenants, err := s.store.Tenants(ctx)
	if err != nil {
		return routing.Signed{}, err
	}
	cells, plans, rates := tenantEntries(tenants)
	return s.Publish(ctx, func(prev routing.Table) routing.Table {
		next := prev
		next.Tenants = cells
		next.Plans = plans
		next.RateLimits = rates
		return next
	})
}

// tenantEntries projects the store's tenant rows into the three per-tenant maps a routing table
// carries: the cell each tenant is pinned to, the plan the router meters it at, derived from
// the row's kind and tier by routing.PlanFor (CLO-177), and the ceiling of its own where one was
// written (CLO-227). Every tenant gets a plan entry, so the published table is explicit and a
// router never has to guess; the default in Table.TenantPlan covers only tables from before the
// field existed.
//
// The rates map is the opposite: it stays EMPTY unless somebody wrote an exception, and comes
// back nil when nobody did, so a fleet with no exception publishes the bytes it published before
// the field existed and an older router reading it is not looking at anything new.
func tenantEntries(tenants []Tenant) (map[engine.TenantID]routing.CellID, map[engine.TenantID]string, map[engine.TenantID]routing.RateLimit) {
	cells := make(map[engine.TenantID]routing.CellID, len(tenants))
	plans := make(map[engine.TenantID]string, len(tenants))
	var rates map[engine.TenantID]routing.RateLimit
	for _, t := range tenants {
		cells[t.ID] = t.Cell
		plans[t.ID] = routing.PlanFor(string(t.Kind), string(t.Tier))
		if t.RateLimit != nil {
			if rates == nil {
				rates = make(map[engine.TenantID]routing.RateLimit)
			}
			rates[t.ID] = *t.RateLimit
		}
	}
	return cells, plans, rates
}
