package solada_test

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/clobberhq/clobber/solada"
)

// The default is JSON in the shape the log intake reads: a message key, a lowercase level, and every
// field of its own faceted rather than buried in a sentence.
func TestNewLoggerWritesIntakeShapedJSON(t *testing.T) {
	buf := &bytes.Buffer{}
	log := solada.NewLogger(buf, "")
	log.Warn("swap", "swap", "sw_1", "payout_txid", "tx-9")

	var line map[string]any
	if err := json.Unmarshal(buf.Bytes(), &line); err != nil {
		t.Fatalf("the default logger does not write JSON: %v in %q", err, buf.String())
	}
	if line["message"] != "swap" {
		t.Fatalf("message = %v, want the msg key remapped", line["message"])
	}
	if line["level"] != "warn" {
		t.Fatalf("level = %v, want a lowercase level", line["level"])
	}
	if line["swap"] != "sw_1" || line["payout_txid"] != "tx-9" {
		t.Fatalf("the fields did not survive: %v", line)
	}
	if line["time"] == nil {
		t.Fatalf("no timestamp: %v", line)
	}
}

// A duration is spelled, not counted in zeros: encoding/json renders time.Duration as
// nanoseconds, which turns a five minute TTL into 300000000000 in a log a human has to read.
func TestNewLoggerSpellsDurations(t *testing.T) {
	buf := &bytes.Buffer{}
	solada.NewLogger(buf, "").Info("escrow payout mode", "attestation_ttl", 5*time.Minute)
	var line map[string]any
	if err := json.Unmarshal(buf.Bytes(), &line); err != nil {
		t.Fatalf("not JSON: %v in %q", err, buf.String())
	}
	if line["attestation_ttl"] != "5m0s" {
		t.Fatalf("attestation_ttl = %v, want it spelled", line["attestation_ttl"])
	}
}

// The level is the floor, and console swaps the encoder for the human readable one.
func TestNewLoggerSpec(t *testing.T) {
	buf := &bytes.Buffer{}
	log := solada.NewLogger(buf, "warn")
	log.Info("quiet")
	if buf.Len() != 0 {
		t.Fatalf("an info line got past a warn floor: %s", buf.String())
	}
	log.Error("loud")
	if !strings.Contains(buf.String(), `"level":"error"`) {
		t.Fatalf("the error line is missing or misshapen: %s", buf.String())
	}

	buf.Reset()
	console := solada.NewLogger(buf, "debug,console")
	console.Debug("swap", "swap", "sw_1")
	out := buf.String()
	if strings.HasPrefix(strings.TrimSpace(out), "{") {
		t.Fatalf("console still wrote JSON: %s", out)
	}
	if !strings.Contains(out, "swap=sw_1") || !strings.Contains(out, "level=debug") {
		t.Fatalf("the console line lost its shape: %s", out)
	}
}

func TestParseLogLevel(t *testing.T) {
	for spec, want := range map[string]slog.Level{
		"debug": slog.LevelDebug, "info": slog.LevelInfo, "warn": slog.LevelWarn,
		"warning": slog.LevelWarn, "error": slog.LevelError, "err": slog.LevelError,
		"": slog.LevelInfo, "nonsense": slog.LevelInfo,
	} {
		if got := solada.ParseLogLevel(spec); got != want {
			t.Fatalf("ParseLogLevel(%q) = %v, want %v", spec, got, want)
		}
	}
}
