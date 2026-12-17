package gateway

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/clobberhq/clobber/engine"
	"github.com/clobberhq/clobber/errors"
)

// cellServer wires a real cell behind the real router, the composition clobberd serves.
func cellServer(t *testing.T) (*Gateway, *Server) {
	t.Helper()
	cell, err := Open(t.TempDir())
	if err != nil {
		t.Fatalf("new cell: %v", err)
	}
	t.Cleanup(func() { cell.Close() })
	s := NewServer(cell)
	RegisterV1(s, cell)
	return cell, s
}

func bootstrapTenant(t *testing.T, c *Gateway, tenant string) string {
	t.Helper()
	key, err := c.Bootstrap(engine.TenantID(tenant))
	if err != nil {
		t.Fatalf("bootstrap %s: %v", tenant, err)
	}
	// Every helper-driven test trades USDC at two decimals, the quickstart's own configuration.
	// Tenants start with zero currencies, so the fixture issues the ConfigureCurrency command the
	// quickstart's first call would; tests about the unconfigured state use a fresh tenant via
	// c.Bootstrap directly, or a code this fixture never touches.
	if _, err := c.Submit(context.Background(), engine.Command{
		Tenant: engine.TenantID(tenant),
		Body:   engine.ConfigureCurrency{Code: "USDC", Scale: 2},
	}); err != nil {
		t.Fatalf("configure USDC for %s: %v", tenant, err)
	}
	return key
}

// call sends one JSON request the way the quickstart's curls do.
func call(s *Server, method, path, bearer, account, body string) *httptest.ResponseRecorder {
	var r *http.Request
	if body == "" {
		r = httptest.NewRequest(method, path, nil)
	} else {
		r = httptest.NewRequest(method, path, strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
	}
	r.Header.Set("Authorization", "Bearer "+bearer)
	if account != "" {
		r.Header.Set("Clobber-Account", account)
	}
	w := httptest.NewRecorder()
	s.ServeHTTP(w, r)
	return w
}

func decodeInto(t *testing.T, w *httptest.ResponseRecorder, dst any) {
	t.Helper()
	if err := json.Unmarshal(w.Body.Bytes(), dst); err != nil {
		t.Fatalf("decoding %q: %v", w.Body.String(), err)
	}
}

func mustCreateAccount(t *testing.T, s *Server, key, reference string) string {
	t.Helper()
	w := call(s, "POST", "/v1/accounts", key, "", `{ "reference": "`+reference+`" }`)
	if w.Code != http.StatusCreated {
		t.Fatalf("create account %s: %d %s", reference, w.Code, w.Body.String())
	}
	var resp struct {
		ID string `json:"id"`
	}
	decodeInto(t, w, &resp)
	return resp.ID
}

const rainMarket = `{
    "symbol": "WILL-IT-RAIN-BA",
    "kind": "binary",
    "tick_size": "0.01",
    "settlement_currency": "USDC"
  }`

// The tenant boundary, adversarially: tenant B's key must be physically unable to see, fund or
// trade against tenant A's objects, and the refusal is always not_found, never 403: a 403 would
// confirm the object exists.
func TestTenantBCannotReachTenantAsObjects(t *testing.T) {
	cell, s := cellServer(t)
	keyA := bootstrapTenant(t, cell, "ten_a")
	keyB := bootstrapTenant(t, cell, "ten_b")

	if w := call(s, "POST", "/v1/markets", keyA, "", rainMarket); w.Code != http.StatusCreated {
		t.Fatalf("tenant A create market: %d %s", w.Code, w.Body.String())
	}
	accA := mustCreateAccount(t, s, keyA, "user_alice")
	if w := call(s, "POST", "/v1/accounts/"+accA+"/credits", keyA, "",
		`{ "currency": "USDC", "amount": "1000.00" }`); w.Code != http.StatusCreated {
		t.Fatalf("tenant A credit: %d %s", w.Code, w.Body.String())
	}

	probes := map[string]*httptest.ResponseRecorder{
		"read A's balances": call(s, "GET", "/v1/accounts/"+accA+"/balances", keyB, "", ""),
		"credit A's account": call(s, "POST", "/v1/accounts/"+accA+"/credits", keyB, "",
			`{ "currency": "USDC", "amount": "1000.00" }`),
		"trade A's market": call(s, "POST", "/v1/orders", keyB, accA,
			`{ "market": "WILL-IT-RAIN-BA", "side": "buy", "type": "limit", "price": "0.61", "qty": "250" }`),
		"resolve A's market": call(s, "POST", "/v1/markets/WILL-IT-RAIN-BA/resolve", keyB, "",
			`{ "outcome": "yes" }`),
	}
	for name, w := range probes {
		if w.Code != http.StatusNotFound {
			t.Errorf("%s: status %d, want 404 (never 403)", name, w.Code)
		}
		var body struct {
			Error struct {
				Code string `json:"code"`
			} `json:"error"`
		}
		decodeInto(t, w, &body)
		if body.Error.Code != string(errors.CodeNotFound) {
			t.Errorf("%s: code %q, want not_found", name, body.Error.Code)
		}
	}

	// And tenant A still works: the probes changed nothing.
	var bal struct {
		Balances []struct {
			Available string `json:"available"`
		} `json:"balances"`
	}
	w := call(s, "GET", "/v1/accounts/"+accA+"/balances", keyA, "", "")
	if w.Code != http.StatusOK {
		t.Fatalf("tenant A balances after probes: %d %s", w.Code, w.Body.String())
	}
	decodeInto(t, w, &bal)
	if len(bal.Balances) != 1 || bal.Balances[0].Available != "1000.00" {
		t.Fatalf("tenant A balance disturbed: %+v", bal)
	}
}

// A pair market over the wire: the ceiling is required and the refusal says so by name, and once
// it is given the market is created with the floor defaulted to zero.
func TestPairMarketCeilingOverTheWire(t *testing.T) {
	cell, s := cellServer(t)
	key := bootstrapTenant(t, cell, "ten_pair")
	if w := call(s, "POST", "/v1/currencies", key, "", `{ "code": "BTC", "scale": 3 }`); w.Code != http.StatusCreated {
		t.Fatalf("configure BTC: %d %s", w.Code, w.Body.String())
	}

	const noBounds = `{
		"symbol": "BTC-USDC", "kind": "pair", "tick_size": "10.00", "lot_size": "0.001",
		"settlement_currency": "USDC", "base_currency": "BTC" }`
	wantErrorParam(t, call(s, "POST", "/v1/markets", key, "", noBounds),
		http.StatusBadRequest, errors.CodeInvalidRequest, "max_price")

	const withCeiling = `{
		"symbol": "BTC-USDC", "kind": "pair", "tick_size": "10.00", "lot_size": "0.001",
		"settlement_currency": "USDC", "base_currency": "BTC", "max_price": "1000000.00" }`
	w := call(s, "POST", "/v1/markets", key, "", withCeiling)
	if w.Code != http.StatusCreated {
		t.Fatalf("create pair market: %d %s", w.Code, w.Body.String())
	}
	var got struct {
		MinPrice string `json:"min_price"`
		MaxPrice string `json:"max_price"`
	}
	decodeInto(t, w, &got)
	if got.MinPrice != "0.00" || got.MaxPrice != "1000000.00" {
		t.Fatalf("bounds are %q..%q, want the floor defaulted to zero", got.MinPrice, got.MaxPrice)
	}
}

// A credit at or above the overflow ceiling (KNOWN-ISSUES.md issue 6) is refused before the
// command ever reaches the engine: the account's balance is unchanged. A credit safely under the
// ceiling still succeeds, and a second credit that would push the running balance over the
// ceiling is refused too, even though neither credit alone would exceed it.
func TestCreditOverflowCeiling(t *testing.T) {
	cell, s := cellServer(t)
	key := bootstrapTenant(t, cell, "ten_credit")
	acc := mustCreateAccount(t, s, key, "user_bob")

	// Above math.MaxInt64/4 (23_058_430_092_136_939.51 in USDC's two decimals), but still a
	// value ParseAmount accepts (below int64's own range).
	const aboveCeiling = `{ "currency": "USDC", "amount": "30000000000000000.00" }`
	wantErrorParam(t, call(s, "POST", "/v1/accounts/"+acc+"/credits", key, "", aboveCeiling),
		http.StatusBadRequest, errors.CodeInvalidRequest, "amount")

	var bal struct {
		Balances []struct {
			Total string `json:"total"`
		} `json:"balances"`
	}
	w := call(s, "GET", "/v1/accounts/"+acc+"/balances", key, "", "")
	decodeInto(t, w, &bal)
	if len(bal.Balances) != 0 {
		t.Fatalf("balance after refused credit: %+v, want none", bal.Balances)
	}

	// Safely under the ceiling: succeeds.
	const underCeiling = `{ "currency": "USDC", "amount": "10000000000000000.00" }`
	if w := call(s, "POST", "/v1/accounts/"+acc+"/credits", key, "", underCeiling); w.Code != http.StatusCreated {
		t.Fatalf("credit under ceiling: %d %s", w.Code, w.Body.String())
	}

	// A second credit that would push the running total over the ceiling is refused, even
	// though this amount alone is under it.
	const pushesOver = `{ "currency": "USDC", "amount": "20000000000000000.00" }`
	wantErrorParam(t, call(s, "POST", "/v1/accounts/"+acc+"/credits", key, "", pushesOver),
		http.StatusBadRequest, errors.CodeInvalidRequest, "amount")
}

func TestOrdersRequireTheAccountHeader(t *testing.T) {
	cell, s := cellServer(t)
	key := bootstrapTenant(t, cell, "ten_a")
	call(s, "POST", "/v1/markets", key, "", rainMarket)

	w := call(s, "POST", "/v1/orders", key, "",
		`{ "market": "WILL-IT-RAIN-BA", "side": "buy", "type": "limit", "price": "0.61", "qty": "1" }`)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("status %d, want 400", w.Code)
	}
	var body struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	decodeInto(t, w, &body)
	if body.Error.Code != string(errors.CodeAccountRequired) {
		t.Fatalf("code %q, want account_required", body.Error.Code)
	}
}

// The decimal edge and the engine split the validation work; these prove each check answers with
// the documented code from the HTTP surface.
func TestOrderValidationCodes(t *testing.T) {
	cell, s := cellServer(t)
	key := bootstrapTenant(t, cell, "ten_a")
	call(s, "POST", "/v1/markets", key, "", rainMarket)
	acc := mustCreateAccount(t, s, key, "user_alice")
	call(s, "POST", "/v1/accounts/"+acc+"/credits", key, "", `{ "currency": "USDC", "amount": "1000.00" }`)

	order := func(body string) (int, string, string) {
		w := call(s, "POST", "/v1/orders", key, acc, body)
		var resp struct {
			Error struct {
				Code  string `json:"code"`
				Param string `json:"param"`
			} `json:"error"`
		}
		decodeInto(t, w, &resp)
		return w.Code, resp.Error.Code, resp.Error.Param
	}

	cases := []struct {
		name, body  string
		status      int
		code, param string
	}{
		{"too many decimals", `{ "market": "WILL-IT-RAIN-BA", "side": "buy", "type": "limit", "price": "0.615", "qty": "1" }`,
			400, "invalid_request", "price"},
		{"off the tick grid", `{ "market": "WILL-IT-RAIN-BA", "side": "buy", "type": "limit", "price": "0.61", "qty": "0.5" }`,
			400, "invalid_request", "qty"}, // scale 0 market: "0.5" cannot even be represented
		{"out of bounds", `{ "market": "WILL-IT-RAIN-BA", "side": "buy", "type": "limit", "price": "1.50", "qty": "1" }`,
			422, "price_out_of_bounds", "price"},
		{"unknown market", `{ "market": "NO-SUCH-MARKET", "side": "buy", "type": "limit", "price": "0.61", "qty": "1" }`,
			404, "not_found", "market"},
		{"insufficient balance", `{ "market": "WILL-IT-RAIN-BA", "side": "buy", "type": "limit", "price": "0.61", "qty": "9999" }`,
			422, "insufficient_balance", "qty"},
		{"bad side", `{ "market": "WILL-IT-RAIN-BA", "side": "hold", "type": "limit", "price": "0.61", "qty": "1" }`,
			400, "invalid_request", "side"},
		{"market order with price", `{ "market": "WILL-IT-RAIN-BA", "side": "buy", "type": "market", "price": "0.61", "qty": "1" }`,
			400, "invalid_request", "price"},
		{"post_only with ioc is a contradiction", `{ "market": "WILL-IT-RAIN-BA", "side": "buy", "type": "limit", "price": "0.61", "qty": "1", "time_in_force": "ioc", "post_only": true }`,
			400, "invalid_request", "post_only"},
		{"slippage cap on a limit order", `{ "market": "WILL-IT-RAIN-BA", "side": "buy", "type": "limit", "price": "0.61", "qty": "1", "max_slippage_bps": 50 }`,
			400, "invalid_request", "max_slippage_bps"},
	}
	for _, c := range cases {
		status, code, param := order(c.body)
		if status != c.status || code != c.code || param != c.param {
			t.Errorf("%s: got %d %s param=%q, want %d %s param=%q",
				c.name, status, code, param, c.status, c.code, c.param)
		}
	}
}

// Keys are journaled engine state: created through Submit, fed to the view on apply, dropped on
// revoke, and rebuilt by replay when the cell reopens.
func TestKeyViewFollowsTheJournal(t *testing.T) {
	dir := t.TempDir()
	cell, err := Open(dir)
	if err != nil {
		t.Fatalf("new cell: %v", err)
	}

	plaintext := NewKeyString(false)
	keyID := engine.KeyID(newID("key"))
	if _, err := cell.Submit(context.Background(), engine.Command{
		Tenant: "ten_a",
		Body: engine.CreateAPIKey{
			Key: keyID, Hash: HashKey(plaintext), Role: engine.KeyRoleTrading,
		},
	}); err != nil {
		t.Fatalf("create key: %v", err)
	}
	k, ok := cell.Lookup(HashKey(plaintext))
	if !ok || k.TenantID != "ten_a" || k.Role != RoleTrading || k.Revoked {
		t.Fatalf("lookup after create = %+v ok=%v", k, ok)
	}

	if err := cell.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	reopened, err := Open(dir)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer reopened.Close()
	if k, ok := reopened.Lookup(HashKey(plaintext)); !ok || k.Role != RoleTrading {
		t.Fatalf("replay did not rebuild the key view: %+v ok=%v", k, ok)
	}

	if _, err := reopened.Submit(context.Background(), engine.Command{
		Tenant: "ten_a",
		Body:   engine.RevokeAPIKey{Key: keyID},
	}); err != nil {
		t.Fatalf("revoke: %v", err)
	}
	if k, ok := reopened.Lookup(HashKey(plaintext)); !ok || !k.Revoked {
		t.Fatalf("lookup after revoke = %+v ok=%v, want Revoked", k, ok)
	}
}

// The full idempotency behaviour lives in idempotency_test.go; endpoints_test keeps only the
// surface-level checks that belong with the endpoint wiring.
