package blob

import (
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/clobberhq/clobber/internal/otlp"
)

// sink collects ended spans.
type sink struct {
	mu    sync.Mutex
	spans []*otlp.Span
}

func (s *sink) Enqueue(sp *otlp.Span) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.spans = append(s.spans, sp)
}

func (s *sink) named(name string) *otlp.Span {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, sp := range s.spans {
		if sp.Name() == name {
			return sp
		}
	}
	return nil
}

func attr(t *testing.T, sp *otlp.Span, key string) string {
	t.Helper()
	if sp == nil {
		t.Fatalf("no span to read %q from", key)
	}
	for _, a := range sp.Attrs() {
		if a.Key == key {
			return a.Str
		}
	}
	return ""
}

func TestTracedEmitsOneClientSpanPerCallWithThePeerOnIt(t *testing.T) {
	sk := &sink{}
	tr := otlp.New(1, sk)
	root := tr.Start("ship.pass", otlp.KindInternal)
	ctx := otlp.WithSpan(context.Background(), root)

	store := Traced(NewMem())
	if err := store.Put(ctx, "cells/x/seg-1", []byte("hello")); err != nil {
		t.Fatalf("put: %v", err)
	}
	if _, err := store.Get(ctx, "cells/x/seg-1"); err != nil {
		t.Fatalf("get: %v", err)
	}
	root.End()

	put := sk.named("s3.Put")
	if put == nil {
		t.Fatal("the put left no span, so the bucket is invisible in a trace")
	}
	if attr(t, put, "rpc.system") != "aws-api" || attr(t, put, "http.request.method") != "PUT" {
		t.Errorf("a bucket call must read as a call leaving the process: %+v", put.Attrs())
	}
	if attr(t, put, "aws.s3.key") != "cells/x/seg-1" {
		t.Errorf("the key belongs on the span: %+v", put.Attrs())
	}
	if put.ParentID() != root.SpanID() {
		t.Error("the call must hang off the pass that made it, or its time goes unexplained")
	}
	if get := sk.named("s3.Get"); get == nil {
		t.Error("the get left no span")
	}
}

func TestTracedIsSilentWithoutAParentAndPassesEverythingThrough(t *testing.T) {
	sk := &sink{}
	store := Traced(NewMem())

	// No span in the context: the pass was not sampled, so nothing is emitted and the calls
	// still work. This is what makes the decorator free to leave in place.
	if err := store.Put(context.Background(), "k", []byte("v")); err != nil {
		t.Fatalf("put: %v", err)
	}
	got, err := store.Get(context.Background(), "k")
	if err != nil || string(got) != "v" {
		t.Fatalf("the decorator changed the answer: %q %v", got, err)
	}
	if len(sk.spans) != 0 {
		t.Errorf("an unsampled pass emitted %d spans", len(sk.spans))
	}
	if _, err := store.Get(context.Background(), "missing"); !errors.Is(err, ErrNotFound) {
		t.Errorf("errors must pass through unchanged, got %v", err)
	}
}

func TestTracedDoesNotWrapTwice(t *testing.T) {
	once := Traced(NewMem())
	if twice := Traced(once); twice != once {
		t.Error("wrapping a wrapped store would double every span")
	}
	if Traced(nil) != nil {
		t.Error("a nil store stays nil")
	}
}

func TestS3PeerNamesTheBucketAndHost(t *testing.T) {
	host, bucket := NewS3("clobber-cells-us-east-1", "us-east-1").Peer()
	if host != "clobber-cells-us-east-1.s3.us-east-1.amazonaws.com" || bucket != "clobber-cells-us-east-1" {
		t.Fatalf("peer = %q %q", host, bucket)
	}
	if host, _ := NewS3("b", "r", WithEndpoint("http://127.0.0.1:9000")).Peer(); host != "http://127.0.0.1:9000" {
		t.Fatalf("a custom endpoint names itself, got %q", host)
	}
}
