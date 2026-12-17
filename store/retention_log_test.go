package store_test

// The sweep's log: an operator who has never opened retention.go should learn from the lines
// themselves that this loop is hourly, what it deletes, and that it finished. That is the whole
// of what the counter and the trigger are for.

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/clobberhq/clobber/internal/clog"
	"github.com/clobberhq/clobber/store"
	"github.com/clobberhq/clobber/store/storetest"
)

// logBuf is a writer safe to read while the sweeper is still writing to it.
type logBuf struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (l *logBuf) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.Write(p)
}

func (l *logBuf) lines(t *testing.T) []map[string]any {
	t.Helper()
	l.mu.Lock()
	raw := l.buf.String()
	l.mu.Unlock()
	var out []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(raw), "\n") {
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

func (l *logBuf) saying(t *testing.T, suffix string) map[string]any {
	t.Helper()
	for _, m := range l.lines(t) {
		if s, ok := m["message"].(string); ok && strings.HasSuffix(s, suffix) {
			return m
		}
	}
	return nil
}

// A sweep that deleted nothing used to say nothing at all, which reads exactly like a sweep that
// hung. Now every pass announces itself with what woke it and closes with 8/8, and the empty
// steps in between stay at debug.
func TestASweepAnnouncesWhatWokeItAndSaysWhenItFinished(t *testing.T) {
	dsn := storetest.ScratchDB(t)
	st, err := store.Open(context.Background(), dsn)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(st.Close)
	if err := st.Migrate(context.Background()); err != nil {
		t.Fatalf("migrate: %v", err)
	}

	var buf logBuf
	ret := store.NewRetention(st, time.Hour)
	ret.Interval = time.Hour // one sweep, then the loop parks on the ticker
	ret.BatchPause = 0
	ret.Log = clog.New(&buf, clog.Options{Level: clog.LevelInfo})

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	done := make(chan struct{})
	go func() { defer close(done); ret.Run(ctx) }()

	deadline := time.Now().Add(15 * time.Second)
	for buf.saying(t, "retention: trimmed") == nil && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	cancel()
	<-done

	announce := buf.saying(t, "trades past 1h0m0s, account rows past 1h0m0s, candles past 720h0m0s, finished deliveries past 72h0m0s")
	if announce == nil {
		t.Fatalf("no sweep said what it was about to delete:\n%s", buf.buf.String())
	}
	if announce["trigger"] != "boot" || announce["routine"] != "retention" {
		t.Fatalf("the first sweep did not name itself: %v", announce)
	}
	if !strings.HasPrefix(announce["message"].(string), "🧹 retention: the first sweep since this cell started, then one every 1h0m0s") {
		t.Fatalf("the announce does not teach the cadence: %q", announce["message"])
	}

	trimmed := buf.saying(t, "retention: trimmed")
	if trimmed == nil {
		t.Fatalf("a sweep that deleted nothing never said it finished:\n%s", buf.buf.String())
	}
	if trimmed["message"] != "✅ 8/8 retention: trimmed" {
		t.Fatalf("the done line is not the last step: %q", trimmed["message"])
	}
	if trimmed["step"] != float64(8) || trimmed["steps"] != float64(8) || trimmed["trigger"] != "boot" {
		t.Fatalf("done fields: %v", trimmed)
	}
	// An empty sweep's six delete steps and its rollup are debug, so info stays two lines.
	if n := len(buf.lines(t)); n > 3 {
		t.Fatalf("an empty sweep wrote %d info lines, want the config line, the announce and the done:\n%s",
			n, buf.buf.String())
	}
}
