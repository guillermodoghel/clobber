package gateway

import (
	stderrors "errors"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/clobberhq/clobber/engine"
)

// The production side of the ledger invariant.
//
// CLAUDE.md: "an internal invariant checker (sum of all entries per currency per tenant is
// conserved) runs in debug builds after every command and in production after every snapshot. The
// docs claim 'the invariant holds at write time'; make that literally true." The debug half has
// always been there (engine.State.Apply, behind InvariantChecksEnabled). This file is the
// production half, which until now did not exist: a release build never called the checker at all,
// so the promise the docs make to customers was carried by a build tag nobody ships.
//
// Where it runs. Cell.Snapshot already drains the engine goroutine and walks the whole state to
// encode it, so a second O(state) pass there is the cheapest place in the system to put one: no
// command can apply underneath it, the state it walks is exactly the state the file would hold,
// and the ack path never sees it. The check runs BEFORE the encode rather than after it, for one
// reason that matters more than the wording of the contract line: a snapshot that failed its own
// proof must never reach the disk. Recovery stands on the newest snapshot, so publishing a corrupt
// one would make the corruption permanent and would take the standby replay story, the whole point
// of keeping the engine deterministic, away from the operator. When the check fails, the pipe
// closes with the violation, journal.WriteSnapshot removes its temporary file, and the last
// provably good snapshot stays the newest one on disk.
//
// What it costs. One pass over the balances plus one walk of the books, on the engine goroutine,
// once per snapshot (the cadence trigger, plus the shutdown snapshot). Measured against the encode
// it stands beside, over the measured tenant profile (10,000 accounts, 20 markets, 5,000 resting
// orders) on an M1: the proof is 4.6ms and the encode 14.5ms, so a snapshot's engine pause grows
// by about a third. Both are linear in the state, so the ratio is what carries to a bigger cell.
// The benchmark is engine/checkstate_bench_test.go.
//
// Logging. The gateway has no structured logger yet: the established mechanism is an injected
// func(error) (Cell.StartSnapshotter, Cell.breakerLog). This file follows it with one hook,
// Cell.OnInvariantViolation, whose default writes one error line per violation to stderr, where
// systemd and clobberlogs already pick it up. When the zerolog migration lands, the reconnection
// is a single call in composition: pass a handler that logs the fields of InvariantViolation and
// then halts.

// ExitInvariantViolated is the process exit status a cell uses when its ledger fails its own
// proof. Distinct on purpose: an operator reading `systemctl status` must be able to tell this
// apart from an ordinary crash without opening the log, because the two want opposite responses.
// 70 is sysexits.h EX_SOFTWARE, "an internal software error has been detected".
const ExitInvariantViolated = 70

// invariantLogLimit caps how many violations one failure prints. A ledger that is broken in ten
// thousand places is broken; printing all of it helps nobody and can wedge a log pipeline at the
// exact moment the operator needs it.
const invariantLogLimit = 20

// InvariantViolation is one failed proof, in the shape a logger wants. Err is the engine's error:
// a *engine.ViolationError when the ledger itself broke, which carries the invariant, tenant,
// account, asset and delta of every violation, or a plainer error when the cached order counts
// disagreed with the books.
type InvariantViolation struct {
	// Seq is the journal sequence the state reflected, so the operator knows exactly which
	// prefix of the log rebuilds it.
	Seq uint64
	// Took is how long the proof ran before it failed.
	Took time.Duration
	Err  error
}

// Violations returns the structured violations when the ledger was what broke, and nil when the
// failure came from somewhere else. The zerolog migration should log these fields, not the string.
func (v InvariantViolation) Violations() []engine.Violation {
	var verr *engine.ViolationError
	if stderrors.As(v.Err, &verr) {
		return verr.Violations
	}
	return nil
}

// LogLines renders the failure as the lines the default handler prints: a headline, then one line
// per violation with the fields split out. Exported so a structured logger can mirror the same
// fields instead of inventing its own.
func (v InvariantViolation) LogLines() []string {
	vs := v.Violations()
	head := fmt.Sprintf(
		"clobber: ERROR event=invariant_violated seq=%d took=%s violations=%d msg=%q",
		v.Seq, v.Took, len(vs), "the ledger failed its own proof at snapshot time; the cell is stopping")
	if len(vs) == 0 {
		return []string{head, fmt.Sprintf("clobber: ERROR event=invariant_violated seq=%d error=%q", v.Seq, v.Err.Error())}
	}
	lines := make([]string, 0, len(vs)+2)
	lines = append(lines, head)
	for i, x := range vs {
		if i == invariantLogLimit {
			lines = append(lines, fmt.Sprintf(
				"clobber: ERROR event=invariant_violated seq=%d msg=%q",
				v.Seq, fmt.Sprintf("and %d more violations, not printed", len(vs)-invariantLogLimit)))
			break
		}
		var b strings.Builder
		fmt.Fprintf(&b, "clobber: ERROR event=invariant_violation seq=%d invariant=%s tenant=%q asset=%q delta=%d",
			v.Seq, x.Invariant, string(x.Tenant), x.Asset.String(), int64(x.Delta))
		if x.Account != "" {
			fmt.Fprintf(&b, " account=%q", string(x.Account))
		}
		if x.Note != "" {
			fmt.Fprintf(&b, " note=%q", x.Note)
		}
		lines = append(lines, b.String())
	}
	return lines
}

// InvariantHandler is what a cell does about a ledger that failed its own proof. It is expected to
// stop the cell: see LogAndHalt for why, and note that returning from it lets the process carry on
// serving a ledger nobody can trust.
type InvariantHandler func(InvariantViolation)

// invariantLogTo and invariantExit exist so the default handler can be tested without taking the
// test binary down with it. Nothing else may reassign them.
var (
	invariantLogTo io.Writer = os.Stderr
	invariantExit            = func() { os.Exit(ExitInvariantViolated) }
)

// LogAndHalt is the default handler: one error line per violation, then stop the process.
//
// Stopping is the decision, and it is the same one the debug build makes for the same reason. A
// violation means value was created or destroyed. Every command applied after it writes correct
// looking entries on top of a state that is not, and each one makes the eventual reconstruction
// harder, so the damage is bounded by stopping and unbounded by continuing. What stopping costs is
// every other tenant on the cell, which is KNOWN-ISSUES 4 and is deliberate: the failure is safe,
// not isolated.
//
// Why an explicit halt rather than the debug build's panic. A panic inside a handler stops at the
// command that did the damage, with that command in hand: maximum forensic value, and nothing has
// been published. A panic at snapshot time has neither property. The damage happened somewhere in
// the last snapshot interval, so the stack points at the checker and says nothing about the cause;
// and unwinding the engine goroutine leaves every in-flight submitter blocked on a reply that will
// never come, plus the feed cut mid-stream, on the way to the same process death. So: report
// first, with the fields that actually locate the fault, and then exit deliberately.
func LogAndHalt(v InvariantViolation) {
	for _, line := range v.LogLines() {
		fmt.Fprintln(invariantLogTo, line)
	}
	invariantExit()
}

// haltAndExit is a cell's default invariant violation handler (wired below, in invariants() and
// OnInvariantViolation's nil case): write the sticky HALTED marker (T20, KNOWN-ISSUES 4) next to
// the journal, record the halt in memory for Submit and Health, then hand off to LogAndHalt, which
// is unchanged: log the violation, exit(70).
//
// The marker is what turns this from "the same os.Exit(70) as before" into a sticky halt.
// Restart=always would otherwise bring the process back up, replay into the same broken state if
// the corruption is deterministic, and accept trading traffic again until the next snapshot finds
// the same violation, which is exactly the flapping KNOWN-ISSUES 4 describes. With the marker on
// disk, the next NewCell (whether systemd's automatic restart or an operator's manual one) finds
// it and refuses trading commands from its very first Submit, no window at all.
//
// Marker before log before exit, in that order: the marker is the fact that has to survive the
// process death that follows, so it is written first, on the chance the write itself is what fails
// under whatever condition corrupted the ledger.
func (c *Cell) haltAndExit(v InvariantViolation) {
	reason := ""
	if v.Err != nil {
		reason = v.Err.Error()
	}
	if err := writeHaltMarker(c.dir, v.Seq, reason); err != nil {
		fmt.Fprintf(invariantLogTo,
			"clobber: ERROR event=halt_marker_write_failed seq=%d error=%q\n", v.Seq, err.Error())
	}
	c.setHalted(v.Seq, reason)
	LogAndHalt(v)
}

// invariantWatch is one cell's record of its post-snapshot proofs: what the metric reads and what
// the failure path calls. It lives beside the Cell rather than inside it (see invariantWatches).
type invariantWatch struct {
	mu         sync.Mutex
	checks     uint64
	violations uint64
	lastAt     time.Time
	lastTook   time.Duration
	handler    InvariantHandler
}

// invariantWatches maps a cell to its watch. A package level map rather than a Cell field because
// this lane does not own the Cell struct; a sync.Map rather than a global singleton so that a test
// binary holding several cells keeps their counters apart. The entries are never removed, which
// costs one small struct per cell ever constructed: one, in production, where the rule is one
// process per cell.
var invariantWatches sync.Map // *Cell -> *invariantWatch

func (c *Cell) invariants() *invariantWatch {
	if w, ok := invariantWatches.Load(c); ok {
		return w.(*invariantWatch)
	}
	w, _ := invariantWatches.LoadOrStore(c, &invariantWatch{handler: c.haltAndExit})
	return w.(*invariantWatch)
}

// OnInvariantViolation replaces what this cell does when a snapshot time proof fails. Composition
// only, before the cell starts snapshotting. A nil handler restores the default, haltAndExit
// (write the sticky HALTED marker, then LogAndHalt).
//
// The handler is expected to stop the cell. Anything that returns leaves the process trading on a
// ledger that failed its own proof, which is the one outcome this whole mechanism exists to
// prevent; the seam is here for the structured logger and for tests, not to make the halt
// optional.
func (c *Cell) OnInvariantViolation(fn InvariantHandler) {
	w := c.invariants()
	w.mu.Lock()
	if fn == nil {
		fn = c.haltAndExit
	}
	w.handler = fn
	w.mu.Unlock()
}

// checkInvariants runs the engine's whole-state proof and records what it cost. It runs on the
// engine goroutine, inside the snapshot's read closure, so nothing can apply a command underneath
// it. The clock reads are the gateway's, not the engine's: they measure the pass and never reach
// engine state, exactly like the sampled engine timing in Cell.loop.
func checkInvariants(st *engine.State) (time.Duration, error) {
	start := time.Now()
	err := engine.CheckState(st)
	return time.Since(start), err
}

// passed records a clean proof.
func (w *invariantWatch) passed(at time.Time, took time.Duration) {
	w.mu.Lock()
	w.checks++
	w.lastAt = at
	w.lastTook = took
	w.mu.Unlock()
}

// failed records a broken one and hands it to the handler, which is expected not to return. The
// counter is bumped before the handler runs so a scrape that races the halt still sees it, and so
// the last thing the process does is observable rather than inferred.
func (w *invariantWatch) failed(at time.Time, v InvariantViolation) {
	w.mu.Lock()
	w.checks++
	w.violations++
	w.lastAt = at
	w.lastTook = v.Took
	handler := w.handler
	w.mu.Unlock()
	handler(v)
}

func (w *invariantWatch) read() (checks, violations uint64, lastAt time.Time, lastTook time.Duration) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.checks, w.violations, w.lastAt, w.lastTook
}

// RegisterInvariantGauges puts the post-snapshot proof on /metrics. Composition only, before
// serving: Metrics.AddGauge appends to a slice the scrape reads without a lock, so registering it
// late races a scrape.
//
// This is the one series in the system that justifies waking a person at three in the morning, so
// it is shaped for an alert rather than for a dashboard:
//
//	clobber_invariant_violations > 0                              page, immediately
//	time() - clobber_invariant_last_check_timestamp_seconds > 7200 the proof stopped running
//
// The second matters as much as the first: a cell that stopped snapshotting also stopped proving
// itself, and a violation counter stuck at zero because nothing checks reads exactly like a
// healthy one.
//
// SEAM: nothing calls this yet, because the composition point (NewCell, next to
// registerEngineGauges) belongs to another lane in this round of work. One line wires it:
//
//	c.RegisterInvariantGauges()
//
// Until that line lands the violation is still visible, through the error lines LogAndHalt writes
// and through the non-zero exit status, but not as a series.
func (c *Cell) RegisterInvariantGauges() {
	w := c.invariants()
	c.metrics.AddGauge("clobber_invariant_checks",
		"Whole-state ledger proofs completed since this process started, one per snapshot.",
		func() []Sample {
			checks, _, _, _ := w.read()
			return []Sample{{Value: float64(checks)}}
		})
	c.metrics.AddGauge("clobber_invariant_violations",
		"Ledger proofs that failed since this process started. Any value above zero is a page: value was created or destroyed.",
		func() []Sample {
			_, violations, _, _ := w.read()
			return []Sample{{Value: float64(violations)}}
		})
	c.metrics.AddGauge("clobber_invariant_last_check_timestamp_seconds",
		"Unix time of the last completed ledger proof, zero if none has run. Alert on its age: a proof that stopped running is a proof that stopped proving.",
		func() []Sample {
			_, _, at, _ := w.read()
			if at.IsZero() {
				return []Sample{{Value: 0}}
			}
			return []Sample{{Value: float64(at.UnixNano()) / 1e9}}
		})
	c.metrics.AddGauge("clobber_invariant_last_check_duration_seconds",
		"How long the last ledger proof took. It runs on the engine goroutine, so this is engine time the cell was not matching.",
		func() []Sample {
			_, _, _, took := w.read()
			return []Sample{{Value: took.Seconds()}}
		})
}
