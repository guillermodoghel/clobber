package gateway

import (
	"encoding/base64"
	"testing"
)

// FeedTokenTenant reads the plaintext tenant out of an ft_ token without the secret and without
// checking the signature. Minting and full verification live in the feed package (which imports
// this one), so the round-trip test lives there (feed/credential_test.go); this file pins the
// decoder's own edge cases: it never panics or trusts a shape it cannot fully parse.
func TestFeedTokenTenantOnMalformedInput(t *testing.T) {
	for _, s := range []string{
		"",
		"ck_test_wrongprefix",
		"ft_",
		"ft_missingdot",
		"ft_" + base64.RawURLEncoding.EncodeToString([]byte("{not json")) + ".sig",
		"ft_" + base64.RawURLEncoding.EncodeToString([]byte(`{"m":"X"}`)) + ".sig", // no "t"
		"ft_not-base64!!!.sig",
	} {
		if got, ok := FeedTokenTenant(s); ok {
			t.Fatalf("FeedTokenTenant(%q) = %q, true; want false", s, got)
		}
	}
}

func TestFeedTokenTenantDecodesPlaintextTenant(t *testing.T) {
	payload := `{"t":"env_direct","m":"TOKENIZED","e":9999999999,"kh":"abc"}`
	tok := "ft_" + base64.RawURLEncoding.EncodeToString([]byte(payload)) + ".ignored-signature"
	got, ok := FeedTokenTenant(tok)
	if !ok || got != "env_direct" {
		t.Fatalf("FeedTokenTenant(%q) = %q, %v; want env_direct, true", tok, got, ok)
	}
}
