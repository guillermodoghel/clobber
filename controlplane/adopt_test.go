package controlplane

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/clobberhq/clobber/controlplane/routing"
)

// CLO-119: a publishable key minted straight against a cell's admin API (which is where
// env_demo's and env_solada's came from, since they predate the control plane) never reaches the
// routing table, and the router validates a pk_ against nothing else. The feed answers close
// 4001 to a key the cell would happily accept.
//
// The repair cannot read the key off the cell: a pk_ is stored as a sha256 hash exactly like an
// API key, and the plaintext exists nowhere on a running cell. So the string is supplied by
// whoever kept it and proved against the cell before it is believed. These two tests hold both
// halves of that: a real key is adopted and published, an invented one is refused and nothing is
// written.

func adoptFixture(t *testing.T) (*Server, *MemStore, *fakeReconcileCell) {
	t.Helper()
	m := NewMemStore()
	tokens := map[string]string{}
	resolve := stubResolveToken(tokens)
	s, err := NewServer(m, "dash-token", "router-token", testSigningKey(t),
		withScraper(NewScraper(m, resolve)), withResolveToken(resolve))
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	token := "tok_adopt"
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
		ID: "env_demo", Cell: "cell0", Kind: TenantSandbox, Tier: TierShared, Region: "us-east-1",
	}); err != nil {
		t.Fatalf("PutTenant: %v", err)
	}
	return s, m, fc
}

func adopt(t *testing.T, s *Server, env, key string) *httptest.ResponseRecorder {
	t.Helper()
	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodPost,
		"/cp/v1/environments/"+env+"/publishable_keys/adopt",
		strings.NewReader(`{"key":"`+key+`"}`))
	r.Header.Set("Authorization", "Bearer dash-token")
	s.ServeHTTP(w, r)
	return w
}

func TestAdoptPublishableKeyMakesAPreControlPlaneKeyRoutable(t *testing.T) {
	s, m, fc := adoptFixture(t)
	ctx := context.Background()

	// The cell holds the key, hashed, exactly as it holds every other key. The routing table
	// does not, which is the whole bug.
	pk := "pk_live_demo0000000000000000000000000000"
	fc.tenantIDs = []string{"env_demo"}
	fc.keys = map[string][]reconcileKeyRow{
		"env_demo": {{ID: "key_pk", Hash: keyHashHex(pk), Live: true}},
	}
	before, err := m.PublishableKeys(ctx)
	if err != nil {
		t.Fatalf("PublishableKeys: %v", err)
	}
	if _, ok := before[pk]; ok {
		t.Fatal("the key was already in the index, so this test proves nothing")
	}

	w := adopt(t, s, "env_demo", pk)
	if w.Code != http.StatusOK {
		t.Fatalf("adopt: got %d, want 200: %s", w.Code, w.Body.String())
	}
	var resp adoptPublishableKeyResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decoding: %v", err)
	}
	if !resp.Adopted || resp.EnvID != "env_demo" || resp.Key != pk {
		t.Fatalf("response = %+v", resp)
	}

	after, err := m.PublishableKeys(ctx)
	if err != nil {
		t.Fatalf("PublishableKeys: %v", err)
	}
	if after[pk] != "env_demo" {
		t.Fatalf("the index maps %q to %q, want env_demo", pk, after[pk])
	}

	// And it is in the table the routers actually read, which is the only place that decides
	// whether the feed answers or closes 4001.
	signed, ok, err := m.Current(ctx)
	if err != nil || !ok {
		t.Fatalf("Current after adoption: ok=%v err=%v", ok, err)
	}
	table, err := routing.Decode(signed.Bytes)
	if err != nil {
		t.Fatalf("decoding the published table: %v", err)
	}
	if table.PublishableKeys[pk] != "env_demo" {
		t.Fatalf("the published routing table does not carry the adopted key: %+v", table.PublishableKeys)
	}
}

func TestAdoptPublishableKeyRefusesWhatTheCellDoesNotHold(t *testing.T) {
	s, m, fc := adoptFixture(t)
	ctx := context.Background()
	fc.tenantIDs = []string{"env_demo"}
	fc.keys = map[string][]reconcileKeyRow{
		"env_demo": {{ID: "key_pk", Hash: keyHashHex("pk_live_real00000000000000000000000000000"), Live: true}},
	}

	// An invented key: right shape, no such hash on the cell. Believing it would put a
	// credential in the routing table that authenticates nobody, or worse, one an outsider
	// chose.
	w := adopt(t, s, "env_demo", "pk_live_invented00000000000000000000000")
	if w.Code != http.StatusNotFound {
		t.Fatalf("adopting an invented key: got %d, want 404: %s", w.Code, w.Body.String())
	}
	keys, err := m.PublishableKeys(ctx)
	if err != nil {
		t.Fatalf("PublishableKeys: %v", err)
	}
	if len(keys) != 0 {
		t.Fatalf("a refused adoption still wrote something: %+v", keys)
	}

	// A ck_ is not adoptable here whatever the cell holds: this endpoint indexes the credential
	// the router matches in plaintext, and a secret key is not that.
	w = adopt(t, s, "env_demo", "ck_live_real00000000000000000000000000000")
	if w.Code != http.StatusBadRequest {
		t.Fatalf("adopting a secret key: got %d, want 400: %s", w.Code, w.Body.String())
	}
}
