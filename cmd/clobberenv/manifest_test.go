package main

import (
	"strings"
	"testing"
)

const fixtureManifest = `
# a comment before the first entry
[[var]]
name     = "CLOBBER_ADMIN_TOKEN"
service  = "clobberd"
tiers    = ["production", "preview"]
required = true
readable = true
consumer = "gateway admin listener"
doc      = "Operator token."

[[var]]
name     = "CLOBBER_ATTEST_KEY"
service  = "clobberd"
tiers    = ["production"]
required = false
readable = false
consumer = "gateway attestation endpoint"
doc      = "Optional signer key."
`

func TestParseManifest(t *testing.T) {
	vars, err := parseManifest(strings.NewReader(fixtureManifest))
	if err != nil {
		t.Fatalf("parseManifest: %v", err)
	}
	if len(vars) != 2 {
		t.Fatalf("got %d vars, want 2", len(vars))
	}

	got := vars[0]
	want := Var{
		Name:     "CLOBBER_ADMIN_TOKEN",
		Service:  "clobberd",
		Tiers:    []string{"production", "preview"},
		Required: true,
		Readable: true,
		Consumer: "gateway admin listener",
		Doc:      "Operator token.",
	}
	if got.Name != want.Name || got.Service != want.Service || got.Required != want.Required ||
		got.Readable != want.Readable || got.Consumer != want.Consumer || got.Doc != want.Doc {
		t.Fatalf("got %+v, want %+v", got, want)
	}
	if len(got.Tiers) != 2 || got.Tiers[0] != "production" || got.Tiers[1] != "preview" {
		t.Fatalf("got tiers %v, want [production preview]", got.Tiers)
	}

	if vars[1].Required {
		t.Fatalf("second var: required=true, want false")
	}
}

func TestParseManifestMalformedLine(t *testing.T) {
	bad := "[[var]]\nname CLOBBER_X\n"
	if _, err := parseManifest(strings.NewReader(bad)); err == nil {
		t.Fatal("expected an error for a line with no =, got nil")
	}
}

func TestParseManifestMissingTiers(t *testing.T) {
	bad := `[[var]]
name     = "CLOBBER_X"
service  = "clobberd"
tiers    = []
required = true
readable = true
consumer = "x"
doc      = "x"
`
	if _, err := parseManifest(strings.NewReader(bad)); err == nil {
		t.Fatal("expected an error for a var with no tiers, got nil")
	}
}

func TestParseManifestUnknownKey(t *testing.T) {
	bad := "[[var]]\nname = \"CLOBBER_X\"\nbogus = \"y\"\n"
	if _, err := parseManifest(strings.NewReader(bad)); err == nil {
		t.Fatal("expected an error for an unknown key, got nil")
	}
}

func TestLoadRealManifest(t *testing.T) {
	vars, err := LoadManifest("../../deploy/env/manifest.toml")
	if err != nil {
		t.Fatalf("LoadManifest(deploy/env/manifest.toml): %v", err)
	}
	if len(vars) == 0 {
		t.Fatal("got 0 vars from the real manifest")
	}
	for _, v := range vars {
		if err := validateVar(v); err != nil {
			t.Errorf("real manifest entry failed validation: %v", err)
		}
	}
}
