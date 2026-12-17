package gateway

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// The migration, driven the way the runbook drives it: two live cells, the admin verbs in
// order (snapshot, merge, hash-verify, evict), and the moved tenant trading on the target with
// the same credential it held on the source. This is the M5 live-migration gate's engine half;
// what it does not cover is the router flip, which does not exist yet.
func TestTenantMigrationOverTheAdminSurface(t *testing.T) {
	adminCall := func(a *AdminServer, method, path, body string, raw []byte) *httptest.ResponseRecorder {
		var r *http.Request
		switch {
		case raw != nil:
			r = httptest.NewRequest(method, path, strings.NewReader(string(raw)))
		case body != "":
			r = httptest.NewRequest(method, path, strings.NewReader(body))
			r.Header.Set("Content-Type", "application/json")
		default:
			r = httptest.NewRequest(method, path, nil)
		}
		r.Header.Set("Authorization", "Bearer op-token")
		w := httptest.NewRecorder()
		a.ServeHTTP(w, r)
		return w
	}

	// The source cell, with a tenant that has life in it.
	source, sourceSrv := cellServer(t)
	key := bootstrapTenant(t, source, "t_mover")
	if w := call(sourceSrv, "POST", "/v1/markets", key, "", `{
		"symbol": "MOVING-MKT", "kind": "binary", "tick_size": "0.01", "settlement_currency": "USDC"
	}`); w.Code != http.StatusCreated {
		t.Fatalf("market: %d %s", w.Code, w.Body.String())
	}
	var acct struct {
		ID string `json:"id"`
	}
	w := call(sourceSrv, "POST", "/v1/accounts", key, "", `{ "reference": "mover" }`)
	decodeInto(t, w, &acct)
	call(sourceSrv, "POST", "/v1/accounts/"+acct.ID+"/credits", key, "", `{ "currency": "USDC", "amount": "500.00" }`)
	if w := call(sourceSrv, "POST", "/v1/orders", key, acct.ID, `{
		"market": "MOVING-MKT", "side": "buy", "type": "limit", "price": "0.40", "qty": "10"
	}`); w.Code != http.StatusCreated {
		t.Fatalf("resting order: %d %s", w.Code, w.Body.String())
	}

	sourceAdmin, err := NewAdminServer(source, "op-token", NewHealth(source).Handler())
	if err != nil {
		t.Fatalf("source admin: %v", err)
	}

	// The target cell, already serving somebody else.
	target, targetSrv := cellServer(t)
	if _, err := target.CreateTenant(context.Background(), "t_resident"); err != nil {
		t.Fatalf("resident: %v", err)
	}
	targetAdmin, err := NewAdminServer(target, "op-token", NewHealth(target).Handler())
	if err != nil {
		t.Fatalf("target admin: %v", err)
	}

	// Extract, with the hash on the header.
	w = adminCall(sourceAdmin, "GET", "/admin/v1/tenants/t_mover/snapshot", "", nil)
	if w.Code != http.StatusOK {
		t.Fatalf("snapshot: %d %s", w.Code, w.Body.String())
	}
	sourceHash := w.Header().Get("Clobber-Tenant-Hash")
	snap := w.Body.Bytes()

	// Merge, and the response's hash must equal the source's: the verify step.
	w = adminCall(targetAdmin, "POST", "/admin/v1/tenants/t_mover/merge", "", snap)
	if w.Code != http.StatusOK {
		t.Fatalf("merge: %d %s", w.Code, w.Body.String())
	}
	var merged struct {
		Hash string `json:"hash"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &merged); err != nil {
		t.Fatalf("merge body: %v", err)
	}
	if merged.Hash != sourceHash || sourceHash == "" {
		t.Fatalf("hash mismatch across the move: source %s target %s", sourceHash, merged.Hash)
	}

	// The same key the tenant held on the source authenticates on the target, and the moved
	// book serves: the resting bid is there.
	var book struct {
		Bids [][]string `json:"bids"`
	}
	w = call(targetSrv, "GET", "/v1/markets/MOVING-MKT/book", key, "", "")
	decodeInto(t, w, &book)
	if w.Code != http.StatusOK || len(book.Bids) != 1 || book.Bids[0][0] != "0.40" {
		t.Fatalf("the moved book on the target: %d %s", w.Code, w.Body.String())
	}

	// Evict from the source: confirmed by name, and afterwards the key stops authenticating
	// there, because the tenant is gone.
	if w := adminCall(sourceAdmin, "DELETE", "/admin/v1/tenants/t_mover", "", nil); w.Code != http.StatusBadRequest {
		t.Fatalf("unconfirmed evict: %d", w.Code)
	}
	if w := adminCall(sourceAdmin, "DELETE", "/admin/v1/tenants/t_mover?confirm=t_mover", "", nil); w.Code != http.StatusOK {
		t.Fatalf("evict: %d %s", w.Code, w.Body.String())
	}
	if w := call(sourceSrv, "GET", "/v1/markets/MOVING-MKT/book", key, "", ""); w.Code != http.StatusUnauthorized {
		t.Fatalf("the evicted tenant's key still authenticates on the source: %d", w.Code)
	}

	// And a restart of the target replays the merge: the tenant is still there, still trading.
	// (The target cell's journal holds the MergeTenant command whole.)
	dir := target.dir
	if err := target.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	reopened, err := Open(dir)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer reopened.Close()
	reopenedSrv := NewServer(reopened)
	RegisterV1(reopenedSrv, reopened)
	w = call(reopenedSrv, "GET", "/v1/markets/MOVING-MKT/book", key, "", "")
	decodeInto(t, w, &book)
	if w.Code != http.StatusOK || len(book.Bids) != 1 {
		t.Fatalf("the merge did not survive a restart: %d %s", w.Code, w.Body.String())
	}
}
