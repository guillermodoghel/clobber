package swap

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func decodeJSON(t *testing.T, body string) map[string]any {
	t.Helper()
	var out map[string]any
	if err := json.Unmarshal([]byte(body), &out); err != nil {
		t.Fatalf("decoding %q: %v", body, err)
	}
	return out
}

func TestHTTPCreateAndGetSwap(t *testing.T) {
	h := newHarness(t)
	srv := httptest.NewServer(h.orch.Handler())
	defer srv.Close()

	req := httptest.NewRequest(http.MethodPost, "/swaps",
		strings.NewReader(`{"direction":"ada_to_sol","to_address":"addr_test1user","refund_note":"note"}`))
	req.Header.Set("CF-Connecting-IP", "198.51.100.9")
	req.Header.Set("X-Forwarded-For", "203.0.113.7, 10.0.0.1")
	rec := httptest.NewRecorder()
	h.orch.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusCreated {
		t.Fatalf("POST /swaps answered %d: %s", rec.Code, rec.Body.String())
	}
	created := decodeJSON(t, rec.Body.String())
	for _, field := range []string{"swap_id", "deposit_address", "deposit_chain", "quote", "min_minor", "max_minor", "expires_at"} {
		if _, ok := created[field]; !ok {
			t.Errorf("POST /swaps response is missing %s", field)
		}
	}
	if created["deposit_chain"] != "cardano" {
		t.Errorf("deposit_chain %v", created["deposit_chain"])
	}
	// Amounts are minor unit integers carried as strings.
	if _, ok := created["min_minor"].(string); !ok {
		t.Errorf("min_minor is %T, want a string", created["min_minor"])
	}
	quote := created["quote"].(map[string]any)
	if quote["ask"] != "12.340000" || quote["bid"] != "12.300000" {
		t.Errorf("quote %v", quote)
	}
	// The trusted CF-Connecting-IP is what the creation limit counts, and the
	// attacker-supplied X-Forwarded-For is ignored even when both are present.
	id := created["swap_id"].(string)
	stored, _ := h.orch.Get(id)
	if stored.CreatorIP != "198.51.100.9" {
		t.Errorf("creator ip %q, want the trusted CF-Connecting-IP", stored.CreatorIP)
	}

	rec = httptest.NewRecorder()
	h.orch.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/swaps/"+id, nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /swaps/{id} answered %d: %s", rec.Code, rec.Body.String())
	}
	got := decodeJSON(t, rec.Body.String())
	for _, field := range []string{
		"state", "direction", "deposit_address", "to_address", "confirmations", "confirmations_needed",
		"deposited_minor", "credited_minor", "fill", "payout", "explorer",
	} {
		if _, ok := got[field]; !ok {
			t.Errorf("GET /swaps/{id} response is missing %s", field)
		}
	}
	if got["state"] != "awaiting_deposit" || got["direction"] != "ada_to_sol" {
		t.Errorf("state %v direction %v", got["state"], got["direction"])
	}
	if got["to_address"] != "addr_test1user" {
		t.Errorf("to_address %v", got["to_address"])
	}
	if got["confirmations"] != float64(0) || got["confirmations_needed"] != float64(15) {
		t.Errorf("confirmations %v of %v", got["confirmations"], got["confirmations_needed"])
	}
	payout := got["payout"].(map[string]any)
	for _, field := range []string{"txid", "state", "amount_minor"} {
		if _, ok := payout[field]; !ok {
			t.Errorf("the payout object is missing %s", field)
		}
	}
	if payout["state"] != "unknown" {
		t.Errorf("payout state %v before there is one", payout["state"])
	}
}

func TestHTTPSwapViewAfterAFullSwap(t *testing.T) {
	h := newHarness(t)
	sw := h.create(ADAToSOL)
	h.ada.Deposit(sw.DepositAddress, adaChain(t, 100_000_000))
	final := h.drive(sw.ID, 8)
	if final.State != StateDone {
		t.Fatalf("swap ended %s", final.State)
	}
	rec := httptest.NewRecorder()
	h.orch.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/swaps/"+sw.ID, nil))
	got := decodeJSON(t, rec.Body.String())
	if got["state"] != "done" {
		t.Fatalf("state %v", got["state"])
	}
	payout := got["payout"].(map[string]any)
	if payout["state"] != "final" || payout["txid"] == "" {
		t.Errorf("payout %v", payout)
	}
	// The payout amount is the payout chain's own minor units, so the page can
	// say what the visitor received.
	if payout["amount_minor"] != minorString(solChain(t, final.PayoutMinor)) {
		t.Errorf("payout amount_minor %v, want %s", payout["amount_minor"], minorString(solChain(t, final.PayoutMinor)))
	}
	fill := got["fill"].(map[string]any)
	if fill["rate"] != "12.410000" {
		t.Errorf("fill rate %v", fill["rate"])
	}
	if fill["fee_minor"] == "0" {
		t.Error("fee_minor should carry the settlement currency fee")
	}
	explorer := got["explorer"].(map[string]any)
	if !strings.HasPrefix(explorer["deposit"].(string), "https://example.invalid/ada/") {
		t.Errorf("deposit explorer %v", explorer["deposit"])
	}
	if !strings.HasPrefix(explorer["payout"].(string), "https://example.invalid/sol/") {
		t.Errorf("payout explorer %v", explorer["payout"])
	}
}

func TestHTTPQuoteAndHealthz(t *testing.T) {
	h := newHarness(t)
	rec := httptest.NewRecorder()
	h.orch.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/quote", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /quote answered %d", rec.Code)
	}
	q := decodeJSON(t, rec.Body.String())
	if q["bid"] != "12.300000" || q["ask"] != "12.340000" {
		t.Errorf("quote %v", q)
	}
	if _, ok := q["ref_usdt"]; !ok {
		t.Error("the quote must carry ref_usdt, empty when there is no reference")
	}
	// 4 bps of spread between 12.30 and 12.34 around a mid of 12.32.
	if q["spread_bps"] != float64(32) {
		t.Errorf("spread_bps %v, want 32", q["spread_bps"])
	}

	rec = httptest.NewRecorder()
	h.orch.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /healthz answered %d", rec.Code)
	}
	health := decodeJSON(t, rec.Body.String())
	if health["ok"] != true || health["market"] != "SOL-ADA" {
		t.Errorf("healthz %v", health)
	}
}

func TestHTTPErrorsCarryTheContractShape(t *testing.T) {
	h := newHarness(t)
	rec := httptest.NewRecorder()
	h.orch.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/swaps/sw_nope", nil))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("an unknown swap answered %d", rec.Code)
	}
	body := decodeJSON(t, rec.Body.String())
	errObj, ok := body["error"].(map[string]any)
	if !ok || errObj["code"] != "not_found" {
		t.Fatalf("error body %v", body)
	}

	rec = httptest.NewRecorder()
	h.orch.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/swaps", strings.NewReader("not json")))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("a bad body answered %d", rec.Code)
	}
	rec = httptest.NewRecorder()
	h.orch.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/swaps",
		strings.NewReader(`{"direction":"sideways","to_address":"x"}`)))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("an unknown direction answered %d", rec.Code)
	}
	if code := decodeJSON(t, rec.Body.String())["error"].(map[string]any)["code"]; code != "invalid_request" {
		t.Errorf("error code %v", code)
	}
}

func TestHTTPCreationLimitAnswers429(t *testing.T) {
	h := newHarness(t)
	// The harness leaves the defaults in place except here, where three open
	// swaps from one address is the cap.
	for i := 0; i < 4; i++ {
		req := httptest.NewRequest(http.MethodPost, "/swaps",
			strings.NewReader(`{"direction":"ada_to_sol","to_address":"addr_test1user"}`))
		req.Header.Set("CF-Connecting-IP", "198.51.100.20")
		rec := httptest.NewRecorder()
		h.orch.Handler().ServeHTTP(rec, req)
		if i < 3 && rec.Code != http.StatusCreated {
			t.Fatalf("swap %d answered %d: %s", i, rec.Code, rec.Body.String())
		}
		if i == 3 {
			if rec.Code != http.StatusTooManyRequests {
				t.Fatalf("the fourth swap from one address answered %d, want 429", rec.Code)
			}
			body := decodeJSON(t, rec.Body.String())
			if code := body["error"].(map[string]any)["code"]; code != "too_many_swaps" {
				t.Errorf("error code %v", code)
			}
		}
	}
}

// A forged, rotating X-Forwarded-For must not buy a fresh limit key: the daemon
// trusts only CF-Connecting-IP, so an attacker on one connection who supplies a
// new XFF per request still trips the per-address cap. This is the regression
// test for the header the daemon used to trust.
func TestForgedXForwardedForDoesNotBypassTheLimit(t *testing.T) {
	h := newHarness(t)
	var last int
	for i := 0; i < 4; i++ {
		req := httptest.NewRequest(http.MethodPost, "/swaps",
			strings.NewReader(`{"direction":"ada_to_sol","to_address":"addr_test1user"}`))
		// Same connection, a different forged first hop every time, and no
		// trusted header at all: the limit must key on RemoteAddr regardless.
		req.Header.Set("X-Forwarded-For", "198.51.100."+itoa(i))
		req.RemoteAddr = "127.0.0.1:40000"
		rec := httptest.NewRecorder()
		h.orch.Handler().ServeHTTP(rec, req)
		last = rec.Code
	}
	if last != http.StatusTooManyRequests {
		t.Fatalf("the fourth swap behind rotating forged XFF answered %d, want 429", last)
	}
}

func itoa(i int) string { return string(rune('0' + i)) }
