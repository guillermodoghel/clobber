package gateway

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/clobberhq/clobber/engine"
	"github.com/clobberhq/clobber/errors"
)

// The currencies configuration surface, per docs/DECISIONS.md 2026-08-06 and its same-day
// correction: sandbox and production tenants start with ZERO currencies, POST defines one with an
// immutable scale, GET lists them, and a market or credit naming an unconfigured code is refused
// at the edge before anything is journaled.

// freshTenant bootstraps a tenant WITHOUT the fixture's USDC, which is the state the contract
// says every sandbox and production environment starts in.
func freshTenant(t *testing.T, c *Gateway, tenant string) string {
	t.Helper()
	key, err := c.Bootstrap(engine.TenantID(tenant))
	if err != nil {
		t.Fatalf("bootstrap %s: %v", tenant, err)
	}
	return key
}

type currencyJSON struct {
	Code      string `json:"code"`
	Scale     *int   `json:"scale"`
	Name      string `json:"name"`
	CreatedAt string `json:"created_at"`
}

type currencyListJSON struct {
	Data []currencyJSON `json:"data"`
}

func TestTenantsStartWithZeroCurrencies(t *testing.T) {
	cell, s := cellServer(t)
	key := freshTenant(t, cell, "ten_fresh")

	var list currencyListJSON
	w := call(s, "GET", "/v1/currencies", key, "", "")
	if w.Code != http.StatusOK {
		t.Fatalf("list: %d %s", w.Code, w.Body.String())
	}
	decodeInto(t, w, &list)
	if len(list.Data) != 0 {
		t.Fatalf("a fresh tenant lists %d currencies, want zero: %+v", len(list.Data), list.Data)
	}

	// A market naming the unconfigured code is refused at the edge, naming the field.
	wantErrorParam(t, call(s, "POST", "/v1/markets", key, "", rainMarket),
		http.StatusBadRequest, errors.CodeInvalidRequest, "settlement_currency")

	// So is a credit. The refusal happens before the amount is even parsed.
	acc := mustCreateAccount(t, s, key, "user_alice")
	wantErrorParam(t, call(s, "POST", "/v1/accounts/"+acc+"/credits", key, "",
		`{ "currency": "USDC", "amount": "1000.00" }`),
		http.StatusBadRequest, errors.CodeInvalidRequest, "currency")

	// Configure it and both doors open.
	if w := call(s, "POST", "/v1/currencies", key, "", `{ "code": "USDC", "scale": 2 }`); w.Code != http.StatusCreated {
		t.Fatalf("configure: %d %s", w.Code, w.Body.String())
	}
	mustCreateMarket(t, s, key, rainMarket)
	mustCredit(t, s, key, acc)
}

func TestCreateCurrencyShape(t *testing.T) {
	cell, s := cellServer(t)
	key := freshTenant(t, cell, "ten_shape")

	// The docs' 201 example: code, scale, name, created_at.
	var gems currencyJSON
	w := call(s, "POST", "/v1/currencies", key, "", `{ "code": "GEMS", "scale": 0, "name": "Gems" }`)
	if w.Code != http.StatusCreated {
		t.Fatalf("create: %d %s", w.Code, w.Body.String())
	}
	decodeInto(t, w, &gems)
	if gems.Code != "GEMS" || gems.Scale == nil || *gems.Scale != 0 || gems.Name != "Gems" || gems.CreatedAt == "" {
		t.Fatalf("201 body off contract: %s", w.Body.String())
	}

	// name is omitted when empty, not served as "".
	w = call(s, "POST", "/v1/currencies", key, "", `{ "code": "USDC", "scale": 2 }`)
	if w.Code != http.StatusCreated {
		t.Fatalf("create USDC: %d %s", w.Code, w.Body.String())
	}
	var raw map[string]any
	decodeInto(t, w, &raw)
	if _, present := raw["name"]; present {
		t.Fatalf("an empty name must be omitted: %s", w.Body.String())
	}

	// The listing returns both, sorted by code, created_at included.
	var list currencyListJSON
	w = call(s, "GET", "/v1/currencies", key, "", "")
	decodeInto(t, w, &list)
	if len(list.Data) != 2 || list.Data[0].Code != "GEMS" || list.Data[1].Code != "USDC" {
		t.Fatalf("listing: %+v, want GEMS then USDC", list.Data)
	}
	if list.Data[0].Name != "Gems" || list.Data[0].CreatedAt == "" {
		t.Fatalf("listing row lost fields: %+v", list.Data[0])
	}
}

func TestCreateCurrencyRefusals(t *testing.T) {
	cell, s := cellServer(t)
	key := freshTenant(t, cell, "ten_refuse")

	cases := []struct {
		name, body string
		status     int
		code       errors.Code
		param      string
	}{
		{"lowercase code", `{ "code": "usdc", "scale": 2 }`, 400, errors.CodeInvalidRequest, "code"},
		{"one character", `{ "code": "U", "scale": 2 }`, 400, errors.CodeInvalidRequest, "code"},
		{"eleven characters", `{ "code": "ABCDEFGHIJK", "scale": 2 }`, 400, errors.CodeInvalidRequest, "code"},
		{"punctuation", `{ "code": "US-D", "scale": 2 }`, 400, errors.CodeInvalidRequest, "code"},
		{"missing scale", `{ "code": "USDC" }`, 400, errors.CodeInvalidRequest, "scale"},
		{"scale nine", `{ "code": "USDC", "scale": 9 }`, 400, errors.CodeInvalidRequest, "scale"},
		{"negative scale", `{ "code": "USDC", "scale": -1 }`, 400, errors.CodeInvalidRequest, "scale"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			wantErrorParam(t, call(s, "POST", "/v1/currencies", key, "", c.body), c.status, c.code, c.param)
		})
	}

	// A duplicate is the contract's 409, and a different scale changes nothing: scale is
	// immutable forever, a wrong one means a new code.
	if w := call(s, "POST", "/v1/currencies", key, "", `{ "code": "USDC", "scale": 2 }`); w.Code != http.StatusCreated {
		t.Fatalf("first configure: %d %s", w.Code, w.Body.String())
	}
	wantErrorCode(t, call(s, "POST", "/v1/currencies", key, "", `{ "code": "USDC", "scale": 2 }`),
		http.StatusConflict, errors.CodeAlreadyExists)
	wantErrorCode(t, call(s, "POST", "/v1/currencies", key, "", `{ "code": "USDC", "scale": 6 }`),
		http.StatusConflict, errors.CodeAlreadyExists)

	// No DELETE, no PATCH: both answer through the catch-all, never a route.
	if w := call(s, "DELETE", "/v1/currencies/USDC", key, "", ""); w.Code != http.StatusNotImplemented {
		t.Fatalf("DELETE answered %d, want the catch-all 501", w.Code)
	}
	if w := call(s, "PATCH", "/v1/currencies/USDC", key, "", `{ "scale": 6 }`); w.Code != http.StatusNotImplemented {
		t.Fatalf("PATCH answered %d, want the catch-all 501", w.Code)
	}
}

func TestCurrencyRoles(t *testing.T) {
	cell, s := cellServer(t)
	key := freshTenant(t, cell, "ten_roles")
	trading := mintKey(t, cell, "ten_roles", engine.KeyRoleTrading)
	reader := mintKey(t, cell, "ten_roles", engine.KeyRoleReadOnly)

	// POST is admin only; trading is refused without echoing its role.
	wantErrorCode(t, call(s, "POST", "/v1/currencies", trading, "", `{ "code": "USDC", "scale": 2 }`),
		http.StatusForbidden, errors.CodeInsufficientRole)

	if w := call(s, "POST", "/v1/currencies", key, "", `{ "code": "USDC", "scale": 2 }`); w.Code != http.StatusCreated {
		t.Fatalf("admin configure: %d %s", w.Code, w.Body.String())
	}
	// GET is read_only, the least privileged role.
	var list currencyListJSON
	w := call(s, "GET", "/v1/currencies", reader, "", "")
	if w.Code != http.StatusOK {
		t.Fatalf("read_only list: %d %s", w.Code, w.Body.String())
	}
	decodeInto(t, w, &list)
	if len(list.Data) != 1 || list.Data[0].Code != "USDC" {
		t.Fatalf("read_only listing: %+v", list.Data)
	}
}

// POST /v1/currencies goes through the same submit path as every other mutation, so
// Idempotency-Key works uniformly: the retry replays the original 201 byte for byte, and the
// record survives a restart because it is journaled engine state.
func TestCurrencyIdempotency(t *testing.T) {
	cell, s := cellServer(t)
	key := freshTenant(t, cell, "ten_idem_cur")

	const body = `{ "code": "USDC", "scale": 2, "name": "USD Coin" }`
	first := callIdem(s, "POST", "/v1/currencies", key, "", "cur-key-1", body)
	if first.Code != http.StatusCreated {
		t.Fatalf("first: %d %s", first.Code, first.Body.String())
	}
	retry := callIdem(s, "POST", "/v1/currencies", key, "", "cur-key-1", body)
	if retry.Code != http.StatusCreated || retry.Header().Get("Clobber-Idempotent-Replay") != "true" {
		t.Fatalf("retry: %d replay=%q %s", retry.Code,
			retry.Header().Get("Clobber-Idempotent-Replay"), retry.Body.String())
	}
	if retry.Body.String() != first.Body.String() {
		t.Fatalf("replay is not byte-identical:\n got %s\nwant %s", retry.Body.String(), first.Body.String())
	}
	// The same key with a different body is the contract's 409.
	wantErrorCode(t, callIdem(s, "POST", "/v1/currencies", key, "", "cur-key-1",
		`{ "code": "GEMS", "scale": 0 }`),
		http.StatusConflict, errors.CodeIdempotencyKeyReused)
}

// The scale actually drives the decimal edge: a scale 0 currency parses and formats whole units,
// and the same tenant's scale 2 currency keeps its two decimals, side by side.
func TestConfiguredScaleDrivesTheDecimalEdge(t *testing.T) {
	cell, s := cellServer(t)
	key := freshTenant(t, cell, "ten_scales")

	for _, body := range []string{
		`{ "code": "USDC", "scale": 2 }`,
		`{ "code": "GEMS", "scale": 0 }`,
	} {
		if w := call(s, "POST", "/v1/currencies", key, "", body); w.Code != http.StatusCreated {
			t.Fatalf("configure: %d %s", w.Code, w.Body.String())
		}
	}
	acc := mustCreateAccount(t, s, key, "user_alice")

	// A fractional amount of a whole-unit currency cannot be represented and is refused.
	wantErrorParam(t, call(s, "POST", "/v1/accounts/"+acc+"/credits", key, "",
		`{ "currency": "GEMS", "amount": "10.50" }`),
		http.StatusBadRequest, errors.CodeInvalidRequest, "amount")

	if w := call(s, "POST", "/v1/accounts/"+acc+"/credits", key, "",
		`{ "currency": "GEMS", "amount": "500" }`); w.Code != http.StatusCreated {
		t.Fatalf("credit GEMS: %d %s", w.Code, w.Body.String())
	}
	mustCredit(t, s, key, acc) // 1000.00 USDC

	// The balances listing renders each currency at its own scale.
	var bal struct {
		Balances []struct {
			Currency  string `json:"currency"`
			Total     string `json:"total"`
			Available string `json:"available"`
		} `json:"balances"`
	}
	w := call(s, "GET", "/v1/accounts/"+acc+"/balances", key, "", "")
	if w.Code != http.StatusOK {
		t.Fatalf("balances: %d %s", w.Code, w.Body.String())
	}
	decodeInto(t, w, &bal)
	if len(bal.Balances) != 2 {
		t.Fatalf("balance rows: %+v", bal.Balances)
	}
	for _, b := range bal.Balances {
		switch b.Currency {
		case "GEMS":
			if b.Total != "500" || b.Available != "500" {
				t.Errorf("GEMS at scale 0 renders %q / %q, want 500 / 500", b.Total, b.Available)
			}
		case "USDC":
			if b.Total != "1000.00" {
				t.Errorf("USDC at scale 2 renders %q, want 1000.00", b.Total)
			}
		default:
			t.Errorf("unexpected currency %q", b.Currency)
		}
	}

	// A GEMS market prices itself in whole units: tick "1", bounds echoed without decimals.
	var market struct {
		TickSize string `json:"tick_size"`
		MinPrice string `json:"min_price"`
		MaxPrice string `json:"max_price"`
	}
	w = call(s, "POST", "/v1/markets", key, "", `{
    "symbol": "GEM-MARKET",
    "kind": "scalar",
    "tick_size": "1",
    "min_price": "0",
    "max_price": "100",
    "settlement_currency": "GEMS"
  }`)
	if w.Code != http.StatusCreated {
		t.Fatalf("GEMS market: %d %s", w.Code, w.Body.String())
	}
	decodeInto(t, w, &market)
	if market.TickSize != "1" || market.MinPrice != "0" || market.MaxPrice != "100" {
		t.Fatalf("GEMS market formats at the wrong scale: %+v", market)
	}
}

// Configured currencies are journaled engine state: a reopened cell still lists them, still
// refuses the duplicate, and still parses at the configured scale.
func TestCurrenciesSurviveRestart(t *testing.T) {
	dir := t.TempDir()
	cell, err := Open(dir)
	if err != nil {
		t.Fatalf("new cell: %v", err)
	}
	s := NewServer(cell)
	RegisterV1(s, cell)
	key := freshTenant(t, cell, "ten_restart")
	if w := call(s, "POST", "/v1/currencies", key, "", `{ "code": "GEMS", "scale": 0, "name": "Gems" }`); w.Code != http.StatusCreated {
		t.Fatalf("configure: %d %s", w.Code, w.Body.String())
	}
	if err := cell.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	reopened, err := Open(dir)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer reopened.Close()
	s2 := NewServer(reopened)
	RegisterV1(s2, reopened)

	var list currencyListJSON
	w := call(s2, "GET", "/v1/currencies", key, "", "")
	if w.Code != http.StatusOK {
		t.Fatalf("list after replay: %d %s", w.Code, w.Body.String())
	}
	decodeInto(t, w, &list)
	if len(list.Data) != 1 || list.Data[0].Code != "GEMS" || list.Data[0].Name != "Gems" {
		t.Fatalf("replay lost the currency: %+v", list.Data)
	}
	wantErrorCode(t, call(s2, "POST", "/v1/currencies", key, "", `{ "code": "GEMS", "scale": 2 }`),
		http.StatusConflict, errors.CodeAlreadyExists)
}

// wantErrorParam is wantErrorCode plus the param the contract's envelope names.
func wantErrorParam(t *testing.T, w *httptest.ResponseRecorder, status int, code errors.Code, param string) {
	t.Helper()
	if w.Code != status {
		t.Fatalf("status %d, want %d: %s", w.Code, status, w.Body.String())
	}
	var body struct {
		Error struct {
			Code  string `json:"code"`
			Param string `json:"param"`
		} `json:"error"`
	}
	decodeInto(t, w, &body)
	if body.Error.Code != string(code) || body.Error.Param != param {
		t.Fatalf("code %q param %q, want %q param %q", body.Error.Code, body.Error.Param, code, param)
	}
}
