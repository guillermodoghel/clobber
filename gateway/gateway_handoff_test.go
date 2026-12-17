package gateway

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/clobberhq/clobber/journal"
)

// handoffSockDir is a short-path temp dir for the handoff socket: macOS caps a Unix socket path
// at 104 bytes and t.TempDir() is longer (cmd/clobberd/handoff_test.go hits the same limit and
// uses /tmp directly for the same reason).
func handoffSockDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "handoffwire")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	return dir
}

// These are the wire protocol tests for CLO-176: the releasing slot's engine socket is carried
// across the handoff alongside the position, and an older peer that never sends one is still
// compatible. The full switch (a standby actually moving its engine link) is exercised in
// cmd/clobberd/handoff_test.go, where two real gateway processes and real engines exist to move
// between; this file only needs the two ends of the handoff socket talking JSON to each other.

// requestInBackground runs client.Request on its own goroutine and returns a channel that
// carries its three results once it returns, so the test can service the server side (reading
// the request off srv.Requests() and answering it) without deadlocking against the client's
// own blocking call.
func requestInBackground(client *HandoffClient, deadline time.Duration) <-chan struct {
	pos          journal.Position
	engineSocket string
	err          error
} {
	out := make(chan struct {
		pos          journal.Position
		engineSocket string
		err          error
	}, 1)
	go func() {
		pos, engineSocket, err := client.Request(deadline)
		out <- struct {
			pos          journal.Position
			engineSocket string
			err          error
		}{pos, engineSocket, err}
	}()
	return out
}

// TestHandoffCarriesTheReleasingSlotsEngineSocket is CLO-176's wire-level regression: Release's
// engine socket argument reaches HandoffClient.Request's second return unchanged, alongside the
// position it already carried. Before this card, Release had no such argument and a standby had
// nothing but its own configured -engine-socket order to go on, which is exactly what stranded a
// fresh gateway slot on a just-retired engine slot on 2026-09-03 (sandbox-1, CLO-176): the order
// always tries engine-a first, and the engine step of that deploy had already moved to engine-b.
func TestHandoffCarriesTheReleasingSlotsEngineSocket(t *testing.T) {
	dir := handoffSockDir(t)
	path := filepath.Join(dir, "gateway-handoff.sock")
	srv, err := ListenHandoff(path, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()

	client, err := DialHandoff(path, "b")
	if err != nil || client == nil {
		t.Fatalf("DialHandoff: client=%v err=%v", client, err)
	}
	defer client.Close()

	out := requestInBackground(client, 2*time.Second)
	req := <-srv.Requests()
	if req.Slot != "b" {
		t.Fatalf("the request named slot %q, want b", req.Slot)
	}
	wantPos := journal.Position{Seq: 42, Segment: "seg-0001", Offset: 17}
	if err := req.Release(wantPos, "/data/clobber/journal/engine-b.sock"); err != nil {
		t.Fatal(err)
	}
	res := <-out
	if res.err != nil {
		t.Fatal(res.err)
	}
	if res.pos != wantPos {
		t.Fatalf("position: %+v, want %+v", res.pos, wantPos)
	}
	if res.engineSocket != "/data/clobber/journal/engine-b.sock" {
		t.Fatalf("engine socket: %q, want /data/clobber/journal/engine-b.sock", res.engineSocket)
	}
}

// TestHandoffRequestWithNoEngineSocketIsCompatible: a releasing slot that never names an engine
// socket (an older build, from before this card) still releases cleanly, and the standby's
// Request reads that as "" rather than an error. The caller (cmd/clobberd/main.go) treats "" as
// "trust my own configured socket order", the exact behaviour from before this card existed, so
// the first deploy that ships this change (the active slot is still the old build) still lands.
func TestHandoffRequestWithNoEngineSocketIsCompatible(t *testing.T) {
	dir := handoffSockDir(t)
	path := filepath.Join(dir, "gateway-handoff.sock")
	srv, err := ListenHandoff(path, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()

	client, err := DialHandoff(path, "b")
	if err != nil || client == nil {
		t.Fatalf("DialHandoff: client=%v err=%v", client, err)
	}
	defer client.Close()

	out := requestInBackground(client, 2*time.Second)
	req := <-srv.Requests()
	wantPos := journal.Position{Seq: 7, Segment: "seg-0000", Offset: 3}
	if err := req.Release(wantPos, ""); err != nil {
		t.Fatal(err)
	}
	res := <-out
	if res.err != nil {
		t.Fatal(res.err)
	}
	if res.pos != wantPos {
		t.Fatalf("position: %+v, want %+v", res.pos, wantPos)
	}
	if res.engineSocket != "" {
		t.Fatalf("engine socket: %q, want empty (an older peer named none)", res.engineSocket)
	}
}
