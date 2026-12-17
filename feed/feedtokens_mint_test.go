package feed

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/clobberhq/clobber/engine"
	"github.com/clobberhq/clobber/gateway"
)

// The whole loop the contract describes: the backend mints a token over REST with an ordinary
// key, the browser authenticates the feed with it, and gets that market's public channels and
// nothing else. Minting and verification share one secret, injected on both sides by the
// composition (clobberd), which is what this test reproduces.
func TestFeedTokenMintedOverRESTAuthenticatesTheFeed(t *testing.T) {
	secret := []byte("test-ft-secret")
	f := newFx(t, WithFeedTokenSecret(secret))
	f.market("TOKENIZED")

	rest := gateway.NewServer(f.cell)
	gateway.RegisterV1(rest, f.cell, gateway.WithFeedTokens(
		func(tn engine.TenantID, m engine.MarketID, kh [32]byte, exp time.Time) string {
			return MintFeedToken(secret, tn, m, kh, exp)
		}))

	// Mint with the tenant's key.
	req := httptest.NewRequest("POST", "/v1/feed_tokens", strings.NewReader(`{"market":"TOKENIZED"}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+f.admin.Secret)
	rec := httptest.NewRecorder()
	rest.ServeHTTP(rec, req)
	if rec.Code != http.StatusCreated {
		t.Fatalf("mint: %d %s", rec.Code, rec.Body.String())
	}
	var minted struct {
		FeedToken string `json:"feed_token"`
		Market    string `json:"market"`
		ExpiresAt string `json:"expires_at"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &minted); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if !strings.HasPrefix(minted.FeedToken, "ft_") || minted.Market != "TOKENIZED" {
		t.Fatalf("minted: %+v", minted)
	}
	exp, err := time.Parse(time.RFC3339, minted.ExpiresAt)
	if err != nil || time.Until(exp) > 16*time.Minute || time.Until(exp) < 14*time.Minute {
		t.Fatalf("expiry: %v (%v)", minted.ExpiresAt, err)
	}

	// The token authenticates the feed, and the grant serves its market's public channels: a
	// book subscription answers with the snapshot.
	w := dial(t, f.url)
	w.send(map[string]any{"op": "auth", "feed_token": minted.FeedToken})
	w.readUntil(func(m map[string]any) bool { return m["type"] == "authenticated" })
	w.subscribe([]string{"book"}, []string{"TOKENIZED"})
	snap := w.readUntil(func(m map[string]any) bool { return m["type"] == "snapshot" })
	if snap["market"] != "TOKENIZED" {
		t.Fatalf("snapshot: %v", snap)
	}
}
