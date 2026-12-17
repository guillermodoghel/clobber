package clog

import (
	"bytes"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"
)

func decode(t *testing.T, line string) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal([]byte(line), &m); err != nil {
		t.Fatalf("line is not JSON: %v\n%s", err, line)
	}
	return m
}

// A line is JSON with the field names the vocabulary promises, not prose with numbers in it.
// This is the whole point of the package, so it is the first test.
func TestLineIsJSONWithFields(t *testing.T) {
	var buf bytes.Buffer
	l := New(&buf, Options{Level: LevelInfo}).Component("journal")
	l.Info().Uint64("seq", 4021).Int64("bytes", 456123904).Float64("duration_ms", MS(112*time.Second)).
		Msg("snapshot written")

	m := decode(t, buf.String())
	if m["component"] != "journal" {
		t.Fatalf("component: %v", m["component"])
	}
	if m["level"] != "info" {
		t.Fatalf("level: %v", m["level"])
	}
	if m["message"] != "snapshot written" {
		t.Fatalf("message: %v", m["message"])
	}
	if m["seq"] != float64(4021) {
		t.Fatalf("seq: %v", m["seq"])
	}
	if m["bytes"] != float64(456123904) {
		t.Fatalf("bytes: %v", m["bytes"])
	}
	if m["duration_ms"] != float64(112000) {
		t.Fatalf("duration_ms: %v", m["duration_ms"])
	}
	if _, ok := m["time"]; !ok {
		t.Fatal("no time field")
	}
}

// The level floor is what makes debug free in production: a line below it is not written at
// all, and the fields it would have carried are never evaluated.
func TestLevelFloor(t *testing.T) {
	var buf bytes.Buffer
	l := New(&buf, Options{Level: LevelWarn})
	l.Debug().Msg("rotation")
	l.Info().Msg("epoch claimed")
	if buf.Len() != 0 {
		t.Fatalf("wrote below the floor: %s", buf.String())
	}
	l.Warn().Msg("upload failed, retrying")
	l.Error().Msg("shipping is down")
	lines := strings.Split(strings.TrimSpace(buf.String()), "\n")
	if len(lines) != 2 {
		t.Fatalf("want two lines, got %d: %s", len(lines), buf.String())
	}
	if decode(t, lines[0])["level"] != "warn" || decode(t, lines[1])["level"] != "error" {
		t.Fatalf("levels: %s", buf.String())
	}
	if l.Enabled(LevelDebug) || !l.Enabled(LevelError) {
		t.Fatal("Enabled disagrees with the floor")
	}
}

func TestParseOptions(t *testing.T) {
	for _, tc := range []struct {
		spec    string
		level   Level
		console bool
	}{
		{"", LevelInfo, false},
		{"debug", LevelDebug, false},
		{"WARN", LevelWarn, false},
		{"error", LevelError, false},
		{"console", LevelInfo, true},
		{"debug,console", LevelDebug, true},
		{" console , warn ", LevelWarn, true},
		{"debug,json", LevelDebug, false},
	} {
		opts, err := ParseOptions(tc.spec)
		if err != nil {
			t.Fatalf("%q: %v", tc.spec, err)
		}
		if opts.Level != tc.level || opts.Console != tc.console {
			t.Fatalf("%q: got %v console=%v, want %v console=%v",
				tc.spec, opts.Level, opts.Console, tc.level, tc.console)
		}
	}
}

// A typo in an env file must be loud. Silently defaulting to info is how a box ends up logging
// something nobody chose.
func TestParseOptionsRefusesNonsense(t *testing.T) {
	if _, err := ParseOptions("verbose"); err == nil {
		t.Fatal("accepted a level that does not exist")
	}
}

// The zero value is the one every package holds before composition points it anywhere. It must
// never panic and never write.
func TestZeroValueIsSilentAndSafe(t *testing.T) {
	var l Logger
	l.Info().Uint64("seq", 1).Msg("nothing should happen")
	l.Error().Err(errors.New("boom")).Msg("nor here")
	l.Component("journal").Str("cell_id", "sandbox-1").Debug().Msg("nor here")
	if l.Enabled(LevelError) {
		t.Fatal("the zero value claims to be enabled")
	}
}

// Str is how cell_id reaches every line without every call site repeating it.
func TestChildFieldsRideEveryLine(t *testing.T) {
	var buf bytes.Buffer
	l := New(&buf, Options{Level: LevelInfo}).Component("ship").Str("cell_id", "sandbox-1")
	l.Info().Uint64("epoch", 17).Msg("epoch claimed")
	m := decode(t, buf.String())
	if m["component"] != "ship" || m["cell_id"] != "sandbox-1" || m["epoch"] != float64(17) {
		t.Fatalf("fields: %s", buf.String())
	}
}

// Logf is the bridge for the components this change does not own. The formatted text has to
// survive as the message, because the runbook quotes some of those strings verbatim.
func TestLogfKeepsTheTextAsTheMessage(t *testing.T) {
	var buf bytes.Buffer
	logf := New(&buf, Options{Level: LevelInfo}).Logf(LevelWarn)
	logf("newrelic: push failed (%d in a row): %v", 1, errors.New("newrelic answered 403"))
	m := decode(t, buf.String())
	if m["level"] != "warn" {
		t.Fatalf("level: %v", m["level"])
	}
	want := "newrelic: push failed (1 in a row): newrelic answered 403"
	if m["message"] != want {
		t.Fatalf("message: %v, want %q", m["message"], want)
	}
}

func TestConsoleModeIsNotJSON(t *testing.T) {
	var buf bytes.Buffer
	New(&buf, Options{Level: LevelInfo, Console: true}).Info().Uint64("seq", 7).Msg("journal opened")
	out := buf.String()
	if strings.HasPrefix(strings.TrimSpace(out), "{") {
		t.Fatalf("console mode still wrote JSON: %s", out)
	}
	// The console encoder colours the key, so the field reads as "seq=" then the value.
	if !strings.Contains(out, "journal opened") || !strings.Contains(out, "seq=") {
		t.Fatalf("console mode lost the line: %s", out)
	}
}

func TestMSKeepsMicroseconds(t *testing.T) {
	if got := MS(1234 * time.Microsecond); got != 1.234 {
		t.Fatalf("MS: %v", got)
	}
	if got := MS(0); got != 0 {
		t.Fatalf("MS(0): %v", got)
	}
}
