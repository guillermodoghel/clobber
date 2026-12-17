package controlplane

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/clobberhq/clobber/controlplane/routing"
)

// fakeReconcileCell serves just enough of gateway/admin.go's surface for postReconcile: GET
// /admin/v1/tenants and GET /admin/v1/tenants/{tenant}/keys (W9-C5), from a fixed set the test
// wires up, standing in for a cell whose tenants and keys predate the control plane.
type fakeReconcileCell struct {
	srv       *httptest.Server
	token     string
	tenantIDs []string
	keys      map[string][]reconcileKeyRow
}

func newFakeReconcileCell(token string) *fakeReconcileCell {
	fc := &fakeReconcileCell{token: token, keys: map[string][]reconcileKeyRow{}}
	fc.srv = httptest.NewServer(http.HandlerFunc(fc.handle))
	return fc
}

func (fc *fakeReconcileCell) handle(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("Authorization") != "Bearer "+fc.token {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	switch {
	case r.Method == http.MethodGet && r.URL.Path == "/admin/v1/tenants":
		type row struct {
			ID string `json:"id"`
		}
		rows := make([]row, len(fc.tenantIDs))
		for i, id := range fc.tenantIDs {
			rows[i] = row{ID: id}
		}
		json.NewEncoder(w).Encode(map[string]any{"data": rows})
	case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/admin/v1/tenants/") && strings.HasSuffix(r.URL.Path, "/keys"):
		tenant := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/admin/v1/tenants/"), "/keys")
		json.NewEncoder(w).Encode(map[string]any{"tenant": tenant, "keys": fc.keys[tenant]})
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func keyHashHex(secret string) string {
	h := sha256.Sum256([]byte(secret))
	return hex.EncodeToString(h[:])
}

// W9-C5: a tenant and key the store already knows about are left untouched; a tenant and key
// that exist only on the cell (the pre-control-plane case) are backfilled and published in one
// new version.
func TestReconcileBackfillsTenantsAndKeys(t *testing.T) {
	m := NewMemStore()
	tokens := map[string]string{}
	resolve := stubResolveToken(tokens)
	sc := NewScraper(m, resolve)
	priv := testSigningKey(t)
	s, err := NewServer(m, "dash-token", "router-token", priv, withScraper(sc), withResolveToken(resolve))
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}

	token := "tok_reconcile"
	fc := newFakeReconcileCell(token)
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

	if err := m.PutTenant(ctx, Tenant{
		ID: "env_known", Cell: "cell0", Kind: TenantSandbox, Tier: TierShared, Region: "us-east-1",
	}); err != nil {
		t.Fatalf("PutTenant: %v", err)
	}
	knownSecret := "ck_test_known0000000000000000000000000000"
	knownHash := sha256.Sum256([]byte(knownSecret))
	if err := m.PutKey(ctx, knownHash, "key_known", "env_known"); err != nil {
		t.Fatalf("PutKey: %v", err)
	}

	unknownSecret := "ck_test_unknown00000000000000000000000000"
	fc.tenantIDs = []string{"env_known", "env_unknown"}
	fc.keys = map[string][]reconcileKeyRow{
		"env_known":   {{ID: "key_known", Hash: keyHashHex(knownSecret), Live: false}},
		"env_unknown": {{ID: "key_new", Hash: keyHashHex(unknownSecret), Live: false}},
	}

	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodPost, "/cp/v1/cells/cell0/reconcile", nil)
	r.Header.Set("Authorization", "Bearer dash-token")
	s.ServeHTTP(w, r)
	if w.Code != http.StatusOK {
		t.Fatalf("reconcile: got %d, want 200: %s", w.Code, w.Body.String())
	}

	var resp reconcileResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decoding response: %v", err)
	}
	if resp.TenantsAdded != 1 || resp.KeysAdded != 1 {
		t.Fatalf("reconcile response = %+v, want TenantsAdded=1 KeysAdded=1 (only env_unknown and its key are new)", resp)
	}

	tenants, err := m.Tenants(ctx)
	if err != nil {
		t.Fatalf("Tenants: %v", err)
	}
	foundUnknown := false
	for _, tt := range tenants {
		if tt.ID == "env_unknown" {
			foundUnknown = true
			if tt.Cell != "cell0" || tt.Tier != TierShared {
				t.Fatalf("backfilled tenant wrong: %+v", tt)
			}
		}
	}
	if !foundUnknown {
		t.Fatal("env_unknown was not backfilled into the store")
	}

	keys, err := m.Keys(ctx)
	if err != nil {
		t.Fatalf("Keys: %v", err)
	}
	unknownHash := sha256.Sum256([]byte(unknownSecret))
	if keys[unknownHash] != "env_unknown" {
		t.Fatalf("backfilled key index: hash for the unknown secret maps to %q, want env_unknown", keys[unknownHash])
	}

	signed, ok, err := m.Current(ctx)
	if err != nil || !ok {
		t.Fatalf("Current after reconcile: ok=%v err=%v", ok, err)
	}
	table, err := routing.Decode(signed.Bytes)
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	if table.Tenants["env_unknown"] != "cell0" {
		t.Fatal("published table missing env_unknown -> cell0")
	}
	if table.Keys[unknownHash] != "env_unknown" {
		t.Fatal("published table missing the backfilled key")
	}
}

func TestReconcileUnknownCellIsNotFound(t *testing.T) {
	m := NewMemStore()
	priv := testSigningKey(t)
	s, err := NewServer(m, "dash-token", "router-token", priv)
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}

	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodPost, "/cp/v1/cells/nope/reconcile", nil)
	r.Header.Set("Authorization", "Bearer dash-token")
	s.ServeHTTP(w, r)
	if w.Code != http.StatusNotFound {
		t.Fatalf("reconcile unknown cell: got %d, want 404: %s", w.Code, w.Body.String())
	}
}
