package router

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/clobberhq/clobber/controlplane/routing"
	"github.com/clobberhq/clobber/engine"
	"github.com/clobberhq/clobber/errors"
	"github.com/clobberhq/clobber/gateway"
)

// echoBody is what the httptest cell reports about a request it received: enough for a test to
// assert the router forwarded the right path and injected a request id, without the cell needing
// any real auth or matching logic of its own.
type echoBody struct {
	Path             string `json:"path"`
	Authorization    string `json:"authorization"`
	ClobberRequestID string `json:"clobber_request_id"`
	ClobberPlan      string `json:"clobber_plan"`
}

// newEchoCell starts an httptest cell that reports what it received.
func newEchoCell(t *testing.T) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(echoBody{
			Path:             r.URL.Path,
			Authorization:    r.Header.Get("Authorization"),
			ClobberRequestID: r.Header.Get("Clobber-Request-Id"),
			ClobberPlan:      r.Header.Get(gateway.PlanHeader),
		})
	}))
}

// buildTable assembles a routing.Table with one shared cell (at cellURL) holding tenant "env_a"
// (reachable by a ck_ key and by a pk_ publishable key) and a Dedicated cell (at dedicatedURL)
// holding tenant "env_dedicated". tenantNoCell has no cell at all; tenantMigratingAway is pinned
// to the shared cell but mid-migration with no target chosen.
func buildTable(cellURL, dedicatedURL string) (Table routing.Table, ckKey string) {
	ckKey = "ck_test_abcdefghijklmnopqrstuvwxyz0123456789ABCD"
	keyHash := gateway.HashKey(ckKey)

	t := routing.Table{
		Version: 1,
		Cells: []routing.Cell{
			{ID: "cell-shared", Region: "us-east", Kind: routing.CellShared, RouterURL: cellURL},
			{ID: "cell-dedicated", Region: "us-east", Kind: routing.CellDedicated, RouterURL: dedicatedURL},
		},
		Tenants: map[engine.TenantID]routing.CellID{
			"env_a":         "cell-shared",
			"env_dedicated": "cell-dedicated",
			"env_migrating": "cell-shared",
		},
		Keys: map[[32]byte]engine.TenantID{
			keyHash: "env_a",
		},
		PublishableKeys: map[string]engine.TenantID{
			"pk_test_abc123": "env_a",
		},
		Migrating: map[engine.TenantID]routing.Migration{
			"env_migrating": {From: "cell-shared", To: ""},
		},
	}
	return t, ckKey
}

func doGet(t *testing.T, handler http.Handler, path, host, auth string) *http.Response {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, path, nil)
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

func decodeEcho(t *testing.T, resp *http.Response) echoBody {
	t.Helper()
	defer resp.Body.Close()
	var body echoBody
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		t.Fatalf("decoding echo body: %v", err)
	}
	return body
}

func decodeErr(t *testing.T, resp *http.Response) errorBody {
	t.Helper()
	defer resp.Body.Close()
	var body errorBody
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		t.Fatalf("decoding error body: %v", err)
	}
	return body
}

func TestValidCKKeyRoutesAndInjectsRequestID(t *testing.T) {
	cell := newEchoCell(t)
	defer cell.Close()
	table, ckKey := buildTable(cell.URL, "http://unused")

	h := NewHolder()
	if err := h.Set(table); err != nil {
		t.Fatalf("Set: %v", err)
	}
	handler := &Handler{Holder: h, Proxies: NewProxies(nil)}

	resp := doGet(t, handler, "/v1/markets", "", "Bearer "+ckKey)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	echo := decodeEcho(t, resp)
	if echo.Path != "/v1/markets" {
		t.Errorf("path = %q, want /v1/markets", echo.Path)
	}
	if echo.Authorization != "Bearer "+ckKey {
		t.Errorf("authorization = %q, want the client's bearer token forwarded untouched", echo.Authorization)
	}
	if echo.ClobberRequestID == "" {
		t.Error("Clobber-Request-Id was not injected on the request the cell received")
	}
}

func TestClientRequestIDForwardedUntouched(t *testing.T) {
	cell := newEchoCell(t)
	defer cell.Close()
	table, ckKey := buildTable(cell.URL, "http://unused")

	h := NewHolder()
	if err := h.Set(table); err != nil {
		t.Fatalf("Set: %v", err)
	}
	handler := &Handler{Holder: h, Proxies: NewProxies(nil)}

	req := httptest.NewRequest(http.MethodGet, "/v1/markets", nil)
	req.Header.Set("Authorization", "Bearer "+ckKey)
	req.Header.Set("Clobber-Request-Id", "req_client_supplied")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	echo := decodeEcho(t, rec.Result())
	if echo.ClobberRequestID != "req_client_supplied" {
		t.Errorf("Clobber-Request-Id = %q, want the client's own id forwarded untouched", echo.ClobberRequestID)
	}
}

// TestProxiedRequestCarriesTheTenantsPlan is CLO-182's transport: every request the router
// proxies reaches the cell with Clobber-Plan (gateway.PlanHeader) set to the plan the routing
// table names for the tenant, production when it names none, and a client that sends its own
// Clobber-Plan has it overwritten, never forwarded. It is the same Holder.PlanForTenant answer
// the router's own edge buckets are charged from, so the cell's ingress budget and the router's
// 429 cannot disagree about the plan.
func TestProxiedRequestCarriesTheTenantsPlan(t *testing.T) {
	cell := newEchoCell(t)
	defer cell.Close()
	table, ckKey := buildTable(cell.URL, "http://unused")

	t.Run("plan from the table", func(t *testing.T) {
		withPlan := table
		withPlan.Plans = map[engine.TenantID]string{"env_a": routing.PlanSandbox}
		h := NewHolder()
		if err := h.Set(withPlan); err != nil {
			t.Fatalf("Set: %v", err)
		}
		handler := &Handler{Holder: h, Proxies: NewProxies(nil)}

		req := httptest.NewRequest(http.MethodGet, "/v1/markets", nil)
		req.Header.Set("Authorization", "Bearer "+ckKey)
		req.Header.Set(gateway.PlanHeader, routing.PlanPro) // the client's word, to be ignored
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		echo := decodeEcho(t, rec.Result())
		if echo.ClobberPlan != routing.PlanSandbox {
			t.Errorf("%s = %q at the cell, want the table's %q (a client-supplied value must be overwritten)",
				gateway.PlanHeader, echo.ClobberPlan, routing.PlanSandbox)
		}
	})

	t.Run("no plan in the table is production", func(t *testing.T) {
		h := NewHolder()
		if err := h.Set(table); err != nil {
			t.Fatalf("Set: %v", err)
		}
		handler := &Handler{Holder: h, Proxies: NewProxies(nil)}
		echo := decodeEcho(t, doGet(t, handler, "/v1/markets", "", "Bearer "+ckKey))
		if echo.ClobberPlan != routing.PlanBasic {
			t.Errorf("%s = %q for a tenant the table names no plan for, want %q",
				gateway.PlanHeader, echo.ClobberPlan, routing.PlanBasic)
		}
	})
}

func TestUnknownKeyIsUnauthorizedInCatalogShape(t *testing.T) {
	cell := newEchoCell(t)
	defer cell.Close()
	table, _ := buildTable(cell.URL, "http://unused")

	h := NewHolder()
	if err := h.Set(table); err != nil {
		t.Fatalf("Set: %v", err)
	}
	handler := &Handler{Holder: h, Proxies: NewProxies(nil)}

	resp := doGet(t, handler, "/v1/markets", "", "Bearer ck_test_doesnotexist000000000000000000")
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401", resp.StatusCode)
	}
	body := decodeErr(t, resp)
	if body.Error.Code != errors.CodeInvalidAPIKey {
		t.Errorf("code = %q, want %q", body.Error.Code, errors.CodeInvalidAPIKey)
	}
	if body.Error.RequestID == "" {
		t.Error("error body carries no request_id")
	}
}

func TestMissingAuthorizationIsUnauthorized(t *testing.T) {
	cell := newEchoCell(t)
	defer cell.Close()
	table, _ := buildTable(cell.URL, "http://unused")

	h := NewHolder()
	if err := h.Set(table); err != nil {
		t.Fatalf("Set: %v", err)
	}
	handler := &Handler{Holder: h, Proxies: NewProxies(nil)}

	resp := doGet(t, handler, "/v1/markets", "", "")
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401", resp.StatusCode)
	}
}

// W9-C5: an unrecognized ck_/pk_ credential is sent to the configured fallback cell instead of
// being refused, so a router can front a cell whose keys predate the control plane.
func TestUnknownKeyWithFallbackCellRoutesToIt(t *testing.T) {
	cell := newEchoCell(t)
	defer cell.Close()
	fallback := newEchoCell(t)
	defer fallback.Close()
	table, _ := buildTable(cell.URL, "http://unused")
	table.Cells = append(table.Cells, routing.Cell{
		ID: "cell-fallback", Region: "us-east", Kind: routing.CellShared, RouterURL: fallback.URL,
	})

	h := NewHolder()
	if err := h.Set(table); err != nil {
		t.Fatalf("Set: %v", err)
	}
	handler := &Handler{Holder: h, Proxies: NewProxies(nil), FallbackCellID: "cell-fallback"}

	resp := doGet(t, handler, "/v1/markets", "", "Bearer ck_test_doesnotexist000000000000000000")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200 (proxied to the fallback cell)", resp.StatusCode)
	}
	echo := decodeEcho(t, resp)
	if echo.Path != "/v1/markets" {
		t.Errorf("path = %q, want /v1/markets", echo.Path)
	}
}

// A request with no credential at all must never fall back: the fallback only ever covers a
// credential the table failed to resolve, not the ordinary unauthenticated case.
func TestMissingAuthorizationIgnoresFallback(t *testing.T) {
	cell := newEchoCell(t)
	defer cell.Close()
	fallback := newEchoCell(t)
	defer fallback.Close()
	table, _ := buildTable(cell.URL, "http://unused")
	table.Cells = append(table.Cells, routing.Cell{
		ID: "cell-fallback", Region: "us-east", Kind: routing.CellShared, RouterURL: fallback.URL,
	})

	h := NewHolder()
	if err := h.Set(table); err != nil {
		t.Fatalf("Set: %v", err)
	}
	handler := &Handler{Holder: h, Proxies: NewProxies(nil), FallbackCellID: "cell-fallback"}

	resp := doGet(t, handler, "/v1/markets", "", "")
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401 (no credential at all must never fall back)", resp.StatusCode)
	}
}

// A -fallback-cell id that is not (or no longer) in the current table behaves exactly as if the
// flag were unset: 401, not a panic or a 5xx.
func TestFallbackCellNotInTableIsUnauthorized(t *testing.T) {
	cell := newEchoCell(t)
	defer cell.Close()
	table, _ := buildTable(cell.URL, "http://unused")

	h := NewHolder()
	if err := h.Set(table); err != nil {
		t.Fatalf("Set: %v", err)
	}
	handler := &Handler{Holder: h, Proxies: NewProxies(nil), FallbackCellID: "cell-does-not-exist"}

	resp := doGet(t, handler, "/v1/markets", "", "Bearer ck_test_doesnotexist000000000000000000")
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401 (fallback cell not in the table)", resp.StatusCode)
	}
}

func TestPublishableKeyRoutes(t *testing.T) {
	cell := newEchoCell(t)
	defer cell.Close()
	table, _ := buildTable(cell.URL, "http://unused")

	h := NewHolder()
	if err := h.Set(table); err != nil {
		t.Fatalf("Set: %v", err)
	}
	handler := &Handler{Holder: h, Proxies: NewProxies(nil)}

	resp := doGet(t, handler, "/v1/markets/foo", "", "Bearer pk_test_abc123")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	echo := decodeEcho(t, resp)
	if echo.Path != "/v1/markets/foo" {
		t.Errorf("path = %q, want /v1/markets/foo", echo.Path)
	}
}

func TestDedicatedHostnameRoutes(t *testing.T) {
	sharedCell := newEchoCell(t)
	defer sharedCell.Close()
	dedicatedCell := newEchoCell(t)
	defer dedicatedCell.Close()
	table, _ := buildTable(sharedCell.URL, dedicatedCell.URL)

	h := NewHolder()
	if err := h.Set(table); err != nil {
		t.Fatalf("Set: %v", err)
	}
	handler := &Handler{Holder: h, Proxies: NewProxies(nil), DedicatedHostSuffix: ".clobberhq.com"}

	resp := doGet(t, handler, "/v1/markets", "env_dedicated.clobberhq.com", "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
}

func TestUnrecognizedHostWithoutBearerIsUnauthorized(t *testing.T) {
	cell := newEchoCell(t)
	defer cell.Close()
	table, _ := buildTable(cell.URL, "http://unused")

	h := NewHolder()
	if err := h.Set(table); err != nil {
		t.Fatalf("Set: %v", err)
	}
	handler := &Handler{Holder: h, Proxies: NewProxies(nil), DedicatedHostSuffix: ".clobberhq.com"}

	resp := doGet(t, handler, "/v1/markets", "not-a-clobber-host.example.com", "")
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401", resp.StatusCode)
	}
}

func TestTenantWithoutCellIsUnavailable(t *testing.T) {
	cell := newEchoCell(t)
	defer cell.Close()
	table, _ := buildTable(cell.URL, "http://unused")
	keyHash := gateway.HashKey("ck_test_notplaced0000000000000000000000000")
	table.Keys[keyHash] = "env_no_cell"
	// env_no_cell is deliberately absent from Tenants: no placement.

	h := NewHolder()
	if err := h.Set(table); err != nil {
		t.Fatalf("Set: %v", err)
	}
	handler := &Handler{Holder: h, Proxies: NewProxies(nil)}

	resp := doGet(t, handler, "/v1/markets", "", "Bearer ck_test_notplaced0000000000000000000000000")
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503", resp.StatusCode)
	}
	body := decodeErr(t, resp)
	if body.Error.Code != errors.CodeCellUnavailable {
		t.Errorf("code = %q, want %q", body.Error.Code, errors.CodeCellUnavailable)
	}
}

func TestMigratingAwayWithNoTargetIsUnavailable(t *testing.T) {
	cell := newEchoCell(t)
	defer cell.Close()
	table, _ := buildTable(cell.URL, "http://unused")
	keyHash := gateway.HashKey("ck_test_migrating0000000000000000000000000")
	table.Keys[keyHash] = "env_migrating"

	h := NewHolder()
	if err := h.Set(table); err != nil {
		t.Fatalf("Set: %v", err)
	}
	handler := &Handler{Holder: h, Proxies: NewProxies(nil)}

	resp := doGet(t, handler, "/v1/markets", "", "Bearer ck_test_migrating0000000000000000000000000")
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503", resp.StatusCode)
	}
	body := decodeErr(t, resp)
	if body.Error.Code != errors.CodeCellUnavailable {
		t.Errorf("code = %q, want %q", body.Error.Code, errors.CodeCellUnavailable)
	}
}

func TestSetRefusesStaleTable(t *testing.T) {
	h := NewHolder()
	if err := h.Set(routing.Table{Version: 3}); err != nil {
		t.Fatalf("Set(3): %v", err)
	}
	if err := h.Set(routing.Table{Version: 3}); err == nil {
		t.Error("Set(3) again should be refused as stale (equal version)")
	}
	if err := h.Set(routing.Table{Version: 2}); err == nil {
		t.Error("Set(2) should be refused as stale (older version)")
	}
	if err := h.Set(routing.Table{Version: 4}); err != nil {
		t.Errorf("Set(4) should succeed: %v", err)
	}
	if v := h.Version(); v != 4 {
		t.Errorf("Version() = %d, want 4", v)
	}
}

func TestHealthzReportsVersionAndCellCount(t *testing.T) {
	// This exercises the same Holder surface cmd/clobber-router wires into /healthz; the binary
	// itself is covered by go build, not a subprocess test here.
	h := NewHolder()
	table, _ := buildTable("http://a", "http://b")
	if err := h.Set(table); err != nil {
		t.Fatalf("Set: %v", err)
	}
	if v := h.Version(); v != table.Version {
		t.Errorf("Version() = %d, want %d", v, table.Version)
	}
	if c := h.CellCount(); c != len(table.Cells) {
		t.Errorf("CellCount() = %d, want %d", c, len(table.Cells))
	}
}

func TestClientTLSAllEmptyIsPlainHTTP(t *testing.T) {
	cfg, err := ClientTLS("", "", "")
	if err != nil {
		t.Fatalf("ClientTLS with all flags empty: %v", err)
	}
	if cfg != nil {
		t.Error("ClientTLS with all flags empty should return a nil config (plain HTTP)")
	}
}

func TestClientTLSPartialIsError(t *testing.T) {
	if _, err := ClientTLS("cert.pem", "", ""); err == nil {
		t.Error("ClientTLS with only -client-cert set should error")
	}
}

// TestVerifyAndSetRoundTrip exercises Sign/Verify/Set together, the same path
// cmd/clobber-router's -static-table and startup fetch both go through.
func TestVerifyAndSetRoundTrip(t *testing.T) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	table := routing.Table{
		Version: 5,
		Cells:   []routing.Cell{{ID: "cell-shared", Region: "us-east", Kind: routing.CellShared, RouterURL: "http://x"}},
		Tenants: map[engine.TenantID]routing.CellID{"env_a": "cell-shared"},
	}
	signed, err := routing.Sign(priv, table)
	if err != nil {
		t.Fatalf("Sign: %v", err)
	}
	verified, err := routing.Verify(pub, signed)
	if err != nil {
		t.Fatalf("Verify: %v", err)
	}
	h := NewHolder()
	if err := h.Set(verified); err != nil {
		t.Fatalf("Set: %v", err)
	}
	if h.Version() != 5 {
		t.Errorf("Version() = %d, want 5", h.Version())
	}

	// A tampered signature must be refused before it ever reaches Set.
	tampered := signed
	tampered.Bytes = append([]byte{}, signed.Bytes...)
	tampered.Bytes[0] ^= 0xFF
	if _, err := routing.Verify(pub, tampered); err == nil {
		t.Error("Verify accepted a tampered table")
	}
}

// The shared hostnames live under the Dedicated suffix too (api-sandbox.clobberhq.com beside
// env_abc123.clobberhq.com). A label the table does not know is not a tenant: without a
// credential the answer is 401, never 503 (which is what the tunnel's first move onto the router
// produced on 2026-09-01), and with a credential the key decides the route, the host is noise.
func TestSharedHostnameUnderTheDedicatedSuffixIsNotATenant(t *testing.T) {
	cell := newEchoCell(t)
	defer cell.Close()
	table, ckKey := buildTable(cell.URL, "http://unused")
	h := NewHolder()
	if err := h.Set(table); err != nil {
		t.Fatalf("Set: %v", err)
	}
	handler := &Handler{Holder: h, Proxies: NewProxies(nil), DedicatedHostSuffix: ".clobberhq.com"}

	resp := doGet(t, handler, "/v1/markets", "api-sandbox.clobberhq.com", "")
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("no credential on the shared hostname: status = %d, want 401", resp.StatusCode)
	}
	if body := decodeErr(t, resp); body.Error.Code != errors.CodeInvalidAPIKey {
		t.Errorf("code = %q, want %q", body.Error.Code, errors.CodeInvalidAPIKey)
	}

	resp = doGet(t, handler, "/v1/markets", "api-sandbox.clobberhq.com", "Bearer "+ckKey)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("a real key on the shared hostname: status = %d, want 200", resp.StatusCode)
	}
	if echo := decodeEcho(t, resp); echo.Path != "/v1/markets" {
		t.Errorf("the cell saw %q, want /v1/markets", echo.Path)
	}
}
