package main

import (
	"encoding/json"
	"strings"
	"syscall"
	"testing"
)

// logLines decodes the JSON lines a run wrote to stderr.
func logLines(t *testing.T, raw string) []map[string]any {
	t.Helper()
	var out []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(raw), "\n") {
		if line == "" {
			continue
		}
		var m map[string]any
		if err := json.Unmarshal([]byte(line), &m); err != nil {
			t.Fatalf("stderr line is not JSON: %v\n%s", err, line)
		}
		out = append(out, m)
	}
	return out
}

// findLine matches on the END of the message, not the whole of it: a line written by one of the
// background routines (internal/clog/routine.go) carries a glyph and a step fraction in front of
// the words it has always said, and the point of putting them in FRONT is that everything which
// greps for those words keeps working. This helper is that grep.
func findLine(lines []map[string]any, msg string) map[string]any {
	for _, m := range lines {
		if s, ok := m["message"].(string); ok && strings.HasSuffix(s, msg) {
			return m
		}
	}
	return nil
}

// The whole point of the change: every line a cell writes is JSON with named fields, so a
// A facet on seq or duration_ms means something. Prose with numbers in it does not.
func TestTheStartLogIsStructuredAndCarriesTheBootFacts(t *testing.T) {
	var stdout, stderr syncBuffer
	cfg := config{
		listen:     "127.0.0.1:0",
		journalDir: t.TempDir(),
		bootstrap:  "ten_logs",
		cellID:     "cell-under-test",
		stdout:     &stdout,
		stderr:     &stderr,
	}
	_, _, done := startRun(t, cfg)
	syscall.Kill(syscall.Getpid(), syscall.SIGTERM)
	if err := <-done; err != nil {
		t.Fatalf("run: %v", err)
	}

	lines := logLines(t, stderr.String())
	if len(lines) == 0 {
		t.Fatal("the cell wrote nothing at all")
	}
	for _, m := range lines {
		if m["cell_id"] != "cell-under-test" {
			t.Fatalf("a line does not name its cell: %v", m)
		}
		if _, ok := m["level"]; !ok {
			t.Fatalf("a line has no level: %v", m)
		}
		if _, ok := m["time"]; !ok {
			t.Fatalf("a line has no time: %v", m)
		}
	}

	// Boot: where this cell came from, said by the cell.
	boot := findLine(lines, "boot: journal directory inspected")
	if boot == nil {
		t.Fatalf("no boot inspection line:\n%s", stderr.String())
	}
	if boot["unclean"] != false {
		t.Fatalf("a fresh directory read as unclean: %v", boot)
	}
	for _, k := range []string{"journal_seq", "snapshot_seq", "floor_seq"} {
		if _, ok := boot[k]; !ok {
			t.Fatalf("the boot line has no %s: %v", k, boot)
		}
	}

	// Replay, recovery and the phases of the stop, which is what KNOWN-ISSUES 16 asked for.
	for _, msg := range []string{
		"replay started",
		"replay finished",
		"cell recovered",
		"serving",
		"draining",
		"listeners drained, closing the journal",
		"snapshot started",
		"snapshot written",
		"journal closed",
		"drained, journal closed",
	} {
		if findLine(lines, msg) == nil {
			t.Fatalf("no line said %q:\n%s", msg, stderr.String())
		}
	}
	written := findLine(lines, "snapshot written")
	if _, ok := written["bytes"]; !ok {
		t.Fatalf("the shutdown snapshot did not report its size: %v", written)
	}
	if _, ok := written["duration_ms"]; !ok {
		t.Fatalf("the shutdown snapshot did not report how long it took: %v", written)
	}
}

// The level is a floor, and the floor is configurable. At error, a healthy start says nothing.
func TestLogLevelSilencesTheHealthyStart(t *testing.T) {
	var stdout, stderr syncBuffer
	cfg := config{
		listen:     "127.0.0.1:0",
		journalDir: t.TempDir(),
		cellID:     "quiet",
		logLevel:   "error",
		stdout:     &stdout,
		stderr:     &stderr,
	}
	_, _, done := startRun(t, cfg)
	syscall.Kill(syscall.Getpid(), syscall.SIGTERM)
	if err := <-done; err != nil {
		t.Fatalf("run: %v", err)
	}
	if out := strings.TrimSpace(stderr.String()); out != "" {
		t.Fatalf("a healthy start at -log-level=error still wrote:\n%s", out)
	}
}

// The environment configures it too, and a typo in it is a startup error rather than a box
// logging at a level nobody chose.
func TestLogLevelComesFromTheEnvironmentAndRefusesNonsense(t *testing.T) {
	t.Setenv("CLOBBER_LOG_LEVEL", "verbose")
	err := run(config{
		listen:     "127.0.0.1:0",
		journalDir: t.TempDir(),
		stdout:     &syncBuffer{},
		stderr:     &syncBuffer{},
	})
	if err == nil || !strings.Contains(err.Error(), "not a log level") {
		t.Fatalf("a nonsense CLOBBER_LOG_LEVEL: %v, want a refusal", err)
	}
}

// The two long processes a cell runs are bracketed: a line that says what is about to happen, a
// numbered step per subsystem, and a line that says it finished. A boot that reaches 16/16 and a
// stop whose last line is its own are what tell an operator the difference between a slow box and
// a wedged one (KNOWN-ISSUES 16).
func TestTheBootAndTheStopAreBracketed(t *testing.T) {
	var stdout, stderr syncBuffer
	cfg := config{
		listen:     "127.0.0.1:0",
		journalDir: t.TempDir(),
		cellID:     "cell-bracketed",
		stdout:     &stdout,
		stderr:     &stderr,
	}
	_, _, done := startRun(t, cfg)
	syscall.Kill(syscall.Getpid(), syscall.SIGTERM)
	if err := <-done; err != nil {
		t.Fatalf("run: %v", err)
	}
	lines := logLines(t, stderr.String())

	// The boot opens with what it is about to do and closes on the step that means "a cell".
	open := findLine(lines, "steps before it serves")
	if open == nil || open["routine"] != "boot" || open["trigger"] != "start" {
		t.Fatalf("no line opened the boot:\n%s", stderr.String())
	}
	if _, ok := open["step"]; ok {
		t.Fatalf("the opening line claimed a step: %v", open)
	}
	serving := findLine(lines, "serving")
	if serving["step"] != float64(bootSteps) || serving["steps"] != float64(bootSteps) {
		t.Fatalf("the boot did not close at %d/%d: %v", bootSteps, bootSteps, serving)
	}
	if !strings.HasPrefix(serving["message"].(string), "✅") {
		t.Fatalf("the closing line does not wear the tick: %q", serving["message"])
	}

	// A subsystem this cell does not run still advances the counter, so two boxes' boots read
	// the same and "it got past the feed" is a thing an operator can see.
	recovered := findLine(lines, "cell recovered")
	if recovered["step"] != float64(1) || recovered["name"] != "recover" {
		t.Fatalf("the first step is not step 1: %v", recovered)
	}

	// The stop's last line is the stop's own, after every defer that narrates into it.
	last := lines[len(lines)-1]
	if !strings.HasSuffix(last["message"].(string), "clobberd stopped") {
		t.Fatalf("the process's last line is not the one that says it stopped: %q", last["message"])
	}
	if last["routine"] != "drain" || last["trigger"] != "sigterm" {
		t.Fatalf("the closing line does not name the stop or what caused it: %v", last)
	}
	if _, ok := last["duration_ms"]; !ok {
		t.Fatal("the closing line does not say what the whole stop cost")
	}
	for _, msg := range []string{"draining", "listeners drained, closing the journal", "drained, journal closed"} {
		m := findLine(lines, msg)
		if m == nil || m["routine"] != "drain" {
			t.Fatalf("%q is not part of the stop's bracket: %v", msg, m)
		}
	}
}
