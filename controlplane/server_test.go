package controlplane

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/clobberhq/clobber/controlplane/routing"
	"github.com/clobberhq/clobber/engine"
)

func testServer(t *testing.T) (*Server, *MemStore) {
	t.Helper()
	m := NewMemStore()
	priv := testSigningKey(t)
	s, err := NewServer(m, "dash-token", "router-token", priv, withPollTiming(5*time.Millisecond, 300*time.Millisecond))
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	return s, m
}

func TestNewServerRefusesEmptyTokens(t *testing.T) {
	m := NewMemStore()
	priv := testSigningKey(t)
	if _, err := NewServer(m, "", "router-token", priv); err == nil {
		t.Fatalf("NewServer with empty dashboard token: want error, got nil")
	}
	if _, err := NewServer(m, "dash-token", "", priv); err == nil {
		t.Fatalf("NewServer with empty router token: want error, got nil")
	}
	if _, err := NewServer(m, "same", "same", priv); err == nil {
		t.Fatalf("NewServer with equal tokens: want error, got nil")
	}
}

func TestHealthzUnauthenticated(t *testing.T) {
	s, _ := testServer(t)
	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodGet, "/cp/v1/healthz", nil)
	s.ServeHTTP(w, r)
	if w.Code != http.StatusOK {
		t.Fatalf("healthz: got %d, want 200", w.Code)
	}
}

func TestRoutingRequiresBearerToken(t *testing.T) {
	s, _ := testServer(t)

	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodGet, "/cp/v1/routing", nil)
	s.ServeHTTP(w, r)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("no token: got %d, want 401", w.Code)
	}

	var body struct {
		Error struct {
			Code      string `json:"code"`
			RequestID string `json:"request_id"`
		} `json:"error"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("decoding error body: %v", err)
	}
	if body.Error.Code != "invalid_api_key" {
		t.Fatalf("error code: got %q, want invalid_api_key", body.Error.Code)
	}
	if body.Error.RequestID == "" {
		t.Fatalf("error body carries no request_id")
	}

	w = httptest.NewRecorder()
	r = httptest.NewRequest(http.MethodGet, "/cp/v1/routing", nil)
	r.Header.Set("Authorization", "Bearer not-a-real-token")
	s.ServeHTTP(w, r)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("wrong token: got %d, want 401", w.Code)
	}
}

func TestRoutingBothAudiencesRead(t *testing.T) {
	s, _ := testServer(t)
	if err := publishForTest(s, "cell0"); err != nil {
		t.Fatalf("seed publish: %v", err)
	}

	for _, tok := range []string{"dash-token", "router-token"} {
		w := httptest.NewRecorder()
		r := httptest.NewRequest(http.MethodGet, "/cp/v1/routing", nil)
		r.Header.Set("Authorization", "Bearer "+tok)
		s.ServeHTTP(w, r)
		if w.Code != http.StatusOK {
			t.Fatalf("token %q: got %d, want 200: %s", tok, w.Code, w.Body.String())
		}
	}
}

func TestRoutingNoTableYetIsNotFound(t *testing.T) {
	s, _ := testServer(t)
	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodGet, "/cp/v1/routing", nil)
	r.Header.Set("Authorization", "Bearer dash-token")
	s.ServeHTTP(w, r)
	if w.Code != http.StatusNotFound {
		t.Fatalf("got %d, want 404: %s", w.Code, w.Body.String())
	}
}

func TestRoutingReturnsCurrentSignedTable(t *testing.T) {
	s, _ := testServer(t)
	if err := publishForTest(s, "cell0"); err != nil {
		t.Fatalf("publish: %v", err)
	}

	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodGet, "/cp/v1/routing", nil)
	r.Header.Set("Authorization", "Bearer dash-token")
	s.ServeHTTP(w, r)
	if w.Code != http.StatusOK {
		t.Fatalf("got %d, want 200: %s", w.Code, w.Body.String())
	}
	var resp routingResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decoding response: %v", err)
	}
	if resp.Version != 1 {
		t.Fatalf("version: got %d, want 1", resp.Version)
	}
	if resp.TableB64 == "" || resp.SignatureB64 == "" {
		t.Fatalf("response missing table or signature: %+v", resp)
	}
}

func TestRoutingLongPollTimesOutAs304(t *testing.T) {
	s, _ := testServer(t)
	if err := publishForTest(s, "cell0"); err != nil {
		t.Fatalf("publish: %v", err)
	}

	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodGet, "/cp/v1/routing?after=1", nil)
	r.Header.Set("Authorization", "Bearer dash-token")
	s.ServeHTTP(w, r)
	if w.Code != http.StatusNotModified {
		t.Fatalf("got %d, want 304: %s", w.Code, w.Body.String())
	}
}

func TestRoutingLongPollWakesOnPublish(t *testing.T) {
	s, _ := testServer(t)
	if err := publishForTest(s, "cell0"); err != nil {
		t.Fatalf("seed publish: %v", err)
	}

	done := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		w := httptest.NewRecorder()
		r := httptest.NewRequest(http.MethodGet, "/cp/v1/routing?after=1", nil)
		r.Header.Set("Authorization", "Bearer router-token")
		s.ServeHTTP(w, r)
		done <- w
	}()

	time.Sleep(20 * time.Millisecond)
	if err := publishForTest(s, "cell1"); err != nil {
		t.Fatalf("second publish: %v", err)
	}

	select {
	case w := <-done:
		if w.Code != http.StatusOK {
			t.Fatalf("got %d, want 200: %s", w.Code, w.Body.String())
		}
		var resp routingResponse
		if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
			t.Fatalf("decoding response: %v", err)
		}
		if resp.Version != 2 {
			t.Fatalf("version: got %d, want 2", resp.Version)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("long poll never woke up after a publish")
	}
}

func TestRoutingAfterNotANumber(t *testing.T) {
	s, _ := testServer(t)
	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodGet, "/cp/v1/routing?after=nope", nil)
	r.Header.Set("Authorization", "Bearer dash-token")
	s.ServeHTTP(w, r)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("got %d, want 400", w.Code)
	}
}

func TestPubkeyMatchesSigningKey(t *testing.T) {
	s, _ := testServer(t)
	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodGet, "/cp/v1/routing/pubkey", nil)
	r.Header.Set("Authorization", "Bearer router-token")
	s.ServeHTTP(w, r)
	if w.Code != http.StatusOK {
		t.Fatalf("got %d, want 200: %s", w.Code, w.Body.String())
	}
	var resp struct {
		PublicKey string `json:"public_key"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decoding response: %v", err)
	}
	if len(resp.PublicKey) != 64 {
		t.Fatalf("public key hex length: got %d, want 64", len(resp.PublicKey))
	}
}

// publishForTest publishes a routing table with one cell, through the server's own Publish (so
// it is signed with the server's own key), for handler tests that need something to read.
func publishForTest(s *Server, cellID routing.CellID) error {
	_, err := s.Publish(context.Background(), func(prev routing.Table) routing.Table {
		cells := append([]routing.Cell{}, prev.Cells...)
		cells = append(cells, routing.Cell{ID: cellID, Region: "us-east-1", Kind: routing.CellShared})
		return routing.Table{Cells: cells, Tenants: map[engine.TenantID]routing.CellID{}}
	})
	return err
}

// The control plane names the build it runs, the way the cell does, and says "unknown" rather
// than nothing for an unstamped one: the deploy's control plane step compares the sha.
func TestHealthzNamesTheBuild(t *testing.T) {
	m := NewMemStore()
	s, err := NewServer(m, "dash-token", "router-token", testSigningKey(t),
		WithBuild(Build{SHA: "abc123", BuiltAt: "2026-09-02T04:00:00Z"}))
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	w := httptest.NewRecorder()
	s.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/cp/v1/healthz", nil))
	var body struct {
		OK    bool  `json:"ok"`
		Build Build `json:"build"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("healthz body: %v", err)
	}
	if !body.OK || body.Build.SHA != "abc123" || body.Build.BuiltAt != "2026-09-02T04:00:00Z" || body.Build.BehaviourVersion == 0 {
		t.Fatalf("healthz: %+v", body)
	}
	unstamped, err := NewServer(m, "dash-token", "router-token", testSigningKey(t), WithBuild(Build{}))
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	w = httptest.NewRecorder()
	unstamped.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/cp/v1/healthz", nil))
	if !strings.Contains(w.Body.String(), `"sha":"unknown"`) {
		t.Fatalf("an unstamped build must say unknown: %s", w.Body.String())
	}
}
