package gateway

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/clobberhq/clobber/errors"
)

// memKeys is the test key view: a map, which is also the shape the real read model will have.
type memKeys map[[32]byte]Key

func (m memKeys) Lookup(h [32]byte) (Key, bool) {
	k, ok := m[h]
	return k, ok
}

func testServer(t *testing.T) (*Server, string, string) {
	t.Helper()
	admin := NewKeyString(false)
	reader := NewKeyString(false)
	keys := memKeys{
		HashKey(admin):  {TenantID: "ten_a", Role: RoleAdmin},
		HashKey(reader): {TenantID: "ten_a", Role: RoleReadOnly},
	}
	return NewServer(keys), admin, reader
}

func do(s *Server, method, path, bearer string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, path, nil)
	if bearer != "" {
		r.Header.Set("Authorization", "Bearer "+bearer)
	}
	w := httptest.NewRecorder()
	s.ServeHTTP(w, r)
	return w
}

func decodeError(t *testing.T, w *httptest.ResponseRecorder) (code, message, param, reqID string) {
	t.Helper()
	var body struct {
		Error struct {
			Code      string `json:"code"`
			Message   string `json:"message"`
			Param     string `json:"param"`
			RequestID string `json:"request_id"`
		} `json:"error"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("error body is not the documented envelope: %v in %q", err, w.Body.String())
	}
	return body.Error.Code, body.Error.Message, body.Error.Param, body.Error.RequestID
}

func TestEveryResponseCarriesARequestID(t *testing.T) {
	s, admin, _ := testServer(t)
	for _, w := range []*httptest.ResponseRecorder{
		do(s, "GET", "/v1/markets", admin), // authed, unimplemented
		do(s, "GET", "/v1/markets", ""),    // unauthorized
		do(s, "GET", "/nowhere", ""),       // outside /v1 entirely
	} {
		h := w.Header().Get("Clobber-Request-Id")
		if !strings.HasPrefix(h, "req_") || len(h) != len("req_")+18 {
			t.Fatalf("Clobber-Request-Id = %q, want req_ plus 18 hex chars", h)
		}
		if _, _, _, id := decodeError(t, w); id != h {
			t.Fatalf("body request_id %q does not match header %q", id, h)
		}
	}
}

func TestAuthRefusalsAreIndistinguishable(t *testing.T) {
	s, _, _ := testServer(t)
	revoked := NewKeyString(false)
	s.keys.(memKeys)[HashKey(revoked)] = Key{TenantID: "ten_a", Role: RoleAdmin, Revoked: true}

	cases := map[string]string{
		"missing header": "",
		"wrong prefix":   "sk_live_notoursnotoursnotours",
		"unknown key":    NewKeyString(false),
		"revoked key":    revoked,
	}
	var messages []string
	for name, bearer := range cases {
		w := do(s, "GET", "/v1/markets", bearer)
		if w.Code != http.StatusUnauthorized {
			t.Fatalf("%s: status %d, want 401", name, w.Code)
		}
		code, msg, _, _ := decodeError(t, w)
		if code != string(errors.CodeInvalidAPIKey) {
			t.Fatalf("%s: code %q, want invalid_api_key", name, code)
		}
		messages = append(messages, msg)
	}
	for _, m := range messages[1:] {
		if m != messages[0] {
			t.Fatalf("refusal messages differ, a probe can tell cases apart: %q vs %q", messages[0], m)
		}
	}
}

func TestRoleFloorIsEnforcedAndDoesNotEchoTheRole(t *testing.T) {
	s, admin, reader := testServer(t)
	s.Mount(func(r chi.Router) {
		r.Post("/markets", RequireRole(RoleAdmin, func(w http.ResponseWriter, r *http.Request) {
			WriteJSON(w, http.StatusCreated, map[string]string{"tenant": AuthedKey(r).TenantID})
		}))
	})

	if w := do(s, "POST", "/v1/markets", reader); w.Code != http.StatusForbidden {
		t.Fatalf("read_only creating a market: status %d, want 403", w.Code)
	} else {
		code, msg, _, _ := decodeError(t, w)
		if code != string(errors.CodeInsufficientRole) {
			t.Fatalf("code %q, want insufficient_role", code)
		}
		if strings.Contains(msg, "read_only") {
			t.Fatalf("refusal echoes the key's own role: %q", msg)
		}
	}
	if w := do(s, "POST", "/v1/markets", admin); w.Code != http.StatusCreated {
		t.Fatalf("admin creating a market: status %d, want 201", w.Code)
	}
}

func TestUnimplementedDocumentedPathsAnswer501(t *testing.T) {
	s, admin, _ := testServer(t)
	w := do(s, "GET", "/v1/orders", admin)
	if w.Code != http.StatusNotImplemented {
		t.Fatalf("status %d, want 501", w.Code)
	}
	if code, _, _, _ := decodeError(t, w); code != string(errors.CodeNotImplemented) {
		t.Fatalf("code %q, want not_implemented", code)
	}
}

func TestKeyStringsHaveTheDocumentedShape(t *testing.T) {
	test, live := NewKeyString(false), NewKeyString(true)
	if !strings.HasPrefix(test, "ck_test_") || len(test) != 34 {
		t.Fatalf("test key %q: want ck_test_ plus 26 chars", test)
	}
	if !strings.HasPrefix(live, "ck_live_") || len(live) != 34 {
		t.Fatalf("live key %q: want ck_live_ plus 26 chars", live)
	}
	if NewKeyString(false) == NewKeyString(false) {
		t.Fatal("two fresh keys are identical")
	}
}
