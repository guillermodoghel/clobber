package main

import (
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"strings"
)

const manifestPath = "deploy/env/manifest.toml"

func main() {
	os.Exit(run(os.Args[1:]))
}

func run(args []string) int {
	if len(args) < 1 {
		usage()
		return 2
	}
	switch args[0] {
	case "check":
		return runCheckCmd(args[1:])
	case "doctor":
		return runDoctorCmd(args[1:])
	default:
		usage()
		return 2
	}
}

func usage() {
	fmt.Fprintln(os.Stderr, "usage: clobberenv check [--service NAME] [--tier production|preview|development]")
	fmt.Fprintln(os.Stderr, "       clobberenv doctor")
}

func runCheckCmd(args []string) int {
	fs := flag.NewFlagSet("check", flag.ExitOnError)
	service := fs.String("service", "", "restrict to one service")
	tier := fs.String("tier", "", "restrict to one tier (production|preview|development)")
	fs.Parse(args)

	vars, err := LoadManifest(manifestPath)
	if err != nil {
		fmt.Fprintln(os.Stderr, "clobberenv:", err)
		return 1
	}
	store, err := newStoreFromEnv()
	if err != nil {
		fmt.Fprintln(os.Stderr, "clobberenv:", err)
		return 1
	}
	codeNames, err := staleScan()
	if err != nil {
		fmt.Fprintln(os.Stderr, "clobberenv:", err)
		return 1
	}

	reports, stale, err := RunCheck(vars, store, codeNames, *service, *tier)
	if err != nil {
		fmt.Fprintln(os.Stderr, "clobberenv:", err)
		return 1
	}

	text, bad := FormatCheck(reports, stale)
	fmt.Print(text)
	if bad {
		return 1
	}
	return 0
}

func runDoctorCmd(args []string) int {
	fs := flag.NewFlagSet("doctor", flag.ExitOnError)
	fs.Parse(args)

	vars, err := LoadManifest(manifestPath)
	if err != nil {
		fmt.Fprintln(os.Stderr, "clobberenv:", err)
		return 1
	}
	store, err := newStoreFromEnv()
	if err != nil {
		fmt.Fprintln(os.Stderr, "clobberenv:", err)
		return 1
	}
	findings, err := RunDoctor(vars, store)
	if err != nil {
		fmt.Fprintln(os.Stderr, "clobberenv:", err)
		return 1
	}

	fmt.Print(FormatDoctor(findings))
	if len(findings) > 0 {
		return 1
	}
	return 0
}

func newStoreFromEnv() (Store, error) {
	token, err := loadToken()
	if err != nil {
		return nil, err
	}
	teamID := os.Getenv("VERCEL_TEAM_ID")
	slug := os.Getenv("VERCEL_TEAM_SLUG")
	return newVercelStore(token, teamID, slug), nil
}

// staleScan runs the same code-name scan scripts/env-names.sh uses, so `clobberenv check` and
// that script agree on what "referenced in code" means, and reports names in code that the
// manifest does not list. The script itself is a pass/fail gate; run() reads its stderr instead
// of trusting its exit code.
func staleScan() ([]string, error) {
	cmd := exec.Command("scripts/env-names.sh")
	var stderr strings.Builder
	cmd.Stderr = &stderr
	err := cmd.Run()
	if err != nil {
		var exitErr *exec.ExitError
		if !errors.As(err, &exitErr) {
			return nil, fmt.Errorf("env-names.sh: %w", err)
		}
	}
	return parseEnvNamesStderr(stderr.String()), nil
}

func parseEnvNamesStderr(s string) []string {
	const header = "env-names: referenced in code but missing from"
	var names []string
	inList := false
	for _, line := range strings.Split(s, "\n") {
		if strings.HasPrefix(line, header) {
			inList = true
			continue
		}
		if !inList {
			continue
		}
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		names = append(names, line)
	}
	return names
}
