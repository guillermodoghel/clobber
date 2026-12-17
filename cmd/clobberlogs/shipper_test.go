package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

type capture struct {
	mu       sync.Mutex
	failNext int // requests to refuse before accepting
	batches  [][]nrLog
	keys     []string
}

func (c *capture) handler(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.failNext > 0 {
		c.failNext--
		http.Error(w, "nope", http.StatusInternalServerError)
		return
	}
	var blocks []nrLogBlock
	if err := json.Unmarshal(body, &blocks); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	// El bloque comun lleva host y tags; se aplanan sobre cada linea para que las aserciones
	// del test lean una linea completa, como la ve New Relic.
	var lines []nrLog
	for _, b := range blocks {
		for _, l := range b.Logs {
			if l.Attributes == nil {
				l.Attributes = map[string]string{}
			}
			for k, v := range b.Common.Attributes {
				if _, ok := l.Attributes[k]; !ok {
					l.Attributes[k] = v
				}
			}
			lines = append(lines, l)
		}
	}
	c.batches = append(c.batches, lines)
	c.keys = append(c.keys, r.Header.Get("Api-Key"))
	w.WriteHeader(http.StatusAccepted)
}

func (c *capture) all() []nrLog {
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []nrLog
	for _, b := range c.batches {
		out = append(out, b...)
	}
	return out
}

func newTestShipper(t *testing.T, cap *capture) *shipper {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(cap.handler))
	t.Cleanup(srv.Close)
	return &shipper{
		endpoint:   srv.URL + "/log/v1",
		apiKey:     "key-under-test",
		client:     srv.Client(),
		host:       "box",
		baseTags:   []string{"cell:test"},
		units:      unitSet("clobberd,clobbersim"),
		kernel:     true,
		batch:      500,
		flush:      20 * time.Millisecond,
		maxBuffer:  5000,
		cursorPath: filepath.Join(t.TempDir(), "cursor"),
		logf:       t.Logf,
	}
}

func line(cursor, unit, aboutUnit, transport, prio, msg string) string {
	f := map[string]any{
		"__CURSOR": cursor, "__REALTIME_TIMESTAMP": "1700000000123456", "PRIORITY": prio,
		"MESSAGE": msg, "_TRANSPORT": transport, "SYSLOG_IDENTIFIER": "x",
	}
	if unit != "" {
		f["_SYSTEMD_UNIT"] = unit
	}
	if aboutUnit != "" {
		f["UNIT"] = aboutUnit
	}
	b, _ := json.Marshal(f)
	return string(b) + "\n"
}

func TestParseFiltersAndShapes(t *testing.T) {
	s := newTestShipper(t, &capture{})

	e := s.parse([]byte(line("c1", "clobberd.service", "", "stdout", "3", "clobberd: snapshot: disk full")))
	if e == nil || e.service != "clobberd" || e.status != "error" || e.ts != 1700000000123 || e.cursor != "c1" {
		t.Fatalf("unit line: %+v", e)
	}
	if strings.Join(e.tags, ",") != "transport:stdout,identifier:x" {
		t.Fatalf("tags: %v", e.tags)
	}

	e = s.parse([]byte(line("c2", "", "", "kernel", "2", "Out of memory: Killed process 1234 (clobberd)")))
	if e == nil || e.service != "kernel" || e.status != "critical" {
		t.Fatalf("kernel line: %+v", e)
	}

	e = s.parse([]byte(line("c3", "init.scope", "clobberd.service", "journal", "6", "clobberd.service: Main process exited, code=killed, status=9/KILL")))
	if e == nil || e.service != "clobberd" || !strings.Contains(strings.Join(e.tags, ","), "logger:systemd") {
		t.Fatalf("systemd-about-unit line: %+v", e)
	}

	if e = s.parse([]byte(line("c4", "sshd.service", "", "journal", "6", "Accepted publickey"))); e != nil {
		t.Fatalf("another unit must be dropped: %+v", e)
	}
	if e = s.parse([]byte(`not json`)); e != nil {
		t.Fatalf("garbage must be dropped, got %+v", e)
	}

	// Non UTF-8 messages arrive as byte arrays.
	raw := `{"__CURSOR":"c5","_SYSTEMD_UNIT":"clobberd.service","PRIORITY":"6","MESSAGE":[104,105]}`
	if e = s.parse([]byte(raw)); e == nil || e.message != "hi" || e.status != "info" {
		t.Fatalf("byte-array message: %+v", e)
	}

	s.kernel = false
	if e = s.parse([]byte(line("c6", "", "", "kernel", "6", "x"))); e != nil {
		t.Fatal("kernel off must drop kernel lines")
	}
}

func TestShipsBatchesWritesCursorAndTags(t *testing.T) {
	cap := &capture{}
	s := newTestShipper(t, cap)
	pr, pw := io.Pipe()
	done := make(chan struct{})
	go func() { s.run(context.Background(), pr); close(done) }()

	fmt.Fprint(pw, line("c1", "clobberd.service", "", "stdout", "6", "one"))
	fmt.Fprint(pw, line("c2", "sshd.service", "", "journal", "6", "dropped"))
	fmt.Fprint(pw, line("c3", "", "", "kernel", "4", "two"))
	pw.Close()
	<-done

	got := cap.all()
	if len(got) != 2 {
		t.Fatalf("shipped %d lines, want 2: %+v", len(got), got)
	}
	if cap.keys[0] != "key-under-test" {
		t.Fatalf("Api-Key = %q", cap.keys[0])
	}
	a := got[0].Attributes
	if got[0].Message != "one" || a["service"] != "clobberd" || a["hostname"] != "box" ||
		a["source"] != "journald" || got[0].Timestamp != 1700000000123 || a["level"] != "info" {
		t.Fatalf("first item: %+v", got[0])
	}
	// The tags used to be one string; here each is an attribute of its own.
	if a["cell"] != "test" || a["transport"] != "stdout" || a["identifier"] != "x" {
		t.Fatalf("attributes: %+v", a)
	}
	if got[1].Attributes["service"] != "kernel" || got[1].Attributes["level"] != "warning" {
		t.Fatalf("second item: %+v", got[1])
	}
	if c := loadCursor(s.cursorPath); c != "c3" {
		t.Fatalf("cursor = %q, want the last accepted line's", c)
	}
	if s.sent != 2 || s.dropped != 0 || s.failures != 0 {
		t.Fatalf("counters: sent %d dropped %d failures %d", s.sent, s.dropped, s.failures)
	}
}

func TestRetriesInOrderAndBoundsTheBuffer(t *testing.T) {
	cap := &capture{failNext: 1}
	s := newTestShipper(t, cap)
	s.maxBuffer = 5
	s.flush = 10 * time.Millisecond
	pr, pw := io.Pipe()
	done := make(chan struct{})
	go func() { s.run(context.Background(), pr); close(done) }()

	for i := 1; i <= 8; i++ {
		fmt.Fprint(pw, line(fmt.Sprintf("c%d", i), "clobberd.service", "", "stdout", "6", fmt.Sprintf("m%d", i)))
	}
	// The first send fails (backoff 1s), so the lines pile up and the oldest three fall off
	// the bounded buffer; the retry after the backoff delivers the rest. Lines still pending
	// at EOF during a backoff are not lost either: follow restarts from the saved cursor.
	time.Sleep(2500 * time.Millisecond)
	pw.Close()
	<-done

	if s.dropped != 3 {
		t.Fatalf("dropped %d, want 3", s.dropped)
	}
	got := cap.all()
	var msgs []string
	for _, g := range got {
		msgs = append(msgs, g.Message)
	}
	if strings.Join(msgs, " ") != "m4 m5 m6 m7 m8" {
		t.Fatalf("delivered %v, want the five newest in order", msgs)
	}
	if s.failures < 1 {
		t.Fatal("expected at least one failed send")
	}
	if c := loadCursor(s.cursorPath); c != "c8" {
		t.Fatalf("cursor = %q", c)
	}
}

func TestJournalArgs(t *testing.T) {
	if got := strings.Join(journalArgs(""), " "); got != "-o json -a -q -f -n 0" {
		t.Fatalf("no cursor: %q", got)
	}
	if got := strings.Join(journalArgs("abc"), " "); got != "-o json -a -q -f --after-cursor=abc" {
		t.Fatalf("with cursor: %q", got)
	}
	if u := unitSet("clobberd, soladad.service,"); !u["clobberd.service"] || !u["soladad.service"] || len(u) != 2 {
		t.Fatalf("unitSet: %v", u)
	}
}

// A fake journalctl: with --after-cursor it refuses (a stale cursor), without it prints one
// line and exits; follow must drop the cursor, restart, and ship the line.
func TestFollowDropsAStaleCursor(t *testing.T) {
	if _, err := os.Stat("/bin/sh"); err != nil {
		t.Skip("needs /bin/sh")
	}
	cap := &capture{}
	s := newTestShipper(t, cap)
	os.WriteFile(s.cursorPath, []byte("stale"), 0o600)
	l := line("fresh", "clobberd.service", "", "stdout", "6", "after restart")
	script := filepath.Join(t.TempDir(), "journalctl")
	os.WriteFile(script, []byte("#!/bin/sh\ncase \"$*\" in *after-cursor*) echo 'Failed to seek to cursor' >&2; exit 1;; esac\nprintf '%s' '"+strings.TrimSpace(l)+"'\necho\nexit 0\n"), 0o755)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- follow(ctx, s, script) }()
	deadline := time.Now().Add(10 * time.Second)
	for len(cap.all()) == 0 && time.Now().Before(deadline) {
		time.Sleep(50 * time.Millisecond)
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("follow: %v", err)
	}
	got := cap.all()
	if len(got) < 1 || got[0].Message != "after restart" {
		t.Fatalf("expected the line after the cursor was dropped, got %+v", got)
	}
	if c := loadCursor(s.cursorPath); c != "fresh" {
		t.Fatalf("cursor = %q, want fresh", c)
	}
}

func TestNewRelicPayloadSharesTheHostAndKeepsPerLineLevels(t *testing.T) {
	s := &shipper{host: "box", baseTags: []string{"cell:test", "env:sandbox"}}
	body, err := s.encodeNewRelic([]*entry{
		{ts: 1_700_000_000_000, service: "clobberd", status: "error", message: "boom",
			tags: []string{"unit:clobberd.service"}},
		{ts: 1_700_000_000_001, service: "kernel", status: "warning", message: "oom"},
	})
	if err != nil {
		t.Fatalf("encoding: %v", err)
	}
	var blocks []nrLogBlock
	if err := json.Unmarshal(body, &blocks); err != nil {
		t.Fatalf("the payload is not the Log API's shape: %v", err)
	}
	if len(blocks) != 1 || len(blocks[0].Logs) != 2 {
		t.Fatalf("one block of two lines, got %d blocks", len(blocks))
	}
	common := blocks[0].Common.Attributes
	if common["hostname"] != "box" || common["source"] != "journald" || common["cell"] != "test" {
		t.Fatalf("the host, the source and the box's tags belong in the common block: %+v", common)
	}
	first := blocks[0].Logs[0]
	if first.Message != "boom" || first.Timestamp != 1_700_000_000_000 {
		t.Fatalf("the line survived wrong: %+v", first)
	}
	if first.Attributes["level"] != "error" {
		t.Errorf("status becomes level, which is what the log UI reads: %+v", first.Attributes)
	}
	if first.Attributes["service"] != "clobberd" || first.Attributes["unit"] != "clobberd.service" {
		t.Errorf("service and the line's own tags stay per line: %+v", first.Attributes)
	}
	if _, dup := first.Attributes["cell"]; dup {
		t.Error("a shared tag was repeated on a line, which is the payload cost this avoids")
	}
	if blocks[0].Logs[1].Attributes["service"] != "kernel" {
		t.Errorf("the second line kept its own service: %+v", blocks[0].Logs[1].Attributes)
	}
}
