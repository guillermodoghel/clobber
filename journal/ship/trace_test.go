package ship_test

import (
	"context"
	"strings"
	"sync"
	"testing"

	"github.com/clobberhq/clobber/blob"
	"github.com/clobberhq/clobber/gateway"
	"github.com/clobberhq/clobber/internal/otlp"
	"github.com/clobberhq/clobber/journal"
	"github.com/clobberhq/clobber/journal/ship"
)

type spanSink struct {
	mu    sync.Mutex
	spans []*otlp.Span
}

func (s *spanSink) Enqueue(sp *otlp.Span) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.spans = append(s.spans, sp)
}

// A pass that uploads must leave a span per object it wrote, hung off the pass, or the bucket is
// invisible in a trace and the shipper's time goes unexplained.
func TestAPassLeavesASpanPerBucketCall(t *testing.T) {
	defer journal.SetMaxSegmentForTests(8 << 10)()
	ctx := context.Background()
	store := blob.Traced(blob.NewMem())

	src := t.TempDir()
	c, err := gateway.Open(src)
	if err != nil {
		t.Fatalf("cell: %v", err)
	}
	defer c.Close()

	s, err := ship.New(ctx, store, "cells/drill", src, "test-holder")
	if err != nil {
		t.Fatalf("shipper: %v", err)
	}
	sink := &spanSink{}
	s.Tracer = otlp.New(1, sink)

	seedTraffic(t, c, 120)
	s.Tick(ctx)

	sink.mu.Lock()
	defer sink.mu.Unlock()
	var pass *otlp.Span
	byName := map[string]int{}
	for _, sp := range sink.spans {
		byName[sp.Name()]++
		if sp.Name() == "ship.pass" {
			pass = sp
		}
	}
	if pass == nil {
		t.Fatal("the pass itself left no span")
	}
	var s3 int
	for name, n := range byName {
		if strings.HasPrefix(name, "s3.") {
			s3 += n
		}
	}
	if s3 == 0 {
		t.Fatalf("a pass that shipped left no bucket span; spans were %v", byName)
	}
	for _, sp := range sink.spans {
		if !strings.HasPrefix(sp.Name(), "s3.") {
			continue
		}
		if sp.ParentID() == "" {
			t.Errorf("%s is a root, so it is not attributed to the pass that made it", sp.Name())
		}
	}
}
