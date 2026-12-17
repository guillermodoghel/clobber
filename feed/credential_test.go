package feed

// FeedTokenTenant (gateway.FeedTokenTenant) reads the plaintext tenant out of an ft_ token so a
// router can pick a cell before it holds that cell's secret. These tests pin the two halves of
// that contract: the plaintext read works without the secret, and tampering with the plaintext
// still fails signature verification at the feed, which is where authorization actually lives.

import (
	"encoding/base64"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/clobberhq/clobber/engine"
	"github.com/clobberhq/clobber/gateway"
)

func TestFeedTokenTenantReadsTheMintedTenant(t *testing.T) {
	t.Parallel()
	secret := []byte("test-router-secret")
	tenant := engine.TenantID("env_routed")
	tok := MintFeedToken(secret, tenant, engine.MarketID("TOKENIZED"),
		gateway.HashKey("whatever"), time.Now().Add(15*time.Minute))

	got, ok := gateway.FeedTokenTenant(tok)
	if !ok || got != tenant {
		t.Fatalf("FeedTokenTenant(%q) = %q, %v; want %q, true", tok, got, ok, tenant)
	}
}

func TestFeedTokenTenantOnGarbageReturnsFalse(t *testing.T) {
	t.Parallel()
	for _, s := range []string{
		"",
		"not-a-feed-token",
		"ft_",
		"ft_nodothere",
		"ft_" + base64.RawURLEncoding.EncodeToString([]byte("not json")) + ".sig",
		"ck_test_wrongkind",
	} {
		if got, ok := gateway.FeedTokenTenant(s); ok {
			t.Fatalf("FeedTokenTenant(%q) = %q, true; want false", s, got)
		}
	}
}

// A tampered tenant in the plaintext still fails verification at the feed: the HMAC covers the
// whole payload, so rewriting "t" without the secret breaks the signature. FeedTokenTenant will
// happily report the tampered tenant back (it is a routing hint, never an authorization), but
// the feed's own verifyFeedToken, exercised here over a real socket, rejects the token outright.
func TestFeedTokenTamperedTenantFailsFeedVerification(t *testing.T) {
	t.Parallel()
	secret := []byte("test-tamper-secret")
	f := newFx(t, WithFeedTokenSecret(secret))
	mkt := f.market("TOKENIZED")
	mintHash := gateway.HashKey(f.admin.Secret)

	tok := MintFeedToken(secret, f.tenant, mkt, mintHash, time.Now().Add(15*time.Minute))
	tampered := tamperTenant(t, tok, "env_someone_else")

	// The plaintext half now names a different tenant: FeedTokenTenant, which never checks the
	// signature, reports whatever the plaintext says.
	if got, ok := gateway.FeedTokenTenant(tampered); !ok || got != engine.TenantID("env_someone_else") {
		t.Fatalf("FeedTokenTenant(tampered) = %q, %v; want env_someone_else, true", got, ok)
	}

	// The feed still verifies the signature over the original payload, so the tampered token is
	// rejected the same way any forged credential is.
	w := dial(t, f.url)
	w.send(map[string]any{"op": "auth", "feed_token": tampered})
	w.expectClose(closeAuthFailed)
}

// tamperTenant rewrites the "t" field of an ft_ token's plaintext half, leaving the signature
// untouched, so the result decodes cleanly but no longer matches its own HMAC.
func tamperTenant(t *testing.T, token, newTenant string) string {
	t.Helper()
	body, ok := strings.CutPrefix(token, "ft_")
	if !ok {
		t.Fatalf("not a feed token: %q", token)
	}
	payloadB64, sigB64, ok := strings.Cut(body, ".")
	if !ok {
		t.Fatalf("malformed feed token: %q", token)
	}
	raw, err := base64.RawURLEncoding.DecodeString(payloadB64)
	if err != nil {
		t.Fatalf("decode payload: %v", err)
	}
	var p map[string]any
	if err := json.Unmarshal(raw, &p); err != nil {
		t.Fatalf("unmarshal payload: %v", err)
	}
	p["t"] = newTenant
	rewritten, err := json.Marshal(p)
	if err != nil {
		t.Fatalf("marshal payload: %v", err)
	}
	return "ft_" + base64.RawURLEncoding.EncodeToString(rewritten) + "." + sigB64
}
