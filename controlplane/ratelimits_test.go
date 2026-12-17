package controlplane

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/clobberhq/clobber/controlplane/routing"
	"github.com/clobberhq/clobber/engine"
)

type rateFixture struct {
	s   *Server
	m   *MemStore
	env string
}

func newRateFixture(t *testing.T) *rateFixture {
	t.Helper()
	s, m := testServer(t)
	f := &rateFixture{s: s, m: m, env: "env_demo"}
	if err := m.PutTenant(context.Background(), Tenant{
		ID: engine.TenantID(f.env), Cell: "sandbox-1", Kind: TenantSandbox, Tier: TierShared, Region: "us-east-1",
	}); err != nil {
		t.Fatalf("seeding the tenant: %v", err)
	}
	return f
}

func (f *rateFixture) do(t *testing.T, method, path string, body any) *httptest.ResponseRecorder {
	t.Helper()
	var buf bytes.Buffer
	if body != nil {
		if err := json.NewEncoder(&buf).Encode(body); err != nil {
			t.Fatalf("encoding request body: %v", err)
		}
	}
	w := httptest.NewRecorder()
	r := httptest.NewRequest(method, path, &buf)
	r.Header.Set("Authorization", "Bearer dash-token")
	r.Header.Set("Content-Type", "application/json")
	f.s.ServeHTTP(w, r)
	return w
}

// published decodes the routing table the control plane last signed.
func (f *rateFixture) published(t *testing.T) routing.Table {
	t.Helper()
	signed, ok, err := f.m.Current(context.Background())
	if err != nil || !ok {
		t.Fatalf("Current: ok=%v err=%v", ok, err)
	}
	table, err := routing.Decode(signed.Bytes)
	if err != nil {
		t.Fatalf("decoding the published table: %v", err)
	}
	return table
}

// TestPutRateLimitStoresPublishesAndReadsBack (CLO-227): the exception lands on the tenant row,
// travels in the next published table, and comes back on the environment so an operator can
// check it without decoding a signed table.
func TestPutRateLimitStoresPublishesAndReadsBack(t *testing.T) {
	f := newRateFixture(t)

	w := f.do(t, http.MethodPut, "/cp/v1/environments/"+f.env+"/rate-limit", map[string]any{
		"orders_per_second": 500, "other_per_second": 200,
	})
	if w.Code != http.StatusOK {
		t.Fatalf("put: got %d, want 200: %s", w.Code, w.Body)
	}

	rl, ok := f.published(t).TenantRateLimit(engine.TenantID(f.env))
	if !ok || rl.OrdersPerSecond != 500 || rl.OtherPerSecond != 200 {
		t.Fatalf("published exception: got %+v ok=%v, want 500/200", rl, ok)
	}

	w = f.do(t, http.MethodGet, "/cp/v1/environments/"+f.env, nil)
	if w.Code != http.StatusOK {
		t.Fatalf("get: got %d, want 200: %s", w.Code, w.Body)
	}
	var env environmentDTO
	if err := json.Unmarshal(w.Body.Bytes(), &env); err != nil {
		t.Fatalf("decoding the environment: %v", err)
	}
	if env.RateLimit == nil || env.RateLimit.OrdersPerSecond == nil || *env.RateLimit.OrdersPerSecond != 500 {
		t.Fatalf("environment does not read the exception back: %s", w.Body)
	}
	// The plan is untouched: an exception is not a plan change, which is the whole point of
	// having one rather than moving the tenant to another row of the price list.
	if plan := f.published(t).TenantPlan(engine.TenantID(f.env)); plan != routing.PlanSandbox {
		t.Fatalf("plan after an exception: got %q, want sandbox", plan)
	}
}

// TestDeleteRateLimitPutsTheTenantBackOnItsPlan (CLO-227), and is idempotent: a tenant that
// never had an exception is already where the delete wants it.
func TestDeleteRateLimitPutsTheTenantBackOnItsPlan(t *testing.T) {
	f := newRateFixture(t)

	if w := f.do(t, http.MethodPut, "/cp/v1/environments/"+f.env+"/rate-limit", map[string]any{
		"orders_per_second": 500, "other_per_second": 200,
	}); w.Code != http.StatusOK {
		t.Fatalf("put: got %d, want 200: %s", w.Code, w.Body)
	}
	if w := f.do(t, http.MethodDelete, "/cp/v1/environments/"+f.env+"/rate-limit", nil); w.Code != http.StatusNoContent {
		t.Fatalf("delete: got %d, want 204: %s", w.Code, w.Body)
	}
	if _, ok := f.published(t).TenantRateLimit(engine.TenantID(f.env)); ok {
		t.Fatalf("the exception is still in the published table after a delete")
	}
	// Twice is the same as once.
	if w := f.do(t, http.MethodDelete, "/cp/v1/environments/"+f.env+"/rate-limit", nil); w.Code != http.StatusNoContent {
		t.Fatalf("second delete: got %d, want 204: %s", w.Code, w.Body)
	}
}

// TestPutRateLimitRefusesAnOmittedClass (CLO-227): 0 is a real value here, "no ceiling on this
// class", so a missing field cannot be defaulted to it. A caller that meant to raise one class
// and forgot the other would otherwise switch a bucket off without saying so.
func TestPutRateLimitRefusesAnOmittedClass(t *testing.T) {
	f := newRateFixture(t)

	for _, body := range []map[string]any{
		{"other_per_second": 200},
		{"orders_per_second": 500},
		{},
	} {
		w := f.do(t, http.MethodPut, "/cp/v1/environments/"+f.env+"/rate-limit", body)
		if w.Code != http.StatusBadRequest {
			t.Fatalf("put %v: got %d, want 400: %s", body, w.Code, w.Body)
		}
	}
	// A negative ceiling is not a ceiling.
	if w := f.do(t, http.MethodPut, "/cp/v1/environments/"+f.env+"/rate-limit", map[string]any{
		"orders_per_second": -1, "other_per_second": 200,
	}); w.Code != http.StatusBadRequest {
		t.Fatalf("negative: got %d, want 400: %s", w.Code, w.Body)
	}
	// Nothing was stored by any of the refusals, and nothing was published either: a refused
	// request must not move the table version, or a fleet would re-verify a table for a change
	// that never happened.
	tenants, err := f.m.Tenants(context.Background())
	if err != nil {
		t.Fatalf("listing tenants: %v", err)
	}
	for _, tt := range tenants {
		if tt.RateLimit != nil {
			t.Fatalf("a refused request still wrote an exception: %+v", tt.RateLimit)
		}
	}
	if _, ok, err := f.m.Current(context.Background()); err != nil || ok {
		t.Fatalf("a refused request published a table: ok=%v err=%v", ok, err)
	}
}

// TestPutRateLimitAcceptsZeroAsUnmetered (CLO-227): the value an operator has to be able to
// spell, and the one a plain omitempty encoding would lose on the way to the routers.
func TestPutRateLimitAcceptsZeroAsUnmetered(t *testing.T) {
	f := newRateFixture(t)

	if w := f.do(t, http.MethodPut, "/cp/v1/environments/"+f.env+"/rate-limit", map[string]any{
		"orders_per_second": 0, "other_per_second": 0,
	}); w.Code != http.StatusOK {
		t.Fatalf("put zero: got %d, want 200: %s", w.Code, w.Body)
	}
	rl, ok := f.published(t).TenantRateLimit(engine.TenantID(f.env))
	if !ok {
		t.Fatalf("a zero exception must be PRESENT in the table, not absent")
	}
	if rl != (routing.RateLimit{}) {
		t.Fatalf("zero exception: got %+v, want both classes at 0", rl)
	}
}

// TestRateLimitOnAnUnknownEnvironmentIs404 (CLO-227).
func TestRateLimitOnAnUnknownEnvironmentIs404(t *testing.T) {
	f := newRateFixture(t)

	if w := f.do(t, http.MethodPut, "/cp/v1/environments/nope/rate-limit", map[string]any{
		"orders_per_second": 1, "other_per_second": 1,
	}); w.Code != http.StatusNotFound {
		t.Fatalf("put: got %d, want 404: %s", w.Code, w.Body)
	}
	if w := f.do(t, http.MethodDelete, "/cp/v1/environments/nope/rate-limit", nil); w.Code != http.StatusNotFound {
		t.Fatalf("delete: got %d, want 404: %s", w.Code, w.Body)
	}
}
