package controlplane

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/clobberhq/clobber/controlplane/routing"
	"github.com/clobberhq/clobber/engine"
)

// fakeCell is a bare httptest stand-in for the three gateway/admin.go endpoints placement.go
// calls: POST /admin/v1/tenants, PUT /admin/v1/tenants/{id}/limits and DELETE
// /admin/v1/tenants/{id}. It also answers /healthz with a fixed capacity object, so the scraper
// (and chooseCell's headroom comparison) has something to read. The card calls this cheaper than
// standing up a real gateway.Cell, and it is enough for this card's tests.
//
// The limits route resolves the preset through engine.LimitsForPreset rather than echoing the
// name, so a test asserts the four caps a tenant really ends up with, against the engine's own
// constants, and not just the string the control plane happened to send.
type fakeCell struct {
	srv      *httptest.Server
	token    string
	headroom int64

	mu      sync.Mutex
	created []string
	evicted []string
	// limits is the caps each tenant was left on, by tenant id: what the preset the control
	// plane sent resolves to in engine/limits.go.
	limits map[string]engine.Limits
	// evictMissing makes the fake answer 404 to an eviction, the shape of a cell that does
	// not hold the tenant any more.
	evictMissing bool
	// limitsRefuse makes the fake answer 500 to the limits call, the shape of a cell that
	// created the tenant and then failed to cap it.
	limitsRefuse bool
}

func newFakeCell(token string, headroom int64) *fakeCell {
	fc := &fakeCell{token: token, headroom: headroom, limits: map[string]engine.Limits{}}
	fc.srv = httptest.NewServer(http.HandlerFunc(fc.handle))
	return fc
}

func (fc *fakeCell) handle(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("Authorization") != "Bearer "+fc.token {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	switch {
	case r.Method == http.MethodGet && r.URL.Path == "/healthz":
		w.WriteHeader(http.StatusOK)
		json.NewEncoder(w).Encode(map[string]any{
			"capacity": map[string]any{"memory_headroom_bytes": fc.headroom},
		})
	case r.Method == http.MethodPost && r.URL.Path == "/admin/v1/tenants":
		var body struct {
			ID string `json:"id"`
		}
		json.NewDecoder(r.Body).Decode(&body)
		fc.mu.Lock()
		fc.created = append(fc.created, body.ID)
		fc.mu.Unlock()
		w.WriteHeader(http.StatusCreated)
		json.NewEncoder(w).Encode(map[string]any{
			"tenant": body.ID,
			"key": map[string]string{
				"id":     "key_" + body.ID,
				"secret": "secret_" + body.ID,
				"role":   "admin",
				"kind":   "live",
			},
		})
	case r.Method == http.MethodPut && strings.HasSuffix(r.URL.Path, "/limits"):
		id := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/admin/v1/tenants/"), "/limits")
		var body struct {
			Preset string `json:"preset"`
		}
		json.NewDecoder(r.Body).Decode(&body)
		fc.mu.Lock()
		refuse := fc.limitsRefuse
		fc.mu.Unlock()
		if refuse {
			w.WriteHeader(http.StatusInternalServerError)
			json.NewEncoder(w).Encode(map[string]any{"error": map[string]string{
				"code": "internal", "message": "the engine is not accepting commands"}})
			return
		}
		limits, ok := engine.LimitsForPreset(body.Preset)
		if !ok {
			// gateway/admin.go's own refusal for a preset it does not know. A test that trips
			// this is a test that sent a name the admin API would reject in production.
			w.WriteHeader(http.StatusBadRequest)
			json.NewEncoder(w).Encode(map[string]any{"error": map[string]string{
				"code": "invalid_request", "message": "unknown preset: " + body.Preset, "param": "preset"}})
			return
		}
		fc.mu.Lock()
		fc.limits[id] = limits
		fc.mu.Unlock()
		w.WriteHeader(http.StatusOK)
		json.NewEncoder(w).Encode(map[string]any{
			"tenant": id,
			"limits": map[string]int{
				"max_markets":                limits.MaxMarkets,
				"max_accounts":               limits.MaxAccounts,
				"max_open_orders":            limits.MaxOpenOrders,
				"max_open_orders_per_market": limits.MaxOpenOrdersPerMarket,
			},
		})
	case r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, "/admin/v1/tenants/"):
		id := strings.TrimPrefix(r.URL.Path, "/admin/v1/tenants/")
		if r.URL.Query().Get("confirm") != id {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		fc.mu.Lock()
		missing := fc.evictMissing
		fc.evicted = append(fc.evicted, id)
		fc.mu.Unlock()
		if missing {
			// The cell no longer holds the tenant: the catalog's not_found, as gateway/admin.go
			// answers when the engine has nothing under the id.
			w.WriteHeader(http.StatusNotFound)
			json.NewEncoder(w).Encode(map[string]any{"error": map[string]string{
				"code": "not_found", "message": "no such tenant: " + id, "param": "tenant"}})
			return
		}
		w.WriteHeader(http.StatusOK)
		json.NewEncoder(w).Encode(map[string]any{"tenant": id, "evicted": true})
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

// capsOf is the caps the cell was left holding for id, and ok reports whether anything set them
// at all. A false ok is the bug this fake exists to catch: a tenant created and never capped
// runs on engine.defaultLimits, which is Basic.
func (fc *fakeCell) capsOf(id string) (engine.Limits, bool) {
	fc.mu.Lock()
	defer fc.mu.Unlock()
	l, ok := fc.limits[id]
	return l, ok
}

func (fc *fakeCell) wasEvicted(id string) bool {
	fc.mu.Lock()
	defer fc.mu.Unlock()
	for _, e := range fc.evicted {
		if e == id {
			return true
		}
	}
	return false
}

// placementFixture wires a Server against a MemStore and a Scraper the test drives by hand
// (ScrapeOnce, never Run), plus a set of fakeCells already registered in the store.
type placementFixture struct {
	s      *Server
	m      *MemStore
	sc     *Scraper
	tokens map[string]string
	cells  map[routing.CellID]*fakeCell
}

func newPlacementFixture(t *testing.T) *placementFixture {
	t.Helper()
	m := NewMemStore()
	tokens := make(map[string]string)
	resolve := stubResolveToken(tokens)
	sc := NewScraper(m, resolve)
	priv := testSigningKey(t)
	s, err := NewServer(m, "dash-token", "router-token", priv, withScraper(sc), withResolveToken(resolve))
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	return &placementFixture{s: s, m: m, sc: sc, tokens: tokens, cells: map[routing.CellID]*fakeCell{}}
}

// addCell registers a fakeCell as id, of kind and region, and makes its token resolvable under
// the ref "<id>_TOKEN".
func (f *placementFixture) addCell(t *testing.T, id routing.CellID, kind routing.CellKind, region string, headroom int64) *fakeCell {
	t.Helper()
	token := "tok_" + string(id)
	fc := newFakeCell(token, headroom)
	t.Cleanup(fc.srv.Close)

	// Both the scraper's and the server's resolvers close over this same map (see
	// newPlacementFixture), so adding the ref here makes it resolvable from both.
	f.tokens[string(id)+"_TOKEN"] = token

	if err := f.m.PutCell(context.Background(), CellRecord{
		Cell:          routing.Cell{ID: id, Region: region, Kind: kind},
		AdminURL:      fc.srv.URL,
		AdminTokenRef: string(id) + "_TOKEN",
	}); err != nil {
		t.Fatalf("PutCell(%s): %v", id, err)
	}
	f.cells[id] = fc
	return fc
}

func (f *placementFixture) scrape() {
	f.sc.ScrapeOnce(context.Background())
}

func doJSON(t *testing.T, s *Server, method, path string, body any) *httptest.ResponseRecorder {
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
	s.ServeHTTP(w, r)
	return w
}

func TestPlacementChoosesSharedCellWithMostHeadroom(t *testing.T) {
	f := newPlacementFixture(t)
	lowCell := f.addCell(t, "cell-low", routing.CellShared, "us-east-1", 100)
	highCell := f.addCell(t, "cell-high", routing.CellShared, "us-east-1", 900)
	f.scrape()

	w := doJSON(t, f.s, http.MethodPost, "/cp/v1/environments", createEnvironmentRequest{
		EnvID:  "env_a",
		Kind:   "sandbox",
		Region: "us-east-1",
	})
	if w.Code != http.StatusCreated {
		t.Fatalf("POST environments: got %d, want 201: %s", w.Code, w.Body.String())
	}

	var resp createEnvironmentResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decoding response: %v", err)
	}
	if resp.CellID != "cell-high" {
		t.Fatalf("cell_id: got %q, want cell-high (the higher headroom cell)", resp.CellID)
	}
	if resp.EnvID != "env_a" || resp.Region != "us-east-1" {
		t.Fatalf("response: %+v", resp)
	}
	if resp.Key.Secret != "secret_env_a" || resp.Key.ID != "key_env_a" {
		t.Fatalf("response key material was not passed through verbatim: %+v", resp.Key)
	}

	if len(highCell.created) != 1 || highCell.created[0] != "env_a" {
		t.Fatalf("high headroom cell should have created the tenant: %+v", highCell.created)
	}
	if len(lowCell.created) != 0 {
		t.Fatalf("low headroom cell should not have been called: %+v", lowCell.created)
	}
}

func TestPlacementBumpsRoutingVersionWithTenant(t *testing.T) {
	f := newPlacementFixture(t)
	f.addCell(t, "cell0", routing.CellShared, "us-east-1", 500)
	f.scrape()

	w := doJSON(t, f.s, http.MethodPost, "/cp/v1/environments", createEnvironmentRequest{
		EnvID:  "env_b",
		Kind:   "production",
		Region: "us-east-1",
	})
	if w.Code != http.StatusCreated {
		t.Fatalf("POST environments: got %d, want 201: %s", w.Code, w.Body.String())
	}

	signed, ok, err := f.m.Current(context.Background())
	if err != nil || !ok {
		t.Fatalf("Current after placement: ok=%v err=%v", ok, err)
	}
	table, err := routing.Decode(signed.Bytes)
	if err != nil {
		t.Fatalf("decoding table: %v", err)
	}
	if table.Version != 1 {
		t.Fatalf("routing version after one placement: got %d, want 1", table.Version)
	}
	if table.Tenants[engine.TenantID("env_b")] != "cell0" {
		t.Fatalf("table.Tenants: got %+v, want env_b -> cell0", table.Tenants)
	}
	// A production KIND on a shared cell is on the Basic plan. The kind and tier vocabulary is
	// the control plane's own and is not renamed; only the plan is (CLO-207). The publish says
	// so explicitly rather than leaning on the reader's default (CLO-177).
	if got := table.Plans[engine.TenantID("env_b")]; got != routing.PlanBasic {
		t.Fatalf("table.Plans[env_b]: got %q, want %q", got, routing.PlanBasic)
	}
	// The first admin key the cell returned is indexed in the same version, so the router
	// routes it from the moment the customer holds it.
	if got := table.Keys[sha256.Sum256([]byte("secret_env_b"))]; got != engine.TenantID("env_b") {
		t.Fatalf("table.Keys lacks the bootstrap key hash: got %q, want env_b (keys %d)", got, len(table.Keys))
	}

	// GET reads back the same row.
	w = httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodGet, "/cp/v1/environments/env_b", nil)
	r.Header.Set("Authorization", "Bearer dash-token")
	f.s.ServeHTTP(w, r)
	if w.Code != http.StatusOK {
		t.Fatalf("GET environment: got %d, want 200: %s", w.Code, w.Body.String())
	}
	var got environmentDTO
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatalf("decoding GET response: %v", err)
	}
	if got.CellID != "cell0" || got.Kind != "production" || got.Tier != "shared" || got.Region != "us-east-1" {
		t.Fatalf("GET environment: %+v", got)
	}
}

// TestPublishTenantsCarriesThePlanFromKindAndTier (CLO-177): the published table gives every
// tenant the plan routing.PlanFor derives from its stored kind and tier: sandbox kind is the
// sandbox plan wherever it sits, a dedicated tier makes the Pro plan, and a production kind on a
// shared cell is Basic. Both publish paths (with and without the key index) carry it.
func TestPublishTenantsCarriesThePlanFromKindAndTier(t *testing.T) {
	f := newPlacementFixture(t)
	ctx := context.Background()
	for _, tn := range []Tenant{
		{ID: "env_sandbox", Cell: "shared0", Kind: TenantSandbox, Tier: TierShared, Region: "us-east-1"},
		{ID: "env_sandbox_ded", Cell: "ded0", Kind: TenantSandbox, Tier: TierDedicated, Region: "us-east-1"},
		{ID: "env_dedicated", Cell: "ded1", Kind: TenantProduction, Tier: TierDedicated, Region: "us-east-1"},
		{ID: "env_production", Cell: "shared0", Kind: TenantProduction, Tier: TierShared, Region: "us-east-1"},
		{ID: "env_staging", Cell: "shared0", Kind: TenantStaging, Tier: TierShared, Region: "us-east-1"},
	} {
		if err := f.m.PutTenant(ctx, tn); err != nil {
			t.Fatalf("PutTenant(%s): %v", tn.ID, err)
		}
	}
	want := map[engine.TenantID]string{
		"env_sandbox":     routing.PlanSandbox,
		"env_sandbox_ded": routing.PlanSandbox,
		"env_dedicated":   routing.PlanPro,
		"env_production":  routing.PlanBasic,
		"env_staging":     routing.PlanBasic,
	}
	check := func(name string, signed routing.Signed) {
		t.Helper()
		table, err := routing.Decode(signed.Bytes)
		if err != nil {
			t.Fatalf("%s: decoding table: %v", name, err)
		}
		for tenant, plan := range want {
			if got := table.Plans[tenant]; got != plan {
				t.Errorf("%s: table.Plans[%s] = %q, want %q", name, tenant, got, plan)
			}
			if got := table.TenantPlan(tenant); got != plan {
				t.Errorf("%s: TenantPlan(%s) = %q, want %q", name, tenant, got, plan)
			}
		}
		if len(table.Plans) != len(want) {
			t.Errorf("%s: table.Plans has %d entries, want %d: %v", name, len(table.Plans), len(want), table.Plans)
		}
	}

	signed, err := f.s.publishTenantsAndKeys(ctx)
	if err != nil {
		t.Fatalf("publishTenantsAndKeys: %v", err)
	}
	check("publishTenantsAndKeys", signed)

	signed, err = f.s.publishTenants(ctx)
	if err != nil {
		t.Fatalf("publishTenants: %v", err)
	}
	check("publishTenants", signed)
}

func TestPlacementDedicatedTierMustBeFree(t *testing.T) {
	f := newPlacementFixture(t)
	// One dedicated cell already has a tenant; a second is free. The tenant already there is a
	// "production" kind on a dedicated tier, to make the point that kind and tier are
	// independent: this request below asks for a "sandbox" kind, also on a dedicated tier.
	f.addCell(t, "ded-taken", routing.CellDedicated, "eu-west-1", 0)
	freeCell := f.addCell(t, "ded-free", routing.CellDedicated, "eu-west-1", 0)
	if err := f.m.PutTenant(context.Background(), Tenant{
		ID: "already_here", Cell: "ded-taken", Kind: TenantProduction, Tier: TierDedicated, Region: "eu-west-1",
	}); err != nil {
		t.Fatalf("seeding existing tenant: %v", err)
	}
	if _, err := f.s.Publish(context.Background(), func(prev routing.Table) routing.Table {
		next := prev
		next.Tenants = map[engine.TenantID]routing.CellID{"already_here": "ded-taken"}
		return next
	}); err != nil {
		t.Fatalf("seed publish: %v", err)
	}

	w := doJSON(t, f.s, http.MethodPost, "/cp/v1/environments", createEnvironmentRequest{
		EnvID:  "env_dedicated",
		Kind:   "sandbox",
		Tier:   "dedicated",
		Region: "eu-west-1",
	})
	if w.Code != http.StatusCreated {
		t.Fatalf("POST environments: got %d, want 201: %s", w.Code, w.Body.String())
	}
	var resp createEnvironmentResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decoding response: %v", err)
	}
	if resp.CellID != "ded-free" {
		t.Fatalf("cell_id: got %q, want ded-free (the only free dedicated cell)", resp.CellID)
	}
	if len(freeCell.created) != 1 || freeCell.created[0] != "env_dedicated" {
		t.Fatalf("free dedicated cell should have created the tenant: %+v", freeCell.created)
	}

	tenants, err := f.m.Tenants(context.Background())
	if err != nil {
		t.Fatalf("Tenants: %v", err)
	}
	found := false
	for _, tn := range tenants {
		if tn.ID == "env_dedicated" {
			found = true
			if tn.Kind != TenantSandbox || tn.Tier != TierDedicated {
				t.Fatalf("stored tenant kind/tier: got kind=%q tier=%q, want sandbox/dedicated", tn.Kind, tn.Tier)
			}
		}
	}
	if !found {
		t.Fatalf("no stored tenant row for env_dedicated: %+v", tenants)
	}
}

func TestPlacementDedicatedNoCapacity(t *testing.T) {
	f := newPlacementFixture(t)
	// No dedicated cell registered in this region at all.
	f.addCell(t, "shared0", routing.CellShared, "eu-west-1", 500)
	f.scrape()

	w := doJSON(t, f.s, http.MethodPost, "/cp/v1/environments", createEnvironmentRequest{
		EnvID:  "env_no_cap",
		Kind:   "sandbox",
		Tier:   "dedicated",
		Region: "eu-west-1",
	})
	if w.Code != http.StatusConflict {
		t.Fatalf("POST environments: got %d, want 409: %s", w.Code, w.Body.String())
	}
	var body struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("decoding error body: %v", err)
	}
	if body.Error.Code != "no_capacity" {
		t.Fatalf("error code: got %q, want no_capacity", body.Error.Code)
	}
}

func TestPlacementValidatesKindAndTierSeparately(t *testing.T) {
	f := newPlacementFixture(t)
	f.addCell(t, "cell0", routing.CellShared, "us-east-1", 500)
	f.scrape()

	cases := []struct {
		name string
		req  createEnvironmentRequest
	}{
		{"kind dedicated is not a kind", createEnvironmentRequest{
			EnvID: "env_bad_kind", Kind: "dedicated", Region: "us-east-1"}},
		{"kind empty", createEnvironmentRequest{
			EnvID: "env_bad_kind2", Kind: "", Region: "us-east-1"}},
		{"tier not shared or dedicated", createEnvironmentRequest{
			EnvID: "env_bad_tier", Kind: "sandbox", Tier: "staging", Region: "us-east-1"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			w := doJSON(t, f.s, http.MethodPost, "/cp/v1/environments", c.req)
			if w.Code != http.StatusBadRequest {
				t.Fatalf("got %d, want 400: %s", w.Code, w.Body.String())
			}
		})
	}
}

func TestPlacementSharedNoCapacityWhenNeverScraped(t *testing.T) {
	f := newPlacementFixture(t)
	f.addCell(t, "cell0", routing.CellShared, "us-east-1", 500)
	// Deliberately never call f.scrape(): the cell has no scrape result yet, so it must be
	// skipped, leaving nothing to place on.

	w := doJSON(t, f.s, http.MethodPost, "/cp/v1/environments", createEnvironmentRequest{
		EnvID:  "env_unscraped",
		Kind:   "sandbox",
		Region: "us-east-1",
	})
	if w.Code != http.StatusConflict {
		t.Fatalf("POST environments: got %d, want 409: %s", w.Code, w.Body.String())
	}
}

// failingPutTenantStore wraps a Store and forces PutTenant to fail, so postEnvironment's orphan
// cleanup path can be exercised: the cell already created the tenant by the time this runs.
type failingPutTenantStore struct {
	Store
}

func (f failingPutTenantStore) PutTenant(_ context.Context, _ Tenant) error {
	return fmt.Errorf("store write forced to fail")
}

func TestPlacementOrphanCleanupOnStoreFailure(t *testing.T) {
	m := NewMemStore()
	tokens := make(map[string]string)
	resolve := stubResolveToken(tokens)
	sc := NewScraper(m, resolve)
	priv := testSigningKey(t)
	failing := failingPutTenantStore{m}
	s, err := NewServer(failing, "dash-token", "router-token", priv, withScraper(sc), withResolveToken(resolve))
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}

	token := "tok_cell0"
	fc := newFakeCell(token, 500)
	t.Cleanup(fc.srv.Close)
	tokens["cell0_TOKEN"] = token
	if err := m.PutCell(context.Background(), CellRecord{
		Cell:          routing.Cell{ID: "cell0", Region: "us-east-1", Kind: routing.CellShared},
		AdminURL:      fc.srv.URL,
		AdminTokenRef: "cell0_TOKEN",
	}); err != nil {
		t.Fatalf("PutCell: %v", err)
	}
	sc.ScrapeOnce(context.Background())

	w := doJSON(t, s, http.MethodPost, "/cp/v1/environments", createEnvironmentRequest{
		EnvID:  "env_orphan",
		Kind:   "sandbox",
		Region: "us-east-1",
	})
	if w.Code != http.StatusInternalServerError {
		t.Fatalf("POST environments: got %d, want 500: %s", w.Code, w.Body.String())
	}
	if !fc.wasEvicted("env_orphan") {
		t.Fatalf("cell was not evicted after the store write failed: created=%v evicted=%v", fc.created, fc.evicted)
	}

	tenants, err := m.Tenants(context.Background())
	if err != nil {
		t.Fatalf("Tenants: %v", err)
	}
	if len(tenants) != 0 {
		t.Fatalf("store must hold no tenant row after the forced failure: %+v", tenants)
	}
}

func TestDeleteEnvironmentEvictsRemovesAndPublishes(t *testing.T) {
	f := newPlacementFixture(t)
	fc := f.addCell(t, "cell0", routing.CellShared, "us-east-1", 500)
	f.scrape()

	w := doJSON(t, f.s, http.MethodPost, "/cp/v1/environments", createEnvironmentRequest{
		EnvID:  "env_del",
		Kind:   "sandbox",
		Region: "us-east-1",
	})
	if w.Code != http.StatusCreated {
		t.Fatalf("POST environments: got %d, want 201: %s", w.Code, w.Body.String())
	}

	w = httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodDelete, "/cp/v1/environments/env_del", nil)
	r.Header.Set("Authorization", "Bearer dash-token")
	f.s.ServeHTTP(w, r)
	if w.Code != http.StatusNoContent {
		t.Fatalf("DELETE environment: got %d, want 204: %s", w.Code, w.Body.String())
	}

	if !fc.wasEvicted("env_del") {
		t.Fatalf("cell was not asked to evict the tenant: evicted=%v", fc.evicted)
	}

	tenants, err := f.m.Tenants(context.Background())
	if err != nil || len(tenants) != 0 {
		t.Fatalf("store still holds a tenant row after DELETE: err=%v %+v", err, tenants)
	}

	signed, ok, err := f.m.Current(context.Background())
	if err != nil || !ok {
		t.Fatalf("Current after DELETE: ok=%v err=%v", ok, err)
	}
	table, err := routing.Decode(signed.Bytes)
	if err != nil {
		t.Fatalf("decoding table: %v", err)
	}
	if table.Version != 2 {
		t.Fatalf("routing version after create then delete: got %d, want 2", table.Version)
	}
	if _, present := table.Tenants[engine.TenantID("env_del")]; present {
		t.Fatalf("table.Tenants still has env_del: %+v", table.Tenants)
	}

	w = httptest.NewRecorder()
	r = httptest.NewRequest(http.MethodGet, "/cp/v1/environments/env_del", nil)
	r.Header.Set("Authorization", "Bearer dash-token")
	f.s.ServeHTTP(w, r)
	if w.Code != http.StatusNotFound {
		t.Fatalf("GET after DELETE: got %d, want 404", w.Code)
	}
}

func TestDeleteEnvironmentNotFound(t *testing.T) {
	f := newPlacementFixture(t)
	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodDelete, "/cp/v1/environments/nope", nil)
	r.Header.Set("Authorization", "Bearer dash-token")
	f.s.ServeHTTP(w, r)
	if w.Code != http.StatusNotFound {
		t.Fatalf("DELETE unknown environment: got %d, want 404", w.Code)
	}
}

// Deleting an environment whose cell no longer holds it (an operator evicted it by hand, or a
// previous delete got halfway) still removes the row and the routing entry: the eviction's
// desired state is "not on the cell", and it already is.
func TestDeleteEnvironmentWhenTheCellNoLongerHoldsIt(t *testing.T) {
	f := newPlacementFixture(t)
	fc := f.addCell(t, "cell0", routing.CellShared, "us-east-1", 500)
	f.scrape()
	w := doJSON(t, f.s, http.MethodPost, "/cp/v1/environments", createEnvironmentRequest{
		EnvID: "env_gone", Kind: "sandbox", Region: "us-east-1",
	})
	if w.Code != http.StatusCreated {
		t.Fatalf("POST environments: got %d, want 201: %s", w.Code, w.Body.String())
	}
	fc.mu.Lock()
	fc.evictMissing = true
	fc.mu.Unlock()

	w = httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodDelete, "/cp/v1/environments/env_gone", nil)
	r.Header.Set("Authorization", "Bearer dash-token")
	f.s.ServeHTTP(w, r)
	if w.Code != http.StatusNoContent {
		t.Fatalf("DELETE environment on a cell that lost it: got %d, want 204: %s", w.Code, w.Body.String())
	}
	if !fc.wasEvicted("env_gone") {
		t.Fatal("the cell was not even asked")
	}
	tenants, err := f.m.Tenants(context.Background())
	if err != nil || len(tenants) != 0 {
		t.Fatalf("store still holds a tenant row after DELETE: err=%v %+v", err, tenants)
	}
	signed, ok, err := f.m.Current(context.Background())
	if err != nil || !ok {
		t.Fatalf("Current after DELETE: ok=%v err=%v", ok, err)
	}
	table, err := routing.Decode(signed.Bytes)
	if err != nil {
		t.Fatalf("decoding the table: %v", err)
	}
	if _, still := table.Tenants["env_gone"]; still {
		t.Fatalf("the routing table still names the deleted environment: %+v", table.Tenants)
	}
}

// TestSelfServeSandboxLandsOnTheSandboxCaps is the regression for the hole the self-serve signup
// left open: creating an environment put a tenant on a cell and NOTHING ever set its caps, so it
// ran on engine.defaultLimits, which is Basic, a ceiling sized for a box with one tenant on it.
// A free sandbox shares its cell, so the caps that are supposed to protect the neighbours were
// 100x the free tier's: 500,000 resting orders instead of 5,000, 250,000 accounts instead of
// 1,000, 1,000 markets instead of 20.
//
// The request here is exactly the one the dashboard's create form sends (kind sandbox, tier
// omitted, which defaults to shared), and the assertion is against engine.LimitsSandbox itself,
// so moving that constant moves the test with it.
func TestSelfServeSandboxLandsOnTheSandboxCaps(t *testing.T) {
	f := newPlacementFixture(t)
	fc := f.addCell(t, "cell0", routing.CellShared, "us-east-1", 500)
	f.scrape()

	w := doJSON(t, f.s, http.MethodPost, "/cp/v1/environments", createEnvironmentRequest{
		EnvID:  "env_selfserve",
		Kind:   "sandbox",
		Region: "us-east-1",
	})
	if w.Code != http.StatusCreated {
		t.Fatalf("POST environments: got %d, want 201: %s", w.Code, w.Body.String())
	}

	got, ok := fc.capsOf("env_selfserve")
	if !ok {
		t.Fatalf("nothing set this environment's caps, so it runs on the engine's default of %+v",
			engine.LimitsBasic)
	}
	if got != engine.LimitsSandbox {
		t.Fatalf("a self-serve sandbox landed on %+v, want the Sandbox preset %+v",
			got, engine.LimitsSandbox)
	}
}

// TestPlacementCapsFollowThePlanOfKindAndTier: the caps a new environment lands on are the
// preset of the plan routing.PlanFor derives from its kind and tier, which is the same fact the
// published routing table meters its rate at (TestPublishTenantsCarriesThePlanFromKindAndTier).
// One derivation, two halves of one plan: a sandbox kind is the Sandbox preset wherever it sits,
// a dedicated tier is Pro, and everything else on a shared cell is Basic.
func TestPlacementCapsFollowThePlanOfKindAndTier(t *testing.T) {
	cases := []struct {
		name string
		kind string
		tier string
		want engine.Limits
	}{
		{"sandbox on a shared cell", "sandbox", "", engine.LimitsSandbox},
		{"sandbox on a dedicated cell", "sandbox", "dedicated", engine.LimitsSandbox},
		{"production on a shared cell", "production", "shared", engine.LimitsBasic},
		{"production on a dedicated cell", "production", "dedicated", engine.LimitsPro},
		{"staging on a shared cell", "staging", "", engine.LimitsBasic},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newPlacementFixture(t)
			shared := f.addCell(t, "cell-shared", routing.CellShared, "us-east-1", 500)
			dedicated := f.addCell(t, "cell-dedicated", routing.CellDedicated, "us-east-1", 900)
			f.scrape()

			w := doJSON(t, f.s, http.MethodPost, "/cp/v1/environments", createEnvironmentRequest{
				EnvID:  "env_x",
				Kind:   c.kind,
				Tier:   c.tier,
				Region: "us-east-1",
			})
			if w.Code != http.StatusCreated {
				t.Fatalf("POST environments: got %d, want 201: %s", w.Code, w.Body.String())
			}
			fc := shared
			if c.tier == "dedicated" {
				fc = dedicated
			}
			got, ok := fc.capsOf("env_x")
			if !ok {
				t.Fatal("nothing set this environment's caps")
			}
			if got != c.want {
				t.Fatalf("caps: got %+v, want %+v", got, c.want)
			}
		})
	}
}

// TestPlacementOrphanCleanupWhenTheCapsCannotBeSet: a cell that creates the tenant and then
// refuses the caps leaves nothing behind. The environment is evicted, no row is stored and the
// caller is told, because an environment on caps nobody chose is exactly the state this whole
// step exists to prevent: half-made is worse than not made.
func TestPlacementOrphanCleanupWhenTheCapsCannotBeSet(t *testing.T) {
	f := newPlacementFixture(t)
	fc := f.addCell(t, "cell0", routing.CellShared, "us-east-1", 500)
	f.scrape()
	fc.mu.Lock()
	fc.limitsRefuse = true
	fc.mu.Unlock()

	w := doJSON(t, f.s, http.MethodPost, "/cp/v1/environments", createEnvironmentRequest{
		EnvID:  "env_uncapped",
		Kind:   "sandbox",
		Region: "us-east-1",
	})
	if w.Code != http.StatusInternalServerError {
		t.Fatalf("POST environments: got %d, want 500: %s", w.Code, w.Body.String())
	}
	if !fc.wasEvicted("env_uncapped") {
		t.Fatalf("the uncapped tenant was left on the cell: created=%v evicted=%v", fc.created, fc.evicted)
	}
	tenants, err := f.m.Tenants(context.Background())
	if err != nil {
		t.Fatalf("Tenants: %v", err)
	}
	if len(tenants) != 0 {
		t.Fatalf("store holds a tenant row for an environment that was never capped: %+v", tenants)
	}
}
