package ship_test

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/clobberhq/clobber/blob"
	"github.com/clobberhq/clobber/engine"
	"github.com/clobberhq/clobber/gateway"
	"github.com/clobberhq/clobber/internal/clog"
	"github.com/clobberhq/clobber/journal"
	"github.com/clobberhq/clobber/journal/ship"
)

// A month of trading spans as many epochs as there were deploys in it, because every blue-green
// swap claims a new one. Restore reaches the live epoch alone, which is right for a disaster and
// useless for an audit: the snapshot that lets you replay last month is several epochs down.
// RestoreWindow is that reach, and these tests hold its two halves: it finds the snapshot wherever
// it lives and assembles everything above it, and it refuses a hole instead of assembling one.

// windowTraffic places n orders under its own id prefix, so a test can run it several times
// against one cell without colliding with an order id it already used.
func windowTraffic(t *testing.T, c *gateway.Gateway, prefix string, n int) {
	t.Helper()
	ctx := context.Background()
	for i := 0; i < n; i++ {
		side, acct := engine.SideBuy, engine.AccountID("acc_a")
		if i%2 == 1 {
			side, acct = engine.SideSell, "acc_b"
		}
		if _, err := c.Submit(ctx, engine.Command{
			Tenant: "t_drill", ID: engine.CommandID("cmd_" + prefix + itoa(i)),
			Body: engine.PlaceOrder{
				Order: engine.OrderID("ord_" + prefix + itoa(i)), Account: acct, Market: "mkt_d",
				Side: side, OrderTp: engine.OrderTypeLimit,
				Price: engine.Price(45 + i%10), Qty: 3, TIF: engine.TIFGTC,
			},
		}); err != nil {
			t.Fatalf("traffic %s%d: %v", prefix, i, err)
		}
	}
}

func TestRestoreWindowReachesBackPastTheLiveEpoch(t *testing.T) {
	defer journal.SetMaxSegmentForTests(8 << 10)()
	ctx := context.Background()
	store := blob.NewMem()
	ship.SetLogger(testLogger(t))
	t.Cleanup(func() { ship.SetLogger(clog.Nop()) })

	src := t.TempDir()
	c, err := gateway.Open(src)
	if err != nil {
		t.Fatalf("cell: %v", err)
	}
	t.Cleanup(func() { c.Close() })

	// Epoch 1: traffic, a snapshot, and a shipping tick. This is the month we will want to count
	// later, and its snapshot is the only one that will ever exist.
	s1, err := ship.New(ctx, store, "cells/window", src, "holder-1")
	if err != nil {
		t.Fatalf("shipper 1: %v", err)
	}
	// seedTraffic opens the market and funds the accounts the rest of the traffic needs.
	seedTraffic(t, c, 40)
	snapSeqWanted, err := c.LocalCell().Snapshot()
	if err != nil {
		t.Fatalf("snapshot: %v", err)
	}
	windowTraffic(t, c, "b", 40)
	s1.Tick(ctx)

	// Local retention moves the snapshot out, which is what makes this test worth writing: no
	// later epoch can re-ship what the box no longer holds, so the only copy of the base the
	// window stands on is the one in epoch 1.
	snapDir := filepath.Join(src, "snapshots")
	entries, err := os.ReadDir(snapDir)
	if err != nil {
		t.Fatalf("reading %s: %v", snapDir, err)
	}
	for _, e := range entries {
		if err := os.Remove(filepath.Join(snapDir, e.Name())); err != nil {
			t.Fatalf("pruning %s: %v", e.Name(), err)
		}
	}

	// Two more deploys, two more epochs, more trading in each.
	s2, err := ship.New(ctx, store, "cells/window", src, "holder-2")
	if err != nil {
		t.Fatalf("shipper 2: %v", err)
	}
	if s2.Epoch() != 2 {
		t.Fatalf("second claim took epoch %d, want 2", s2.Epoch())
	}
	windowTraffic(t, c, "c", 40)
	s2.Tick(ctx)

	s3, err := ship.New(ctx, store, "cells/window", src, "holder-3")
	if err != nil {
		t.Fatalf("shipper 3: %v", err)
	}
	windowTraffic(t, c, "d", 40)
	s3.Tick(ctx)

	want := cellHash(t, c)
	wantLast, err := c.Applied()
	if err != nil {
		t.Fatalf("applied: %v", err)
	}

	// The live epoch holds no snapshot at all, which is exactly the shape that makes Restore the
	// wrong tool here: it can only stand on what its own epoch carries.
	liveDest := t.TempDir()
	liveSnap, _, err := ship.Restore(ctx, store, "cells/window", liveDest)
	if err != nil {
		t.Fatalf("restore of the live epoch: %v", err)
	}
	if liveSnap != 0 {
		t.Fatalf("the live epoch carried snapshot %d, so this test is not exercising the reach it claims", liveSnap)
	}

	// The window: stand on the snapshot in epoch 1 and assemble forward through all three.
	dest := t.TempDir()
	snapSeq, lastSeq, err := ship.RestoreWindow(ctx, store, "cells/window", dest, snapSeqWanted)
	if err != nil {
		t.Fatalf("restore window: %v", err)
	}
	if snapSeq != snapSeqWanted {
		t.Fatalf("stood on snapshot %d, want %d (the one in epoch 1)", snapSeq, snapSeqWanted)
	}
	if lastSeq != wantLast {
		t.Fatalf("the window reaches seq %d, want %d: it did not assemble every epoch above the snapshot", lastSeq, wantLast)
	}

	// The assembled directory has to be a journal a cell can open, not a pile of objects: same
	// ledger hash as the source is the only reading of "the month replays to the same numbers".
	restored, err := gateway.Open(dest)
	if err != nil {
		t.Fatalf("opening the restored directory: %v", err)
	}
	t.Cleanup(func() { restored.Close() })
	if got := cellHash(t, restored); got != want {
		t.Fatalf("the restored window hashes %x, the source %x", got, want)
	}
}

// A window whose snapshot is below every snapshot the bucket still holds cannot be counted, and
// the honest answer is a refusal: replaying a partial log rebuilds a book that never existed, and
// a number taken off it would be wrong in the direction that undercharges without saying so.
func TestRestoreWindowRefusesAnUncoverableSeq(t *testing.T) {
	defer journal.SetMaxSegmentForTests(8 << 10)()
	ctx := context.Background()
	store := blob.NewMem()
	src := t.TempDir()
	c, err := gateway.Open(src)
	if err != nil {
		t.Fatalf("cell: %v", err)
	}
	t.Cleanup(func() { c.Close() })

	s, err := ship.New(ctx, store, "cells/floor", src, "h")
	if err != nil {
		t.Fatalf("shipper: %v", err)
	}
	// seedTraffic opens the market and funds the accounts the rest of the traffic needs.
	seedTraffic(t, c, 40)
	if _, err := c.LocalCell().Snapshot(); err != nil {
		t.Fatalf("snapshot: %v", err)
	}
	// Enough traffic to rotate the first segment closed, so the bucket holds it whole and the
	// test can drop it to raise the floor.
	windowTraffic(t, c, "b", 120)
	s.Tick(ctx)

	// Drop the segment that starts the log, which is what a bucket lifecycle rule or a botched
	// cleanup would do, leaving a floor above seq 1. The snapshot that survives stands at a seq
	// well above the window asked for below, so nothing bridges it.
	objs, err := store.List(ctx, "cells/floor/e0000000001/segments/")
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	var dropped bool
	for _, o := range objs {
		if journal.SegmentSeq(o.Key) == 1 {
			if err := store.Delete(ctx, o.Key); err != nil {
				t.Fatalf("delete: %v", err)
			}
			dropped = true
		}
	}
	if !dropped {
		t.Fatalf("the bucket holds no segment starting at seq 1 among %d, so the floor cannot be raised", len(objs))
	}

	_, _, err = ship.RestoreWindow(ctx, store, "cells/floor", t.TempDir(), 1)
	if err == nil {
		t.Fatal("a window below the bucket's floor restored anyway")
	}
}

// A chunk chain with a hole in it is refused, in the window path exactly as in Restore: bytes
// that are missing are never guessed at.
func TestRestoreWindowRefusesAHoleInAChain(t *testing.T) {
	defer journal.SetMaxSegmentForTests(8 << 10)()
	ctx := context.Background()
	store := blob.NewMem()
	src := t.TempDir()
	c, err := gateway.Open(src)
	if err != nil {
		t.Fatalf("cell: %v", err)
	}
	t.Cleanup(func() { c.Close() })

	s, err := ship.New(ctx, store, "cells/hole", src, "h")
	if err != nil {
		t.Fatalf("shipper: %v", err)
	}
	seedTraffic(t, c, 20)
	s.Tick(ctx)
	// A second tick with more traffic behind it appends to the same tail, so the active segment
	// arrives as a chain of chunks rather than as one object.
	windowTraffic(t, c, "b", 20)
	s.Tick(ctx)

	chunks, err := store.List(ctx, "cells/hole/e0000000001/chunks/")
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(chunks) < 2 {
		t.Skipf("the tail shipped as %d chunks, too few to punch a hole in", len(chunks))
	}
	// Remove the first chunk of the chain: the next one starts at an offset the assembly cannot
	// reach, which is the shape of a missing object.
	if err := store.Delete(ctx, chunks[0].Key); err != nil {
		t.Fatalf("delete: %v", err)
	}

	if _, _, err := ship.RestoreWindow(ctx, store, "cells/hole", t.TempDir(), 1); err == nil {
		t.Fatal("a chain with a hole assembled instead of being refused")
	}
}
