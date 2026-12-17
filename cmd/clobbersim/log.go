package main

// The level ladder, self contained because it has to be: sim_test.go's import test forbids this
// binary from depending on anything of the platform, internal/clog included, and that rule is the
// whole reason clobbersim counts as honest dogfooding. So the vocabulary is copied rather than
// imported, deliberately identical to clobberd's: debug, info, warn, error, read from -log-level
// or CLOBBER_LOG_LEVEL. An operator who knows how to turn one of the two binaries up already
// knows how to turn the other one up, and DEBUG=1 is the shorthand for the one level anybody
// reaches for in anger.
//
// Everything that runs in this process writes through one `logf func(string, ...any)`, which is
// the info level and stays exactly what it was. Levels arrive as debugf(logf, ...), a package
// function rather than a method, so no bot's constructor had to grow a second logger to gain a
// debug line.

import (
	"fmt"
	"os"
	"strings"
	"sync/atomic"
	"time"
)

type level int32

const (
	levelDebug level = iota
	levelInfo
	levelWarn
	levelError
)

var levelNames = map[string]level{
	"debug": levelDebug,
	"info":  levelInfo,
	"warn":  levelWarn,
	"error": levelError,
}

// floor is the process wide level, set once before any bot starts and read from every goroutine
// after. Atomic rather than a plain int because the tests set it while bots are running.
var floor atomic.Int32

func setLevel(l level) { floor.Store(int32(l)) }

func enabled(l level) bool { return int32(l) >= floor.Load() }

// parseLevel reads clobberd's comma separated spec. The encoder tokens are accepted and ignored
// (this binary has one encoder, plain lines for a human at a terminal), and anything else is an
// error rather than a silent fallback: a typo in a verbosity flag that leaves the process quiet
// is the worst possible answer, because it looks like nothing is happening.
func parseLevel(spec string) (level, error) {
	out := levelInfo
	for _, raw := range strings.Split(spec, ",") {
		tok := strings.ToLower(strings.TrimSpace(raw))
		switch tok {
		case "", "json", "console", "pretty":
			continue
		}
		l, ok := levelNames[tok]
		if !ok {
			return levelInfo, fmt.Errorf("unknown log level %q: debug, info, warn or error", tok)
		}
		out = l
	}
	return out, nil
}

// resolveLevel is the precedence: the flag, then CLOBBER_LOG_LEVEL, then DEBUG=1, then info.
// DEBUG is read here rather than at the call sites so that "how do I see more" has exactly one
// answer no matter which of the three an operator reaches for.
func resolveLevel(flagSpec, envSpec, debugEnv string) (level, error) {
	if strings.TrimSpace(flagSpec) != "" {
		return parseLevel(flagSpec)
	}
	if strings.TrimSpace(envSpec) != "" {
		return parseLevel(envSpec)
	}
	switch strings.ToLower(strings.TrimSpace(debugEnv)) {
	case "1", "true", "yes":
		return levelDebug, nil
	}
	return levelInfo, nil
}

func levelName(l level) string {
	for name, v := range levelNames {
		if v == l {
			return name
		}
	}
	return "info"
}

// debugf writes through the caller's own logf, so a fleet bot's "[env_x] " prefix survives, and
// costs a single atomic load when the level is off.
func debugf(logf func(string, ...any), format string, args ...any) {
	atf(logf, levelDebug, format, args...)
}

// warnf and errorf are the two levels this binary never had, and their absence is why an hour of
// the demo cell's log showed every one of these at info:
//
//	clobbersim: taker on RAIN-BA-0831: Get ".../book?depth=2": dial tcp: connection refused
//
// The cell being down is not information, and it is not a level anybody can filter on either:
// clobberd writes JSON with a level field, this binary writes plain lines for a human at a
// terminal (see the package comment), so the level has to be IN the line or it does not exist.
// It goes in front, in the same shape debugf has always used.
func warnf(logf func(string, ...any), format string, args ...any) {
	atf(logf, levelWarn, format, args...)
}

func errorf(logf func(string, ...any), format string, args ...any) {
	atf(logf, levelError, format, args...)
}

// atf writes one line at a chosen level, for the callers that pick the level from how long
// something has been failing (see streak in routine.go). Info is the level logf itself already
// means, so it is written unadorned and every line that exists today is unchanged.
func atf(logf func(string, ...any), l level, format string, args ...any) {
	if !enabled(l) {
		return
	}
	if l == levelInfo {
		logf(format, args...)
		return
	}
	logf(levelName(l)+": "+format, args...)
}

// envLogSpec is what main reads for the two environment forms. Split out so the tests can drive
// resolveLevel without touching the process environment.
func envLogSpec() (string, string) {
	return os.Getenv("CLOBBER_LOG_LEVEL"), os.Getenv("DEBUG")
}

// startupLine is what the process says about itself before it does anything. Until this existed a
// running sim never named its own configuration: the log opened on whatever the first bot did, so
// the rate, the bankroll and the mode it was running in could only be recovered from the unit
// file, and only if the unit file was still the one it started with.
func startupLine(cfg config, lvl level) string {
	var mode []string
	if cfg.bootstrapSolada {
		mode = append(mode, "bootstrap-solada")
	}
	if cfg.key != "" {
		mode = append(mode, "static key")
	}
	if cfg.targetsURL != "" {
		mode = append(mode, "fleet")
	}
	if cfg.cross.on {
		mode = append(mode, "cross maker on "+cfg.cross.market)
	}
	if len(mode) == 0 {
		mode = append(mode, "nothing configured")
	}
	// The two settings CLO-194 added belong here for the reason the rest of the line exists: a
	// shallow book is either the plan being shrunk by the budget or the position being read too
	// slowly, and both of those are configuration an operator should not have to go and find.
	return fmt.Sprintf("starting: %s, mode %s, rate %.0f/s, bankroll %s, levels %d, "+
		"quote budget %d%% of available, positions every %s, requote %s, "+
		"taker %.2f/s, vol %.1f, discover %s, stats %s, seed %d, log %s",
		cfg.baseURL, strings.Join(mode, " + "), cfg.rate, cfg.bankroll, cfg.levels,
		cfg.budgetPct, positionEvery(cfg.position), cfg.requote,
		cfg.takerRate, cfg.vol, cfg.discover, cfg.stats, cfg.seed, levelName(lvl))
}

// positionEvery is what the wallet will actually use, not what the flag literally says: zero means
// the default, and a startup line that printed "0s" would be describing a cadence nothing runs at.
func positionEvery(d time.Duration) time.Duration {
	if d <= 0 {
		return walletEvery
	}
	return d
}

// trimZeros makes a wire decimal scannable without lying about it: "100000.000000" reads
// "100000" and "12.500" reads "12.5", and nothing that changes the value is ever removed. Display
// only, and only in the lines a human reads at a glance; anything the bots compute with goes
// through decimal.go.
func trimZeros(s string) string {
	if !strings.Contains(s, ".") {
		return s
	}
	s = strings.TrimRight(s, "0")
	return strings.TrimSuffix(s, ".")
}
