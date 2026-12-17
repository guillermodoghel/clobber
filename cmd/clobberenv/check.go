package main

import (
	"fmt"
	"sort"
	"strings"
)

// Report is the missing/unknown/ok count for one (service, tier) pair.
type Report struct {
	Service string
	Tier    string
	Missing []string
	Unknown []string
	OK      int
}

// RunCheck compares the manifest against the store, for every (service, tier) pair the manifest
// declares (narrowed by filterService/filterTier when non-empty), and against codeNames (the
// scripts/env-names.sh scan) for names read in code that the manifest never lists.
func RunCheck(vars []Var, store Store, codeNames []string, filterService, filterTier string) (reports []Report, stale []string, err error) {
	type key struct{ service, tier string }
	byKey := map[key][]Var{}
	for _, v := range vars {
		if filterService != "" && v.Service != filterService {
			continue
		}
		for _, t := range v.Tiers {
			if filterTier != "" && t != filterTier {
				continue
			}
			k := key{v.Service, t}
			byKey[k] = append(byKey[k], v)
		}
	}

	manifestNames := map[string]bool{}
	for _, v := range vars {
		manifestNames[v.Name] = true
	}
	for _, n := range codeNames {
		if !manifestNames[n] {
			stale = append(stale, n)
		}
	}
	sort.Strings(stale)

	var keys []key
	for k := range byKey {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].service != keys[j].service {
			return keys[i].service < keys[j].service
		}
		return keys[i].tier < keys[j].tier
	})

	for _, k := range keys {
		want := byKey[k]
		have, err := store.List(k.service, k.tier)
		if err != nil {
			return nil, nil, fmt.Errorf("list %s/%s: %w", k.service, k.tier, err)
		}

		wantNames := map[string]bool{}
		var missing []string
		ok := 0
		for _, v := range want {
			wantNames[v.Name] = true
			if _, present := have[v.Name]; present {
				ok++
			} else if v.Required {
				missing = append(missing, v.Name)
			}
		}
		var unknown []string
		for name := range have {
			if !wantNames[name] {
				unknown = append(unknown, name)
			}
		}
		sort.Strings(missing)
		sort.Strings(unknown)

		reports = append(reports, Report{
			Service: k.service,
			Tier:    k.tier,
			Missing: missing,
			Unknown: unknown,
			OK:      ok,
		})
	}
	return reports, stale, nil
}

// FormatCheck renders check's report lines. It returns (text, exitNonZero): exitNonZero is true
// when any missing, unknown or stale line has content, per the card's exit contract.
func FormatCheck(reports []Report, stale []string) (string, bool) {
	var b strings.Builder
	bad := false
	for _, r := range reports {
		if len(r.Missing) > 0 {
			bad = true
			fmt.Fprintf(&b, "missing: %s/%s: %s\n", r.Service, r.Tier, strings.Join(r.Missing, ", "))
		}
	}
	for _, r := range reports {
		if len(r.Unknown) > 0 {
			bad = true
			fmt.Fprintf(&b, "unknown: %s/%s: %s\n", r.Service, r.Tier, strings.Join(r.Unknown, ", "))
		}
	}
	if len(stale) > 0 {
		bad = true
		fmt.Fprintf(&b, "stale: %s\n", strings.Join(stale, ", "))
	}
	for _, r := range reports {
		fmt.Fprintf(&b, "ok: %s/%s: %d\n", r.Service, r.Tier, r.OK)
	}
	return b.String(), bad
}

// DoctorFinding names a variable and a shape verdict, deliberately carrying no value: doctor's
// whole point is reporting shapes without ever printing a byte of a secret.
type DoctorFinding struct {
	Name    string
	Service string
	Tier    string
	Verdict string
}

const (
	verdictSensitivePlaceholder = "sensitive_placeholder"
	verdictEmptyRequired        = "empty_required"
	verdictTruncated            = "truncated"
)

// sensitivePlaceholder is the literal string Vercel returns in place of a "Sensitive" variable's
// value: 11 characters, per the card.
const sensitivePlaceholder = "[SENSITIVE]"

// truncatedPrefixes are known secret prefixes with a minimum plausible total length; a shorter
// value under one of these prefixes looks like it was cut off in transit or at rest.
var truncatedPrefixes = []struct {
	prefix string
	minLen int
}{
	{"ck_live_", 20},
	{"ddpat_", 20},
}

// RunDoctor fetches values (never printed, only classified) and reports which readable=true
// variables came back as the sensitive placeholder, which required variables are empty, and
// which look truncated.
func RunDoctor(vars []Var, store Store) ([]DoctorFinding, error) {
	type key struct{ service, tier string }
	byKey := map[key][]Var{}
	for _, v := range vars {
		for _, t := range v.Tiers {
			k := key{v.Service, t}
			byKey[k] = append(byKey[k], v)
		}
	}

	var keys []key
	for k := range byKey {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].service != keys[j].service {
			return keys[i].service < keys[j].service
		}
		return keys[i].tier < keys[j].tier
	})

	var findings []DoctorFinding
	for _, k := range keys {
		have, err := store.List(k.service, k.tier)
		if err != nil {
			return nil, fmt.Errorf("list %s/%s: %w", k.service, k.tier, err)
		}
		for _, v := range byKey[k] {
			val, present := have[v.Name]
			if !present {
				continue
			}
			if v.Readable && val == sensitivePlaceholder {
				findings = append(findings, DoctorFinding{v.Name, k.service, k.tier, verdictSensitivePlaceholder})
			}
			if v.Required && val == "" {
				findings = append(findings, DoctorFinding{v.Name, k.service, k.tier, verdictEmptyRequired})
			}
			if looksTruncated(val) {
				findings = append(findings, DoctorFinding{v.Name, k.service, k.tier, verdictTruncated})
			}
		}
	}
	sort.Slice(findings, func(i, j int) bool {
		if findings[i].Service != findings[j].Service {
			return findings[i].Service < findings[j].Service
		}
		if findings[i].Tier != findings[j].Tier {
			return findings[i].Tier < findings[j].Tier
		}
		return findings[i].Name < findings[j].Name
	})
	return findings, nil
}

func looksTruncated(val string) bool {
	for _, p := range truncatedPrefixes {
		if strings.HasPrefix(val, p.prefix) && len(val) < p.minLen {
			return true
		}
	}
	return false
}

// FormatDoctor renders doctor's finding lines: names and verdicts only, never a value.
func FormatDoctor(findings []DoctorFinding) string {
	if len(findings) == 0 {
		return "doctor: ok\n"
	}
	var b strings.Builder
	for _, f := range findings {
		fmt.Fprintf(&b, "%s: %s/%s: %s\n", f.Verdict, f.Service, f.Tier, f.Name)
	}
	return b.String()
}
