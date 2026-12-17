package controlplane

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/clobberhq/clobber/controlplane/routing"
	"github.com/clobberhq/clobber/engine"
	"github.com/clobberhq/clobber/errors"
)

// fakeAdminCell is a bare httptest stand-in for the four gateway/admin.go endpoints keys.go
// proxies: POST/DELETE .../keys, POST .../publishable_keys and PUT .../limits. Kept local to
// this file, separate from placement_test.go's fakeCell, since this file's fixture never needs
// /healthz or tenant create/evict.
type fakeAdminCell struct {
	srv   *httptest.Server
	token string

	mu           sync.Mutex
	nextKeyID    int
	mintedRoles  []string
	revoked      []string
	limitsBodies [][]byte
	// refuseMint, when non-zero, makes mintKey answer that status with a catalog-shaped error
	// body instead of minting, so tests can exercise the passthrough of a cell's own error.
	refuseMint int
}

func newFakeAdminCell(token string) *fakeAdminCell {
	fc := &fakeAdminCell{token: token}
	fc.srv = httptest.NewServer(http.HandlerFunc(fc.handle))
	return fc
}

func (fc *fakeAdminCell) handle(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("Authorization") != "Bearer "+fc.token {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	switch {
	case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/keys"):
		fc.mu.Lock()
		if fc.refuseMint != 0 {
			status := fc.refuseMint
			fc.mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(status)
			json.NewEncoder(w).Encode(map[string]any{
				"error": map[string]any{
					"code":       "invalid_request",
					"message":    "role must be admin, trading or read_only",
					"param":      "role",
					"request_id": "req_fake",
				},
			})
			return
		}
		var req struct {
			Role string `json:"role"`
			Kind string `json:"kind"`
		}
		json.NewDecoder(r.Body).Decode(&req)
		fc.nextKeyID++
		id := "key_" + strconv.Itoa(fc.nextKeyID)
		fc.mintedRoles = append(fc.mintedRoles, req.Role)
		fc.mu.Unlock()
		kind := "test"
		if req.Kind == "live" {
			kind = "live"
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		json.NewEncoder(w).Encode(map[string]any{
			"tenant": strings.Split(strings.TrimPrefix(r.URL.Path, "/admin/v1/tenants/"), "/")[0],
			"key": map[string]string{
				"id":     id,
				"secret": "sk_" + id + "_secret",
				"role":   req.Role,
				"kind":   kind,
			},
		})
	case r.Method == http.MethodDelete && strings.Contains(r.URL.Path, "/keys/"):
		parts := strings.Split(r.URL.Path, "/keys/")
		id := parts[len(parts)-1]
		fc.mu.Lock()
		fc.revoked = append(fc.revoked, id)
		fc.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		json.NewEncoder(w).Encode(map[string]any{"id": id, "revoked": true})
	case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/publishable_keys"):
		fc.mu.Lock()
		fc.nextKeyID++
		id := "pkid_" + strconv.Itoa(fc.nextKeyID)
		fc.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		json.NewEncoder(w).Encode(map[string]any{
			"tenant": strings.Split(strings.TrimPrefix(r.URL.Path, "/admin/v1/tenants/"), "/")[0],
			"key": map[string]string{
				"id":     id,
				"secret": "pk_" + id,
				"role":   "",
				"kind":   "test",
			},
		})
	case r.Method == http.MethodPut && strings.HasSuffix(r.URL.Path, "/limits"):
		body := make([]byte, r.ContentLength)
		r.Body.Read(body)
		fc.mu.Lock()
		fc.limitsBodies = append(fc.limitsBodies, body)
		fc.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		json.NewEncoder(w).Encode(map[string]any{
			"tenant": strings.Split(strings.TrimPrefix(r.URL.Path, "/admin/v1/tenants/"), "/")[0],
			"limits": map[string]int{
				"max_markets": 5, "max_accounts": 5, "max_open_orders": 5, "max_open_orders_per_market": 5,
			},
		})
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

// keysFixture wires a Server, a MemStore holding one tenant already placed on a fakeAdminCell,
// so every test here starts from "the environment exists" and exercises only the keys.go
// handlers, not placement.
type keysFixture struct {
	s      *Server
	m      *MemStore
	cell   *fakeAdminCell
	tenant engine.TenantID
	env    string
}

func newKeysFixture(t *testing.T) *keysFixture {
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

	token := "tok_cell0"
	fc := newFakeAdminCell(token)
	t.Cleanup(fc.srv.Close)
	tokens["cell0_TOKEN"] = token

	if err := m.PutCell(context.Background(), CellRecord{
		Cell:          routing.Cell{ID: "cell0", Region: "us-east-1", Kind: routing.CellShared},
		AdminURL:      fc.srv.URL,
		AdminTokenRef: "cell0_TOKEN",
	}); err != nil {
		t.Fatalf("PutCell: %v", err)
	}

	env := "env_a"
	if err := m.PutTenant(context.Background(), Tenant{
		ID: engine.TenantID(env), Cell: "cell0", Kind: TenantSandbox, Tier: TierShared, Region: "us-east-1",
	}); err != nil {
		t.Fatalf("PutTenant: %v", err)
	}

	return &keysFixture{s: s, m: m, cell: fc, tenant: engine.TenantID(env), env: env}
}

func (f *keysFixture) do(t *testing.T, method, path string, body any) *httptest.ResponseRecorder {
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

func TestPostKeyStoresHashAndBumpsVersion(t *testing.T) {
	f := newKeysFixture(t)

	w := f.do(t, http.MethodPost, "/cp/v1/environments/"+f.env+"/keys", map[string]string{
		"role": "trading", "kind": "test",
	})
	if w.Code != http.StatusCreated {
		t.Fatalf("POST keys: got %d, want 201: %s", w.Code, w.Body.String())
	}

	var resp struct {
		Tenant string      `json:"tenant"`
		Key    adminKeyDTO `json:"key"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decoding response: %v", err)
	}
	if resp.Key.Secret == "" || resp.Key.ID == "" || resp.Key.Role != "trading" {
		t.Fatalf("mint response was not passed through verbatim: %+v", resp)
	}

	wantHash := sha256.Sum256([]byte(resp.Key.Secret))
	keys, err := f.m.Keys(context.Background())
	if err != nil {
		t.Fatalf("Keys: %v", err)
	}
	if keys[wantHash] != f.tenant {
		t.Fatalf("key index: hash for the minted secret maps to %q, want %q", keys[wantHash], f.tenant)
	}

	signed, ok, err := f.m.Current(context.Background())
	if err != nil || !ok {
		t.Fatalf("Current after mint: ok=%v err=%v", ok, err)
	}
	table, err := routing.Decode(signed.Bytes)
	if err != nil {
		t.Fatalf("decoding table: %v", err)
	}
	if table.Version != 1 {
		t.Fatalf("routing version after one mint: got %d, want 1", table.Version)
	}
	if table.Keys[wantHash] != f.tenant {
		t.Fatalf("table.Keys: got %+v, want the minted hash mapped to %q", table.Keys, f.tenant)
	}
}

func TestDeleteKeyRemovesFromIndexAndBumpsVersion(t *testing.T) {
	f := newKeysFixture(t)

	w := f.do(t, http.MethodPost, "/cp/v1/environments/"+f.env+"/keys", map[string]string{"role": "admin"})
	if w.Code != http.StatusCreated {
		t.Fatalf("POST keys: got %d, want 201: %s", w.Code, w.Body.String())
	}
	var minted struct {
		Key adminKeyDTO `json:"key"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &minted); err != nil {
		t.Fatalf("decoding mint response: %v", err)
	}
	wantHash := sha256.Sum256([]byte(minted.Key.Secret))

	w = f.do(t, http.MethodDelete, "/cp/v1/environments/"+f.env+"/keys/"+minted.Key.ID, nil)
	if w.Code != http.StatusOK {
		t.Fatalf("DELETE key: got %d, want 200: %s", w.Code, w.Body.String())
	}

	keys, err := f.m.Keys(context.Background())
	if err != nil {
		t.Fatalf("Keys: %v", err)
	}
	if _, present := keys[wantHash]; present {
		t.Fatalf("key index still has the revoked hash: %+v", keys)
	}

	signed, ok, err := f.m.Current(context.Background())
	if err != nil || !ok {
		t.Fatalf("Current after revoke: ok=%v err=%v", ok, err)
	}
	table, err := routing.Decode(signed.Bytes)
	if err != nil {
		t.Fatalf("decoding table: %v", err)
	}
	if table.Version != 2 {
		t.Fatalf("routing version after mint then revoke: got %d, want 2", table.Version)
	}
	if _, present := table.Keys[wantHash]; present {
		t.Fatalf("table.Keys still has the revoked hash: %+v", table.Keys)
	}

	if len(f.cell.revoked) != 1 || f.cell.revoked[0] != minted.Key.ID {
		t.Fatalf("cell was not asked to revoke the key: %+v", f.cell.revoked)
	}
}

func TestPostPublishableKeyStoresAndBumpsVersion(t *testing.T) {
	f := newKeysFixture(t)

	w := f.do(t, http.MethodPost, "/cp/v1/environments/"+f.env+"/publishable_keys", map[string]string{"kind": "test"})
	if w.Code != http.StatusCreated {
		t.Fatalf("POST publishable_keys: got %d, want 201: %s", w.Code, w.Body.String())
	}
	var resp struct {
		Key adminKeyDTO `json:"key"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decoding response: %v", err)
	}
	if !strings.HasPrefix(resp.Key.Secret, "pk_") {
		t.Fatalf("publishable key response was not passed through verbatim: %+v", resp)
	}

	pks, err := f.m.PublishableKeys(context.Background())
	if err != nil {
		t.Fatalf("PublishableKeys: %v", err)
	}
	if pks[resp.Key.Secret] != f.tenant {
		t.Fatalf("publishable key index: got %+v, want %q -> %q", pks, resp.Key.Secret, f.tenant)
	}

	signed, ok, err := f.m.Current(context.Background())
	if err != nil || !ok {
		t.Fatalf("Current after publishable mint: ok=%v err=%v", ok, err)
	}
	table, err := routing.Decode(signed.Bytes)
	if err != nil {
		t.Fatalf("decoding table: %v", err)
	}
	if table.Version != 1 {
		t.Fatalf("routing version after one publishable mint: got %d, want 1", table.Version)
	}
	if table.PublishableKeys[resp.Key.Secret] != f.tenant {
		t.Fatalf("table.PublishableKeys: got %+v", table.PublishableKeys)
	}
}

func TestPostKeyPassesThroughCellError(t *testing.T) {
	f := newKeysFixture(t)
	f.cell.refuseMint = http.StatusBadRequest

	w := f.do(t, http.MethodPost, "/cp/v1/environments/"+f.env+"/keys", map[string]string{"role": "bogus"})
	if w.Code != http.StatusBadRequest {
		t.Fatalf("POST keys with a cell refusal: got %d, want 400: %s", w.Code, w.Body.String())
	}
	var body struct {
		Error struct {
			Code  string `json:"code"`
			Param string `json:"param"`
		} `json:"error"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("decoding error body: %v", err)
	}
	if body.Error.Code != "invalid_request" || body.Error.Param != "role" {
		t.Fatalf("error body was not passed through verbatim: %+v", body)
	}

	keys, err := f.m.Keys(context.Background())
	if err != nil || len(keys) != 0 {
		t.Fatalf("key index must stay empty when the cell refused the mint: err=%v %+v", err, keys)
	}
	if _, ok, err := f.m.Current(context.Background()); err != nil || ok {
		t.Fatalf("no routing table should have been published: ok=%v err=%v", ok, err)
	}
}

func TestPutLimitsProxiesVerbatimNoStoreWrite(t *testing.T) {
	f := newKeysFixture(t)

	w := f.do(t, http.MethodPut, "/cp/v1/environments/"+f.env+"/limits", map[string]any{
		"max_markets": 3, "max_accounts": 3, "max_open_orders": 3, "max_open_orders_per_market": 3,
	})
	if w.Code != http.StatusOK {
		t.Fatalf("PUT limits: got %d, want 200: %s", w.Code, w.Body.String())
	}
	var resp struct {
		Tenant string `json:"tenant"`
		Limits struct {
			MaxMarkets int `json:"max_markets"`
		} `json:"limits"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decoding response: %v", err)
	}
	if resp.Tenant != f.env || resp.Limits.MaxMarkets != 5 {
		t.Fatalf("limits response was not the cell's own body: %+v", resp)
	}
	if len(f.cell.limitsBodies) != 1 {
		t.Fatalf("cell should have received exactly one limits call: %+v", f.cell.limitsBodies)
	}

	if _, ok, err := f.m.Current(context.Background()); err != nil || ok {
		t.Fatalf("PUT limits must not publish a routing table: ok=%v err=%v", ok, err)
	}
}

func TestKeysEndpointsUnknownEnvironment(t *testing.T) {
	f := newKeysFixture(t)

	cases := []struct {
		method, path string
		body         any
	}{
		{http.MethodPost, "/cp/v1/environments/nope/keys", map[string]string{"role": "trading"}},
		{http.MethodDelete, "/cp/v1/environments/nope/keys/key_x", nil},
		{http.MethodPost, "/cp/v1/environments/nope/publishable_keys", map[string]string{}},
		{http.MethodPut, "/cp/v1/environments/nope/limits", map[string]string{"preset": "sandbox"}},
	}
	for _, c := range cases {
		w := f.do(t, c.method, c.path, c.body)
		if w.Code != http.StatusNotFound {
			t.Fatalf("%s %s: got %d, want 404: %s", c.method, c.path, w.Code, w.Body.String())
		}
		var body struct {
			Error struct {
				Code errors.Code `json:"code"`
			} `json:"error"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
			t.Fatalf("decoding error body: %v", err)
		}
		if body.Error.Code != errors.CodeNotFound {
			t.Fatalf("%s %s: error code got %q, want not_found", c.method, c.path, body.Error.Code)
		}
	}
}
