package gateway

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/clobberhq/clobber/errors"
)

// The contract's Idempotency section, held to the letter: a repeat of the same key and body
// returns the original result byte for byte with Clobber-Idempotent-Replay: true and the
// original status; the same key with a different body is 409 idempotency_key_reused; a race on a
// fresh key executes exactly once; and the record survives a restart, because it is journaled
// engine state. Mechanics per docs/DECISIONS.md, M1 slice 3.

// callIdem is call() plus the Idempotency-Key header.
func callIdem(s *Server, method, path, bearer, account, idemKey, body string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("Authorization", "Bearer "+bearer)
	if account != "" {
		r.Header.Set("Clobber-Account", account)
	}
	r.Header.Set("Idempotency-Key", idemKey)
	w := httptest.NewRecorder()
	s.ServeHTTP(w, r)
	return w
}

func fundedAliceMarket(t *testing.T, cell *Gateway, s *Server) (key, acc string) {
	t.Helper()
	key = bootstrapTenant(t, cell, "ten_idem")
	if w := call(s, "POST", "/v1/markets", key, "", rainMarket); w.Code != http.StatusCreated {
		t.Fatalf("create market: %d %s", w.Code, w.Body.String())
	}
	acc = mustCreateAccount(t, s, key, "user_alice")
	if w := call(s, "POST", "/v1/accounts/"+acc+"/credits", key, "",
		`{ "currency": "USDC", "amount": "1000.00" }`); w.Code != http.StatusCreated {
		t.Fatalf("credit: %d %s", w.Code, w.Body.String())
	}
	return key, acc
}

const bidBody = `{ "market": "WILL-IT-RAIN-BA", "side": "buy", "type": "limit", "price": "0.61", "qty": "250" }`

func TestIdempotentReplayIsByteIdentical(t *testing.T) {
	cell, s := cellServer(t)
	key, acc := fundedAliceMarket(t, cell, s)

	first := callIdem(s, "POST", "/v1/orders", key, acc, "key-bid-1", bidBody)
	if first.Code != http.StatusCreated {
		t.Fatalf("first placement: %d %s", first.Code, first.Body.String())
	}
	if first.Header().Get("Clobber-Idempotent-Replay") != "" {
		t.Error("a fresh execution must not carry the replay header")
	}

	second := callIdem(s, "POST", "/v1/orders", key, acc, "key-bid-1", bidBody)
	if second.Code != http.StatusCreated {
		t.Fatalf("replay status %d, want the original 201: %s", second.Code, second.Body.String())
	}
	if second.Header().Get("Clobber-Idempotent-Replay") != "true" {
		t.Error("a replayed response must carry Clobber-Idempotent-Replay: true")
	}
	if second.Body.String() != first.Body.String() {
		t.Errorf("replay is not byte-identical:\n got %s\nwant %s", second.Body.String(), first.Body.String())
	}

	// The hold happened once: one resting bid of 152.50, not two.
	var bal struct {
		Balances []struct {
			Held      string `json:"held"`
			Available string `json:"available"`
		} `json:"balances"`
	}
	w := call(s, "GET", "/v1/accounts/"+acc+"/balances", key, "", "")
	decodeInto(t, w, &bal)
	if bal.Balances[0].Held != "152.50" || bal.Balances[0].Available != "847.50" {
		t.Errorf("the replay executed a second order: %+v", bal.Balances[0])
	}

	// Uniformly applied: the credits endpoint replays the same way.
	c1 := callIdem(s, "POST", "/v1/accounts/"+acc+"/credits", key, "", "key-topup",
		`{ "currency": "USDC", "amount": "5.00" }`)
	c2 := callIdem(s, "POST", "/v1/accounts/"+acc+"/credits", key, "", "key-topup",
		`{ "currency": "USDC", "amount": "5.00" }`)
	if c1.Code != http.StatusCreated || c2.Code != http.StatusCreated ||
		c2.Body.String() != c1.Body.String() ||
		c2.Header().Get("Clobber-Idempotent-Replay") != "true" {
		t.Errorf("credit replay off contract: %d %q vs %d %q",
			c1.Code, c1.Body.String(), c2.Code, c2.Body.String())
	}
}

func TestIdempotencyKeyReusedIsConflict(t *testing.T) {
	cell, s := cellServer(t)
	key, acc := fundedAliceMarket(t, cell, s)

	if w := callIdem(s, "POST", "/v1/orders", key, acc, "key-bid-1", bidBody); w.Code != http.StatusCreated {
		t.Fatalf("first placement: %d %s", w.Code, w.Body.String())
	}
	w := callIdem(s, "POST", "/v1/orders", key, acc, "key-bid-1",
		`{ "market": "WILL-IT-RAIN-BA", "side": "buy", "type": "limit", "price": "0.61", "qty": "1" }`)
	if w.Code != http.StatusConflict {
		t.Fatalf("reused key with a different body: %d, want 409: %s", w.Code, w.Body.String())
	}
	var body struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	decodeInto(t, w, &body)
	if body.Error.Code != string(errors.CodeIdempotencyKeyReused) {
		t.Errorf("code %q, want idempotency_key_reused", body.Error.Code)
	}
}

// Two concurrent requests with the same fresh key defeat the pre-check on purpose: both may
// journal, and the engine's arbitration must leave exactly one execution and two identical
// responses. This is the race the whole journaled design exists for.
func TestIdempotencyRaceExecutesOnce(t *testing.T) {
	cell, s := cellServer(t)
	key, alice := fundedAliceMarket(t, cell, s)
	bob := mustCreateAccount(t, s, key, "user_bob")
	if w := call(s, "POST", "/v1/accounts/"+bob+"/credits", key, "",
		`{ "currency": "USDC", "amount": "1000.00" }`); w.Code != http.StatusCreated {
		t.Fatalf("credit bob: %d %s", w.Code, w.Body.String())
	}
	// A resting ask, so the racing buys would each produce a fill if they both executed.
	if w := call(s, "POST", "/v1/orders", key, bob,
		`{ "market": "WILL-IT-RAIN-BA", "side": "sell", "type": "limit", "price": "0.61", "qty": "250" }`); w.Code != http.StatusCreated {
		t.Fatalf("resting ask: %d %s", w.Code, w.Body.String())
	}

	var (
		start     sync.WaitGroup
		done      sync.WaitGroup
		responses [2]*httptest.ResponseRecorder
	)
	start.Add(1)
	for i := range responses {
		i := i
		done.Add(1)
		go func() {
			defer done.Done()
			start.Wait()
			responses[i] = callIdem(s, "POST", "/v1/orders", key, alice, "key-race", bidBody)
		}()
	}
	start.Done()
	done.Wait()

	replays := 0
	for i, w := range responses {
		if w.Code != http.StatusCreated {
			t.Fatalf("racer %d: %d %s", i, w.Code, w.Body.String())
		}
		if w.Header().Get("Clobber-Idempotent-Replay") == "true" {
			replays++
		}
	}
	if responses[0].Body.String() != responses[1].Body.String() {
		t.Errorf("the racers read different responses:\n one %s\n two %s",
			responses[0].Body.String(), responses[1].Body.String())
	}
	if replays < 1 {
		t.Errorf("neither racer was flagged as a replay")
	}

	// Exactly one fill-producing execution: alice paid 152.50 once and the ask is gone once.
	var bal struct {
		Balances []struct {
			Total string `json:"total"`
			Held  string `json:"held"`
		} `json:"balances"`
	}
	w := call(s, "GET", "/v1/accounts/"+alice+"/balances", key, "", "")
	decodeInto(t, w, &bal)
	if bal.Balances[0].Total != "847.50" || bal.Balances[0].Held != "0.00" {
		t.Errorf("alice after the race: %+v, want one fill's worth", bal.Balances[0])
	}
}

// The migration-window promise: the record is journaled engine state, so a cell rebuilt from its
// journal answers the retry with the same bytes the original cell acknowledged.
func TestIdempotentReplaySurvivesRestart(t *testing.T) {
	dir := t.TempDir()
	cell, err := Open(dir)
	if err != nil {
		t.Fatalf("new cell: %v", err)
	}
	s := NewServer(cell)
	RegisterV1(s, cell)
	key, acc := fundedAliceMarket(t, cell, s)

	first := callIdem(s, "POST", "/v1/orders", key, acc, "key-bid-1", bidBody)
	if first.Code != http.StatusCreated {
		t.Fatalf("first placement: %d %s", first.Code, first.Body.String())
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

	again := callIdem(s2, "POST", "/v1/orders", key, acc, "key-bid-1", bidBody)
	if again.Code != http.StatusCreated || again.Header().Get("Clobber-Idempotent-Replay") != "true" {
		t.Fatalf("replay after restart: %d, header %q: %s",
			again.Code, again.Header().Get("Clobber-Idempotent-Replay"), again.Body.String())
	}
	if again.Body.String() != first.Body.String() {
		t.Errorf("replay after restart is not byte-identical:\n got %s\nwant %s",
			again.Body.String(), first.Body.String())
	}
}
