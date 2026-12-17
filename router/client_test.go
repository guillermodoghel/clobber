package router

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/clobberhq/clobber/controlplane/routing"
	"github.com/clobberhq/clobber/engine"
	"github.com/clobberhq/clobber/internal/clog"
)

// signTable builds and signs a minimal one-cell table at version, with priv.
func signTable(t *testing.T, priv ed25519.PrivateKey, version uint64) routing.Signed {
	t.Helper()
	table := routing.Table{
		Version: version,
		Cells:   []routing.Cell{{ID: "cell-a", Region: "us-east", Kind: routing.CellShared, RouterURL: "http://cell-a"}},
		Tenants: map[engine.TenantID]routing.CellID{"env_a": "cell-a"},
	}
	signed, err := routing.Sign(priv, table)
	if err != nil {
		t.Fatalf("Sign: %v", err)
	}
	return signed
}

// tamperedSigned returns a table signed at version, then corrupted so it fails Verify: this is
// the "tampered" table the card asks the test to serve, distinct from a table signed by the
// wrong key.
func tamperedSigned(t *testing.T, priv ed25519.PrivateKey, version uint64) routing.Signed {
	t.Helper()
	s := signTable(t, priv, version)
	tampered := s
	tampered.Signature = append([]byte(nil), s.Signature...)
	tampered.Signature[0] ^= 0xFF
	return tampered
}

// wireJSON renders signed into the GET /cp/v1/routing wire shape.
func wireJSON(t *testing.T, signed routing.Signed, version uint64) []byte {
	t.Helper()
	b, err := json.Marshal(RoutingWire{
		Version:      version,
		TableB64:     base64.StdEncoding.EncodeToString(signed.Bytes),
		SignatureB64: base64.StdEncoding.EncodeToString(signed.Signature),
	})
	if err != nil {
		t.Fatalf("marshaling RoutingWire: %v", err)
	}
	return b
}

// waitForVersion polls until c.Version() == want or timeout elapses.
func waitForVersion(t *testing.T, c *Client, want uint64, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if c.Version() == want {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("Version() did not reach %d within %v, got %d", want, timeout, c.Version())
}

// TestClientLongPollLifecycle exercises the whole card in one run: the initial plain fetch
// (version 1), a long poll that blocks briefly then answers a newer table (version 2), a
// tampered table that fails Verify (refused, the client keeps polling at the version it already
// holds), a 500 (another failure, same fallback), and recovery on version 4. The after= query
// parameter each request carries is direct evidence of what the Holder held at that moment: it
// proves the holder stayed at version 2 across both failures without any extra synchronization.
func TestClientLongPollLifecycle(t *testing.T) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}

	v1 := signTable(t, priv, 1)
	v2 := signTable(t, priv, 2)
	v3tampered := tamperedSigned(t, priv, 3)
	v4 := signTable(t, priv, 4)

	var mu sync.Mutex
	var calls int
	var afterParams []string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		n := calls
		calls++
		afterParams = append(afterParams, r.URL.Query().Get("after"))
		mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		switch n {
		case 0:
			w.WriteHeader(http.StatusOK)
			w.Write(wireJSON(t, v1, 1))
		case 1:
			time.Sleep(30 * time.Millisecond) // simulate the server's long-poll block
			w.WriteHeader(http.StatusOK)
			w.Write(wireJSON(t, v2, 2))
		case 2:
			w.WriteHeader(http.StatusOK)
			w.Write(wireJSON(t, v3tampered, 3))
		case 3:
			w.WriteHeader(http.StatusInternalServerError)
		case 4:
			w.WriteHeader(http.StatusOK)
			w.Write(wireJSON(t, v4, 4))
		default:
			w.WriteHeader(http.StatusNotModified)
		}
	}))
	defer srv.Close()

	holder := NewHolder()
	client, err := NewClient(ClientConfig{
		CPURL:        srv.URL,
		Pubkey:       pub,
		Holder:       holder,
		Logger:       clog.Nop(),
		PollInterval: 10 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go client.Run(ctx)

	select {
	case <-client.Ready():
	case <-time.After(2 * time.Second):
		t.Fatal("Ready() did not close in time")
	}
	if v := client.Version(); v != 1 {
		t.Fatalf("Version() right after Ready() = %d, want 1", v)
	}
	if h := holder.Version(); h != 1 {
		t.Fatalf("Holder.Version() right after Ready() = %d, want 1", h)
	}

	waitForVersion(t, client, 4, 3*time.Second)
	if h := holder.Version(); h != 4 {
		t.Fatalf("Holder.Version() after recovery = %d, want 4", h)
	}

	mu.Lock()
	got := append([]string(nil), afterParams...)
	mu.Unlock()
	if len(got) < 5 {
		t.Fatalf("only %d requests observed, want at least 5: %v", len(got), got)
	}
	want := []string{"", "1", "2", "2", "2"}
	for i, w := range want {
		if got[i] != w {
			t.Errorf("afterParams[%d] = %q, want %q (full sequence: %v)", i, got[i], w, got)
		}
	}

	if f := client.ConsecutiveFailures(); f != 0 {
		t.Errorf("ConsecutiveFailures() after recovery = %d, want 0", f)
	}
	if age := client.LastRefreshAge(); age < 0 || age > 3*time.Second {
		t.Errorf("LastRefreshAge() = %v, want a small non-negative duration", age)
	}
}

// TestClientRefusesTableSignedByDifferentKey confirms a table that verifies against no key the
// client trusts is refused, never installed and never closes Ready, and that the client keeps
// retrying (the fallback poll) rather than giving up.
func TestClientRefusesTableSignedByDifferentKey(t *testing.T) {
	pub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	_, otherPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("generate other key: %v", err)
	}
	wrongKey := signTable(t, otherPriv, 1)

	var calls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&calls, 1)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		w.Write(wireJSON(t, wrongKey, 1))
	}))
	defer srv.Close()

	holder := NewHolder()
	client, err := NewClient(ClientConfig{
		CPURL:        srv.URL,
		Pubkey:       pub,
		Holder:       holder,
		Logger:       clog.Nop(),
		PollInterval: 5 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()
	client.Run(ctx)

	select {
	case <-client.Ready():
		t.Fatal("Ready() closed despite every served table failing verification")
	default:
	}
	if v := client.Version(); v != 0 {
		t.Errorf("Version() = %d, want 0: nothing should ever be accepted", v)
	}
	if n := atomic.LoadInt32(&calls); n < 2 {
		t.Errorf("calls = %d, want at least 2: the client should keep retrying", n)
	}
	if f := client.ConsecutiveFailures(); f == 0 {
		t.Error("ConsecutiveFailures() = 0, want > 0 after repeated verification failures")
	}
}

// TestNewClientValidation checks the constructor refuses an unusable config rather than
// producing a Client that will fail confusingly at Run time.
func TestNewClientValidation(t *testing.T) {
	pub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	holder := NewHolder()

	if _, err := NewClient(ClientConfig{Pubkey: pub, Holder: holder}); err == nil {
		t.Error("NewClient with no CPURL should error")
	}
	if _, err := NewClient(ClientConfig{CPURL: "http://x", Holder: holder}); err == nil {
		t.Error("NewClient with no Pubkey should error")
	}
	if _, err := NewClient(ClientConfig{CPURL: "http://x", Pubkey: pub}); err == nil {
		t.Error("NewClient with no Holder should error")
	}
	if _, err := NewClient(ClientConfig{CPURL: "http://x", Pubkey: pub, Holder: holder}); err != nil {
		t.Errorf("NewClient with a valid config should succeed: %v", err)
	}
}
