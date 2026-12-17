package controlplane

import (
	"context"
	"encoding/json"
	"net/http"
	"sort"

	"github.com/go-chi/chi/v5"

	"github.com/clobberhq/clobber/controlplane/routing"
	"github.com/clobberhq/clobber/engine"
	"github.com/clobberhq/clobber/errors"
)

// limitsreconcile.go is the retroactive half of "an environment is admitted against its plan's
// caps". placement.go applies the preset at CREATION, which fixes every environment made from
// 2026-09-14 on; every environment made before that never had a SetLimits issued at all, so it
// sits on engine.defaultLimits, which is Basic. On a shared cell that is the whole problem: a
// free sandbox holding a Basic ceiling (250,000 accounts, 500,000 resting orders) is sized for a
// box with ONE tenant on it, and sandbox-1 also carries the router, the control plane, the
// projection, the bots and every other free sandbox.
//
// It is a separate endpoint from POST /cells/{id}/reconcile on purpose, because it runs the other
// way. reconcile reads the CELL and fills the store with what the store is missing. This reads the
// STORE, which is where a tenant's plan lives, and corrects the cell. Folding them together would
// make one verb that both trusts and corrects the same source.
//
// The dry run is the point, and it is the default: an operator sees the whole cell's drift, tenant
// by tenant, with the direction of every change, before anything is written. Lowering a cap is
// safe by construction (engine/limits.go: existing markets, accounts and orders stay, the tenant
// simply cannot add more) but it is not invisible, so it is not something to discover afterwards.

// limitsTenantRow is GET /admin/v1/tenants including the caps, which reconcileTenantRow
// deliberately drops.
type limitsTenantRow struct {
	ID     string        `json:"id"`
	Limits limitsNumbers `json:"limits"`
}

// limitsNumbers mirrors gateway/admin.go's limitsBody, the wire shape of engine.Limits.
type limitsNumbers struct {
	MaxMarkets             int `json:"max_markets"`
	MaxAccounts            int `json:"max_accounts"`
	MaxOpenOrders          int `json:"max_open_orders"`
	MaxOpenOrdersPerMarket int `json:"max_open_orders_per_market"`
}

func limitsNumbersOf(l engine.Limits) limitsNumbers {
	return limitsNumbers{
		MaxMarkets:             l.MaxMarkets,
		MaxAccounts:            l.MaxAccounts,
		MaxOpenOrders:          l.MaxOpenOrders,
		MaxOpenOrdersPerMarket: l.MaxOpenOrdersPerMarket,
	}
}

func (n limitsNumbers) engineLimits() engine.Limits {
	return engine.Limits{
		MaxMarkets:             n.MaxMarkets,
		MaxAccounts:            n.MaxAccounts,
		MaxOpenOrders:          n.MaxOpenOrders,
		MaxOpenOrdersPerMarket: n.MaxOpenOrdersPerMarket,
	}
}

// The verdicts a tenant's row can carry. They are about DIRECTION, because that is what an
// operator is deciding about: a lower ceiling stops growth, a higher one cannot refuse anything
// that used to be accepted, and "unknown" is the row that must never be written blind.
const (
	// limitsMatch: the cell already enforces the plan's caps. Nothing to do.
	limitsMatch = "ok"
	// limitsLower: at least one cap comes DOWN and none goes up. Safe, and visible.
	limitsLower = "lower"
	// limitsRaise: at least one cap goes UP and none comes down.
	limitsRaise = "raise"
	// limitsMixed: some up, some down. Rare, and worth its own word rather than being folded
	// into either neighbour.
	limitsMixed = "mixed"
	// limitsUnknown: the cell holds a tenant the store has no row for, so there is no plan to
	// derive caps from. Reported and SKIPPED, never guessed: reconcile is the verb that adopts
	// an unknown tenant, and it defaults one to sandbox, which is exactly the guess that must
	// not be made silently against live caps.
	limitsUnknown = "unknown"
)

// verdictFor compares what the cell enforces against what the plan wants, cap by cap.
func verdictFor(current, wanted engine.Limits) string {
	up, down := false, false
	for _, pair := range [][2]int{
		{current.MaxMarkets, wanted.MaxMarkets},
		{current.MaxAccounts, wanted.MaxAccounts},
		{current.MaxOpenOrders, wanted.MaxOpenOrders},
		{current.MaxOpenOrdersPerMarket, wanted.MaxOpenOrdersPerMarket},
	} {
		// Zero is engine/limits.go's "no limit", so it is the HIGHEST value there is, not the
		// lowest. A tenant on all zeroes moving to a real ceiling is a lowering, and reading it
		// arithmetically would call it a raise and hide the only case that can refuse something.
		c, w := pair[0], pair[1]
		switch {
		case c == w:
		case c <= 0:
			down = true
		case w <= 0:
			up = true
		case w > c:
			up = true
		default:
			down = true
		}
	}
	switch {
	case up && down:
		return limitsMixed
	case up:
		return limitsRaise
	case down:
		return limitsLower
	default:
		return limitsMatch
	}
}

// limitsReconcileRow is one tenant's line of the report.
type limitsReconcileRow struct {
	Tenant string `json:"tenant"`
	// Plan is the plan the store's record derives to, empty on an unknown tenant.
	Plan    string        `json:"plan,omitempty"`
	Current limitsNumbers `json:"current"`
	// Wanted is omitted on an unknown tenant: there is nothing to want.
	Wanted  *limitsNumbers `json:"wanted,omitempty"`
	Verdict string         `json:"verdict"`
	// Applied says whether THIS call wrote the caps. False on every dry run, and false on a row
	// that already matched.
	Applied bool `json:"applied"`
}

type limitsReconcileResponse struct {
	CellID string `json:"cell_id"`
	// Apply echoes the mode back, so a report in a terminal scrollback says for itself whether
	// it was the plan or the execution.
	Apply     bool                 `json:"apply"`
	Tenants   []limitsReconcileRow `json:"tenants"`
	Changed   int                  `json:"changed"`
	Unchanged int                  `json:"unchanged"`
	Unknown   int                  `json:"unknown"`
}

// postLimitsReconcile implements POST /cp/v1/cells/{id}/limits-reconcile.
//
// Dry by default. ?apply=true writes, and only then, and only for the tenants whose caps actually
// differ from their plan's: a PUT for a tenant already on its plan would journal a SetLimits that
// changes nothing, and the journal is the audit trail.
func (s *Server) postLimitsReconcile(w http.ResponseWriter, r *http.Request) {
	id := routing.CellID(chi.URLParam(r, "id"))
	ctx := r.Context()
	apply := r.URL.Query().Get("apply") == "true"

	// ?tenant= narrows the run to the tenants named, repeatable. Absent means the whole cell.
	//
	// It exists because the first real run split exactly this way: five sandboxes a stranger had
	// just been given through self-serve signup, whose caps could come down with nothing to
	// think about, and three old internal environments where a lower ceiling is a decision
	// somebody has to make with their use in front of them. A cell-wide verb with no way to say
	// "these" forces that choice to be all or nothing.
	var only map[string]bool
	if named := r.URL.Query()["tenant"]; len(named) > 0 {
		only = make(map[string]bool, len(named))
		for _, t := range named {
			only[t] = true
		}
	}

	cell, err := s.store.Cell(ctx, id)
	if err == ErrNotFound {
		writeError(w, r, errors.New(errors.CodeNotFound, "no such cell"))
		return
	}
	if err != nil {
		writeError(w, r, errors.New(errors.CodeInternal, "reading cell %s: %v", id, err))
		return
	}

	cellTenants, cerr := s.cellListTenantsWithLimits(ctx, cell)
	if cerr != nil {
		writeError(w, r, cerr)
		return
	}

	known, err := s.store.Tenants(ctx)
	if err != nil {
		writeError(w, r, errors.New(errors.CodeInternal, "listing tenants: %v", err))
		return
	}
	plan := make(map[engine.TenantID]string, len(known))
	for _, t := range known {
		if t.Cell != cell.Cell.ID {
			continue
		}
		plan[t.ID] = routing.PlanFor(string(t.Kind), string(t.Tier))
	}

	sort.Slice(cellTenants, func(i, j int) bool { return cellTenants[i].ID < cellTenants[j].ID })

	resp := limitsReconcileResponse{CellID: string(id), Apply: apply, Tenants: []limitsReconcileRow{}}
	// A name that matches no tenant on the cell is a typo, and a typo that silently does nothing
	// on an ?apply=true run reads as "there was nothing to change". Refuse instead.
	if only != nil {
		held := make(map[string]bool, len(cellTenants))
		for _, row := range cellTenants {
			held[row.ID] = true
		}
		for name := range only {
			if !held[name] {
				writeError(w, r, errors.New(errors.CodeInvalidRequest,
					"cell %s holds no tenant %q", id, name).WithParam("tenant"))
				return
			}
		}
	}
	for _, row := range cellTenants {
		if only != nil && !only[row.ID] {
			continue
		}
		tenant := engine.TenantID(row.ID)
		out := limitsReconcileRow{Tenant: row.ID, Current: row.Limits}

		preset, ok := plan[tenant]
		if !ok {
			out.Verdict = limitsUnknown
			resp.Unknown++
			resp.Tenants = append(resp.Tenants, out)
			continue
		}
		wanted, ok := engine.LimitsForPreset(preset)
		if !ok {
			// A plan with no preset is Enterprise, which is priced per contract and has no
			// measured ceiling to apply (engine/limits.go). Reported, never guessed.
			out.Plan = preset
			out.Verdict = limitsUnknown
			resp.Unknown++
			resp.Tenants = append(resp.Tenants, out)
			continue
		}

		wantedWire := limitsNumbersOf(wanted)
		out.Plan = preset
		out.Wanted = &wantedWire
		out.Verdict = verdictFor(row.Limits.engineLimits(), wanted)

		if out.Verdict == limitsMatch {
			resp.Unchanged++
			resp.Tenants = append(resp.Tenants, out)
			continue
		}
		resp.Changed++
		if apply {
			if cerr := s.cellSetLimitsPreset(ctx, cell, row.ID, preset); cerr != nil {
				writeError(w, r, cerr)
				return
			}
			out.Applied = true
		}
		resp.Tenants = append(resp.Tenants, out)
	}

	writeJSON(w, http.StatusOK, resp)
}

// cellListTenantsWithLimits is cellListTenants plus the caps each row carries.
func (s *Server) cellListTenantsWithLimits(ctx context.Context, cell CellRecord) ([]limitsTenantRow, *errors.Error) {
	status, body, cerr := s.cellRequest(ctx, cell, http.MethodGet, "/admin/v1/tenants", nil)
	if cerr != nil {
		return nil, cerr
	}
	if status != http.StatusOK {
		return nil, errors.New(errors.CodeInternal,
			"cell %s refused to list tenants: status %d: %s", cell.Cell.ID, status, string(body))
	}
	var parsed struct {
		Data []limitsTenantRow `json:"data"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return nil, errors.New(errors.CodeInternal, "decoding tenants response: %v", err)
	}
	return parsed.Data, nil
}
