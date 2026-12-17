package gateway

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/clobberhq/clobber/controlplane/routing"
	"github.com/clobberhq/clobber/engine"
)

// CLO-103, then CLO-182. The scheduler's per tenant rate is not journaled, on purpose: it sits
// upstream of the journal and is never replayed. Before CLO-103 that made a restart a silent plan
// upgrade, because the scheduler's default is Production: every sandbox tenant came back at 500
// commands a second against a plan of 50, until an operator called PUT limits again. CLO-103
// recovered the plan from the caps the preset had left in engine state. CLO-182 removed that
// path: the plan is the control plane's (kind and tier), the router reads it from the routing
// table and puts it on every proxied request (PlanHeader), and the gateway applies it on its
// router-fed listener before the command is queued. There is nothing to recover at connect, so
// the restart property holds by construction, and these tests hold it to account from the
// outside: the rate a gateway actually serves after each kind of request, before and after a
// restart.

// schedulerRate reads back the plan rate a tenant's queue is metering at, in commands per second,
// which is the inverse of the per command cost setRate stores. Zero means unmetered. The second
// result is false when the tenant has no queue at all, which is how "nothing has described this
// tenant yet" is told apart from "it was described as unmetered".
func schedulerRate(s *Scheduler, tenant engine.TenantID) (int, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	q, ok := s.queues[tenant]
	if !ok {
		return 0, false
	}
	if q.cost == 0 {
		return 0, true
	}
	return int(time.Second / q.cost), true
}

// routerFedServer is the listener a router dials (cmd/clobberd main.go builds it exactly so):
// WithRouterFed, the v1 surface on it.
func routerFedServer(cell *Gateway) *Server {
	s := NewServer(cell, WithRouterFed())
	RegisterV1(s, cell)
	return s
}

// createAccount sends one journaled write the way the router would deliver it: an admin key's
// POST /v1/accounts, with plan on the PlanHeader when it is not empty. It fails the test on
// anything but 201, so a case that reads the rate afterwards knows the command really went
// through Gateway.Submit and the scheduler.
func createAccount(t *testing.T, s *Server, key, plan, reference string) {
	t.Helper()
	r := httptest.NewRequest("POST", "/v1/accounts", strings.NewReader(`{"reference":"`+reference+`"}`))
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("Authorization", "Bearer "+key)
	if plan != "" {
		r.Header.Set(PlanHeader, plan)
	}
	w := httptest.NewRecorder()
	s.ServeHTTP(w, r)
	if w.Code != http.StatusCreated {
		t.Fatalf("create account %s (plan %q): %d %s", reference, plan, w.Code, w.Body.String())
	}
}

// TestFairnessBudgetIsThePlanTheRouterCarries is the card's three cases plus the one that makes
// the header safe: on the router-fed listener a request carrying plan sandbox puts the tenant on
// the 50 budget, one carrying nothing (or a value the table does not spell) is production at 500,
// a PUT /limits with the dedicated preset changes the caps and leaves a sandbox tenant's budget
// at 50, and the same header on the public listener is ignored, since only the router is trusted
// to name a tenant's plan.
func TestFairnessBudgetIsThePlanTheRouterCarries(t *testing.T) {
	cell, err := Open(t.TempDir())
	if err != nil {
		t.Fatalf("new cell: %v", err)
	}
	defer cell.Close()
	routed := routerFedServer(cell)

	const (
		sandboxTenant = engine.TenantID("t_sandbox")
		bareTenant    = engine.TenantID("t_bare")
		oddTenant     = engine.TenantID("t_odd")
		publicTenant  = engine.TenantID("t_public")
	)
	keys := map[engine.TenantID]string{}
	for _, tenant := range []engine.TenantID{sandboxTenant, bareTenant, oddTenant, publicTenant} {
		keys[tenant] = bootstrapTenant(t, cell, string(tenant))
	}

	// Case one: plan sandbox on the request, budget 50.
	createAccount(t, routed, keys[sandboxTenant], "sandbox", "acc-1")
	if rate, ok := schedulerRate(cell.scheduler, sandboxTenant); !ok || rate != RateSandbox {
		t.Errorf("router-fed request with plan sandbox: rate %d (present %v), want %d",
			rate, ok, RateSandbox)
	}

	// Case two: no header at all, production.
	createAccount(t, routed, keys[bareTenant], "", "acc-1")
	if rate, ok := schedulerRate(cell.scheduler, bareTenant); !ok || rate != RateBasic {
		t.Errorf("router-fed request with no plan header: rate %d (present %v), want %d",
			rate, ok, RateBasic)
	}
	// And a plan the contract does not sell is production too, not a refusal and not unmetered.
	createAccount(t, routed, keys[oddTenant], "gold", "acc-1")
	if rate, ok := schedulerRate(cell.scheduler, oddTenant); !ok || rate != RateBasic {
		t.Errorf("router-fed request with an unknown plan: rate %d (present %v), want %d",
			rate, ok, RateBasic)
	}

	// Case three: PUT /limits with the dedicated preset on the sandbox tenant. The caps move to
	// the dedicated preset's; the budget stays where the router put it.
	token := "op_" + NewKeyString(false)
	admin, err := NewAdminServer(cell, token, NewHealth(cell).Handler())
	if err != nil {
		t.Fatalf("new admin server: %v", err)
	}
	r := httptest.NewRequest("PUT", "/admin/v1/tenants/"+string(sandboxTenant)+"/limits",
		strings.NewReader(`{"preset":"dedicated"}`))
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("Authorization", "Bearer "+token)
	w := httptest.NewRecorder()
	admin.ServeHTTP(w, r)
	if w.Code != http.StatusOK {
		t.Fatalf("PUT limits preset dedicated: %d %s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), `"max_markets":`) {
		t.Fatalf("PUT limits answered without the caps it set: %s", w.Body.String())
	}
	if rate, ok := schedulerRate(cell.scheduler, sandboxTenant); !ok || rate != RateSandbox {
		t.Errorf("PUT limits preset dedicated moved a sandbox tenant's budget: rate %d (present %v), want %d",
			rate, ok, RateSandbox)
	}
	// And the next routed request, still sandbox, still 50: the preset left nothing behind that
	// the plan has to fight.
	createAccount(t, routed, keys[sandboxTenant], "sandbox", "acc-2")
	if rate, _ := schedulerRate(cell.scheduler, sandboxTenant); rate != RateSandbox {
		t.Errorf("after PUT limits, the next sandbox request budgets at %d, want %d", rate, RateSandbox)
	}

	// The public listener never reads the header: a client naming itself dedicated on the direct
	// path stays at the scheduler's default.
	public := NewServer(cell)
	RegisterV1(public, cell)
	createAccount(t, public, keys[publicTenant], "dedicated", "acc-1")
	if rate, ok := schedulerRate(cell.scheduler, publicTenant); !ok || rate != RateBasic {
		t.Errorf("public listener honoured a client's plan header: rate %d (present %v), want %d",
			rate, ok, RateBasic)
	}
}

// TestFairnessSurvivesRestart is CLO-103's property under CLO-182's mechanism: a restarted
// gateway applies the right budget from the first router-fed request it sees, with nothing
// restored at connect. Before the first request the restarted tenant has no queue at all, which
// is the point: there is no state to recover, the plan arrives with the work.
func TestFairnessSurvivesRestart(t *testing.T) {
	dir := t.TempDir()
	const (
		sandboxTenant   = engine.TenantID("t_sandbox")
		dedicatedTenant = engine.TenantID("t_dedicated")
	)

	cell, err := Open(dir)
	if err != nil {
		t.Fatalf("new cell: %v", err)
	}
	routed := routerFedServer(cell)
	sandboxKey := bootstrapTenant(t, cell, string(sandboxTenant))
	dedicatedKey := bootstrapTenant(t, cell, string(dedicatedTenant))
	createAccount(t, routed, sandboxKey, "sandbox", "acc-1")
	createAccount(t, routed, dedicatedKey, "dedicated", "acc-1")
	if rate, _ := schedulerRate(cell.scheduler, sandboxTenant); rate != RateSandbox {
		t.Fatalf("before restart, sandbox tenant at %d, want %d", rate, RateSandbox)
	}
	if rate, _ := schedulerRate(cell.scheduler, dedicatedTenant); rate != RatePro {
		t.Fatalf("before restart, dedicated tenant at %d, want the pro row %d", rate, RatePro)
	}
	if err := cell.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	// The restart. Nothing calls the admin surface on the way up, and nothing is restored from
	// the caps either: the tenants have no queue until the router describes them again.
	restarted, err := Open(dir)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer restarted.Close()
	if _, ok := schedulerRate(restarted.scheduler, sandboxTenant); ok {
		t.Errorf("a restarted gateway has a queue for a tenant before any request reached it; " +
			"nothing should be restored at connect any more")
	}

	// The first router-fed request carries the plan, and the budget is right from that request.
	routed = routerFedServer(restarted)
	createAccount(t, routed, sandboxKey, "sandbox", "acc-2")
	createAccount(t, routed, dedicatedKey, "dedicated", "acc-2")
	if rate, ok := schedulerRate(restarted.scheduler, sandboxTenant); !ok || rate != RateSandbox {
		t.Errorf("sandbox tenant after restart: rate %d (present %v), want %d",
			rate, ok, RateSandbox)
	}
	if rate, ok := schedulerRate(restarted.scheduler, dedicatedTenant); !ok || rate != RatePro {
		t.Errorf("dedicated tenant after restart: rate %d (present %v), want the pro row %d",
			rate, ok, RatePro)
	}
}

// TestFairnessRestoreIsNotAPlanUpgrade is the regression CLO-103 was about, kept under CLO-182:
// a sandbox tenant is never served the Production rate after a restart once the router has
// spoken. Before CLO-103 the assertion below read RateBasic, and nothing in the system
// said so out loud.
func TestFairnessRestoreIsNotAPlanUpgrade(t *testing.T) {
	dir := t.TempDir()
	const tenant = engine.TenantID("t_plan")

	cell, err := Open(dir)
	if err != nil {
		t.Fatalf("new cell: %v", err)
	}
	key := bootstrapTenant(t, cell, string(tenant))
	createAccount(t, routerFedServer(cell), key, "sandbox", "acc-1")
	before, _ := schedulerRate(cell.scheduler, tenant)
	if err := cell.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	restarted, err := Open(dir)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer restarted.Close()
	createAccount(t, routerFedServer(restarted), key, "sandbox", "acc-2")

	after, ok := schedulerRate(restarted.scheduler, tenant)
	if !ok {
		t.Fatal("no queue for the tenant after its first request on the restarted gateway")
	}
	if after != before {
		t.Errorf("rate changed across a restart: %d before, %d after", before, after)
	}
	if after == RateBasic {
		t.Errorf("a sandbox tenant is being served the Production rate (%d) after a restart",
			RateBasic)
	}
}

// TestPlanNamesAreTheRoutingTables is the drift guard between the two sides of the header: the
// strings rateForPlan and withTrustedPlan recognise are the ones the control plane publishes and
// the router sends (routing.PlanSandbox, PlanBasic, PlanPro). A plan renamed on one side only
// fails here rather than as every tenant silently budgeting at the paid default.
//
// Since CLO-207 it guards a second thing: the pre 2026-09-06 spellings. The header's value comes
// from whatever routing table the proxying router is holding, and a live one still says
// "production" and "dedicated", so across any deploy a cell running this code is fed the old
// names. Reading only the new ones would drop every Pro tenant to the basic budget for as long as
// that lasts, with no error anywhere to see it by.
func TestPlanNamesAreTheRoutingTables(t *testing.T) {
	cases := map[string]int{
		routing.PlanSandbox: RateSandbox,
		routing.PlanBasic:   RateBasic,
		routing.PlanPro:     RatePro,

		routing.PlanLegacyBasic: RateBasic,
		routing.PlanLegacyPro:   RatePro,
	}
	for plan, want := range cases {
		if got := rateForPlan(plan); got != want {
			t.Errorf("rateForPlan(%q) = %d, want %d", plan, got, want)
		}
	}
	if got := rateForPlan(""); got != RateBasic {
		t.Errorf("rateForPlan(\"\") = %d, want the basic default %d", got, RateBasic)
	}
	if got := rateForPlan("gold"); got != RateBasic {
		t.Errorf("rateForPlan(unknown) = %d, want the basic default %d", got, RateBasic)
	}
	// withTrustedPlan must let every table value through unchanged, in either vocabulary, or a
	// plan the table names would be flattened before rateForPlan ever saw it.
	for plan := range cases {
		var seen string
		h := withTrustedPlan(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			seen = routedPlan(r.Context())
		}))
		r := httptest.NewRequest("GET", "/v1/markets", nil)
		r.Header.Set(PlanHeader, plan)
		h.ServeHTTP(httptest.NewRecorder(), r)
		if seen != plan {
			t.Errorf("withTrustedPlan turned %q into %q", plan, seen)
		}
	}
	// A name nobody publishes, and a missing header, both land on the paid default, which is
	// what the router applies to a tenant its table names no plan for.
	for _, plan := range []string{"", "gold"} {
		var seen string
		h := withTrustedPlan(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			seen = routedPlan(r.Context())
		}))
		r := httptest.NewRequest("GET", "/v1/markets", nil)
		if plan != "" {
			r.Header.Set(PlanHeader, plan)
		}
		h.ServeHTTP(httptest.NewRecorder(), r)
		if rateForPlan(seen) != RateBasic {
			t.Errorf("withTrustedPlan(%q) produced %q, which budgets at %d, want the basic default %d",
				plan, seen, rateForPlan(seen), RateBasic)
		}
	}
}
