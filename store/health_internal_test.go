package store

// The health readings' arithmetic and the error classification, tested without a database:
// these are the parts that decide what an operator sees at three in the morning, and they must
// not need Postgres to be checkable.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/clobberhq/clobber/internal/clog"
)

func TestLagSecondsIsTheAgeOfTheLastProjectedCommand(t *testing.T) {
	now := time.Date(2026, 8, 21, 12, 0, 0, 0, time.UTC)

	// The incident's shape: the last command the projection made durable was stamped forty
	// hours ago, so the query side is forty hours behind whatever it is showing.
	h := ProjectionHealth{At: now.Add(-40 * time.Hour).UnixNano()}
	if got := h.LagSeconds(now); got != 40*3600 {
		t.Fatalf("lag seconds = %v, want %v", got, float64(40*3600))
	}

	// Nothing projected yet reads zero rather than "since the epoch": a projector with an
	// empty journal is not fifty six years behind.
	if got := (ProjectionHealth{}).LagSeconds(now); got != 0 {
		t.Fatalf("lag seconds with nothing projected = %v, want 0", got)
	}

	// A command stamped slightly ahead of this clock is a clock, not a negative lag.
	ahead := ProjectionHealth{At: now.Add(2 * time.Second).UnixNano()}
	if got := ahead.LagSeconds(now); got != 0 {
		t.Fatalf("lag seconds for a command from the future = %v, want 0", got)
	}
}

func TestHealthyAgeIsFlooredAtTheProjectorsOwnStart(t *testing.T) {
	start := time.Date(2026, 8, 21, 12, 0, 0, 0, time.UTC)

	// Never a clean pass: the reading is the age of the projector, which is loud from the
	// first scrape instead of reporting the age of the zero time.
	never := ProjectionHealth{Started: start}
	if got := never.HealthyAge(start.Add(90 * time.Second)); got != 90 {
		t.Fatalf("healthy age with no clean pass = %v, want 90", got)
	}

	// One clean pass since: the reading is the age of that pass.
	ok := ProjectionHealth{Started: start, LastOK: start.Add(time.Minute)}
	if got := ok.HealthyAge(start.Add(90 * time.Second)); got != 30 {
		t.Fatalf("healthy age after a clean pass = %v, want 30", got)
	}

	// And it keeps growing while passes stop completing, which is the whole point of it.
	if got := ok.HealthyAge(start.Add(40 * time.Hour)); got != 40*3600-60 {
		t.Fatalf("healthy age of a stuck projector = %v, want %v", got, float64(40*3600-60))
	}
}

func TestLagSeqNeverGoesNegative(t *testing.T) {
	h := ProjectionHealth{Seq: 1000}
	if got := h.LagSeq(1400); got != 400 {
		t.Fatalf("lag seq = %d, want 400", got)
	}
	if got := h.LagSeq(1000); got != 0 {
		t.Fatalf("lag seq when caught up = %d, want 0", got)
	}
	// The engine can report a position below the journal's for a moment; that is not a
	// negative lag and it must not wrap a uint64 into a catastrophe on a dashboard.
	if got := h.LagSeq(900); got != 0 {
		t.Fatalf("lag seq behind the watermark = %d, want 0", got)
	}
}

func TestSweepAgeIsFlooredAtTheSweepersOwnStart(t *testing.T) {
	start := time.Date(2026, 8, 18, 3, 0, 0, 0, time.UTC)
	h := RetentionHealth{Started: start}
	if got := h.SweepAge(start.Add(2 * time.Hour)); got != 7200 {
		t.Fatalf("sweep age with no clean sweep = %v, want 7200", got)
	}
	h.LastSweep = start.Add(time.Hour)
	if got := h.SweepAge(start.Add(2 * time.Hour)); got != 3600 {
		t.Fatalf("sweep age after a clean sweep = %v, want 3600", got)
	}
}

func TestErrorsAreClassifiedForTheOperator(t *testing.T) {
	cases := []struct {
		name  string
		err   error
		want  dbFailure
		state string
	}{
		{"nothing", nil, failNone, ""},
		{"a dial that failed", errors.New("dial tcp 127.0.0.1:5432: connect: refused"), failTransient, ""},
		{"a closed pool", errors.New("closed pool"), failTransient, ""},
		{"a deadlock, which clears", &pgconn.PgError{Code: "40P01"}, failTransient, "40P01"},
		{"too many connections", &pgconn.PgError{Code: "53300"}, failTransient, "53300"},
		{"the database restarting", &pgconn.PgError{Code: "57P03"}, failTransient, "57P03"},
		{"a read-only database", &pgconn.PgError{Code: "25006"}, failRefused, "25006"},
		{"a full disk", &pgconn.PgError{Code: "53100"}, failRefused, "53100"},
		{"a lost grant", &pgconn.PgError{Code: "42501"}, failRefused, "42501"},
		{"a database that is gone", &pgconn.PgError{Code: "3D000"}, failRefused, "3D000"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			// Wrapped, because that is how these arrive: flush wraps every failure in its
			// own context before the projector ever sees it.
			err := c.err
			if err != nil {
				err = fmt.Errorf("store: committing flush to seq 42: %w", err)
			}
			kind, state := classifyDBError(err)
			if kind != c.want || state != c.state {
				t.Fatalf("classify(%v) = (%v, %q), want (%v, %q)", c.err, kind, state, c.want, c.state)
			}
		})
	}
}

// A shutdown is not a fault. A projector whose context is cancelled mid-pass must not move the
// error counter, or every deploy would look like an incident.
func TestCancelledPassIsNotAnError(t *testing.T) {
	p := &Projector{cell: "cell_cancel", Clock: time.Now}
	p.health = ProjectionHealth{Started: time.Now(), DBWritable: true}

	p.record(fmt.Errorf("store: flushing: %w", context.Canceled))
	p.record(fmt.Errorf("store: flushing: %w", context.DeadlineExceeded))
	if h := p.Health(); h.Errors != 0 || !h.DBWritable {
		t.Fatalf("a cancelled pass moved the readings: errors %d, writable %v", h.Errors, h.DBWritable)
	}
}

// The transitions an operator reads: a refusal says so once and loudly, and recovery says so
// once. Repeated refusals stay quiet, because Run already logs every failed pass and a three
// day outage must not be a three day wall of the same line.
func TestRefusalAndRecoveryAreLoggedOncePerTransition(t *testing.T) {
	var buf bytes.Buffer
	p := &Projector{cell: "cell_ro", Clock: time.Now}
	p.health = ProjectionHealth{Started: time.Now(), DBWritable: true}
	p.Log = clog.New(&buf, clog.Options{Level: clog.LevelInfo})

	refused := fmt.Errorf("store: flushing: %w", &pgconn.PgError{Code: "25006", Message: "cannot execute INSERT in a read-only transaction"})
	p.record(refused)
	p.record(refused)
	p.record(refused)

	if h := p.Health(); h.Errors != 3 || h.WriteRefusals != 3 || h.DBWritable {
		t.Fatalf("after three refusals: errors %d, refusals %d, writable %v",
			h.Errors, h.WriteRefusals, h.DBWritable)
	}
	lines := logLines(t, &buf)
	if len(lines) != 1 {
		t.Fatalf("three refusals wrote %d lines, want 1: %+v", len(lines), lines)
	}
	if lines[0]["level"] != "error" || lines[0]["sqlstate"] != "25006" ||
		!contains(fmt.Sprint(lines[0]["message"]), "refused") {
		t.Fatalf("the refusal line does not name the refusal: %+v", lines[0])
	}

	p.record(nil)
	lines = logLines(t, &buf)
	if len(lines) != 2 {
		t.Fatalf("recovery wrote %d lines total, want 2: %+v", len(lines), lines)
	}
	if lines[1]["level"] != "info" || !contains(fmt.Sprint(lines[1]["message"]), "accepting writes again") {
		t.Fatalf("the recovery line does not say so: %+v", lines[1])
	}
	if h := p.Health(); !h.DBWritable || h.LastState != "" {
		t.Fatalf("recovery left the readings dirty: %+v", h)
	}

	// A second clean pass says nothing more.
	p.record(nil)
	if lines = logLines(t, &buf); len(lines) != 2 {
		t.Fatalf("a steady clean pass wrote a line: %+v", lines)
	}
}

func contains(s, sub string) bool {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return true
		}
	}
	return false
}

// logLines decodes every JSON line a test logger has written so far.
func logLines(t *testing.T, buf *bytes.Buffer) []map[string]any {
	t.Helper()
	var out []map[string]any
	for _, line := range strings.Split(strings.TrimRight(buf.String(), "\n"), "\n") {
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
