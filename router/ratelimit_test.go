package router

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/clobberhq/clobber/controlplane/routing"
	"github.com/clobberhq/clobber/engine"
	"github.com/clobberhq/clobber/errors"
	"github.com/clobberhq/clobber/gateway"
	"github.com/clobberhq/clobber/internal/ratelimit"
)

// fakeKeys is the smallest gateway.KeyView that can stand in for a cell's real key store in a
// test: one ck_ key, mapped straight to the tenant and role the test needs.
type fakeKeys map[[32]byte]gateway.Key

func (f fakeKeys) Lookup(hash [32]byte) (gateway.Key, bool) {
	k, ok := f[hash]
	return k, ok
}

// rateLimitHeaders pulls the three documented headers off a response, in the shape both
// TestRateLimitHeadersMatchGatewayByteForByte comparisons need.
func rateLimitHeaders(h http.Header) [3]string {
	return [3]string{
		h.Get("Clobber-RateLimit-Limit"),
		h.Get("Clobber-RateLimit-Remaining"),
		h.Get("Clobber-RateLimit-Reset"),
	}
}

// doMethod is doGet with an explicit method, for exercising the order path (POST/DELETE), which
// doGet's hardcoded GET cannot reach.
func doMethod(t *testing.T, handler http.Handler, method, path, host, auth string) *http.Response {
	t.Helper()
	req := httptest.NewRequest(method, path, nil)
	if host != "" {
		req.Host = host
	}
	if auth != "" {
		req.Header.Set("Authorization", auth)
	}
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	return rec.Result()
}

// TestRateLimitHeadersMatchGatewayByteForByte proves the router's edge limiter, keyed by the same
// key hash and built from the same internal/ratelimit package as gateway's, produces the exact
// same Clobber-RateLimit-* headers a gateway.NewServer would for the same bucket state: same
// perSecond, same burst, same key, same call sequence.
func TestRateLimitHeadersMatchGatewayByteForByte(t *testing.T) {
	const perSecond, burst = 1, 5
	ckKey := "ck_test_abcdefghijklmnopqrstuvwxyz0123456789ABCD"
	hash := gateway.HashKey(ckKey)

	gw := gateway.NewServer(fakeKeys{hash: {TenantID: "env_a", Role: gateway.RoleAdmin}},
		gateway.WithRateLimit(perSecond, burst))

	cell := newEchoCell(t)
	defer cell.Close()
	table, _ := buildTable(cell.URL, "http://unused")
	holder := NewHolder()
	if err := holder.Set(table); err != nil {
		t.Fatalf("Set: %v", err)
	}
	rt := &Handler{Holder: holder, Proxies: NewProxies(nil), Limiter: ratelimit.New(ratelimit.SameKeyAndTenant(perSecond, burst))}

	// Drive the same bucket state on both sides, one request at a time, and compare headers
	// after each: the burst is spent identically on both, so remaining and reset must agree at
	// every step, right up to (and including) the 429 that ends the burst.
	for i := 0; i <= burst; i++ {
		gwResp := doGet(t, gw, "/v1/markets", "", "Bearer "+ckKey)
		gwHeaders := rateLimitHeaders(gwResp.Header)

		rtResp := doGet(t, rt, "/v1/markets", "", "Bearer "+ckKey)
		rtHeaders := rateLimitHeaders(rtResp.Header)

		if gwHeaders != rtHeaders {
			t.Fatalf("request %d: gateway headers %v, router headers %v, want identical",
				i+1, gwHeaders, rtHeaders)
		}
		if i < burst {
			if gwResp.StatusCode == http.StatusTooManyRequests {
				t.Fatalf("request %d: gateway limited before the burst was spent", i+1)
			}
			if rtResp.StatusCode == http.StatusTooManyRequests {
				t.Fatalf("request %d: router limited before the burst was spent", i+1)
			}
		} else {
			if gwResp.StatusCode != http.StatusTooManyRequests {
				t.Fatalf("gateway status = %d, want 429 past the burst", gwResp.StatusCode)
			}
			if rtResp.StatusCode != http.StatusTooManyRequests {
				t.Fatalf("router status = %d, want 429 past the burst", rtResp.StatusCode)
			}
			gwRetry := gwResp.Header.Get("Retry-After")
			rtRetry := rtResp.Header.Get("Retry-After")
			if gwRetry == "" || gwRetry != rtRetry {
				t.Fatalf("Retry-After: gateway %q, router %q, want identical and non-empty", gwRetry, rtRetry)
			}
		}
	}
}

// TestRateLimitRefusesPastBurstWithCatalogBody proves a burst that exceeds the router's bucket
// gets refused with the documented 429: rate_limited, Retry-After, and the same error envelope
// shape the gateway uses. The cell behind the router never sees the refused request.
func TestRateLimitRefusesPastBurstWithCatalogBody(t *testing.T) {
	const perSecond, burst = 1, 3
	var hits int32
	cell := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&hits, 1)
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(echoBody{Path: r.URL.Path})
	}))
	defer cell.Close()

	table, ckKey := buildTable(cell.URL, "http://unused")
	holder := NewHolder()
	if err := holder.Set(table); err != nil {
		t.Fatalf("Set: %v", err)
	}
	rt := &Handler{Holder: holder, Proxies: NewProxies(nil), Limiter: ratelimit.New(ratelimit.SameKeyAndTenant(perSecond, burst))}

	for i := 0; i < burst; i++ {
		resp := doGet(t, rt, "/v1/markets", "", "Bearer "+ckKey)
		if resp.StatusCode == http.StatusTooManyRequests {
			t.Fatalf("request %d: limited before the burst was spent", i+1)
		}
	}

	resp := doGet(t, rt, "/v1/markets", "", "Bearer "+ckKey)
	if resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("past the burst: status %d, want 429", resp.StatusCode)
	}
	body := decodeErr(t, resp)
	if body.Error.Code != errors.CodeRateLimited {
		t.Fatalf("code %q, want rate_limited", body.Error.Code)
	}
	if body.Error.Message != ratelimit.Message {
		t.Fatalf("message %q, want the catalog message %q", body.Error.Message, ratelimit.Message)
	}
	if body.Error.RequestID == "" {
		t.Fatal("429 body carries no request_id")
	}
	retry := resp.Header.Get("Retry-After")
	if retry == "" {
		t.Fatal("429 carries no Retry-After")
	}

	if got := atomic.LoadInt32(&hits); got != int32(burst) {
		t.Fatalf("cell saw %d requests, want exactly %d: the refused request must never reach it", got, burst)
	}
}

// twoKeyTable is buildTable's shape with a second key for env_a and one for env_b, which is what
// the per-key limiter could not tell apart from two separate customers.
func twoKeyTable(cellURL string) (routing.Table, string, string, string) {
	a1 := "ck_test_abcdefghijklmnopqrstuvwxyz0123456789ABCD"
	a2 := "ck_test_bbcdefghijklmnopqrstuvwxyz0123456789ABCD"
	b1 := "ck_test_cbcdefghijklmnopqrstuvwxyz0123456789ABCD"
	return routing.Table{
		Version: 1,
		Cells: []routing.Cell{
			{ID: "cell-shared", Region: "us-east", Kind: routing.CellShared, RouterURL: cellURL},
		},
		Tenants: map[engine.TenantID]routing.CellID{"env_a": "cell-shared", "env_b": "cell-shared"},
		Keys: map[[32]byte]engine.TenantID{
			gateway.HashKey(a1): "env_a",
			gateway.HashKey(a2): "env_a",
			gateway.HashKey(b1): "env_b",
		},
	}, a1, a2, b1
}

// The same exit condition as the gateway's, through the router, because the router is where the
// edge limit lives for every tenant that is not on the Dedicated direct path.
func TestRouterTwoKeysOfOneTenantShareTheirCeiling(t *testing.T) {
	const burst = 3
	cell := newEchoCell(t)
	defer cell.Close()
	table, a1, a2, b1 := twoKeyTable(cell.URL)
	holder := NewHolder()
	if err := holder.Set(table); err != nil {
		t.Fatalf("Set: %v", err)
	}
	rt := &Handler{Holder: holder, Proxies: NewProxies(nil),
		Limiter: ratelimit.New(ratelimit.SameKeyAndTenant(1, burst))}

	for i, key := range []string{a1, a2, a1} {
		if resp := doGet(t, rt, "/v1/markets", "", "Bearer "+key); resp.StatusCode == http.StatusTooManyRequests {
			t.Fatalf("request %d: limited inside env_a's burst of %d", i+1, burst)
		}
	}
	resp := doGet(t, rt, "/v1/markets", "", "Bearer "+a2)
	if resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("env_a's second key bought a fourth request out of a burst of %d: status %d",
			burst, resp.StatusCode)
	}
	if got := resp.Header.Get(ratelimit.HeaderScope); got != "tenant" {
		t.Fatalf("scope header %q, want tenant", got)
	}

	// And env_b, on the same limiter, is untouched.
	if resp := doGet(t, rt, "/v1/markets", "", "Bearer "+b1); resp.StatusCode == http.StatusTooManyRequests {
		t.Fatal("env_b was limited by env_a's traffic")
	}
}

// classifyCases is the table both gateway and router must classify identically. It exercises
// ratelimit.Classify directly, the one function both packages call (gateway/ratelimit.go's
// withRateLimit and router/proxy.go's Handler.ServeHTTP), so there is no separate copy on either
// side that could drift.
var classifyCases = []struct {
	method, path string
	want         ratelimit.Class
}{
	{"POST", "/v1/orders", ratelimit.ClassOrders},
	{"DELETE", "/v1/orders/ord_1", ratelimit.ClassOrders},
	{"POST", "/v1/orders/batch", ratelimit.ClassOrders},
	{"POST", "/v1/orders/cancel_all", ratelimit.ClassOrders},
	{"GET", "/v1/orders", ratelimit.ClassOther},
	{"GET", "/v1/orders/ord_1", ratelimit.ClassOther},
	{"GET", "/v1/fills", ratelimit.ClassOther},
	{"GET", "/v1/markets", ratelimit.ClassOther},
}

// TestGatewayAndRouterClassifyIdentically proves gateway and router charge the same class for the
// same request: CLO-76's "gateway and router classify the same request identically", checked
// against the exact method/path pairs the byte-for-byte header tests below also exercise.
func TestGatewayAndRouterClassifyIdentically(t *testing.T) {
	for _, c := range classifyCases {
		if got := ratelimit.Classify(c.method, c.path); got != c.want {
			t.Errorf("Classify(%q, %q) = %v, want %v", c.method, c.path, got, c.want)
		}
	}
}

// TestRateLimitHeadersMatchGatewayByteForByteOnOrderPath is
// TestRateLimitHeadersMatchGatewayByteForByte's counterpart for the order path: gateway and router
// must agree not only on the bucket state but on WHICH bucket a POST /v1/orders draws from. The
// order and other classes are given different rates here specifically so a header mismatch would
// mean one side classified the request into the wrong bucket.
func TestRateLimitHeadersMatchGatewayByteForByteOnOrderPath(t *testing.T) {
	rates := ratelimit.ClassRates{
		Orders: ratelimit.Rates{Key: ratelimit.Rate{PerSecond: 1, Burst: 5}, Tenant: ratelimit.Rate{PerSecond: 1, Burst: 5}},
		Other:  ratelimit.Rates{Key: ratelimit.Rate{PerSecond: 1, Burst: 50}, Tenant: ratelimit.Rate{PerSecond: 1, Burst: 50}},
	}
	ckKey := "ck_test_abcdefghijklmnopqrstuvwxyz0123456789ABCD"
	hash := gateway.HashKey(ckKey)

	gw := gateway.NewServer(fakeKeys{hash: {TenantID: "env_a", Role: gateway.RoleAdmin}},
		gateway.WithRateLimits(rates))

	cell := newEchoCell(t)
	defer cell.Close()
	table, _ := buildTable(cell.URL, "http://unused")
	holder := NewHolder()
	if err := holder.Set(table); err != nil {
		t.Fatalf("Set: %v", err)
	}
	rt := &Handler{Holder: holder, Proxies: NewProxies(nil), Limiter: ratelimit.New(rates)}

	const burst = 5
	for i := 0; i <= burst; i++ {
		gwResp := doMethod(t, gw, "POST", "/v1/orders", "", "Bearer "+ckKey)
		gwHeaders := rateLimitHeaders(gwResp.Header)

		rtResp := doMethod(t, rt, "POST", "/v1/orders", "", "Bearer "+ckKey)
		rtHeaders := rateLimitHeaders(rtResp.Header)

		if gwHeaders != rtHeaders {
			t.Fatalf("request %d: gateway headers %v, router headers %v, want identical",
				i+1, gwHeaders, rtHeaders)
		}
		// Both sides must have drawn from the 5-burst order bucket, not the 50-burst other one:
		// a limit of 50 here would mean one side (or both) misclassified the request.
		if got := gwResp.Header.Get("Clobber-RateLimit-Limit"); got != "5" {
			t.Fatalf("request %d: gateway Limit %q, want the order bucket's 5", i+1, got)
		}
		if i < burst {
			if gwResp.StatusCode == http.StatusTooManyRequests || rtResp.StatusCode == http.StatusTooManyRequests {
				t.Fatalf("request %d: limited before the order burst was spent", i+1)
			}
		} else {
			if gwResp.StatusCode != http.StatusTooManyRequests || rtResp.StatusCode != http.StatusTooManyRequests {
				t.Fatalf("request %d: gateway=%d router=%d, want both 429 past the order burst",
					i+1, gwResp.StatusCode, rtResp.StatusCode)
			}
		}
	}

	// The other class, same key and tenant, is untouched by the order-path flood above.
	gwOther := doGet(t, gw, "/v1/markets", "", "Bearer "+ckKey)
	if gwOther.StatusCode == http.StatusTooManyRequests {
		t.Fatal("gateway: the other class was limited by the order path's own flood")
	}
	rtOther := doGet(t, rt, "/v1/markets", "", "Bearer "+ckKey)
	if rtOther.StatusCode == http.StatusTooManyRequests {
		t.Fatal("router: the other class was limited by the order path's own flood")
	}
}

// --- CLO-180: the router charges the plan's rate ---

// planKeys is one ck_ key per tenant of planTable, by tenant id.
var planKeys = map[engine.TenantID]string{
	"env_sandbox":    "ck_test_1bcdefghijklmnopqrstuvwxyz0123456789ABCD",
	"env_production": "ck_test_2bcdefghijklmnopqrstuvwxyz0123456789ABCD",
	"env_dedicated":  "ck_test_3bcdefghijklmnopqrstuvwxyz0123456789ABCD",
	"env_noplan":     "ck_test_4bcdefghijklmnopqrstuvwxyz0123456789ABCD",
	"env_odd":        "ck_test_5bcdefghijklmnopqrstuvwxyz0123456789ABCD",
	"env_oldbasic":   "ck_test_6bcdefghijklmnopqrstuvwxyz0123456789ABCD",
	"env_oldpro":     "ck_test_7bcdefghijklmnopqrstuvwxyz0123456789ABCD",
}

// planTable is one shared cell holding five tenants whose plan entries cover CLO-180's cases: the
// three contract plans, a tenant the table names no plan for, and one whose plan string the
// limiter has no rates for.
func planTable(cellURL string) routing.Table {
	t := routing.Table{
		Version: 1,
		Cells: []routing.Cell{
			{ID: "cell-shared", Region: "us-east", Kind: routing.CellShared, RouterURL: cellURL},
		},
		Tenants: map[engine.TenantID]routing.CellID{},
		Keys:    map[[32]byte]engine.TenantID{},
		Plans: map[engine.TenantID]string{
			"env_sandbox":    routing.PlanSandbox,
			"env_production": routing.PlanBasic,
			"env_dedicated":  routing.PlanPro,
			"env_odd":        "gold",
			// The pre 2026-09-06 spellings, which is what a live table published before that
			// day still carries (CLO-207). They must meter exactly as the names that replaced
			// them.
			"env_oldbasic": routing.PlanLegacyBasic,
			"env_oldpro":   routing.PlanLegacyPro,
		},
	}
	for tenant, key := range planKeys {
		t.Tenants[tenant] = "cell-shared"
		t.Keys[gateway.HashKey(key)] = tenant
	}
	return t
}

// planFallback is the flag-built rates a router would start from in these tests: a key scope too
// wide to ever bind, so the tenant scope is what the cases below observe, and a tenant scope set
// apart from every contract number (7/14 other, 9/18 orders), so a fallback charge cannot be
// mistaken for a plan's.
func planFallback() ratelimit.ClassRates {
	wide := ratelimit.Rate{PerSecond: 100000, Burst: 1000000}
	return ratelimit.ClassRates{
		Orders: ratelimit.Rates{Key: wide, Tenant: ratelimit.Rate{PerSecond: 9, Burst: 18}},
		Other:  ratelimit.Rates{Key: wide, Tenant: ratelimit.Rate{PerSecond: 7, Burst: 14}},
	}
}

// planHandler is a router over planTable with the contract's plans on planFallback, its clock
// pinned so that no refill happens between the requests a test counts.
func planHandler(t *testing.T, cellURL string, fallback ratelimit.ClassRates) *Handler {
	t.Helper()
	holder := NewHolder()
	if err := holder.Set(planTable(cellURL)); err != nil {
		t.Fatalf("Set: %v", err)
	}
	fixed := time.Now()
	return &Handler{
		Holder:  holder,
		Proxies: NewProxies(nil),
		Limiter: ratelimit.NewWithPlans(fallback, ratelimit.ContractPlanRates()),
		Now:     func() time.Time { return fixed },
	}
}

// TestRouterChargesThePlansRate is CLO-180's table, through the router: a sandbox key is refused
// at its 41st non-order request and its 101st order (two seconds of 20 and 50), a Basic key at its
// 201st and 501st, a Pro key at its 2,001st other request and its 10,001st order. A tenant with no
// plan is charged as Basic, and so is one whose plan string nobody recognises.
//
// CLO-207 changed that last row. An unknown plan used to fall through to the operator's flag
// placeholder, which meant a plan string the router did not know silently metered a paying tenant
// at a number nobody chose, and it disagreed with the cell, whose scheduler already treated an
// unknown plan as the paid default. Table.TenantPlan now folds anything it does not recognise to
// PlanBasic, so both layers land on the same row. The two legacy rows below are the other half of
// that change: a table published before the rename still says "production" and "dedicated", and
// those tenants must meter exactly as Basic and Pro.
// Every response describes the tenant bucket as the binding one, Clobber-RateLimit-Scope included.
func TestRouterChargesThePlansRate(t *testing.T) {
	cell := newEchoCell(t)
	defer cell.Close()

	cases := []struct {
		name    string
		tenant  engine.TenantID
		method  string
		path    string
		allowed int
	}{
		{"sandbox other", "env_sandbox", http.MethodGet, "/v1/markets", 40},
		{"sandbox orders", "env_sandbox", http.MethodPost, "/v1/orders", 100},
		{"production other", "env_production", http.MethodGet, "/v1/markets", 200},
		{"production orders", "env_production", http.MethodPost, "/v1/orders", 500},
		{"dedicated other", "env_dedicated", http.MethodGet, "/v1/markets", 2000},
		{"dedicated orders", "env_dedicated", http.MethodPost, "/v1/orders", 10000},
		{"no plan other, as basic", "env_noplan", http.MethodGet, "/v1/markets", 200},
		{"no plan orders, as basic", "env_noplan", http.MethodPost, "/v1/orders", 500},
		{"unknown plan other, as basic", "env_odd", http.MethodGet, "/v1/markets", 200},
		{"unknown plan orders, as basic", "env_odd", http.MethodPost, "/v1/orders", 500},
		{"legacy production other, as basic", "env_oldbasic", http.MethodGet, "/v1/markets", 200},
		{"legacy production orders, as basic", "env_oldbasic", http.MethodPost, "/v1/orders", 500},
		{"legacy dedicated other, as pro", "env_oldpro", http.MethodGet, "/v1/markets", 2000},
		{"legacy dedicated orders, as pro", "env_oldpro", http.MethodPost, "/v1/orders", 10000},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			rt := planHandler(t, cell.URL, planFallback())
			auth := "Bearer " + planKeys[c.tenant]
			for n := 1; n <= c.allowed; n++ {
				resp := doMethod(t, rt, c.method, c.path, "", auth)
				if resp.StatusCode == http.StatusTooManyRequests {
					t.Fatalf("request %d refused inside a burst of %d", n, c.allowed)
				}
				if got := resp.Header.Get(ratelimit.HeaderLimit); got != strconv.Itoa(c.allowed) {
					t.Fatalf("request %d: Limit %q, want %d", n, got, c.allowed)
				}
				if got := resp.Header.Get(ratelimit.HeaderScope); got != "tenant" {
					t.Fatalf("request %d: Scope %q, want tenant", n, got)
				}
			}
			resp := doMethod(t, rt, c.method, c.path, "", auth)
			if resp.StatusCode != http.StatusTooManyRequests {
				t.Fatalf("request %d: status %d, want 429 past a burst of %d", c.allowed+1, resp.StatusCode, c.allowed)
			}
			if got := resp.Header.Get(ratelimit.HeaderLimit); got != strconv.Itoa(c.allowed) {
				t.Fatalf("refusal: Limit %q, want %d", got, c.allowed)
			}
			if got := resp.Header.Get(ratelimit.HeaderRemaining); got != "0" {
				t.Fatalf("refusal: Remaining %q, want 0", got)
			}
			if got := resp.Header.Get(ratelimit.HeaderScope); got != "tenant" {
				t.Fatalf("refusal: Scope %q, want tenant", got)
			}
			if resp.Header.Get(ratelimit.HeaderRetryAfter) == "" {
				t.Fatal("refusal carries no Retry-After")
			}
			if body := decodeErr(t, resp); body.Error.Code != errors.CodeRateLimited {
				t.Fatalf("refusal code %q, want rate_limited", body.Error.Code)
			}
		})
	}
}

// TestRouterDedicatedOrdersAreUnmetered kept its name for the history it guards: until
// 2026-09-06 the dedicated orders row was unmetered. Now it is the Pro row, 5,000/s with a burst
// of 10,000, so three thousand orders at one instant are all allowed and the tenant bucket is
// what describes them. The second half is the contract's other promise: the key rate still
// contains a runaway key, whatever plan it belongs to.
func TestRouterDedicatedOrdersAreUnmetered(t *testing.T) {
	cell := newEchoCell(t)
	defer cell.Close()
	auth := "Bearer " + planKeys["env_dedicated"]

	rt := planHandler(t, cell.URL, planFallback())
	for n := 1; n <= 3000; n++ {
		resp := doMethod(t, rt, http.MethodPost, "/v1/orders", "", auth)
		if resp.StatusCode == http.StatusTooManyRequests {
			t.Fatalf("order %d refused inside the pro row's burst of 10,000", n)
		}
		if got := resp.Header.Get(ratelimit.HeaderScope); got != "tenant" {
			t.Fatalf("order %d: Scope %q, want tenant (the pro row's bucket binds before the wide key fallback)", n, got)
		}
		if got := resp.Header.Get(ratelimit.HeaderLimit); got != "10000" {
			t.Fatalf("order %d: Limit %q, want the pro row's 10000", n, got)
		}
	}

	// The key scope keeps the flag rate: with -rate-limit-orders at 1/5, the dedicated key's
	// sixth order is refused by its own bucket, scope key, while the tenant has no ceiling.
	contained := planFallback()
	contained.Orders.Key = ratelimit.Rate{PerSecond: 1, Burst: 5}
	rt = planHandler(t, cell.URL, contained)
	for n := 1; n <= 5; n++ {
		if resp := doMethod(t, rt, http.MethodPost, "/v1/orders", "", auth); resp.StatusCode == http.StatusTooManyRequests {
			t.Fatalf("order %d refused inside the key's burst of 5", n)
		}
	}
	resp := doMethod(t, rt, http.MethodPost, "/v1/orders", "", auth)
	if resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("sixth order: status %d, want 429 from the key bucket", resp.StatusCode)
	}
	if got := resp.Header.Get(ratelimit.HeaderScope); got != "key" {
		t.Fatalf("sixth order: Scope %q, want key", got)
	}
	if got := resp.Header.Get(ratelimit.HeaderLimit); got != "5" {
		t.Fatalf("sixth order: Limit %q, want the key bucket's 5", got)
	}
}

// TestRouterSandboxBookReadReadsLimit40 is the card's deploy check, as a test: a book read on a
// sandbox-plan tenant reads Clobber-RateLimit-Limit: 40 with scope tenant, where the flat flag
// rate read 200.
func TestRouterSandboxBookReadReadsLimit40(t *testing.T) {
	cell := newEchoCell(t)
	defer cell.Close()
	// The real flag defaults, not the test fallback: this is what a router on a box starts from.
	defaults := ratelimit.RatesFromFlags(
		ratelimit.ScopeRatesFromFlags(ratelimit.DefaultOrdersRatePerSecond, ratelimit.DefaultOrdersRateBurst,
			ratelimit.Inherit, ratelimit.Inherit, 0, ratelimit.Inherit),
		ratelimit.ScopeRatesFromFlags(ratelimit.DefaultRatePerSecond, ratelimit.DefaultRateBurst,
			ratelimit.Inherit, ratelimit.Inherit, 0, ratelimit.Inherit))
	rt := planHandler(t, cell.URL, defaults)

	resp := doGet(t, rt, "/v1/markets/GEMS-PLAY/book", "", "Bearer "+planKeys["env_sandbox"])
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("book read: status %d, want 200", resp.StatusCode)
	}
	if got := resp.Header.Get(ratelimit.HeaderLimit); got != "40" {
		t.Fatalf("Clobber-RateLimit-Limit %q, want 40 (two seconds of the sandbox plan's 20)", got)
	}
	if got := resp.Header.Get(ratelimit.HeaderRemaining); got != "39" {
		t.Fatalf("Clobber-RateLimit-Remaining %q, want 39", got)
	}
	if got := resp.Header.Get(ratelimit.HeaderScope); got != "tenant" {
		t.Fatalf("Clobber-RateLimit-Scope %q, want tenant", got)
	}
}

// TestAssemblyPutsTheContractPlansOnTheLimiter: router.New is where the contract's table goes on
// the limiter cmd/clobber-router built from flags, so a router assembled the way the binary
// assembles it charges a sandbox tenant's tenant scope 40 and a plan-less tenant's as production,
// not the flag's number; the flag rate stays on the key, and still binds first when it is the
// narrower of the two.
func TestAssemblyPutsTheContractPlansOnTheLimiter(t *testing.T) {
	cell := newEchoCell(t)
	defer cell.Close()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("GenerateKey: %v", err)
	}
	signed, err := routing.Sign(priv, planTable(cell.URL))
	if err != nil {
		t.Fatalf("Sign: %v", err)
	}
	assemble := func(limiter *ratelimit.Limiter) http.Handler {
		t.Helper()
		a, err := New(context.Background(), Config{Pubkey: pub, StaticTable: signed, Limiter: limiter})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		return a.Handler
	}

	// A wide key scope, so the tenant scope is what the headers describe.
	wideKey := assemble(ratelimit.New(planFallback()))
	resp := doGet(t, wideKey, "/v1/markets", "", "Bearer "+planKeys["env_sandbox"])
	if got := resp.Header.Get(ratelimit.HeaderLimit); got != "40" {
		t.Fatalf("sandbox through the assembly: Limit %q, want the plan's 40, not the flag's 14", got)
	}
	if got := resp.Header.Get(ratelimit.HeaderScope); got != "tenant" {
		t.Fatalf("sandbox through the assembly: Scope %q, want tenant", got)
	}
	resp = doGet(t, wideKey, "/v1/markets", "", "Bearer "+planKeys["env_noplan"])
	if got := resp.Header.Get(ratelimit.HeaderLimit); got != "200" {
		t.Fatalf("no plan through the assembly: Limit %q, want production's 200, not the flag's 14", got)
	}
	if got := resp.Header.Get(ratelimit.HeaderScope); got != "tenant" {
		t.Fatalf("no plan through the assembly: Scope %q, want tenant", got)
	}

	// The flag rate on the key: narrower than the sandbox plan's 40, so it is what binds, which
	// is the contract's "a single key is still metered on its own".
	narrowKey := assemble(ratelimit.New(ratelimit.SameKeyAndTenant(1, 5)))
	resp = doGet(t, narrowKey, "/v1/markets", "", "Bearer "+planKeys["env_sandbox"])
	if got := resp.Header.Get(ratelimit.HeaderLimit); got != "5" {
		t.Fatalf("sandbox behind a narrow key: Limit %q, want the flag key bucket's 5", got)
	}
	if got := resp.Header.Get(ratelimit.HeaderScope); got != "key" {
		t.Fatalf("sandbox behind a narrow key: Scope %q, want key", got)
	}

	// And a nil Limiter stays nil through the assembly: no headers at all.
	off, err := New(context.Background(), Config{Pubkey: pub, StaticTable: signed})
	if err != nil {
		t.Fatalf("New (limiter off): %v", err)
	}
	resp = doGet(t, off.Handler, "/v1/markets", "", "Bearer "+planKeys["env_sandbox"])
	if resp.StatusCode != http.StatusOK || resp.Header.Get(ratelimit.HeaderLimit) != "" {
		t.Fatalf("limiter off: status %d Limit %q, want 200 and no header", resp.StatusCode, resp.Header.Get(ratelimit.HeaderLimit))
	}
}
