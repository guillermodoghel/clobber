package main

import (
	"fmt"
	"strings"
	"testing"
)

// fakeStore is the Store used by every test in this file: keyed by "service/tier", never touching
// a network.
type fakeStore struct {
	data map[string]map[string]string
}

func (s *fakeStore) List(service, tier string) (map[string]string, error) {
	have, ok := s.data[service+"/"+tier]
	if !ok {
		return map[string]string{}, nil
	}
	return have, nil
}

func fixtureVars() []Var {
	return []Var{
		{
			Name: "CLOBBER_ADMIN_TOKEN", Service: "clobberd", Tiers: []string{"production", "preview"},
			Required: true, Readable: true, Consumer: "gateway", Doc: "admin token",
		},
		{
			Name: "CLOBBER_DSN", Service: "clobberd", Tiers: []string{"production", "preview"},
			Required: true, Readable: true, Consumer: "projection writer", Doc: "postgres dsn",
		},
		{
			Name: "CLOBBER_LOG_LEVEL", Service: "clobberd", Tiers: []string{"production", "preview"},
			Required: false, Readable: true, Consumer: "logger", Doc: "log level",
		},
		{
			Name: "CP_URL", Service: "dashboard", Tiers: []string{"production"},
			Required: true, Readable: false, Consumer: "cp-client", Doc: "control plane url",
		},
	}
}

func TestRunCheckMissing(t *testing.T) {
	store := &fakeStore{data: map[string]map[string]string{
		"clobberd/production": {
			// CLOBBER_ADMIN_TOKEN absent: required, so it must be reported missing.
			"CLOBBER_DSN": "postgres://x",
		},
		"clobberd/preview": {
			"CLOBBER_ADMIN_TOKEN": "tok",
			"CLOBBER_DSN":         "postgres://y",
		},
		"dashboard/production": {
			"CP_URL": "https://cp",
		},
	}}

	reports, _, err := RunCheck(fixtureVars(), store, nil, "", "")
	if err != nil {
		t.Fatalf("RunCheck: %v", err)
	}

	found := false
	for _, r := range reports {
		if r.Service == "clobberd" && r.Tier == "production" {
			found = true
			if len(r.Missing) != 1 || r.Missing[0] != "CLOBBER_ADMIN_TOKEN" {
				t.Fatalf("got missing %v, want [CLOBBER_ADMIN_TOKEN]", r.Missing)
			}
		}
	}
	if !found {
		t.Fatal("no report for clobberd/production")
	}
}

func TestRunCheckUnknown(t *testing.T) {
	store := &fakeStore{data: map[string]map[string]string{
		"clobberd/production": {
			"CLOBBER_ADMIN_TOKEN": "tok",
			"CLOBBER_DSN":         "postgres://x",
			"SOME_LEFTOVER_VAR":   "oops",
		},
		"clobberd/preview": {
			"CLOBBER_ADMIN_TOKEN": "tok",
			"CLOBBER_DSN":         "postgres://y",
		},
		"dashboard/production": {
			"CP_URL": "https://cp",
		},
	}}

	reports, _, err := RunCheck(fixtureVars(), store, nil, "", "")
	if err != nil {
		t.Fatalf("RunCheck: %v", err)
	}

	for _, r := range reports {
		if r.Service == "clobberd" && r.Tier == "production" {
			if len(r.Unknown) != 1 || r.Unknown[0] != "SOME_LEFTOVER_VAR" {
				t.Fatalf("got unknown %v, want [SOME_LEFTOVER_VAR]", r.Unknown)
			}
			return
		}
	}
	t.Fatal("no report for clobberd/production")
}

func TestRunCheckStale(t *testing.T) {
	store := &fakeStore{}
	codeNames := []string{"CLOBBER_ADMIN_TOKEN", "CLOBBER_SOMETHING_NEW"}

	_, stale, err := RunCheck(fixtureVars(), store, codeNames, "", "")
	if err != nil {
		t.Fatalf("RunCheck: %v", err)
	}
	if len(stale) != 1 || stale[0] != "CLOBBER_SOMETHING_NEW" {
		t.Fatalf("got stale %v, want [CLOBBER_SOMETHING_NEW]", stale)
	}
}

func TestRunCheckOK(t *testing.T) {
	store := &fakeStore{data: map[string]map[string]string{
		"clobberd/production": {
			"CLOBBER_ADMIN_TOKEN": "tok",
			"CLOBBER_DSN":         "postgres://x",
			"CLOBBER_LOG_LEVEL":   "info",
		},
	}}
	reports, _, err := RunCheck(fixtureVars(), store, nil, "clobberd", "production")
	if err != nil {
		t.Fatalf("RunCheck: %v", err)
	}
	if len(reports) != 1 {
		t.Fatalf("got %d reports, want 1 (filtered to clobberd/production)", len(reports))
	}
	if reports[0].OK != 3 {
		t.Fatalf("got ok=%d, want 3", reports[0].OK)
	}
	if len(reports[0].Missing) != 0 || len(reports[0].Unknown) != 0 {
		t.Fatalf("expected a clean report, got %+v", reports[0])
	}
}

func TestRunCheckFilters(t *testing.T) {
	store := &fakeStore{data: map[string]map[string]string{
		"dashboard/production": {"CP_URL": "https://cp"},
	}}
	reports, _, err := RunCheck(fixtureVars(), store, nil, "dashboard", "")
	if err != nil {
		t.Fatalf("RunCheck: %v", err)
	}
	for _, r := range reports {
		if r.Service != "dashboard" {
			t.Fatalf("filter --service dashboard leaked service %q", r.Service)
		}
	}
}

func TestFormatCheckExitsNonZeroOnMissing(t *testing.T) {
	reports := []Report{{Service: "clobberd", Tier: "production", Missing: []string{"CLOBBER_ADMIN_TOKEN"}, OK: 1}}
	text, bad := FormatCheck(reports, nil)
	if !bad {
		t.Fatal("expected bad=true with a missing entry")
	}
	if !strings.Contains(text, "missing: clobberd/production: CLOBBER_ADMIN_TOKEN") {
		t.Fatalf("output missing the expected line: %q", text)
	}
}

func TestFormatCheckCleanExitsZero(t *testing.T) {
	reports := []Report{{Service: "clobberd", Tier: "production", OK: 3}}
	_, bad := FormatCheck(reports, nil)
	if bad {
		t.Fatal("expected bad=false with no missing, unknown or stale entries")
	}
}

func TestRunDoctorSensitivePlaceholder(t *testing.T) {
	const secretValue = "sk_live_this_is_a_real_secret_value_never_printed"
	store := &fakeStore{data: map[string]map[string]string{
		"clobberd/production": {
			"CLOBBER_ADMIN_TOKEN": sensitivePlaceholder, // readable=true but store hid it
			"CLOBBER_DSN":         secretValue,
		},
	}}
	vars := []Var{
		{Name: "CLOBBER_ADMIN_TOKEN", Service: "clobberd", Tiers: []string{"production"}, Required: true, Readable: true},
		{Name: "CLOBBER_DSN", Service: "clobberd", Tiers: []string{"production"}, Required: true, Readable: true},
	}

	findings, err := RunDoctor(vars, store)
	if err != nil {
		t.Fatalf("RunDoctor: %v", err)
	}
	if len(findings) != 1 || findings[0].Name != "CLOBBER_ADMIN_TOKEN" || findings[0].Verdict != verdictSensitivePlaceholder {
		t.Fatalf("got findings %+v, want one sensitive_placeholder finding for CLOBBER_ADMIN_TOKEN", findings)
	}

	// The whole point of doctor: never print a value. Assert the real secret value that flowed
	// through the fake store never appears in the finding or its formatted output.
	out := FormatDoctor(findings)
	if strings.Contains(out, secretValue) || strings.Contains(fmt.Sprintf("%+v", findings), secretValue) {
		t.Fatalf("doctor output leaked a value: %q", out)
	}
}

func TestRunDoctorEmptyRequired(t *testing.T) {
	store := &fakeStore{data: map[string]map[string]string{
		"clobberd/production": {"CLOBBER_ADMIN_TOKEN": ""},
	}}
	vars := []Var{
		{Name: "CLOBBER_ADMIN_TOKEN", Service: "clobberd", Tiers: []string{"production"}, Required: true, Readable: true},
	}
	findings, err := RunDoctor(vars, store)
	if err != nil {
		t.Fatalf("RunDoctor: %v", err)
	}
	if len(findings) != 1 || findings[0].Verdict != verdictEmptyRequired {
		t.Fatalf("got findings %+v, want one empty_required finding", findings)
	}
}

func TestRunDoctorTruncated(t *testing.T) {
	store := &fakeStore{data: map[string]map[string]string{
		"clobberd/production": {"CLOBBER_ADMIN_TOKEN": "ck_live_short"},
	}}
	vars := []Var{
		{Name: "CLOBBER_ADMIN_TOKEN", Service: "clobberd", Tiers: []string{"production"}, Required: false, Readable: true},
	}
	findings, err := RunDoctor(vars, store)
	if err != nil {
		t.Fatalf("RunDoctor: %v", err)
	}
	if len(findings) != 1 || findings[0].Verdict != verdictTruncated {
		t.Fatalf("got findings %+v, want one truncated finding", findings)
	}
}

func TestRunDoctorClean(t *testing.T) {
	store := &fakeStore{data: map[string]map[string]string{
		"clobberd/production": {"CLOBBER_ADMIN_TOKEN": "a-perfectly-normal-value"},
	}}
	vars := []Var{
		{Name: "CLOBBER_ADMIN_TOKEN", Service: "clobberd", Tiers: []string{"production"}, Required: true, Readable: true},
	}
	findings, err := RunDoctor(vars, store)
	if err != nil {
		t.Fatalf("RunDoctor: %v", err)
	}
	if len(findings) != 0 {
		t.Fatalf("got findings %+v, want none", findings)
	}
	if FormatDoctor(findings) != "doctor: ok\n" {
		t.Fatalf("got %q, want \"doctor: ok\\n\"", FormatDoctor(findings))
	}
}

func TestParseEnvNamesStderr(t *testing.T) {
	stderr := "env-names: referenced in code but missing from deploy/env/manifest.toml:\nCLOBBER_FOO\nCLOBBER_BAR\n"
	got := parseEnvNamesStderr(stderr)
	if len(got) != 2 || got[0] != "CLOBBER_FOO" || got[1] != "CLOBBER_BAR" {
		t.Fatalf("got %v, want [CLOBBER_FOO CLOBBER_BAR]", got)
	}
}

func TestParseEnvNamesStderrClean(t *testing.T) {
	got := parseEnvNamesStderr("env-names: ok, 40 code-referenced names covered, 200 total in manifest\n")
	if len(got) != 0 {
		t.Fatalf("got %v, want none (no missing-from header present)", got)
	}
}
