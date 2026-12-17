package ship_test

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"

	"github.com/clobberhq/clobber/blob"
	"github.com/clobberhq/clobber/gateway"
	"github.com/clobberhq/clobber/internal/clog"
	"github.com/clobberhq/clobber/journal"
	"github.com/clobberhq/clobber/journal/ship"
)

// capture collects the package's JSON lines for one test.
type capture struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (c *capture) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.buf.Write(p)
}

// find matches on the END of the message: a line written by the shipping routine
// (internal/clog/routine.go) wears a glyph and its stage fraction in front of the words it has
// always said, and the point of putting them in front is that a grep for those words keeps
// working. This is that grep.
func (c *capture) find(t *testing.T, msg string) map[string]any {
	t.Helper()
	c.mu.Lock()
	raw := c.buf.String()
	c.mu.Unlock()
	for _, line := range strings.Split(strings.TrimSpace(raw), "\n") {
		if line == "" {
			continue
		}
		var m map[string]any
		if err := json.Unmarshal([]byte(line), &m); err != nil {
			t.Fatalf("log line is not JSON: %v\n%s", err, line)
		}
		if line, ok := m["message"].(string); ok && strings.HasSuffix(line, msg) {
			return m
		}
	}
	return nil
}

func (c *capture) mustFind(t *testing.T, msg string) map[string]any {
	t.Helper()
	m := c.find(t, msg)
	if m == nil {
		c.mu.Lock()
		defer c.mu.Unlock()
		t.Fatalf("no line said %q:\n%s", msg, c.buf.String())
	}
	return m
}

func captureShip(t *testing.T, level clog.Level) *capture {
	t.Helper()
	c := &capture{}
	ship.SetLogger(clog.New(c, clog.Options{Level: level}))
	t.Cleanup(func() { ship.SetLogger(clog.Nop()) })
	return c
}

// flakyStore is a bucket that can be made to refuse writes and then let them through again,
// which is what an S3 outage looks like from inside a cell.
type flakyStore struct {
	blob.Store
	fail *bool
	err  error
}

func (f flakyStore) Put(ctx context.Context, key string, data []byte) error {
	if *f.fail {
		return f.err
	}
	return f.Store.Put(ctx, key, data)
}

// The watermark is the point of the whole exercise: next to clobber_journal_seq it is the
// recovery point objective, live, instead of a promise about a cadence.
func TestShippedSeqFollowsTheBucket(t *testing.T) {
	defer journal.SetMaxSegmentForTests(8 << 10)()
	c := captureShip(t, clog.LevelDebug)

	ctx := context.Background()
	src := t.TempDir()
	store := blob.NewMem()
	cell, err := gateway.Open(src)
	if err != nil {
		t.Fatalf("cell: %v", err)
	}
	defer cell.Close()

	s, err := ship.New(ctx, store, "cells/watermark", src, "test-holder")
	if err != nil {
		t.Fatalf("shipper: %v", err)
	}
	if s.ShippedSeq() != 0 {
		t.Fatalf("a shipper that has not shipped reports seq %d", s.ShippedSeq())
	}
	c.mustFind(t, "shipping epoch claimed")

	seedTraffic(t, cell, 40)
	s.Tick(ctx)

	last, err := journal.LastSeqAnyBehaviour(src)
	if err != nil {
		t.Fatal(err)
	}
	if got := s.ShippedSeq(); got != last {
		t.Fatalf("shipped seq %d, the journal is at %d", got, last)
	}
	// Success is a line now, where it used to be silence.
	chunk := c.mustFind(t, "tail chunk shipped")
	if chunk["level"] != "debug" {
		t.Fatalf("a chunk is not a debug line: %v", chunk)
	}
	if _, ok := chunk["seq"]; !ok {
		t.Fatalf("the chunk line carries no sequence: %v", chunk)
	}

	// More traffic, another pass: the watermark moves with it.
	seedTraffic2(t, cell, 40)
	s.Tick(ctx)
	next, err := journal.LastSeqAnyBehaviour(src)
	if err != nil {
		t.Fatal(err)
	}
	if next <= last {
		t.Fatalf("the second batch journaled nothing: %d then %d", last, next)
	}
	if got := s.ShippedSeq(); got != next {
		t.Fatalf("shipped seq %d after a second pass, journal at %d", got, next)
	}

	// A pass with nothing new must not move it, and must never move it backwards.
	s.Tick(ctx)
	if got := s.ShippedSeq(); got != next {
		t.Fatalf("an idle pass moved the watermark to %d, want %d", got, next)
	}
}

// A bucket that stops accepting writes is a warning while it might be a hiccup, and an error
// once it plainly is not. Either way the log says it, which is the half that already existed;
// the recovery line is the half that did not.
func TestAFailingBucketWarnsThenErrorsThenRecovers(t *testing.T) {
	defer journal.SetMaxSegmentForTests(8 << 10)()
	c := captureShip(t, clog.LevelInfo)

	ctx := context.Background()
	src := t.TempDir()
	cell, err := gateway.Open(src)
	if err != nil {
		t.Fatalf("cell: %v", err)
	}
	defer cell.Close()
	seedTraffic(t, cell, 10)

	fail := false
	store := flakyStore{Store: blob.NewMem(), fail: &fail, err: context.DeadlineExceeded}
	s, err := ship.New(ctx, store, "cells/sick", src, "test-holder")
	if err != nil {
		t.Fatalf("shipper: %v", err)
	}

	fail = true
	s.Tick(ctx)
	first := c.mustFind(t, "shipping pass failed, retrying next cadence")
	if first["level"] != "warn" || first["consecutive"] != float64(1) {
		t.Fatalf("first failure: %v", first)
	}
	if c.find(t, "shipping is down: the bucket has not accepted an upload for several passes") != nil {
		t.Fatal("one failed pass already claimed shipping is down")
	}
	for i := 0; i < 4; i++ {
		s.Tick(ctx)
	}
	down := c.mustFind(t, "shipping is down: the bucket has not accepted an upload for several passes")
	if down["level"] != "error" {
		t.Fatalf("a run of failures is not an error line: %v", down)
	}
	if s.ShippedSeq() != 0 {
		t.Fatalf("nothing was accepted but the watermark moved to %d", s.ShippedSeq())
	}

	fail = false
	s.Tick(ctx)
	rec := c.mustFind(t, "shipping recovered")
	if rec["level"] != "info" {
		t.Fatalf("recovery line: %v", rec)
	}
	if s.ShippedSeq() == 0 {
		t.Fatal("the watermark did not move once the bucket came back")
	}
}

// The shipper's accounting is what a durability dashboard reads: how much went up, how long it
// spent doing it, when it last succeeded, and how much local disk the bucket bought back. The
// log carried every one of these events one line at a time, which answers what happened and
// never how much or how long ago.
func TestStatsAccountForWhatWentUp(t *testing.T) {
	defer journal.SetMaxSegmentForTests(8 << 10)()
	captureShip(t, clog.LevelDebug)

	ctx := context.Background()
	src := t.TempDir()
	store := blob.NewMem()
	cell, err := gateway.Open(src)
	if err != nil {
		t.Fatalf("cell: %v", err)
	}
	defer cell.Close()

	s, err := ship.New(ctx, store, "cells/stats", src, "test-holder")
	if err != nil {
		t.Fatalf("shipper: %v", err)
	}

	// Nothing has happened yet, and the zero reading says so rather than implying a shipper
	// that shipped nothing successfully a long time ago.
	if st := s.Stats(); st.Chunks != 0 || st.Bytes != 0 || !st.LastUpload.IsZero() {
		t.Fatalf("a shipper that has not shipped reports %+v", st)
	}

	seedTraffic(t, cell, 40)
	s.Tick(ctx)

	st := s.Stats()
	if st.Chunks == 0 && st.Segments == 0 {
		t.Fatalf("a pass that shipped the journal counted no objects: %+v", st)
	}
	if st.Bytes <= 0 {
		t.Fatalf("objects went up carrying no bytes: %+v", st)
	}
	if st.LastUpload.IsZero() {
		t.Fatal("a successful upload left no timestamp behind")
	}
	if st.LastPassOK.IsZero() {
		t.Fatal("a clean pass left no timestamp behind")
	}
	if st.Failures != 0 || st.Consecutive != 0 {
		t.Fatalf("a clean pass counted failures: %+v", st)
	}
	if st.Epoch == 0 {
		t.Fatalf("stats carry no epoch: %+v", st)
	}
	if st.ShippedSeq == 0 {
		t.Fatalf("stats carry no watermark after a pass that shipped: %+v", st)
	}
	// Seconds is lifetime time inside Put. A memory store is fast, not instant, and either way
	// it must never go backwards or negative.
	if st.Seconds < 0 {
		t.Fatalf("negative time inside the store: %+v", st)
	}

	before := st
	seedTraffic2(t, cell, 40)
	s.Tick(ctx)
	after := s.Stats()
	if after.Bytes <= before.Bytes {
		t.Fatalf("a second shipping pass added no bytes: %d then %d", before.Bytes, after.Bytes)
	}
	if after.Seconds < before.Seconds {
		t.Fatalf("lifetime time went backwards: %v then %v", before.Seconds, after.Seconds)
	}

	// A pass with nothing to do must not invent uploads, and must still stamp the pass.
	idle := s.Stats()
	s.Tick(ctx)
	quiet := s.Stats()
	if quiet.Chunks != idle.Chunks || quiet.Bytes != idle.Bytes {
		t.Fatalf("an idle pass counted an upload: %+v then %+v", idle, quiet)
	}
	if !quiet.LastPassOK.After(idle.LastPassOK) && !quiet.LastPassOK.Equal(idle.LastPassOK) {
		t.Fatal("an idle pass moved the last clean pass backwards")
	}
}

// A bucket that refuses counts, and the count is lifetime: the consecutive run resets on
// recovery and the total does not, because "it has failed eleven times today" and "it is
// failing right now" are different questions and an alert needs both.
func TestStatsCountFailuresForLife(t *testing.T) {
	defer journal.SetMaxSegmentForTests(8 << 10)()
	captureShip(t, clog.LevelDebug)

	ctx := context.Background()
	src := t.TempDir()
	fail := false
	store := flakyStore{Store: blob.NewMem(), fail: &fail, err: context.DeadlineExceeded}
	cell, err := gateway.Open(src)
	if err != nil {
		t.Fatalf("cell: %v", err)
	}
	defer cell.Close()

	s, err := ship.New(ctx, store, "cells/failstats", src, "test-holder")
	if err != nil {
		t.Fatalf("shipper: %v", err)
	}
	seedTraffic(t, cell, 40)

	fail = true
	s.Tick(ctx)
	s.Tick(ctx)
	failed := s.Stats()
	if failed.Failures == 0 {
		t.Fatalf("a refusing bucket counted no failures: %+v", failed)
	}
	if failed.Consecutive == 0 {
		t.Fatalf("a refusing bucket reports no current run: %+v", failed)
	}

	fail = false
	s.Tick(ctx)
	recovered := s.Stats()
	if recovered.Consecutive != 0 {
		t.Fatalf("the run did not reset on recovery: %+v", recovered)
	}
	if recovered.Failures != failed.Failures {
		t.Fatalf("the lifetime count moved on recovery: %d then %d",
			failed.Failures, recovered.Failures)
	}
	if recovered.LastPassOK.IsZero() {
		t.Fatal("the recovering pass left no clean timestamp")
	}
}
