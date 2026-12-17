package clog_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/clobberhq/clobber/internal/clog"
)

func lines(t *testing.T, buf *bytes.Buffer) []map[string]any {
	t.Helper()
	var out []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(buf.String()), "\n") {
		if line == "" {
			continue
		}
		var m map[string]any
		if err := json.Unmarshal([]byte(line), &m); err != nil {
			t.Fatalf("log line is not JSON: %v\n%s", err, line)
		}
		out = append(out, m)
	}
	return out
}

func testRoutine(w *bytes.Buffer, lv clog.Level) *clog.Routine {
	return &clog.Routine{
		Name:   "sweep",
		Steps:  3,
		Mark:   "🧹",
		Glyphs: map[string]string{"trades": "🧹", "done": "✅"},
		Log:    clog.New(w, clog.Options{Level: lv}),
	}
}

// The whole point: the words the line already said stay at the end of the message, so every
// monitor, saved query and runbook grep written against them keeps matching, and the glyph and
// the fraction arrive in front where the eye finds them first.
func TestAStepKeepsItsWordsAndGainsAFraction(t *testing.T) {
	var buf bytes.Buffer
	run := testRoutine(&buf, clog.LevelInfo).Start("interval", clog.F("cell", "sandbox-1"))
	run.Next("trades")
	run.Send(run.Info().Int64("rows", 40000), "retention: trimmed")

	got := lines(t, &buf)
	if len(got) != 1 {
		t.Fatalf("wrote %d lines, want 1: %s", len(got), buf.String())
	}
	m := got[0]
	if m["message"] != "🧹 1/3 retention: trimmed" {
		t.Fatalf("message: %q", m["message"])
	}
	if !strings.HasSuffix(m["message"].(string), "retention: trimmed") {
		t.Fatalf("the words a grep looks for are not at the end: %q", m["message"])
	}
	for k, want := range map[string]any{
		"routine": "sweep", "trigger": "interval", "name": "trades",
		"step": float64(1), "steps": float64(3), "rows": float64(40000),
		"cell": "sandbox-1",
	} {
		if m[k] != want {
			t.Fatalf("field %s is %v, want %v (line %v)", k, m[k], want, m)
		}
	}
	if _, ok := m["elapsed_ms"]; !ok {
		t.Fatal("no elapsed_ms: a line of a run has to say how far into the run it is in time too")
	}
}

// A step with no work goes to debug and STILL advances the counter, so the steps that do speak
// report a true fraction rather than a running count of the interesting ones.
func TestASkippedStepIsQuietButStillCounts(t *testing.T) {
	var buf bytes.Buffer
	run := testRoutine(&buf, clog.LevelInfo).Start("interval")
	run.Skip("trades")
	run.Skip("fills")
	run.Next("done")
	run.Send(run.Info(), "retention: trimmed")

	got := lines(t, &buf)
	if len(got) != 1 {
		t.Fatalf("info level wrote %d lines, want only the one that had work: %s", len(got), buf.String())
	}
	if got[0]["message"] != "✅ 3/3 retention: trimmed" {
		t.Fatalf("the skipped steps did not advance the counter: %q", got[0]["message"])
	}

	buf.Reset()
	run = testRoutine(&buf, clog.LevelDebug).Start("interval")
	run.Skip("trades")
	if got := lines(t, &buf); len(got) != 1 || got[0]["level"] != "debug" {
		t.Fatalf("a skipped step is invisible at debug: %s", buf.String())
	}
}

// The announce is the line that answers "why is this here again" without the reader opening the
// source: the trigger as a field, and the cadence in words.
func TestTheAnnounceCarriesTheTriggerAndTheCadence(t *testing.T) {
	var buf bytes.Buffer
	run := testRoutine(&buf, clog.LevelInfo).Start("boot")
	run.Announce("the first sweep since this cell started, then one every %s", "1h0m0s")

	m := lines(t, &buf)[0]
	if m["message"] != "🧹 sweep: the first sweep since this cell started, then one every 1h0m0s" {
		t.Fatalf("announce message: %q", m["message"])
	}
	if m["trigger"] != "boot" || m["steps"] != float64(3) {
		t.Fatalf("announce fields: %v", m)
	}
	if _, ok := m["step"]; ok {
		t.Fatal("the announce is before step 1, so it must not claim a step")
	}
}

// A failure keeps the words the routine's failure line already had, and gains the fraction that
// says how far it got.
func TestAFailureKeepsItsWordsAndSaysHowFarItGot(t *testing.T) {
	var buf bytes.Buffer
	run := testRoutine(&buf, clog.LevelInfo).Start("interval")
	run.Next("trades")
	run.Fail(errors.New("the database is read only"), "retention: sweep failed",
		clog.F("sqlstate", "25006"))

	m := lines(t, &buf)[0]
	if m["message"] != "❌ 1/3 retention: sweep failed" {
		t.Fatalf("failure message: %q", m["message"])
	}
	if m["level"] != "error" || m["sqlstate"] != "25006" {
		t.Fatalf("failure fields: %v", m)
	}
	if !strings.Contains(m["error"].(string), "read only") {
		t.Fatalf("the error did not survive as a field: %v", m["error"])
	}
}

// A nil run is a working no-op, so an offline caller (a drill, a test, a tool) can pass nothing
// and log nothing without every call site guarding.
func TestANilRunLogsNothingAndDoesNotPanic(t *testing.T) {
	var run *clog.Run
	run.Announce("nobody hears this")
	run.Next("trades")
	run.Step("trades")
	run.Skip("fills")
	run.Send(run.Info(), "nor this")
	run.Fail(errors.New("boom"), "")
	if run.Trigger() != "" || run.Elapsed() != 0 {
		t.Fatal("a nil run answered as though it were running")
	}
}

// The bracket: Announce opens a run and Done closes it. The closing line reads m/m whatever the
// steps did, because "it finished" is the fact an operator needs and a counter that stops at 6/8
// says the opposite.
func TestDoneClosesTheBracketAnnounceOpened(t *testing.T) {
	var buf bytes.Buffer
	run := testRoutine(&buf, clog.LevelInfo).Start("interval")
	run.Announce("one every %s", "1h0m0s")
	run.Skip("trades")
	run.Send(run.Done().Int("rows", 12), "retention: swept")

	got := lines(t, &buf)
	if len(got) != 2 {
		t.Fatalf("wrote %d lines, want the announce and the done: %s", len(got), buf.String())
	}
	end := got[1]
	if end["message"] != "✅ 3/3 retention: swept" {
		t.Fatalf("done message: %q", end["message"])
	}
	for k, want := range map[string]any{
		"name": "done", "step": float64(3), "steps": float64(3), "rows": float64(12),
	} {
		if end[k] != want {
			t.Fatalf("field %s is %v, want %v (line %v)", k, end[k], want, end)
		}
	}
	if _, ok := end["elapsed_ms"]; !ok {
		t.Fatal("the closing line has to carry the run's total")
	}
}

// A routine that never named a glyph for "done" still gets the tick, so nobody has to remember
// to spell it, and a run that ends at debug (the loops whose cadence is seconds) is still a
// bracket, just a quiet one.
func TestDoneWearsTheTickAndCanBeQuiet(t *testing.T) {
	var buf bytes.Buffer
	r := &clog.Routine{Name: "ship", Steps: 2, Mark: "📤", Log: clog.New(&buf, clog.Options{Level: clog.LevelDebug})}
	run := r.Start("cadence")
	run.Send(run.DoneAt(clog.LevelDebug), "shipping: nothing to do")

	m := lines(t, &buf)[0]
	if m["message"] != "✅ 2/2 shipping: nothing to do" || m["level"] != "debug" {
		t.Fatalf("quiet done: %v", m)
	}
}
