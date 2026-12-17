package gateway

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/clobberhq/clobber/engine"
	"github.com/clobberhq/clobber/errors"
	"github.com/clobberhq/clobber/journal"
)

// adminFixture is the deployment shape under test: one cell behind two real HTTP listeners, the
// public surface and the admin surface, the way clobberd serves them.
type adminFixture struct {
	cell   *Gateway
	public *httptest.Server
	admin  *httptest.Server
	token  string
}

func newAdminFixture(t *testing.T) *adminFixture {
	t.Helper()
	cell, err := Open(t.TempDir())
	if err != nil {
		t.Fatalf("new cell: %v", err)
	}
	t.Cleanup(func() { cell.Close() })

	health := NewHealth(cell)
	s := NewServer(cell)
	RegisterV1(s, cell)
	s.HandleHealth(health.Handler())

	token := "op_" + NewKeyString(false)
	a, err := NewAdminServer(cell, token, health.Handler())
	if err != nil {
		t.Fatalf("new admin server: %v", err)
	}

	f := &adminFixture{
		cell:   cell,
		public: httptest.NewServer(s),
		admin:  httptest.NewServer(a),
		token:  token,
	}
	t.Cleanup(f.public.Close)
	t.Cleanup(f.admin.Close)
	return f
}

// httpDo sends one request over the wire and hands back status and body.
func httpDo(t *testing.T, method, url, bearer, body string) (int, http.Header, []byte) {
	t.Helper()
	var rd io.Reader
	if body != "" {
		rd = strings.NewReader(body)
	}
	req, err := http.NewRequest(method, url, rd)
	if err != nil {
		t.Fatalf("building %s %s: %v", method, url, err)
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, url, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("reading %s %s: %v", method, url, err)
	}
	return resp.StatusCode, resp.Header, raw
}

// keyJSON mirrors the admin surface's key material shape.
type keyJSON struct {
	ID     string `json:"id"`
	Secret string `json:"secret"`
	Role   string `json:"role"`
	Kind   string `json:"kind"`
}

type tenantRespJSON struct {
	Tenant string  `json:"tenant"`
	Key    keyJSON `json:"key"`
}

func errCodeOf(t *testing.T, raw []byte) (code string, reqID string) {
	t.Helper()
	var body struct {
		Error struct {
			Code      string `json:"code"`
			RequestID string `json:"request_id"`
		} `json:"error"`
	}
	if err := json.Unmarshal(raw, &body); err != nil {
		t.Fatalf("not the documented envelope: %v in %q", err, raw)
	}
	return body.Error.Code, body.Error.RequestID
}

func TestAdminServerRefusesToExistWithoutAToken(t *testing.T) {
	cell, err := Open(t.TempDir())
	if err != nil {
		t.Fatalf("new cell: %v", err)
	}
	defer cell.Close()
	if _, err := NewAdminServer(cell, "", NewHealth(cell).Handler()); err == nil {
		t.Fatal("an admin server without an operator token was constructed; it must be impossible")
	}
}

func TestAdminSurfaceRequiresTheOperatorToken(t *testing.T) {
	f := newAdminFixture(t)
	for name, bearer := range map[string]string{
		"missing token": "",
		"wrong token":   "op_" + NewKeyString(false),
	} {
		status, hdr, raw := httpDo(t, "POST", f.admin.URL+"/admin/v1/tenants", bearer, `{"id":"ten_x"}`)
		if status != http.StatusUnauthorized {
			t.Fatalf("%s: status %d, want 401: %s", name, status, raw)
		}
		code, reqID := errCodeOf(t, raw)
		if code != string(errors.CodeInvalidAPIKey) {
			t.Fatalf("%s: code %q, want invalid_api_key", name, code)
		}
		if reqID == "" || hdr.Get("Clobber-Request-Id") != reqID {
			t.Fatalf("%s: request id missing or mismatched: body %q header %q",
				name, reqID, hdr.Get("Clobber-Request-Id"))
		}
	}
}

// The slice's story end to end: a control plane creates a tenant, the minted key works on the
// public listener, a duplicate create is refused, an extra key is minted and then revoked, and
// the revoked key stops authenticating.
func TestAdminTenantAndKeyLifecycle(t *testing.T) {
	f := newAdminFixture(t)

	// Create the tenant; its first admin key comes back, secret shown once.
	status, _, raw := httpDo(t, "POST", f.admin.URL+"/admin/v1/tenants", f.token, `{"id":"ten_ops"}`)
	if status != http.StatusCreated {
		t.Fatalf("create tenant: %d %s", status, raw)
	}
	var created tenantRespJSON
	if err := json.Unmarshal(raw, &created); err != nil {
		t.Fatalf("decoding create response %q: %v", raw, err)
	}
	if created.Tenant != "ten_ops" || created.Key.Role != "admin" || created.Key.Kind != "test" {
		t.Fatalf("first key is not the tenant's admin test key: %+v", created)
	}
	if !strings.HasPrefix(created.Key.Secret, "ck_test_") {
		t.Fatalf("secret %q does not carry the documented prefix", created.Key.Secret)
	}

	// The minted secret authenticates on the public listener.
	if status, _, raw := httpDo(t, "GET", f.public.URL+"/v1/markets", created.Key.Secret, ""); status != http.StatusOK {
		t.Fatalf("minted admin key on the public listener: %d %s", status, raw)
	}

	// A duplicate tenant is a 409, not a second first key.
	status, _, raw = httpDo(t, "POST", f.admin.URL+"/admin/v1/tenants", f.token, `{"id":"ten_ops"}`)
	if status != http.StatusConflict {
		t.Fatalf("duplicate tenant: %d, want 409: %s", status, raw)
	}
	if code, _ := errCodeOf(t, raw); code != string(errors.CodeAlreadyExists) {
		t.Fatalf("duplicate tenant code %q, want already_exists", code)
	}

	// Mint a trading key, use it, revoke it, watch it stop working.
	status, _, raw = httpDo(t, "POST", f.admin.URL+"/admin/v1/tenants/ten_ops/keys", f.token,
		`{"role":"trading","kind":"test"}`)
	if status != http.StatusCreated {
		t.Fatalf("mint trading key: %d %s", status, raw)
	}
	var minted tenantRespJSON
	if err := json.Unmarshal(raw, &minted); err != nil {
		t.Fatalf("decoding mint response %q: %v", raw, err)
	}
	if minted.Key.Role != "trading" || minted.Key.Kind != "test" || minted.Key.ID == "" {
		t.Fatalf("minted key is not what was asked for: %+v", minted)
	}
	if status, _, raw := httpDo(t, "GET", f.public.URL+"/v1/markets", minted.Key.Secret, ""); status != http.StatusOK {
		t.Fatalf("minted trading key on the public listener: %d %s", status, raw)
	}

	status, _, raw = httpDo(t, "DELETE",
		f.admin.URL+"/admin/v1/tenants/ten_ops/keys/"+minted.Key.ID, f.token, "")
	if status != http.StatusOK {
		t.Fatalf("revoke: %d %s", status, raw)
	}
	status, _, raw = httpDo(t, "GET", f.public.URL+"/v1/markets", minted.Key.Secret, "")
	if status != http.StatusUnauthorized {
		t.Fatalf("revoked key still authenticates: %d %s", status, raw)
	}
	if code, _ := errCodeOf(t, raw); code != string(errors.CodeInvalidAPIKey) {
		t.Fatalf("revoked key code %q, want invalid_api_key", code)
	}

	// A second revoke finds nothing: the engine's reading, passed through verbatim.
	status, _, raw = httpDo(t, "DELETE",
		f.admin.URL+"/admin/v1/tenants/ten_ops/keys/"+minted.Key.ID, f.token, "")
	if status != http.StatusNotFound {
		t.Fatalf("second revoke: %d, want 404: %s", status, raw)
	}

	// The admin key survives all of it.
	if status, _, raw := httpDo(t, "GET", f.public.URL+"/v1/markets", created.Key.Secret, ""); status != http.StatusOK {
		t.Fatalf("admin key after sibling revoke: %d %s", status, raw)
	}
}

// keyRowJSON is one row of GET /admin/v1/tenants/{tenant}/keys.
type keyRowJSON struct {
	ID      string `json:"id"`
	Hash    string `json:"hash"`
	Role    string `json:"role"`
	Live    bool   `json:"live"`
	Revoked bool   `json:"revoked"`
}

// keysRespJSON is the wire shape of GET /admin/v1/tenants/{tenant}/keys.
type keysRespJSON struct {
	Tenant string       `json:"tenant"`
	Keys   []keyRowJSON `json:"keys"`
}

// W9-C5: the key view has to answer with ids, hashes, roles and live flags, never a secret, and
// it must keep a revoked key's row rather than dropping it, since a router still needs to know
// which tenant a revoked hash belonged to.
func TestAdminListKeysReflectsTheKeyView(t *testing.T) {
	f := newAdminFixture(t)

	status, _, raw := httpDo(t, "POST", f.admin.URL+"/admin/v1/tenants", f.token, `{"id":"ten_list"}`)
	if status != http.StatusCreated {
		t.Fatalf("create tenant: %d %s", status, raw)
	}
	var created tenantRespJSON
	if err := json.Unmarshal(raw, &created); err != nil {
		t.Fatalf("decoding create response %q: %v", raw, err)
	}

	status, _, raw = httpDo(t, "POST", f.admin.URL+"/admin/v1/tenants/ten_list/keys", f.token,
		`{"role":"trading","kind":"live"}`)
	if status != http.StatusCreated {
		t.Fatalf("mint trading key: %d %s", status, raw)
	}
	var minted tenantRespJSON
	if err := json.Unmarshal(raw, &minted); err != nil {
		t.Fatalf("decoding mint response %q: %v", raw, err)
	}
	status, _, raw = httpDo(t, "DELETE",
		f.admin.URL+"/admin/v1/tenants/ten_list/keys/"+minted.Key.ID, f.token, "")
	if status != http.StatusOK {
		t.Fatalf("revoke: %d %s", status, raw)
	}

	status, _, raw = httpDo(t, "GET", f.admin.URL+"/admin/v1/tenants/ten_list/keys", f.token, "")
	if status != http.StatusOK {
		t.Fatalf("list keys: %d %s", status, raw)
	}
	var list keysRespJSON
	if err := json.Unmarshal(raw, &list); err != nil {
		t.Fatalf("decoding list response %q: %v", raw, err)
	}
	if list.Tenant != "ten_list" {
		t.Fatalf("tenant = %q, want ten_list", list.Tenant)
	}
	if len(list.Keys) != 2 {
		t.Fatalf("keys = %d, want 2 (the admin key and the revoked trading key): %+v", len(list.Keys), list.Keys)
	}
	byID := map[string]keyRowJSON{}
	for _, k := range list.Keys {
		byID[k.ID] = k
		if strings.Contains(k.Hash, "ck_") || len(k.Hash) != 64 {
			t.Fatalf("row for %s does not look like a bare sha256 hex hash: %q", k.ID, k.Hash)
		}
	}
	admin, ok := byID[created.Key.ID]
	if !ok || admin.Role != "admin" || admin.Live || admin.Revoked {
		t.Fatalf("admin key row wrong: %+v (ok=%v)", admin, ok)
	}
	adminHash := HashKey(created.Key.Secret)
	if wantHash := hex.EncodeToString(adminHash[:]); admin.Hash != wantHash {
		t.Fatalf("admin key hash = %q, want %q", admin.Hash, wantHash)
	}
	trading, ok := byID[minted.Key.ID]
	if !ok || trading.Role != "trading" || !trading.Live || !trading.Revoked {
		t.Fatalf("revoked trading key row wrong: %+v (ok=%v)", trading, ok)
	}
}

func TestAdminMintValidatesRoleAndKind(t *testing.T) {
	f := newAdminFixture(t)
	if status, _, raw := httpDo(t, "POST", f.admin.URL+"/admin/v1/tenants", f.token, `{"id":"ten_v"}`); status != http.StatusCreated {
		t.Fatalf("create tenant: %d %s", status, raw)
	}
	for name, body := range map[string]string{
		"missing role": `{}`,
		"unknown role": `{"role":"root"}`,
		"unknown kind": `{"role":"trading","kind":"prod"}`,
	} {
		status, _, raw := httpDo(t, "POST", f.admin.URL+"/admin/v1/tenants/ten_v/keys", f.token, body)
		if status != http.StatusBadRequest {
			t.Fatalf("%s: status %d, want 400: %s", name, status, raw)
		}
		if code, _ := errCodeOf(t, raw); code != string(errors.CodeInvalidRequest) {
			t.Fatalf("%s: code %q, want invalid_request", name, code)
		}
	}
}

// healthzJSON is the documented health shape, both listeners.
type healthzJSON struct {
	Status  string `json:"status"`
	Engine  bool   `json:"engine"`
	Journal bool   `json:"journal"`
	UptimeS *int64 `json:"uptime_s"`
}

func TestHealthzAnswersOnBothListenersWithoutAuth(t *testing.T) {
	f := newAdminFixture(t)
	for name, base := range map[string]string{"public": f.public.URL, "admin": f.admin.URL} {
		status, _, raw := httpDo(t, "GET", base+"/healthz", "", "")
		if status != http.StatusOK {
			t.Fatalf("%s healthz: %d %s", name, status, raw)
		}
		var h healthzJSON
		if err := json.Unmarshal(raw, &h); err != nil {
			t.Fatalf("%s healthz body %q: %v", name, raw, err)
		}
		if h.Status != "ok" || !h.Engine || !h.Journal || h.UptimeS == nil {
			t.Fatalf("%s healthz: want ok/true/true with uptime, got %s", name, raw)
		}
	}
}

func TestHealthzReportsAClosedCell(t *testing.T) {
	f := newAdminFixture(t)
	if err := f.cell.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	status, _, raw := httpDo(t, "GET", f.public.URL+"/healthz", "", "")
	if status != http.StatusServiceUnavailable {
		t.Fatalf("healthz on a closed cell: %d, want 503: %s", status, raw)
	}
	var h healthzJSON
	if err := json.Unmarshal(raw, &h); err != nil {
		t.Fatalf("healthz body %q: %v", raw, err)
	}
	if h.Status != "unavailable" || h.Journal {
		t.Fatalf("closed cell should read unavailable with journal false: %s", raw)
	}
}

// The reconciliation read: a cell enumerates its tenants with their caps, newest configuration
// included, and an empty cell answers an empty list rather than an error.
func TestAdminListsTenantsWithLimits(t *testing.T) {
	f := newAdminFixture(t)

	code, _, raw := httpDo(t, "GET", f.admin.URL+"/admin/v1/tenants", f.token, "")
	if code != http.StatusOK || !strings.Contains(string(raw), `"data":[]`) {
		t.Fatalf("empty cell: %d %s", code, raw)
	}

	for _, id := range []string{"ten_b", "ten_a"} {
		if code, _, raw := httpDo(t, "POST", f.admin.URL+"/admin/v1/tenants", f.token,
			`{"id":"`+id+`"}`); code != http.StatusCreated {
			t.Fatalf("create %s: %d %s", id, code, raw)
		}
	}
	if code, _, raw := httpDo(t, "PUT", f.admin.URL+"/admin/v1/tenants/ten_a/limits", f.token,
		`{"preset":"sandbox"}`); code != http.StatusOK {
		t.Fatalf("set limits: %d %s", code, raw)
	}

	code, _, raw = httpDo(t, "GET", f.admin.URL+"/admin/v1/tenants", f.token, "")
	if code != http.StatusOK {
		t.Fatalf("list: %d %s", code, raw)
	}
	var list struct {
		Data []struct {
			ID     string `json:"id"`
			Limits struct {
				MaxMarkets int `json:"max_markets"`
			} `json:"limits"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &list); err != nil {
		t.Fatalf("decode: %v %s", err, raw)
	}
	if len(list.Data) != 2 || list.Data[0].ID != "ten_a" || list.Data[1].ID != "ten_b" {
		t.Fatalf("tenants, sorted: %s", raw)
	}
	if list.Data[0].Limits.MaxMarkets != engine.LimitsSandbox.MaxMarkets ||
		list.Data[1].Limits.MaxMarkets != engine.LimitsBasic.MaxMarkets {
		t.Fatalf("limits per tenant (sandbox %d, the Basic default %d): %s",
			engine.LimitsSandbox.MaxMarkets, engine.LimitsBasic.MaxMarkets, raw)
	}

	// No token, no enumeration.
	if code, _, _ := httpDo(t, "GET", f.admin.URL+"/admin/v1/tenants", "", ""); code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated list: %d", code)
	}
}

// SetLimits over the admin surface is enforced by the engine on the very next command: a sandbox
// preset with 20 markets refuses the 21st with the catalog's limit_exceeded.
func TestAdminSetLimitsIsEnforced(t *testing.T) {
	f := newAdminFixture(t)
	code, _, raw := httpDo(t, "POST", f.admin.URL+"/admin/v1/tenants", f.token, `{"id":"ten_lim"}`)
	if code != http.StatusCreated {
		t.Fatalf("create: %d %s", code, raw)
	}
	var created struct {
		Key struct {
			Secret string `json:"secret"`
		} `json:"key"`
	}
	if err := json.Unmarshal(raw, &created); err != nil {
		t.Fatalf("decode: %v", err)
	}
	admin := created.Key.Secret

	if code, _, raw := httpDo(t, "PUT", f.admin.URL+"/admin/v1/tenants/ten_lim/limits", f.token,
		`{"max_markets":1,"max_accounts":10,"max_open_orders":10,"max_open_orders_per_market":10}`); code != http.StatusOK {
		t.Fatalf("explicit limits: %d %s", code, raw)
	}

	mkMarket := func(symbol string) (int, []byte) {
		req, _ := http.NewRequest("POST", f.public.URL+"/v1/markets", strings.NewReader(
			`{"symbol":"`+symbol+`","kind":"binary","tick_size":"0.01","settlement_currency":"USDC"}`))
		req.Header.Set("Authorization", "Bearer "+admin)
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("market %s: %v", symbol, err)
		}
		defer resp.Body.Close()
		raw, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, raw
	}
	if code, _, raw := httpDo(t, "POST", f.public.URL+"/v1/currencies", admin,
		`{"code":"USDC","scale":2}`); code != http.StatusCreated {
		t.Fatalf("configure currency: %d %s", code, raw)
	}

	if code, raw := mkMarket("ONE"); code != http.StatusCreated {
		t.Fatalf("first market: %d %s", code, raw)
	}
	code, raw = mkMarket("TWO")
	if code != http.StatusUnprocessableEntity || !strings.Contains(string(raw), "limit_exceeded") {
		t.Fatalf("second market should hit limit_exceeded: %d %s", code, raw)
	}

	// A preset and explicit caps together are refused.
	if code, _, raw := httpDo(t, "PUT", f.admin.URL+"/admin/v1/tenants/ten_lim/limits", f.token,
		`{"preset":"sandbox","max_markets":5}`); code != http.StatusBadRequest {
		t.Fatalf("preset plus explicit: %d %s", code, raw)
	}
}

// TestAdminLimitsPresetVocabulary is the compatibility half of CLO-207 at the admin API: the plan
// names became Sandbox / Basic / Pro on 2026-09-06, and the preset parameter goes on accepting the
// two names they replaced.
//
// The preset arrives from an operator typing it or from a runbook step, and both of those are read
// during an incident. A name that worked last week and 400s today is a second problem on top of
// whatever the operator was already fixing, so "production" and "dedicated" are accepted forever
// as aliases of "basic" and "pro". They are never emitted: the refusal message names the three
// current spellings first.
func TestAdminLimitsPresetVocabulary(t *testing.T) {
	f := newAdminFixture(t)
	if code, _, raw := httpDo(t, "POST", f.admin.URL+"/admin/v1/tenants", f.token, `{"id":"ten_pre"}`); code != http.StatusCreated {
		t.Fatalf("create: %d %s", code, raw)
	}
	limitsOf := func() engine.Limits {
		t.Helper()
		code, _, raw := httpDo(t, "GET", f.admin.URL+"/admin/v1/tenants", f.token, "")
		if code != http.StatusOK {
			t.Fatalf("list: %d %s", code, raw)
		}
		// engine.Limits carries no JSON tags; the admin surface's own wire shape does.
		var list struct {
			Data []struct {
				ID     string `json:"id"`
				Limits struct {
					MaxMarkets             int `json:"max_markets"`
					MaxAccounts            int `json:"max_accounts"`
					MaxOpenOrders          int `json:"max_open_orders"`
					MaxOpenOrdersPerMarket int `json:"max_open_orders_per_market"`
				} `json:"limits"`
			} `json:"data"`
		}
		if err := json.Unmarshal(raw, &list); err != nil {
			t.Fatalf("decode: %v %s", err, raw)
		}
		for _, d := range list.Data {
			if d.ID == "ten_pre" {
				return engine.Limits{
					MaxMarkets:             d.Limits.MaxMarkets,
					MaxAccounts:            d.Limits.MaxAccounts,
					MaxOpenOrders:          d.Limits.MaxOpenOrders,
					MaxOpenOrdersPerMarket: d.Limits.MaxOpenOrdersPerMarket,
				}
			}
		}
		t.Fatalf("ten_pre missing from %s", raw)
		return engine.Limits{}
	}

	for _, c := range []struct {
		preset string
		want   engine.Limits
	}{
		{"sandbox", engine.LimitsSandbox},
		{"basic", engine.LimitsBasic},
		{"pro", engine.LimitsPro},
		// The pre 2026-09-06 spellings resolve to the plans that replaced them.
		{"production", engine.LimitsBasic},
		{"dedicated", engine.LimitsPro},
	} {
		if code, _, raw := httpDo(t, "PUT", f.admin.URL+"/admin/v1/tenants/ten_pre/limits", f.token,
			`{"preset":"`+c.preset+`"}`); code != http.StatusOK {
			t.Fatalf("preset %q: %d %s", c.preset, code, raw)
		}
		if got := limitsOf(); got != c.want {
			t.Errorf("preset %q set %+v, want %+v", c.preset, got, c.want)
		}
	}

	// An unknown preset is still refused, and the message teaches the current vocabulary.
	code, _, raw := httpDo(t, "PUT", f.admin.URL+"/admin/v1/tenants/ten_pre/limits", f.token, `{"preset":"gold"}`)
	if code != http.StatusBadRequest {
		t.Fatalf("unknown preset: %d %s", code, raw)
	}
	for _, want := range []string{"sandbox", "basic", "pro"} {
		if !strings.Contains(string(raw), want) {
			t.Errorf("the refusal does not name %q: %s", want, raw)
		}
	}
	// Enterprise has no preset: no box is named for it and nothing is measured, so there is no
	// ceiling to resolve it to.
	if code, _, raw := httpDo(t, "PUT", f.admin.URL+"/admin/v1/tenants/ten_pre/limits", f.token,
		`{"preset":"enterprise"}`); code != http.StatusBadRequest {
		t.Fatalf("enterprise preset: %d %s", code, raw)
	}
}

// The publishable key mint: pk_ shape, its own route, and the feed is where it works; the REST
// surface refuses the shape by construction.
func TestAdminMintsPublishableKeys(t *testing.T) {
	f := newAdminFixture(t)
	if code, _, raw := httpDo(t, "POST", f.admin.URL+"/admin/v1/tenants", f.token,
		`{"id":"ten_pk"}`); code != http.StatusCreated {
		t.Fatalf("create: %d %s", code, raw)
	}
	code, _, raw := httpDo(t, "POST", f.admin.URL+"/admin/v1/tenants/ten_pk/publishable_keys",
		f.token, `{}`)
	if code != http.StatusCreated {
		t.Fatalf("mint pk: %d %s", code, raw)
	}
	var minted struct {
		Key struct {
			ID     string `json:"id"`
			Secret string `json:"secret"`
		} `json:"key"`
	}
	if err := json.Unmarshal(raw, &minted); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if !strings.HasPrefix(minted.Key.Secret, "pk_test_") {
		t.Fatalf("pk shape: %q", minted.Key.Secret)
	}
	if code, _, raw := httpDo(t, "POST", f.admin.URL+"/admin/v1/tenants/ten_pk/publishable_keys",
		f.token, `{"kind":"nope"}`); code != http.StatusBadRequest {
		t.Fatalf("bad kind: %d %s", code, raw)
	}
}

// The metrics surface: behind the operator token, the exposition format, the cell's counters.
func TestMetricsEndpoint(t *testing.T) {
	cell, err := Open(t.TempDir())
	if err != nil {
		t.Fatalf("cell: %v", err)
	}
	defer cell.Close()
	if _, err := cell.CreateTenant(context.Background(), "t_metrics"); err != nil {
		t.Fatalf("tenant: %v", err)
	}
	admin, err := NewAdminServer(cell, "op-token", NewHealth(cell).Handler())
	if err != nil {
		t.Fatalf("admin: %v", err)
	}

	// No token, no metrics.
	r := httptest.NewRequest("GET", "/metrics", nil)
	w := httptest.NewRecorder()
	admin.ServeHTTP(w, r)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated metrics: %d", w.Code)
	}

	r = httptest.NewRequest("GET", "/metrics", nil)
	r.Header.Set("Authorization", "Bearer op-token")
	w = httptest.NewRecorder()
	admin.ServeHTTP(w, r)
	if w.Code != http.StatusOK {
		t.Fatalf("metrics: %d %s", w.Code, w.Body.String())
	}
	out := w.Body.String()
	for _, want := range []string{
		"# TYPE clobber_commands_total counter",
		`clobber_commands_total{tenant="t_metrics",kind="create_api_key"}`,
		"# TYPE clobber_ack_seconds histogram",
		"clobber_ack_seconds_bucket{le=\"+Inf\"}",
		"# TYPE clobber_fsync_seconds histogram",
		"clobber_fsync_seconds_bucket{le=\"+Inf\"}",
		"# TYPE clobber_journal_seq gauge",
		// The cell's own tenant count (CLO-258): the number the fleet's ceiling is compared
		// against, and the one metric here with no label at all. This cell holds t_metrics
		// and nothing else.
		"# TYPE clobber_tenants gauge",
		"clobber_tenants 1",
		"# TYPE clobber_resting_orders gauge",
		"# TYPE clobber_idem_records gauge",
		"# TYPE clobber_idem_bytes gauge",
		"# TYPE clobber_retired_orders gauge",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("metrics output missing %q:\n%s", want, out)
		}
	}
}

// adminSubmit is the direct-to-cell seeding path the halt and resume tests use to stand up
// markets: it goes around HTTP because seeding a market is not itself under test.
func adminSubmit(t *testing.T, c *Gateway, tenant engine.TenantID, body engine.CommandBody) {
	t.Helper()
	if _, err := c.Submit(context.Background(), engine.Command{Tenant: tenant, Body: body}); err != nil {
		t.Fatalf("seeding %T for %s: %v", body, tenant, err)
	}
}

func adminOpenMarket(t *testing.T, c *Gateway, tenant engine.TenantID, id, symbol string) {
	t.Helper()
	adminSubmit(t, c, tenant, engine.CreateMarket{
		Market: engine.MarketID(id), Symbol: symbol, MarketKd: engine.MarketKindBinary,
		Status: engine.MarketStatusOpen, SettlementCurrency: "USDC",
		TickSize: 1, LotSize: 1, MinPrice: 0, MaxPrice: 100,
	})
}

func adminMarketStatus(t *testing.T, c *Gateway, tenant engine.TenantID, symbol string) (engine.MarketStatus, string) {
	t.Helper()
	var status engine.MarketStatus
	var reason string
	found := false
	if err := c.LocalCell().Read(func(st *engine.State) {
		m, ok := st.MarketBySymbol(tenant, symbol)
		if !ok {
			return
		}
		found = true
		status, reason = m.Status, m.HaltReason
	}); err != nil {
		t.Fatalf("read: %v", err)
	}
	if !found {
		t.Fatalf("no such market: %s/%s", tenant, symbol)
	}
	return status, reason
}

// TestAdminHaltResumeTenant covers the halt and resume verbs end to end: halting a tenant halts
// exactly its own open markets (a closed market is skipped, another tenant's market is never
// seen), and resume takes the halt's own list back to reopen exactly those markets and clear
// their halt reason.
func TestAdminHaltResumeTenant(t *testing.T) {
	f := newAdminFixture(t)
	const tenantA, tenantB = engine.TenantID("t_a"), engine.TenantID("t_b")
	if _, err := f.cell.CreateTenant(context.Background(), tenantA); err != nil {
		t.Fatalf("tenant a: %v", err)
	}
	if _, err := f.cell.CreateTenant(context.Background(), tenantB); err != nil {
		t.Fatalf("tenant b: %v", err)
	}

	adminOpenMarket(t, f.cell, tenantA, "mkt_a1", "ALPHA-ONE")
	adminOpenMarket(t, f.cell, tenantA, "mkt_a2", "ALPHA-TWO")
	adminOpenMarket(t, f.cell, tenantA, "mkt_a3", "ALPHA-THREE")
	closedStatus := engine.MarketStatusClosed
	adminSubmit(t, f.cell, tenantA, engine.UpdateMarket{Market: "mkt_a3", Status: &closedStatus})
	adminOpenMarket(t, f.cell, tenantB, "mkt_b1", "BETA-ONE")

	// Halt without a reason is refused.
	status, _, raw := httpDo(t, "POST", f.admin.URL+"/admin/v1/tenants/t_a/halt", f.token, `{"reason":""}`)
	if status != http.StatusBadRequest {
		t.Fatalf("empty reason: status %d, want 400: %s", status, raw)
	}
	if code, _ := errCodeOf(t, raw); code != string(errors.CodeInvalidRequest) {
		t.Fatalf("empty reason: code %q", code)
	}

	status, _, raw = httpDo(t, "POST", f.admin.URL+"/admin/v1/tenants/t_a/halt", f.token, `{"reason":"migrating"}`)
	if status != http.StatusOK {
		t.Fatalf("halt: status %d: %s", status, raw)
	}
	var haltResp struct {
		Halted []string `json:"halted"`
	}
	if err := json.Unmarshal(raw, &haltResp); err != nil {
		t.Fatalf("decoding halt response: %v", err)
	}
	if want := []string{"ALPHA-ONE", "ALPHA-TWO"}; !equalStrings(haltResp.Halted, want) {
		t.Fatalf("halted = %v, want %v (the closed market and the other tenant's market must be absent)",
			haltResp.Halted, want)
	}

	// The two halted markets carry the reason; the closed market and the other tenant's market
	// are untouched.
	for _, sym := range []string{"ALPHA-ONE", "ALPHA-TWO"} {
		st, reason := adminMarketStatus(t, f.cell, tenantA, sym)
		if st != engine.MarketStatusHalted || reason != "migrating" {
			t.Fatalf("%s: status %v reason %q, want halted/migrating", sym, st, reason)
		}
	}
	if st, _ := adminMarketStatus(t, f.cell, tenantA, "ALPHA-THREE"); st != engine.MarketStatusClosed {
		t.Fatalf("ALPHA-THREE: status %v, the closed market must not move", st)
	}
	if st, _ := adminMarketStatus(t, f.cell, tenantB, "BETA-ONE"); st != engine.MarketStatusOpen {
		t.Fatalf("BETA-ONE: status %v, another tenant's market must never be touched", st)
	}

	// Resume: hand back exactly the list halt returned, plus (adversarially) the other tenant's
	// symbol, which must be silently skipped rather than erroring or reopening anything on t_b.
	body := `{"markets":["ALPHA-ONE","ALPHA-TWO","BETA-ONE"]}`
	status, _, raw = httpDo(t, "POST", f.admin.URL+"/admin/v1/tenants/t_a/resume", f.token, body)
	if status != http.StatusOK {
		t.Fatalf("resume: status %d: %s", status, raw)
	}
	var resumeResp struct {
		Resumed []string `json:"resumed"`
	}
	if err := json.Unmarshal(raw, &resumeResp); err != nil {
		t.Fatalf("decoding resume response: %v", err)
	}
	if want := []string{"ALPHA-ONE", "ALPHA-TWO"}; !equalStrings(resumeResp.Resumed, want) {
		t.Fatalf("resumed = %v, want %v", resumeResp.Resumed, want)
	}
	for _, sym := range []string{"ALPHA-ONE", "ALPHA-TWO"} {
		st, reason := adminMarketStatus(t, f.cell, tenantA, sym)
		if st != engine.MarketStatusOpen || reason != "" {
			t.Fatalf("%s: status %v reason %q, want open with the halt reason cleared", sym, st, reason)
		}
	}
	// Untouched by the cross-tenant symbol in the resume request.
	if st, _ := adminMarketStatus(t, f.cell, tenantB, "BETA-ONE"); st != engine.MarketStatusOpen {
		t.Fatalf("BETA-ONE: status %v, resume on t_a must never move t_b's market", st)
	}
}

// TestAdminQuiesceReadsZeroWhenIdle checks the runbook's read step against an idle cell: nothing
// queued, applied_seq matches Cell.Applied, and both projection lag fields are null because no
// projection is wired.
func TestAdminQuiesceReadsZeroWhenIdle(t *testing.T) {
	f := newAdminFixture(t)
	const tenant = engine.TenantID("t_quiet")
	if _, err := f.cell.CreateTenant(context.Background(), tenant); err != nil {
		t.Fatalf("tenant: %v", err)
	}
	wantApplied, err := f.cell.Applied()
	if err != nil {
		t.Fatalf("applied: %v", err)
	}

	status, _, raw := httpDo(t, "GET", f.admin.URL+"/admin/v1/tenants/t_quiet/quiesce", f.token, "")
	if status != http.StatusOK {
		t.Fatalf("quiesce: status %d: %s", status, raw)
	}
	var resp struct {
		Queued               int      `json:"queued"`
		AppliedSeq           uint64   `json:"applied_seq"`
		ProjectionLagSeq     *uint64  `json:"projection_lag_seq"`
		ProjectionLagSeconds *float64 `json:"projection_lag_seconds"`
	}
	if err := json.Unmarshal(raw, &resp); err != nil {
		t.Fatalf("decoding quiesce response: %v", err)
	}
	if resp.Queued != 0 {
		t.Fatalf("queued = %d, want 0 on an idle cell", resp.Queued)
	}
	if resp.AppliedSeq != wantApplied {
		t.Fatalf("applied_seq = %d, want %d", resp.AppliedSeq, wantApplied)
	}
	if resp.ProjectionLagSeq != nil || resp.ProjectionLagSeconds != nil {
		t.Fatalf("projection lag = (%v, %v), want null/null with no projection wired",
			resp.ProjectionLagSeq, resp.ProjectionLagSeconds)
	}
}

// TestAdminHaltSurvivesRestart proves the halt rides the ordinary journaled command path: a
// restart replays the log and the market comes back halted with its reason, exactly as the
// docs promise for any other state change.
func TestAdminHaltSurvivesRestart(t *testing.T) {
	dir := t.TempDir()
	cell, err := Open(dir)
	if err != nil {
		t.Fatalf("new cell: %v", err)
	}
	const tenant = engine.TenantID("t_restart")
	if _, err := cell.CreateTenant(context.Background(), tenant); err != nil {
		t.Fatalf("tenant: %v", err)
	}
	adminOpenMarket(t, cell, tenant, "mkt_r1", "RESTART-ONE")

	token := "op_" + NewKeyString(false)
	admin, err := NewAdminServer(cell, token, NewHealth(cell).Handler())
	if err != nil {
		t.Fatalf("admin server: %v", err)
	}
	srv := httptest.NewServer(admin)
	status, _, raw := httpDo(t, "POST", srv.URL+"/admin/v1/tenants/t_restart/halt", token,
		`{"reason":"draining before the move"}`)
	srv.Close()
	if status != http.StatusOK {
		t.Fatalf("halt: status %d: %s", status, raw)
	}
	if err := cell.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	reopened, err := Open(dir)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer reopened.Close()
	st, reason := adminMarketStatus(t, reopened, tenant, "RESTART-ONE")
	if st != engine.MarketStatusHalted || reason != "draining before the move" {
		t.Fatalf("after replay: status %v reason %q, want halted/%q",
			st, reason, "draining before the move")
	}
}

// equalStrings compares two string slices in order, which is what the halted/resumed lists
// promise: Markets(tenant) is symbol-sorted, so the order is deterministic.
func equalStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// The profiles are on the admin listener for the same reason the metrics are, and behind the
// same token for the same reason: an operator surface that answers without one must not exist.
// The heap profile is the cheap one to ask for in a test, and a profile that comes back parseable
// is the whole point (2026-08-28: a pinned cell with no pprof cost an hour of reading Go frames
// out of a kernel profiler installed over SSM).
func TestProfilesRequireTheOperatorTokenAndAnswer(t *testing.T) {
	f := newAdminFixture(t)

	for name, bearer := range map[string]string{
		"missing token": "",
		"wrong token":   "op_" + NewKeyString(false),
	} {
		status, _, raw := httpDo(t, "GET", f.admin.URL+"/debug/pprof/heap", bearer, "")
		if status != http.StatusUnauthorized {
			t.Fatalf("%s: status %d, want 401: %s", name, status, raw)
		}
		if code, _ := errCodeOf(t, raw); code != string(errors.CodeInvalidAPIKey) {
			t.Fatalf("%s: code %q, want invalid_api_key", name, code)
		}
	}

	// With the token it serves a real profile: gzipped protobuf, which begins 0x1f 0x8b.
	status, _, raw := httpDo(t, "GET", f.admin.URL+"/debug/pprof/heap", f.token, "")
	if status != http.StatusOK {
		t.Fatalf("heap profile: status %d: %s", status, raw)
	}
	if len(raw) < 2 || raw[0] != 0x1f || raw[1] != 0x8b {
		t.Fatalf("heap profile is %d bytes and does not start like a gzipped profile: %x",
			len(raw), raw[:min(len(raw), 8)])
	}

	// And the index lists them, so an operator who lands there sees what is on offer.
	status, _, raw = httpDo(t, "GET", f.admin.URL+"/debug/pprof/", f.token, "")
	if status != http.StatusOK || !bytes.Contains(raw, []byte("goroutine")) {
		t.Fatalf("the pprof index answered %d without listing the profiles: %s", status, raw)
	}
}

// mustNotRead is a request body the handler under test must reject before reading: a declared
// Content-Length above the record bound is answer enough, and a handler that read a gigabyte to
// find that out would be the old bug with a bigger number.
type mustNotRead struct{ t *testing.T }

func (m *mustNotRead) Read([]byte) (int, error) {
	m.t.Fatal("the handler read a body whose declared length it should have refused")
	return 0, io.EOF
}

// A merge body the journal cannot hold as one record is refused with the catalog's shape, before
// anything is journaled, and the cell carries on as if the request never happened. The merge
// used to read its body through a 64 MiB limit of its own and journal whatever survived the cut
// (docs/DECISIONS.md, 2026-09-01); the only bound now is the journal's, journal.MaxRecord.
func TestMergeTenantRefusesASnapshotTheJournalCannotHold(t *testing.T) {
	f := newAdminFixture(t)
	admin, err := NewAdminServer(f.cell, f.token, NewHealth(f.cell).Handler())
	if err != nil {
		t.Fatalf("admin server: %v", err)
	}
	post := func(body io.Reader, length int64) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodPost, "/admin/v1/tenants/t_big/merge", body)
		r.ContentLength = length
		r.Header.Set("Authorization", "Bearer "+f.token)
		r.Header.Set("Content-Type", "application/octet-stream")
		w := httptest.NewRecorder()
		admin.ServeHTTP(w, r)
		return w
	}
	assertRefused := func(w *httptest.ResponseRecorder, wantInMessage string) {
		t.Helper()
		if w.Code != errors.Status(errors.CodeInvalidRequest) {
			t.Fatalf("status %d, want %d: %s", w.Code, errors.Status(errors.CodeInvalidRequest), w.Body.String())
		}
		var body struct {
			Error struct {
				Code      string `json:"code"`
				Message   string `json:"message"`
				Param     string `json:"param"`
				RequestID string `json:"request_id"`
			} `json:"error"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
			t.Fatalf("not the documented envelope: %v in %q", err, w.Body.String())
		}
		if body.Error.Code != string(errors.CodeInvalidRequest) || body.Error.Param != "snapshot" || body.Error.RequestID == "" {
			t.Fatalf("envelope: %+v", body.Error)
		}
		if !strings.Contains(body.Error.Message, wantInMessage) {
			t.Fatalf("the message does not name %q: %q", wantInMessage, body.Error.Message)
		}
	}

	// A declared length above the bound is refused on the header alone: the body is never read.
	w := post(&mustNotRead{t}, int64(journal.MaxRecord)+1)
	assertRefused(w, fmt.Sprintf("%d bytes (journal.MaxRecord)", int64(journal.MaxRecord)))

	// The journal's own refusal, the backstop for a body that passes the handler's arithmetic and
	// still does not fit once the command envelope is around it. Shrinking the journal's bound
	// stands in for a body within a few bytes of a gigabyte, which no unit test should build.
	// The body has to be a real tenant snapshot: the handler restores it before journaling
	// (engine.MergeTenant.Prepared), so bytes that are not a snapshot are refused earlier and
	// for that reason. Three thousand accounts make about 120 KiB of one.
	t.Cleanup(journal.SetMaxRecordForTests(64 << 10))
	snap := bigTenantSnapshot(t, "t_big", 3000)
	if len(snap) <= 64<<10 {
		t.Fatalf("the test tenant snapshots at %d bytes, not above the shrunken bound", len(snap))
	}
	w = post(bytes.NewReader(snap), int64(len(snap)))
	assertRefused(w, "does not fit one journal record")

	// Nothing was journaled and the cell is not failed: the tenant is absent and the cell still
	// takes commands, on the sequence the refusal did not consume.
	r := httptest.NewRequest(http.MethodGet, "/admin/v1/tenants/t_big/snapshot", nil)
	r.Header.Set("Authorization", "Bearer "+f.token)
	rec := httptest.NewRecorder()
	admin.ServeHTTP(rec, r)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("the refused tenant exists on the cell: %d %s", rec.Code, rec.Body.String())
	}
	before, err := f.cell.Applied()
	if err != nil {
		t.Fatalf("applied: %v", err)
	}
	if _, err := f.cell.CreateTenant(context.Background(), "t_after"); err != nil {
		t.Fatalf("the cell refuses work after a refused merge: %v", err)
	}
	if after, _ := f.cell.Applied(); after != before+1 {
		t.Fatalf("applied seq went from %d to %d across one command, so the refused merge consumed a sequence", before, after)
	}
}

// bigTenantSnapshot builds a one-tenant snapshot with n accounts, in process, for the tests
// that need a real snapshot of a chosen size.
func bigTenantSnapshot(t *testing.T, tenant engine.TenantID, n int) []byte {
	t.Helper()
	st := engine.NewState()
	apply := func(id string, body engine.CommandBody) {
		t.Helper()
		if _, err := st.Apply(engine.Command{Tenant: tenant, ID: engine.CommandID(id), IssuedAt: 1, Body: body}); err != nil {
			t.Fatalf("building the tenant, %s: %v", id, err)
		}
	}
	apply("cmd_limits", engine.SetLimits{Limits: engine.Limits{}})
	for i := 0; i < n; i++ {
		apply(fmt.Sprintf("cmd_acc_%d", i), engine.CreateAccount{
			Account: engine.AccountID(fmt.Sprintf("acc_%06d", i)), Reference: fmt.Sprintf("user_%06d", i)})
	}
	var buf bytes.Buffer
	if err := st.SnapshotTenant(&buf, tenant, 1); err != nil {
		t.Fatalf("snapshot tenant: %v", err)
	}
	return buf.Bytes()
}
