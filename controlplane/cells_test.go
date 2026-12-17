package controlplane

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/clobberhq/clobber/controlplane/routing"
)

func postJSON(t *testing.T, s *Server, method, path string, body any) *httptest.ResponseRecorder {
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

func testCellDTO(id string) cellDTO {
	return cellDTO{
		ID:            id,
		Region:        "us-east-1",
		Kind:          "shared",
		APIURL:        "https://" + id + ".example/api",
		AdminURL:      "https://" + id + ".example/admin",
		RouterURL:     "https://" + id + ".example/router",
		FeedURL:       "https://" + id + ".example/feed",
		AdminTokenRef: id + "_ADMIN_TOKEN",
	}
}

func TestPostCellCreatesAndBumpsRoutingVersion(t *testing.T) {
	s, _ := testServer(t)

	w := postJSON(t, s, http.MethodPost, "/cp/v1/cells", testCellDTO("cell0"))
	if w.Code != http.StatusCreated {
		t.Fatalf("POST cell: got %d, want 201: %s", w.Code, w.Body.String())
	}
	var got cellDTO
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatalf("decoding response: %v", err)
	}
	if got != testCellDTO("cell0") {
		t.Fatalf("response DTO: got %+v, want %+v", got, testCellDTO("cell0"))
	}

	signed, ok, err := s.store.Current(context.Background())
	if err != nil || !ok {
		t.Fatalf("Current after POST: ok=%v err=%v", ok, err)
	}
	table, err := routing.Decode(signed.Bytes)
	if err != nil {
		t.Fatalf("decoding table: %v", err)
	}
	if table.Version != 1 {
		t.Fatalf("routing version after one cell write: got %d, want 1", table.Version)
	}
	if len(table.Cells) != 1 || table.Cells[0].ID != "cell0" {
		t.Fatalf("table.Cells: %+v", table.Cells)
	}
}

func TestPostCellValidation(t *testing.T) {
	s, _ := testServer(t)

	cases := []struct {
		name string
		d    cellDTO
	}{
		{"missing id", func() cellDTO { d := testCellDTO("cell0"); d.ID = ""; return d }()},
		{"bad kind", func() cellDTO { d := testCellDTO("cell0"); d.Kind = "weird"; return d }()},
		{"missing admin_url", func() cellDTO { d := testCellDTO("cell0"); d.AdminURL = ""; return d }()},
		{"missing admin_token_ref", func() cellDTO { d := testCellDTO("cell0"); d.AdminTokenRef = ""; return d }()},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			w := postJSON(t, s, http.MethodPost, "/cp/v1/cells", c.d)
			if w.Code != http.StatusBadRequest {
				t.Fatalf("got %d, want 400: %s", w.Code, w.Body.String())
			}
		})
	}
}

func TestGetCellsAndGetOne(t *testing.T) {
	s, _ := testServer(t)
	postJSON(t, s, http.MethodPost, "/cp/v1/cells", testCellDTO("cell0"))
	postJSON(t, s, http.MethodPost, "/cp/v1/cells", testCellDTO("cell1"))

	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodGet, "/cp/v1/cells", nil)
	r.Header.Set("Authorization", "Bearer dash-token")
	s.ServeHTTP(w, r)
	if w.Code != http.StatusOK {
		t.Fatalf("GET cells: got %d: %s", w.Code, w.Body.String())
	}
	var list struct {
		Cells []cellDTO `json:"cells"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &list); err != nil || len(list.Cells) != 2 {
		t.Fatalf("cells list: err=%v %+v", err, list)
	}

	w = httptest.NewRecorder()
	r = httptest.NewRequest(http.MethodGet, "/cp/v1/cells/cell1", nil)
	r.Header.Set("Authorization", "Bearer dash-token")
	s.ServeHTTP(w, r)
	if w.Code != http.StatusOK {
		t.Fatalf("GET cell: got %d: %s", w.Code, w.Body.String())
	}
	var got cellDTO
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil || got != testCellDTO("cell1") {
		t.Fatalf("cell: err=%v %+v", err, got)
	}

	w = httptest.NewRecorder()
	r = httptest.NewRequest(http.MethodGet, "/cp/v1/cells/no-such-cell", nil)
	r.Header.Set("Authorization", "Bearer dash-token")
	s.ServeHTTP(w, r)
	if w.Code != http.StatusNotFound {
		t.Fatalf("GET missing cell: got %d, want 404", w.Code)
	}
}

func TestDeleteCellConflictsWithPlacedTenants(t *testing.T) {
	s, m := testServer(t)
	postJSON(t, s, http.MethodPost, "/cp/v1/cells", testCellDTO("cell0"))

	if err := m.PutTenant(context.Background(), Tenant{ID: "tenant_a", Cell: "cell0", Kind: TenantProduction, Region: "us-east-1"}); err != nil {
		t.Fatalf("PutTenant: %v", err)
	}

	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodDelete, "/cp/v1/cells/cell0", nil)
	r.Header.Set("Authorization", "Bearer dash-token")
	s.ServeHTTP(w, r)
	if w.Code != http.StatusConflict {
		t.Fatalf("DELETE cell with a tenant: got %d, want 409: %s", w.Code, w.Body.String())
	}
	var body errorBody
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil || body.Error.Code != "cell_has_tenants" {
		t.Fatalf("error body: err=%v %+v", err, body)
	}

	if err := m.DeleteTenant(context.Background(), "tenant_a"); err != nil {
		t.Fatalf("DeleteTenant: %v", err)
	}
	w = httptest.NewRecorder()
	r = httptest.NewRequest(http.MethodDelete, "/cp/v1/cells/cell0", nil)
	r.Header.Set("Authorization", "Bearer dash-token")
	s.ServeHTTP(w, r)
	if w.Code != http.StatusNoContent {
		t.Fatalf("DELETE cell after eviction: got %d, want 204: %s", w.Code, w.Body.String())
	}

	signed, ok, err := s.store.Current(context.Background())
	if err != nil || !ok {
		t.Fatalf("Current after DELETE: ok=%v err=%v", ok, err)
	}
	table, err := routing.Decode(signed.Bytes)
	if err != nil {
		t.Fatalf("decoding table: %v", err)
	}
	if table.Version != 2 {
		t.Fatalf("routing version after create+delete: got %d, want 2", table.Version)
	}
	if len(table.Cells) != 0 {
		t.Fatalf("table.Cells after delete: %+v", table.Cells)
	}

	w = httptest.NewRecorder()
	r = httptest.NewRequest(http.MethodDelete, "/cp/v1/cells/cell0", nil)
	r.Header.Set("Authorization", "Bearer dash-token")
	s.ServeHTTP(w, r)
	if w.Code != http.StatusNotFound {
		t.Fatalf("DELETE already-gone cell: got %d, want 404", w.Code)
	}
}

func TestCellsEndpointsRefuseRouterAudience(t *testing.T) {
	s, _ := testServer(t)
	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodGet, "/cp/v1/cells", nil)
	r.Header.Set("Authorization", "Bearer router-token")
	s.ServeHTTP(w, r)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("router token on /cells: got %d, want 401", w.Code)
	}
}

func TestFleetRendersCellsMinusTokenRefWithTenantCount(t *testing.T) {
	s, m := testServer(t)
	postJSON(t, s, http.MethodPost, "/cp/v1/cells", testCellDTO("cell0"))
	postJSON(t, s, http.MethodPost, "/cp/v1/cells", testCellDTO("cell1"))
	if err := m.PutTenant(context.Background(), Tenant{ID: "tenant_a", Cell: "cell0", Kind: TenantProduction, Region: "us-east-1"}); err != nil {
		t.Fatalf("PutTenant: %v", err)
	}
	if err := m.PutTenant(context.Background(), Tenant{ID: "tenant_b", Cell: "cell0", Kind: TenantProduction, Region: "us-east-1"}); err != nil {
		t.Fatalf("PutTenant: %v", err)
	}

	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodGet, "/cp/v1/fleet", nil)
	r.Header.Set("Authorization", "Bearer dash-token")
	s.ServeHTTP(w, r)
	if w.Code != http.StatusOK {
		t.Fatalf("GET fleet: got %d: %s", w.Code, w.Body.String())
	}

	if bytes.Contains(w.Body.Bytes(), []byte("ADMIN_TOKEN")) {
		t.Fatalf("fleet body leaks an admin_token_ref: %s", w.Body.String())
	}

	var out struct {
		Cells []fleetCell `json:"cells"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		t.Fatalf("decoding fleet: %v", err)
	}
	if len(out.Cells) != 2 {
		t.Fatalf("fleet cells: got %d, want 2", len(out.Cells))
	}
	byID := map[string]fleetCell{}
	for _, c := range out.Cells {
		byID[c.ID] = c
	}
	if byID["cell0"].TenantCount != 2 {
		t.Fatalf("cell0 tenant_count: got %d, want 2", byID["cell0"].TenantCount)
	}
	if byID["cell1"].TenantCount != 0 {
		t.Fatalf("cell1 tenant_count: got %d, want 0", byID["cell1"].TenantCount)
	}
	if byID["cell0"].AdminTokenRef != "" {
		t.Fatalf("cell0 fleet DTO carries admin_token_ref: %q", byID["cell0"].AdminTokenRef)
	}
	// no scrape has run yet in this test.
	if byID["cell0"].Scraped {
		t.Fatalf("cell0 reports scraped before any scrape ran")
	}
}
