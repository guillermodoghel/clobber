package gateway

import (
	"context"
	"encoding/binary"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/clobberhq/clobber/engine"
	"github.com/clobberhq/clobber/journal"
)

// Recovery from snapshots: the cadence decision (DECISIONS 2026-08-04) said when snapshots
// happen; this file is what they buy. A restart stands on the newest snapshot and replays the
// tail; a shutdown snapshot always covers the whole journal, which is what turns a behaviour
// version upgrade into a restart; and a snapshot that does not cover the log refuses loudly
// instead of rebuilding a state nobody was told about.

func snapTenant() engine.TenantID { return "t_snap" }

// snapSeed drives a cell through enough life to make recovery interesting: an account, money,
// a market, a resting order and a fill.
func snapSeed(t *testing.T, c *Gateway) {
	t.Helper()
	ctx := context.Background()
	submit := func(body engine.CommandBody) {
		t.Helper()
		if _, err := c.Submit(ctx, engine.Command{Tenant: snapTenant(), Body: body}); err != nil {
			t.Fatalf("seeding %T: %v", body, err)
		}
	}
	submit(engine.CreateAccount{Account: "acc_a", Reference: "a"})
	submit(engine.CreateAccount{Account: "acc_b", Reference: "b"})
	submit(engine.Credit{Account: "acc_a", Currency: "USDC", Amount: 100000})
	submit(engine.Credit{Account: "acc_b", Currency: "USDC", Amount: 100000})
	submit(engine.CreateMarket{
		Market: "mkt_snap", Symbol: "SNAP", MarketKd: engine.MarketKindBinary,
		Status: engine.MarketStatusOpen, SettlementCurrency: "USDC",
		TickSize: 1, LotSize: 1, MinPrice: 0, MaxPrice: 100,
	})
	submit(engine.PlaceOrder{
		Order: "ord_rest", Account: "acc_a", Market: "mkt_snap",
		Side: engine.SideBuy, OrderTp: engine.OrderTypeLimit, Price: 40, Qty: 10,
		TIF: engine.TIFGTC,
	})
	submit(engine.PlaceOrder{
		Order: "ord_take", Account: "acc_b", Market: "mkt_snap",
		Side: engine.SideSell, OrderTp: engine.OrderTypeLimit, Price: 40, Qty: 4,
		TIF: engine.TIFGTC,
	})
}

func ledgerHash(t *testing.T, c *Gateway) [32]byte {
	t.Helper()
	var h [32]byte
	if err := c.LocalCell().Read(func(st *engine.State) { h = st.Ledger().Hash() }); err != nil {
		t.Fatalf("read: %v", err)
	}
	return h
}

func TestRestartStandsOnTheShutdownSnapshot(t *testing.T) {
	dir := t.TempDir()
	c, err := Open(dir)
	if err != nil {
		t.Fatalf("new cell: %v", err)
	}
	key, err := c.CreateTenant(context.Background(), snapTenant())
	if err != nil {
		t.Fatalf("tenant: %v", err)
	}
	snapSeed(t, c)

	// A mid-life snapshot, then more commands, then the shutdown snapshot on Close: the
	// restart must stand on the newest one.
	if _, err := c.LocalCell().Snapshot(); err != nil {
		t.Fatalf("snapshot: %v", err)
	}
	if _, err := c.Submit(context.Background(), engine.Command{Tenant: snapTenant(), Body: engine.Credit{
		Account: "acc_a", Currency: "USDC", Amount: 5,
	}}); err != nil {
		t.Fatalf("post-snapshot credit: %v", err)
	}
	before := ledgerHash(t, c)
	lastSeq := c.jr().LastSeq()
	if err := c.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	snaps, err := journal.Snapshots(dir)
	if err != nil || len(snaps) != 2 {
		t.Fatalf("want the mid-life and the shutdown snapshot, got %v (%v)", snaps, err)
	}
	if got := journal.SnapshotSeq(snaps[1]); got != lastSeq {
		t.Fatalf("the shutdown snapshot reflects seq %d, the journal ends at %d", got, lastSeq)
	}

	r, err := Open(dir)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer r.Close()
	if after := ledgerHash(t, r); after != before {
		t.Fatal("the restored ledger does not hash like the one that shut down")
	}
	// The credential minted before the snapshot still authenticates: the key view was rebuilt
	// from state, not just from replayed commands.
	if _, ok := r.Lookup(HashKey(key.Secret)); !ok {
		t.Fatal("the tenant's key no longer authenticates after a snapshot restart")
	}
	// And the journal continues where it left off instead of restamping sequences.
	if _, err := r.Submit(context.Background(), engine.Command{Tenant: snapTenant(), Body: engine.Credit{
		Account: "acc_b", Currency: "USDC", Amount: 7,
	}}); err != nil {
		t.Fatalf("post-restart submit: %v", err)
	}
	if got := r.jr().LastSeq(); got != lastSeq+1 {
		t.Fatalf("journal continued at %d, want %d", got, lastSeq+1)
	}
}

// hackBehaviour rewrites the engine behaviour version every segment header declares, which is
// what a journal written by another build looks like without needing another build.
func hackBehaviour(t *testing.T, dir string, v uint32) {
	t.Helper()
	segs, err := journal.Segments(dir)
	if err != nil || len(segs) == 0 {
		t.Fatalf("no segments to hack: %v", err)
	}
	for _, s := range segs {
		f, err := os.OpenFile(s, os.O_RDWR, 0o644)
		if err != nil {
			t.Fatalf("open %s: %v", s, err)
		}
		var buf [4]byte
		binary.LittleEndian.PutUint32(buf[:], v)
		// The behaviour field sits right after the magic and the format byte.
		if _, err := f.WriteAt(buf[:], int64(len("CLBRJRNL"))+1); err != nil {
			t.Fatalf("hack %s: %v", s, err)
		}
		f.Close()
	}
}

func TestBehaviourUpgradeSealsTheOldLogAndContinues(t *testing.T) {
	dir := t.TempDir()
	c, err := Open(dir)
	if err != nil {
		t.Fatalf("new cell: %v", err)
	}
	if _, err := c.CreateTenant(context.Background(), snapTenant()); err != nil {
		t.Fatalf("tenant: %v", err)
	}
	snapSeed(t, c)
	before := ledgerHash(t, c)
	lastSeq := c.jr().LastSeq()
	if err := c.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	// The whole log now claims another behaviour version, and the shutdown snapshot covers
	// it: this is the deploy, seen from the new binary.
	hacked := engine.BehaviourVersion + 1
	hackBehaviour(t, dir, hacked)

	r, err := Open(dir)
	if err != nil {
		t.Fatalf("upgrade restart: %v", err)
	}
	defer r.Close()
	if after := ledgerHash(t, r); after != before {
		t.Fatal("the upgraded cell does not hash like the one that shut down")
	}

	// The old segments were sealed aside, named by the version that wrote them, and the live
	// directory starts a fresh segment at the snapshot's position.
	sealed, err := os.ReadDir(filepath.Join(dir, "sealed-bv3"))
	if hacked != 3 {
		// The subdir is named after the hacked version, whatever this build's number is.
		sealed, err = os.ReadDir(filepath.Join(dir, "sealed-bv"+uitoa(uint64(hacked))))
	}
	if err != nil || len(sealed) == 0 {
		t.Fatalf("sealed segments: %v (%v)", sealed, err)
	}
	segs, _ := journal.Segments(dir)
	if len(segs) != 1 || !strings.Contains(segs[0], uitoa20(lastSeq+1)) {
		t.Fatalf("live segments after the upgrade: %v, want one starting at %d", segs, lastSeq+1)
	}

	// And life goes on: new commands land, sequences continue.
	if _, err := r.Submit(context.Background(), engine.Command{Tenant: snapTenant(), Body: engine.Credit{
		Account: "acc_a", Currency: "USDC", Amount: 9,
	}}); err != nil {
		t.Fatalf("post-upgrade submit: %v", err)
	}
	if got := r.jr().LastSeq(); got != lastSeq+1 {
		t.Fatalf("journal continued at %d, want %d", got, lastSeq+1)
	}
}

func TestBehaviourUpgradeRefusesWhenTheSnapshotIsBehind(t *testing.T) {
	dir := t.TempDir()
	c, err := Open(dir)
	if err != nil {
		t.Fatalf("new cell: %v", err)
	}
	if _, err := c.CreateTenant(context.Background(), snapTenant()); err != nil {
		t.Fatalf("tenant: %v", err)
	}
	snapSeed(t, c)
	if err := c.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	// Take the shutdown snapshot away: what is left is an older snapshot or none, and a log
	// past it that this build would answer differently. The only honest move is refusal.
	snaps, _ := journal.Snapshots(dir)
	if len(snaps) == 0 {
		t.Fatal("no snapshots written at close")
	}
	if err := os.Remove(snaps[len(snaps)-1]); err != nil {
		t.Fatalf("removing snapshot: %v", err)
	}
	hackBehaviour(t, dir, engine.BehaviourVersion+1)

	if _, err := Open(dir); err == nil {
		t.Fatal("a behaviour mismatched log past its snapshot must refuse to open")
	} else if !strings.Contains(err.Error(), "behaviour") {
		t.Fatalf("the refusal does not say why: %v", err)
	}
}

// A snapshot that cannot reach disk must fail, not wedge. The streamed pipe (KNOWN-ISSUES 15)
// has the engine goroutine writing chunks while the caller drains them into the file; when the
// file cannot even be created the drain never runs, and without the abort path the engine would
// block on the pipe forever, taking the whole cell with it.
func TestSnapshotFailureDoesNotWedgeTheEngine(t *testing.T) {
	dir := t.TempDir()
	c, err := Open(dir)
	if err != nil {
		t.Fatalf("new cell: %v", err)
	}
	defer c.Close()
	if _, err := c.CreateTenant(context.Background(), snapTenant()); err != nil {
		t.Fatalf("tenant: %v", err)
	}
	snapSeed(t, c)

	// A regular file where the snapshot directory should be: MkdirAll fails before any byte
	// is drained.
	sdir := journal.SnapshotDir(dir)
	os.RemoveAll(sdir)
	if err := os.WriteFile(sdir, []byte("in the way"), 0o644); err != nil {
		t.Fatalf("blocking the snapshot dir: %v", err)
	}

	snapErr := make(chan error, 1)
	go func() {
		_, err := c.LocalCell().Snapshot()
		snapErr <- err
	}()
	select {
	case err := <-snapErr:
		if err == nil {
			t.Fatal("a snapshot with nowhere to go reported success")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("a snapshot with nowhere to go hung instead of failing")
	}

	// The engine is still alive: the next command lands.
	if _, err := c.Submit(context.Background(), engine.Command{Tenant: snapTenant(), Body: engine.Credit{
		Account: "acc_a", Currency: "USDC", Amount: 3,
	}}); err != nil {
		t.Fatalf("the engine is wedged after a failed snapshot: %v", err)
	}
}

func uitoa(v uint64) string {
	if v == 0 {
		return "0"
	}
	var b [20]byte
	i := len(b)
	for v > 0 {
		i--
		b[i] = byte('0' + v%10)
		v /= 10
	}
	return string(b[i:])
}

func uitoa20(v uint64) string {
	s := uitoa(v)
	for len(s) < 20 {
		s = "0" + s
	}
	return s
}
