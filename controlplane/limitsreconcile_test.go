package controlplane

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/clobberhq/clobber/controlplane/routing"
	"github.com/clobberhq/clobber/engine"
)

// fakeLimitsCell serves GET /admin/v1/tenants WITH each tenant's caps, and records every PUT
// /admin/v1/tenants/{t}/limits, which is what an apply run is supposed to produce and a dry run
// is supposed to produce none of.
type fakeLimitsCell struct {
	srv   *httptest.Server
	token string

	mu      sync.Mutex
	limits  map[string]limitsNumbers
	order   []string
	applied []string
}

func newFakeLimitsCell(token string) *fakeLimitsCell {
	fc := &fakeLimitsCell{token: token, limits: map[string]limitsNumbers{}}
	fc.srv = httptest.NewServer(http.HandlerFunc(fc.handle))
	return fc
}

func (fc *fakeLimitsCell) put(id string, l engine.Limits) {
	fc.limits[id] = limitsNumbersOf(l)
	fc.order = append(fc.order, id)
}

func (fc *fakeLimitsCell) handle(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("Authorization") != "Bearer "+fc.token {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	fc.mu.Lock()
	defer fc.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	switch {
	case r.Method == http.MethodGet && r.URL.Path == "/admin/v1/tenants":
		rows := make([]limitsTenantRow, 0, len(fc.order))
		for _, id := range fc.order {
			rows = append(rows, limitsTenantRow{ID: id, Limits: fc.limits[id]})
		}
		json.NewEncoder(w).Encode(map[string]any{"data": rows})
	case r.Method == http.MethodPut && strings.HasSuffix(r.URL.Path, "/limits"):
		tenant := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/admin/v1/tenants/"), "/limits")
		var body struct {
			Preset string `json:"preset"`
		}
		json.NewDecoder(r.Body).Decode(&body)
		caps, ok := engine.LimitsForPreset(body.Preset)
		if !ok {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		fc.limits[tenant] = limitsNumbersOf(caps)
		fc.applied = append(fc.applied, tenant+"="+body.Preset)
		json.NewEncoder(w).Encode(map[string]any{"tenant": tenant, "limits": fc.limits[tenant]})
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func (fc *fakeLimitsCell) appliedCalls() []string {
	fc.mu.Lock()
	defer fc.mu.Unlock()
	return append([]string(nil), fc.applied...)
}

// limitsFixture wires a cell whose tenants carry the caps the world actually had on 2026-09-14:
// everything created before that day sits on engine.defaultLimits, which is Basic, whatever plan
// it is sold as.
func limitsFixture(t *testing.T) (*Server, *fakeLimitsCell, *MemStore) {
	t.Helper()
	m := NewMemStore()
	tokens := map[string]string{}
	resolve := stubResolveToken(tokens)
	priv := testSigningKey(t)
	s, err := NewServer(m, "dash-token", "router-token", priv, withResolveToken(resolve))
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}

	token := "tok_limits"
	fc := newFakeLimitsCell(token)
	t.Cleanup(fc.srv.Close)
	tokens["cell0_TOKEN"] = token

	ctx := context.Background()
	if err := m.PutCell(ctx, CellRecord{
		Cell:          routing.Cell{ID: "cell0", Region: "us-east-1", Kind: routing.CellShared},
		AdminURL:      fc.srv.URL,
		AdminTokenRef: "cell0_TOKEN",
	}); err != nil {
		t.Fatalf("PutCell: %v", err)
	}
	return s, fc, m
}

func limitsReconcile(t *testing.T, s *Server, query string) limitsReconcileResponse {
	t.Helper()
	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodPost, "/cp/v1/cells/cell0/limits-reconcile"+query, nil)
	r.Header.Set("Authorization", "Bearer dash-token")
	s.ServeHTTP(w, r)
	if w.Code != http.StatusOK {
		t.Fatalf("limits-reconcile%s: got %d, want 200: %s", query, w.Code, w.Body.String())
	}
	var resp limitsReconcileResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decoding response: %v", err)
	}
	return resp
}

func rowFor(t *testing.T, resp limitsReconcileResponse, tenant string) limitsReconcileRow {
	t.Helper()
	for _, row := range resp.Tenants {
		if row.Tenant == tenant {
			return row
		}
	}
	t.Fatalf("no row for %s in %+v", tenant, resp.Tenants)
	return limitsReconcileRow{}
}

// The whole point of the dry run: it reports the drift and writes nothing. This is the shape of
// sandbox-1 on 2026-09-14, where every environment sat on Basic because nothing ever issued a
// SetLimits, free sandboxes included.
func TestLimitsReconcileDryRunReportsAndWritesNothing(t *testing.T) {
	s, fc, m := limitsFixture(t)
	ctx := context.Background()

	fc.put("env_sandbox", engine.LimitsBasic)
	fc.put("env_paid", engine.LimitsBasic)
	if err := m.PutTenant(ctx, Tenant{ID: "env_sandbox", Cell: "cell0", Kind: TenantSandbox, Tier: TierShared, Region: "us-east-1"}); err != nil {
		t.Fatalf("PutTenant: %v", err)
	}
	if err := m.PutTenant(ctx, Tenant{ID: "env_paid", Cell: "cell0", Kind: TenantProduction, Tier: TierShared, Region: "us-east-1"}); err != nil {
		t.Fatalf("PutTenant: %v", err)
	}

	resp := limitsReconcile(t, s, "")
	if resp.Apply {
		t.Fatal("a call with no ?apply=true reported itself as an apply")
	}
	if resp.Changed != 1 || resp.Unchanged != 1 {
		t.Fatalf("got changed=%d unchanged=%d, want 1 and 1: the sandbox drifts, the Basic tenant does not", resp.Changed, resp.Unchanged)
	}

	sandbox := rowFor(t, resp, "env_sandbox")
	if sandbox.Verdict != limitsLower {
		t.Fatalf("a free sandbox holding Basic caps should read as %q, got %q", limitsLower, sandbox.Verdict)
	}
	if sandbox.Plan != routing.PlanSandbox {
		t.Fatalf("sandbox plan = %q, want %q", sandbox.Plan, routing.PlanSandbox)
	}
	if sandbox.Wanted == nil || sandbox.Wanted.MaxAccounts != engine.LimitsSandbox.MaxAccounts {
		t.Fatalf("sandbox wanted = %+v, want the Sandbox ceiling", sandbox.Wanted)
	}
	if sandbox.Current.MaxAccounts != engine.LimitsBasic.MaxAccounts {
		t.Fatalf("sandbox current = %+v, want the Basic ceiling it actually holds", sandbox.Current)
	}
	if sandbox.Applied {
		t.Fatal("a dry run marked a row as applied")
	}
	if rowFor(t, resp, "env_paid").Verdict != limitsMatch {
		t.Fatal("a Basic tenant already on Basic caps should read as ok")
	}

	if calls := fc.appliedCalls(); len(calls) != 0 {
		t.Fatalf("the dry run wrote to the cell: %v", calls)
	}
}

// ?apply=true writes, and only for the rows that differ: a PUT for a tenant already on its plan
// would journal a SetLimits that changes nothing.
func TestLimitsReconcileApplyWritesOnlyTheDrift(t *testing.T) {
	s, fc, m := limitsFixture(t)
	ctx := context.Background()

	fc.put("env_sandbox", engine.LimitsBasic)
	fc.put("env_paid", engine.LimitsBasic)
	for _, tt := range []Tenant{
		{ID: "env_sandbox", Cell: "cell0", Kind: TenantSandbox, Tier: TierShared, Region: "us-east-1"},
		{ID: "env_paid", Cell: "cell0", Kind: TenantProduction, Tier: TierShared, Region: "us-east-1"},
	} {
		if err := m.PutTenant(ctx, tt); err != nil {
			t.Fatalf("PutTenant: %v", err)
		}
	}

	resp := limitsReconcile(t, s, "?apply=true")
	if !resp.Apply || resp.Changed != 1 {
		t.Fatalf("apply run = %+v, want Apply=true Changed=1", resp)
	}
	if !rowFor(t, resp, "env_sandbox").Applied {
		t.Fatal("the drifting row was not marked applied")
	}
	if rowFor(t, resp, "env_paid").Applied {
		t.Fatal("a row that already matched was written anyway")
	}

	calls := fc.appliedCalls()
	if len(calls) != 1 || calls[0] != "env_sandbox=sandbox" {
		t.Fatalf("cell writes = %v, want exactly [env_sandbox=sandbox]", calls)
	}

	// And it converges: a second run has nothing left to do.
	again := limitsReconcile(t, s, "?apply=true")
	if again.Changed != 0 || again.Unchanged != 2 {
		t.Fatalf("second apply = %+v, want nothing left to change", again)
	}
	if len(fc.appliedCalls()) != 1 {
		t.Fatal("the second apply wrote again to a cell that already matched")
	}
}

// A tenant the store has no row for is REPORTED and SKIPPED. reconcile is the verb that adopts an
// unknown tenant, and it defaults one to sandbox: making that guess here would silently drop a
// live tenant's ceiling to 1,000 accounts on the strength of an absent row.
func TestLimitsReconcileNeverGuessesAnUnknownTenant(t *testing.T) {
	s, fc, _ := limitsFixture(t)
	fc.put("env_orphan", engine.LimitsBasic)

	resp := limitsReconcile(t, s, "?apply=true")
	if resp.Unknown != 1 || resp.Changed != 0 {
		t.Fatalf("got %+v, want the orphan reported as unknown and nothing changed", resp)
	}
	row := rowFor(t, resp, "env_orphan")
	if row.Verdict != limitsUnknown || row.Wanted != nil || row.Plan != "" {
		t.Fatalf("orphan row = %+v, want unknown with no plan and nothing wanted", row)
	}
	if calls := fc.appliedCalls(); len(calls) != 0 {
		t.Fatalf("an unknown tenant was written to: %v", calls)
	}
}

// Zero is engine/limits.go's "no limit", so it is the HIGHEST value there is. A tenant that
// predates limits entirely (all zeroes, the snapshot decode default) moving onto a real ceiling
// is a LOWERING, and the report has to say so: it is the only direction that can start refusing
// something the tenant used to be allowed.
func TestLimitsReconcileReadsZeroAsUncappedNotAsLowest(t *testing.T) {
	s, fc, m := limitsFixture(t)
	ctx := context.Background()

	fc.put("env_ancient", engine.Limits{})
	if err := m.PutTenant(ctx, Tenant{ID: "env_ancient", Cell: "cell0", Kind: TenantProduction, Tier: TierDedicated, Region: "us-east-1"}); err != nil {
		t.Fatalf("PutTenant: %v", err)
	}

	resp := limitsReconcile(t, s, "")
	row := rowFor(t, resp, "env_ancient")
	if row.Plan != routing.PlanPro {
		t.Fatalf("a dedicated-tier tenant should derive to %q, got %q", routing.PlanPro, row.Plan)
	}
	if row.Verdict != limitsLower {
		t.Fatalf("uncapped -> Pro read as %q, want %q: zero is no limit, not the smallest one", row.Verdict, limitsLower)
	}
}

// The direction the promise in engine/limits.go is about: raising a cap cannot refuse anything
// that used to be accepted, and the report distinguishes it from a lowering so an operator is
// never told "lower" about a change that only grows.
func TestLimitsReconcileNamesARaiseARaise(t *testing.T) {
	s, fc, m := limitsFixture(t)
	ctx := context.Background()

	fc.put("env_small", engine.LimitsSandbox)
	if err := m.PutTenant(ctx, Tenant{ID: "env_small", Cell: "cell0", Kind: TenantProduction, Tier: TierShared, Region: "us-east-1"}); err != nil {
		t.Fatalf("PutTenant: %v", err)
	}

	if v := rowFor(t, limitsReconcile(t, s, ""), "env_small").Verdict; v != limitsRaise {
		t.Fatalf("Sandbox caps on a Basic plan read as %q, want %q", v, limitsRaise)
	}
}

// A tenant pinned to another cell must never be read as this cell's drift: the store holds the
// whole fleet, and the caps being corrected are one cell's.
func TestLimitsReconcileIgnoresAnotherCellsTenants(t *testing.T) {
	s, fc, m := limitsFixture(t)
	ctx := context.Background()

	fc.put("env_here", engine.LimitsBasic)
	if err := m.PutTenant(ctx, Tenant{ID: "env_here", Cell: "cell0", Kind: TenantSandbox, Tier: TierShared, Region: "us-east-1"}); err != nil {
		t.Fatalf("PutTenant: %v", err)
	}
	if err := m.PutTenant(ctx, Tenant{ID: "env_elsewhere", Cell: "cell9", Kind: TenantSandbox, Tier: TierShared, Region: "us-east-1"}); err != nil {
		t.Fatalf("PutTenant: %v", err)
	}

	resp := limitsReconcile(t, s, "")
	if len(resp.Tenants) != 1 || resp.Tenants[0].Tenant != "env_here" {
		t.Fatalf("report = %+v, want only this cell's tenant", resp.Tenants)
	}
}

// ?tenant= narrows the run. The first real run on sandbox-1 split exactly this way: the free
// sandboxes self-serve signup had just created could come down with nothing to think about, and
// the old internal environments needed their use looked at first.
func TestLimitsReconcileAppliesOnlyTheNamedTenants(t *testing.T) {
	s, fc, m := limitsFixture(t)
	ctx := context.Background()

	for _, id := range []string{"env_stranger", "env_internal"} {
		fc.put(id, engine.LimitsBasic)
		if err := m.PutTenant(ctx, Tenant{ID: engine.TenantID(id), Cell: "cell0", Kind: TenantSandbox, Tier: TierShared, Region: "us-east-1"}); err != nil {
			t.Fatalf("PutTenant: %v", err)
		}
	}

	resp := limitsReconcile(t, s, "?apply=true&tenant=env_stranger")
	if len(resp.Tenants) != 1 || resp.Tenants[0].Tenant != "env_stranger" {
		t.Fatalf("report = %+v, want only the named tenant", resp.Tenants)
	}
	if resp.Changed != 1 {
		t.Fatalf("changed = %d, want 1", resp.Changed)
	}
	calls := fc.appliedCalls()
	if len(calls) != 1 || calls[0] != "env_stranger=sandbox" {
		t.Fatalf("cell writes = %v, want only env_stranger", calls)
	}

	// The one that was not named keeps the caps it had.
	full := limitsReconcile(t, s, "")
	if v := rowFor(t, full, "env_internal").Verdict; v != limitsLower {
		t.Fatalf("the unnamed tenant was touched: verdict %q, want it still drifting", v)
	}
}

// A ?tenant= the cell does not hold is a typo, and a typo that silently changes nothing on an
// apply run reads as "there was nothing to change".
func TestLimitsReconcileRefusesATenantTheCellDoesNotHold(t *testing.T) {
	s, fc, m := limitsFixture(t)
	ctx := context.Background()

	fc.put("env_real", engine.LimitsBasic)
	if err := m.PutTenant(ctx, Tenant{ID: "env_real", Cell: "cell0", Kind: TenantSandbox, Tier: TierShared, Region: "us-east-1"}); err != nil {
		t.Fatalf("PutTenant: %v", err)
	}

	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodPost, "/cp/v1/cells/cell0/limits-reconcile?apply=true&tenant=env_typo", nil)
	r.Header.Set("Authorization", "Bearer dash-token")
	s.ServeHTTP(w, r)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("got %d, want 400 for a tenant the cell does not hold: %s", w.Code, w.Body.String())
	}
	if calls := fc.appliedCalls(); len(calls) != 0 {
		t.Fatalf("a refused run still wrote: %v", calls)
	}
}
