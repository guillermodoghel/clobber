package ship_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/clobberhq/clobber/blob"
	"github.com/clobberhq/clobber/engine"
	"github.com/clobberhq/clobber/gateway"
	"github.com/clobberhq/clobber/internal/clog"
	"github.com/clobberhq/clobber/internal/otlp"
	"github.com/clobberhq/clobber/journal"
	"github.com/clobberhq/clobber/journal/ship"
)

// testWriter puts the shipper's structured lines in the test log, where they used to go
// through the Logf hook this package no longer has.
type testWriter struct{ t *testing.T }

func (w testWriter) Write(p []byte) (int, error) {
	w.t.Log(strings.TrimSpace(string(p)))
	return len(p), nil
}

func testLogger(t *testing.T) clog.Logger {
	return clog.New(testWriter{t}, clog.Options{Level: clog.LevelDebug})
}

// The drill, in miniature: a cell lives, ships, dies with its disk, and comes back from the
// bucket alone with the identical ledger. This is the property the whole package exists for;
// everything else in this file is the mechanics that make it hold.

func seedTraffic(t *testing.T, c *gateway.Gateway, n int) {
	t.Helper()
	ctx := context.Background()
	submit := func(id string, body engine.CommandBody) {
		t.Helper()
		if _, err := c.Submit(ctx, engine.Command{
			Tenant: "t_drill", ID: engine.CommandID(id), Body: body,
		}); err != nil {
			t.Fatalf("%s: %v", id, err)
		}
	}
	submit("cmd_a", engine.CreateAccount{Account: "acc_a", Reference: "a"})
	submit("cmd_b", engine.CreateAccount{Account: "acc_b", Reference: "b"})
	submit("cmd_ca", engine.Credit{Account: "acc_a", Currency: "USDC", Amount: 10_000_000})
	submit("cmd_cb", engine.Credit{Account: "acc_b", Currency: "USDC", Amount: 10_000_000})
	submit("cmd_m", engine.CreateMarket{
		Market: "mkt_d", Symbol: "DRILL", MarketKd: engine.MarketKindBinary,
		Status: engine.MarketStatusOpen, SettlementCurrency: "USDC",
		TickSize: 1, LotSize: 1, MinPrice: 0, MaxPrice: 100,
	})
	for i := 0; i < n; i++ {
		side, acct := engine.SideBuy, engine.AccountID("acc_a")
		if i%2 == 1 {
			side, acct = engine.SideSell, "acc_b"
		}
		submit("cmd_o"+itoa(i), engine.PlaceOrder{
			Order: engine.OrderID("ord_" + itoa(i)), Account: acct, Market: "mkt_d",
			Side: side, OrderTp: engine.OrderTypeLimit,
			Price: engine.Price(40 + i%20), Qty: 5, TIF: engine.TIFGTC,
		})
	}
}

func itoa(v int) string {
	if v == 0 {
		return "0"
	}
	var b [12]byte
	i := len(b)
	for v > 0 {
		i--
		b[i] = byte('0' + v%10)
		v /= 10
	}
	return string(b[i:])
}

func cellHash(t *testing.T, c *gateway.Gateway) [32]byte {
	t.Helper()
	var h [32]byte
	if err := c.LocalCell().Read(func(st *engine.State) { h = st.Ledger().Hash() }); err != nil {
		t.Fatalf("read: %v", err)
	}
	return h
}

func TestShipAndRestoreRoundTrip(t *testing.T) {
	defer journal.SetMaxSegmentForTests(8 << 10)()
	ctx := context.Background()
	store := blob.NewMem()

	src := t.TempDir()
	c, err := gateway.Open(src)
	if err != nil {
		t.Fatalf("cell: %v", err)
	}

	s, err := ship.New(ctx, store, "cells/drill", src, "test-holder")
	if err != nil {
		t.Fatalf("shipper: %v", err)
	}
	if s.Epoch() != 1 {
		t.Fatalf("first epoch = %d, want 1", s.Epoch())
	}
	ship.SetLogger(testLogger(t))
	t.Cleanup(func() { ship.SetLogger(clog.Nop()) })

	// Life: traffic, a mid-life snapshot, more traffic, shipping ticks interleaved. Small
	// segments force several rotations, so closed segments, chunks and snapshots all ship.
	seedTraffic(t, c, 120)
	s.Tick(ctx)
	if _, err := c.LocalCell().Snapshot(); err != nil {
		t.Fatalf("snapshot: %v", err)
	}
	seedTraffic2(t, c, 60)
	s.Tick(ctx)
	want := cellHash(t, c)

	// The disk dies here: nothing of src is ever read again. Restore from the bucket alone.
	dest := t.TempDir()
	snapSeq, lastSeq, err := ship.Restore(ctx, store, "cells/drill", dest)
	if err != nil {
		t.Fatalf("restore: %v", err)
	}
	if lastSeq < snapSeq {
		t.Fatalf("restore reports snapshot %d past journal %d", snapSeq, lastSeq)
	}

	r, err := gateway.Open(dest)
	if err != nil {
		t.Fatalf("restored cell: %v", err)
	}
	defer r.Close()
	if got := cellHash(t, r); got != want {
		t.Fatal("the restored ledger does not hash like the source")
	}

	// And the restored cell is alive: it accepts new commands.
	if _, err := r.Submit(ctx, engine.Command{Tenant: "t_drill", Body: engine.Credit{
		Account: "acc_a", Currency: "USDC", Amount: 1,
	}}); err != nil {
		t.Fatalf("restored cell refuses work: %v", err)
	}
	c.Close()
}

// seedTraffic2 is more of the same under different ids, to grow the log past the snapshot.
func seedTraffic2(t *testing.T, c *gateway.Gateway, n int) {
	t.Helper()
	ctx := context.Background()
	for i := 0; i < n; i++ {
		side, acct := engine.SideBuy, engine.AccountID("acc_a")
		if i%2 == 1 {
			side, acct = engine.SideSell, "acc_b"
		}
		if _, err := c.Submit(ctx, engine.Command{
			Tenant: "t_drill", ID: engine.CommandID("cmd_p" + itoa(i)),
			Body: engine.PlaceOrder{
				Order: engine.OrderID("ord_p" + itoa(i)), Account: acct, Market: "mkt_d",
				Side: side, OrderTp: engine.OrderTypeLimit,
				Price: engine.Price(45 + i%10), Qty: 3, TIF: engine.TIFGTC,
			},
		}); err != nil {
			t.Fatalf("traffic2 %d: %v", i, err)
		}
	}
}

// A second claimant bumps the epoch, and its epoch is self contained: restore reads only the
// new epoch and still lands on the full state, because the epoch starts from the newest
// snapshot the claimant held.
func TestSecondEpochIsSelfContained(t *testing.T) {
	defer journal.SetMaxSegmentForTests(8 << 10)()
	ctx := context.Background()
	store := blob.NewMem()

	src := t.TempDir()
	c, err := gateway.Open(src)
	if err != nil {
		t.Fatalf("cell: %v", err)
	}

	s1, err := ship.New(ctx, store, "cells/drill", src, "holder-1")
	if err != nil {
		t.Fatalf("shipper 1: %v", err)
	}
	seedTraffic(t, c, 80)
	s1.Tick(ctx)
	if _, err := c.LocalCell().Snapshot(); err != nil {
		t.Fatalf("snapshot: %v", err)
	}

	// The process restarts: a new shipper claims epoch 2 and ships from the snapshot.
	s2, err := ship.New(ctx, store, "cells/drill", src, "holder-2")
	if err != nil {
		t.Fatalf("shipper 2: %v", err)
	}
	if s2.Epoch() != 2 {
		t.Fatalf("second epoch = %d, want 2", s2.Epoch())
	}
	seedTraffic2(t, c, 40)
	s2.Tick(ctx)
	want := cellHash(t, c)

	dest := t.TempDir()
	if _, _, err := ship.Restore(ctx, store, "cells/drill", dest); err != nil {
		t.Fatalf("restore: %v", err)
	}
	r, err := gateway.Open(dest)
	if err != nil {
		t.Fatalf("restored cell: %v", err)
	}
	defer r.Close()
	if got := cellHash(t, r); got != want {
		t.Fatal("epoch 2 alone does not restore the full state")
	}
	c.Close()
}

// Local retention: once two shipped snapshots cover a segment, it leaves the local disk, and
// the cell still restarts locally (from the newest snapshot) and restores from the bucket.
func TestLocalRetentionPrunesCoveredSegments(t *testing.T) {
	defer journal.SetMaxSegmentForTests(4 << 10)()
	ctx := context.Background()
	store := blob.NewMem()

	src := t.TempDir()
	c, err := gateway.Open(src)
	if err != nil {
		t.Fatalf("cell: %v", err)
	}
	s, err := ship.New(ctx, store, "cells/drill", src, "holder")
	if err != nil {
		t.Fatalf("shipper: %v", err)
	}

	seedTraffic(t, c, 100)
	s.Tick(ctx)
	if _, err := c.LocalCell().Snapshot(); err != nil {
		t.Fatalf("snapshot 1: %v", err)
	}
	seedTraffic2(t, c, 50)
	s.Tick(ctx)
	if _, err := c.LocalCell().Snapshot(); err != nil {
		t.Fatalf("snapshot 2: %v", err)
	}
	before, _ := journal.Segments(src)
	s.Tick(ctx)
	after, _ := journal.Segments(src)
	if len(after) >= len(before) {
		t.Fatalf("retention pruned nothing: %d segments before, %d after", len(before), len(after))
	}

	want := cellHash(t, c)
	if err := c.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	// The pruned local disk still restarts: recovery stands on the snapshot, not the history.
	local, err := gateway.Open(src)
	if err != nil {
		t.Fatalf("pruned local restart: %v", err)
	}
	if got := cellHash(t, local); got != want {
		t.Fatal("the pruned local restart lost state")
	}
	local.Close()
}

// A failing bucket never advances the shipped state: the next tick retries and the bucket
// converges, which is what makes shipping safe to run against a flaky network.
func TestShippingRetriesAfterFailure(t *testing.T) {
	defer journal.SetMaxSegmentForTests(8 << 10)()
	ctx := context.Background()
	store := blob.NewMem()

	src := t.TempDir()
	c, err := gateway.Open(src)
	if err != nil {
		t.Fatalf("cell: %v", err)
	}
	defer c.Close()
	s, err := ship.New(ctx, store, "cells/drill", src, "holder")
	if err != nil {
		t.Fatalf("shipper: %v", err)
	}

	seedTraffic(t, c, 60)
	store.FailPut = context.DeadlineExceeded
	s.Tick(ctx) // everything fails, nothing is marked shipped
	store.FailPut = nil
	s.Tick(ctx) // and everything ships now
	want := cellHash(t, c)

	dest := t.TempDir()
	if _, _, err := ship.Restore(ctx, store, "cells/drill", dest); err != nil {
		t.Fatalf("restore after retry: %v", err)
	}
	r, err := gateway.Open(dest)
	if err != nil {
		t.Fatalf("restored cell: %v", err)
	}
	defer r.Close()
	if got := cellHash(t, r); got != want {
		t.Fatal("retried shipping does not restore the full state")
	}
}

// The restored directory looks like a journal directory, not like an export: segments under
// the root, snapshots under snapshots/, nothing else.
func TestRestoreLayoutIsAJournalDir(t *testing.T) {
	defer journal.SetMaxSegmentForTests(8 << 10)()
	ctx := context.Background()
	store := blob.NewMem()
	src := t.TempDir()
	c, err := gateway.Open(src)
	if err != nil {
		t.Fatalf("cell: %v", err)
	}
	s, err := ship.New(ctx, store, "cells/x", src, "h")
	if err != nil {
		t.Fatalf("shipper: %v", err)
	}
	seedTraffic(t, c, 40)
	s.Tick(ctx)
	c.Close()

	dest := t.TempDir()
	if _, _, err := ship.Restore(ctx, store, "cells/x", dest); err != nil {
		t.Fatalf("restore: %v", err)
	}
	entries, _ := os.ReadDir(dest)
	for _, e := range entries {
		name := e.Name()
		switch {
		case e.IsDir() && name == "snapshots":
		case !e.IsDir() && strings.HasSuffix(name, ".jrnl"):
		default:
			t.Fatalf("unexpected entry in the restored dir: %s", filepath.Join(dest, name))
		}
	}
}

// A pass with real work roots one ship.pass span, its own service, with a child per stage that
// actually did something: a snapshot, a whole segment or its chunk, a prune. A nil Tracer stays
// a no-op (checked separately, T49's other engine-adjacent packages carry the same test), which
// is what lets shipping be traced or not without any call site caring.
func TestTickTracesOnePassSpanPerService(t *testing.T) {
	defer journal.SetMaxSegmentForTests(8 << 10)()
	ctx := context.Background()
	store := blob.NewMem()

	src := t.TempDir()
	c, err := gateway.Open(src)
	if err != nil {
		t.Fatalf("cell: %v", err)
	}
	defer c.Close()

	mem := &otlp.Memory{}
	s, err := ship.New(ctx, store, "cells/traced", src, "holder")
	if err != nil {
		t.Fatalf("shipper: %v", err)
	}
	s.Tracer = otlp.New(1, mem)

	seedTraffic(t, c, 120)
	s.Tick(ctx)

	spans := mem.Take()
	var pass *otlp.Span
	services := map[string]bool{}
	for _, sp := range spans {
		services[sp.Service()] = true
		if sp.Name() == "ship.pass" {
			pass = sp
		}
	}
	if pass == nil {
		t.Fatalf("no ship.pass span among %d spans", len(spans))
	}
	if pass.Service() != "clobber-ship" {
		t.Fatalf("ship.pass service = %q, want clobber-ship", pass.Service())
	}
	if pass.ParentID() != "" {
		t.Fatal("ship.pass must be a root span")
	}
	// Every span this pass emits declares clobber-ship: it is the only service shipping ever
	// speaks as (T49 keeps every background loop's spans in its own single service).
	if len(services) != 1 || !services["clobber-ship"] {
		t.Fatalf("spans span more than one service: %v", services)
	}
	// A pass that shipped real traffic has at least one child under the root: a snapshot,
	// whole segments or their chunks, and a prune all cut on a fresh epoch's first pass.
	if len(spans) < 2 {
		t.Fatalf("a pass with real traffic produced only %d span(s)", len(spans))
	}
}

// A nil Tracer, the default before composition wires one in, is a working no-op: shipping with
// tracing off never blocks on it and never panics reaching into it.
func TestTickWithNoTracerIsANoOp(t *testing.T) {
	defer journal.SetMaxSegmentForTests(8 << 10)()
	ctx := context.Background()
	store := blob.NewMem()
	src := t.TempDir()
	c, err := gateway.Open(src)
	if err != nil {
		t.Fatalf("cell: %v", err)
	}
	defer c.Close()
	s, err := ship.New(ctx, store, "cells/untraced", src, "holder")
	if err != nil {
		t.Fatalf("shipper: %v", err)
	}
	seedTraffic(t, c, 20)
	s.Tick(ctx) // s.Tracer is nil; this must not panic
	if s.ShippedSeq() == 0 {
		t.Fatal("an untraced pass shipped nothing")
	}
}
