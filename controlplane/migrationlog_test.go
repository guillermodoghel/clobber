package controlplane

// A migration is watched live: it is somebody's maintenance window, and the nine steps go past
// in about thirty milliseconds. Before this the control plane logged nothing at all, so the
// steps landed in migration_steps rows and the terminal stayed empty while the tenant moved.
// These tests hold the log to the three things that make it worth reading: every step says
// where it is in the nine, the line before them says which builds are involved, and a move
// across engine behaviour versions says so loudly.

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/clobberhq/clobber/internal/clog"
)

// logCapture collects this package's JSON lines for one test.
type logCapture struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (c *logCapture) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.buf.Write(p)
}

// lines decodes everything logged so far, in order.
func (c *logCapture) lines(t *testing.T) []map[string]any {
	t.Helper()
	c.mu.Lock()
	raw := c.buf.String()
	c.mu.Unlock()
	var out []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(raw), "\n") {
		if line == "" {
			continue
		}
		var m map[string]any
		if err := json.Unmarshal([]byte(line), &m); err != nil {
			t.Fatalf("log line is not JSON: %q: %v", line, err)
		}
		out = append(out, m)
	}
	return out
}

// withCapturedLog points the package logger at a buffer for the duration of one test.
func withCapturedLog(t *testing.T) *logCapture {
	t.Helper()
	c := &logCapture{}
	SetLogger(clog.New(c, clog.Options{Level: clog.LevelDebug}))
	t.Cleanup(func() { logger.Store(nil) })
	return c
}

func msgOf(m map[string]any) string {
	s, _ := m["message"].(string)
	return s
}

func TestMigrationLogsEveryStepWithItsNumberAndTheBuilds(t *testing.T) {
	logs := withCapturedLog(t)

	f := newMigrationFixture(t, "hash-same", "hash-same", 0, nil)
	f.source.setBuild(cellBuild{SHA: "aaaaaaaaaaaa1111", BuiltAt: "2026-09-01T10:00:00Z", BehaviourVersion: 11})
	f.target.setBuild(cellBuild{SHA: "bbbbbbbbbbbb2222", BuiltAt: "2026-09-01T12:00:00Z", BehaviourVersion: 11})

	w := doJSON(t, f.s, http.MethodPost, "/cp/v1/migrations", postMigrationRequest{
		Env: "t_env", TargetCell: "cell-tgt", When: "now",
	})
	if w.Code != http.StatusCreated {
		t.Fatalf("POST migrations: got %d, want 201: %s", w.Code, w.Body.String())
	}

	lines := logs.lines(t)
	if len(lines) == 0 {
		t.Fatal("the migration logged nothing at all, which is the state this test exists to end")
	}

	// The line before step 1: which cells, which builds, and that two different builds make this
	// a deploy rather than a rebalance.
	start := lines[0]
	if !strings.HasPrefix(msgOf(start), "🚚") {
		t.Fatalf("first line is %q, want the migration announcement", msgOf(start))
	}
	if start["kind"] != "deploy" {
		t.Fatalf("kind = %v, want deploy: the two cells run different builds", start["kind"])
	}
	if start["source_build"] != "aaaaaaaaaaaa" || start["target_build"] != "bbbbbbbbbbbb" {
		t.Fatalf("builds = %v to %v, want the two stamps short form", start["source_build"], start["target_build"])
	}
	if start["env"] != "t_env" || start["source"] != "cell-src" || start["target"] != "cell-tgt" {
		t.Fatalf("the announcement does not name the move: %v", start)
	}

	// Then the ten steps, in order, each saying which one of ten it is.
	wantSteps := []string{"halt", "quiesce", "snapshot", "merge", "hash", "flip", "resume", "webhooks", "evict", "done"}
	var steps []map[string]any
	for _, m := range lines {
		if _, ok := m["step"]; ok {
			steps = append(steps, m)
		}
	}
	if len(steps) != len(wantSteps) {
		t.Fatalf("logged %d steps, want %d", len(steps), len(wantSteps))
	}
	for i, want := range wantSteps {
		m := steps[i]
		if m["name"] != want {
			t.Fatalf("step %d is %v, want %q", i+1, m["name"], want)
		}
		if n, _ := m["step"].(float64); int(n) != i+1 {
			t.Fatalf("step %q is numbered %v, want %d", want, m["step"], i+1)
		}
		if total, _ := m["steps"].(float64); int(total) != migrationSteps {
			t.Fatalf("step %q says %v steps in total, want %d", want, m["steps"], migrationSteps)
		}
		// The message carries the same counter, because the raw line is what a terminal shows.
		counter := fmt.Sprintf("%d/%d", i+1, migrationSteps)
		if !strings.Contains(msgOf(m), counter) {
			t.Fatalf("step %q message %q does not carry %q", want, msgOf(m), counter)
		}
		if _, ok := m["duration_ms"]; !ok {
			t.Fatalf("step %q has no duration", want)
		}
		if m["migration"] == nil || m["migration"] == "" {
			t.Fatalf("step %q does not carry the migration id, so the lines cannot be grouped", want)
		}
	}

	// The halt total rides resume and done: it is the number a maintenance window is judged by.
	if _, ok := steps[6]["halt_ms"]; !ok {
		t.Fatal("the resume line does not carry halt_ms")
	}
	if _, ok := steps[9]["halt_ms"]; !ok {
		t.Fatal("the done line does not carry halt_ms")
	}

	// Same behaviour version on both sides: nothing to warn about.
	for _, m := range lines {
		if strings.Contains(msgOf(m), "⚠️") {
			t.Fatalf("unexpected warning on a same-behaviour move: %q", msgOf(m))
		}
	}

	// Under -v, the log as an operator sees it. This is the artefact the test is really about,
	// and reading it is the fastest way to notice it has stopped being readable.
	for _, m := range lines {
		t.Log(msgOf(m))
	}
}

// A move between two cells running different engine behaviour versions is a version boundary:
// the snapshot carries the tenant across and the journal cannot (journal.ErrBehaviourMismatch).
// The log has to say that out loud rather than leave two version numbers in a field list for
// somebody to compare by eye at three in the morning.
func TestMigrationLogWarnsWhenTheCellsRunDifferentBehaviourVersions(t *testing.T) {
	logs := withCapturedLog(t)

	f := newMigrationFixture(t, "hash-same", "hash-same", 0, nil)
	f.source.setBuild(cellBuild{SHA: "aaaaaaaaaaaa1111", BuiltAt: "2026-09-01T10:00:00Z", BehaviourVersion: 11})
	f.target.setBuild(cellBuild{SHA: "bbbbbbbbbbbb2222", BuiltAt: "2026-09-01T12:00:00Z", BehaviourVersion: 12})

	w := doJSON(t, f.s, http.MethodPost, "/cp/v1/migrations", postMigrationRequest{
		Env: "t_env", TargetCell: "cell-tgt", When: "now",
	})
	if w.Code != http.StatusCreated {
		t.Fatalf("POST migrations: got %d, want 201: %s", w.Code, w.Body.String())
	}

	var warned map[string]any
	for _, m := range logs.lines(t) {
		// Contains rather than HasPrefix: since the choreography moved onto the shared routine
		// (internal/clog/routine.go) every line of a migration wears "🚚 migration:" or its
		// step's own glyph in front, and the warning's ⚠️ follows it.
		if strings.Contains(msgOf(m), "⚠️") && strings.Contains(msgOf(m), "behaviour") {
			warned = m
			break
		}
	}
	if warned == nil {
		t.Fatal("a migration across behaviour versions logged no warning")
	}
	if warned["level"] != "warn" {
		t.Fatalf("the behaviour version warning is at level %v, want warn", warned["level"])
	}
	if sv, _ := warned["source_behaviour"].(float64); int(sv) != 11 {
		t.Fatalf("source_behaviour = %v, want 11", warned["source_behaviour"])
	}
	if tv, _ := warned["target_behaviour"].(float64); int(tv) != 12 {
		t.Fatalf("target_behaviour = %v, want 12", warned["target_behaviour"])
	}
}

// A cell that cannot answer /healthz must not take the migration down with it: the line says
// unknown and the nine steps run exactly as before. Decoration is never a dependency.
func TestMigrationRunsWhenACellWillNotSayWhatItIsRunning(t *testing.T) {
	logs := withCapturedLog(t)

	// Neither fake cell is stamped, so both answer the zero build and readCellBuild falls back.
	f := newMigrationFixture(t, "hash-same", "hash-same", 0, nil)

	w := doJSON(t, f.s, http.MethodPost, "/cp/v1/migrations", postMigrationRequest{
		Env: "t_env", TargetCell: "cell-tgt", When: "now",
	})
	if w.Code != http.StatusCreated {
		t.Fatalf("POST migrations: got %d, want 201: %s", w.Code, w.Body.String())
	}
	var dto migrationDTO
	if err := json.Unmarshal(w.Body.Bytes(), &dto); err != nil {
		t.Fatalf("decoding migration: %v", err)
	}
	if dto.State != "succeeded" {
		t.Fatalf("migration state %q, want succeeded: an unreadable build must not fail a move (%s)", dto.State, dto.Detail)
	}

	lines := logs.lines(t)
	if lines[0]["source_build"] != "unknown" || lines[0]["target_build"] != "unknown" {
		t.Fatalf("unstamped cells logged %v and %v, want unknown both",
			lines[0]["source_build"], lines[0]["target_build"])
	}
	if lines[0]["kind"] != "rebalance" {
		t.Fatalf("kind = %v: two cells that report the same build are not a deploy", lines[0]["kind"])
	}
}
