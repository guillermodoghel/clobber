package main

import (
	"strings"
	"testing"
	"time"
)

func TestResolveLevel(t *testing.T) {
	cases := []struct {
		name                    string
		flag, envSpec, debugEnv string
		want                    level
		wantErr                 bool
	}{
		{name: "default is info", want: levelInfo},
		{name: "the flag wins", flag: "debug", envSpec: "error", debugEnv: "1", want: levelDebug},
		{name: "then the env spec", envSpec: "warn", debugEnv: "1", want: levelWarn},
		{name: "then DEBUG=1", debugEnv: "1", want: levelDebug},
		{name: "DEBUG=true is the same thing", debugEnv: "true", want: levelDebug},
		{name: "DEBUG=0 is not a level", debugEnv: "0", want: levelInfo},
		{name: "clobberd's encoder token is accepted and ignored", flag: "debug,console", want: levelDebug},
		{name: "a typo is an error, never a quiet process", flag: "verbose", wantErr: true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, err := resolveLevel(c.flag, c.envSpec, c.debugEnv)
			if c.wantErr {
				if err == nil {
					t.Fatalf("resolveLevel(%q, %q, %q) accepted a typo", c.flag, c.envSpec, c.debugEnv)
				}
				return
			}
			if err != nil {
				t.Fatalf("resolveLevel: %v", err)
			}
			if got != c.want {
				t.Fatalf("resolveLevel(%q, %q, %q) = %s, want %s",
					c.flag, c.envSpec, c.debugEnv, levelName(got), levelName(c.want))
			}
		})
	}
}

// The gate is the whole point of the debug lines: at info they must cost nothing and say nothing,
// and at debug they must carry the caller's own prefix, which is what keeps a fleet bot's
// "[env_x] " on its debug output.
func TestDebugfGate(t *testing.T) {
	restore := floor.Load()
	defer floor.Store(restore)

	var lines []string
	logf := func(format string, args ...any) {
		lines = append(lines, "[env_x] "+format)
	}

	setLevel(levelInfo)
	debugf(logf, "placed %s", "an order")
	if len(lines) != 0 {
		t.Fatalf("info level wrote a debug line: %q", lines)
	}

	setLevel(levelDebug)
	debugf(logf, "placed %s", "an order")
	if len(lines) != 1 || !strings.HasPrefix(lines[0], "[env_x] debug: ") {
		t.Fatalf("debug level wrote %q", lines)
	}
}

func TestTrimZeros(t *testing.T) {
	for in, want := range map[string]string{
		"100000.000000": "100000",
		"12.500":        "12.5",
		"0.61":          "0.61",
		"100000":        "100000",
		"0.000001":      "0.000001",
	} {
		if got := trimZeros(in); got != want {
			t.Errorf("trimZeros(%q) = %q, want %q", in, got, want)
		}
	}
}

// The startup line has one job: an operator reading the log a week later can tell what the process
// was configured with without finding the unit file it was started from.
func TestStartupLine(t *testing.T) {
	cfg := config{
		baseURL: "http://127.0.0.1:8080", key: "ck_test_abc", rate: 8, bankroll: "100000",
		levels: 5, budgetPct: 25, requote: 2 * time.Second, takerRate: 0.5, vol: 1,
		discover: time.Minute, stats: time.Minute, seed: 1,
	}
	cfg.cross.on = true
	cfg.cross.market = "SOL-ADA"

	line := startupLine(cfg, levelInfo)
	for _, want := range []string{
		"http://127.0.0.1:8080", "static key", "cross maker on SOL-ADA",
		"rate 8/s", "bankroll 100000", "levels 5", "quote budget 25% of available",
		"positions every 3s", "requote 2s", "taker 0.50/s",
		"discover 1m0s", "stats 1m0s", "seed 1", "log info",
	} {
		if !strings.Contains(line, want) {
			t.Errorf("startup line is missing %q:\n%s", want, line)
		}
	}
	if strings.Contains(line, "ck_test_abc") {
		t.Errorf("the startup line names the key:\n%s", line)
	}
}
