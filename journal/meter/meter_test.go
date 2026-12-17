package meter_test

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/clobberhq/clobber/engine"
	"github.com/clobberhq/clobber/gateway"
	"github.com/clobberhq/clobber/journal"
	"github.com/clobberhq/clobber/journal/meter"
)

const meterTenant = engine.TenantID("t_meter")

// meterCell opens a cell with a market and two funded accounts, which is the least a trade needs.
func meterCell(t *testing.T) (*gateway.Gateway, string) {
	t.Helper()
	dir := t.TempDir()
	c, err := gateway.Open(dir)
	if err != nil {
		t.Fatalf("cell: %v", err)
	}
	t.Cleanup(func() { c.Close() })
	submit(t, c, engine.CreateMarket{
		Market: "mkt_m", Symbol: "METER", MarketKd: engine.MarketKindBinary,
		Status: engine.MarketStatusOpen, SettlementCurrency: "USDC",
		TickSize: 1, LotSize: 1, QtyScale: 0, MinPrice: 0, MaxPrice: 100,
	})
	for _, acc := range []engine.AccountID{"acc_maker", "acc_taker"} {
		submit(t, c, engine.CreateAccount{Account: acc, Reference: string(acc)})
		submit(t, c, engine.Credit{Account: acc, Currency: "USDC", Amount: 10_000_000})
	}
	return c, dir
}

func submit(t *testing.T, c *gateway.Gateway, body engine.CommandBody) []engine.Event {
	t.Helper()
	events, err := c.Submit(context.Background(), engine.Command{Tenant: meterTenant, Body: body})
	if err != nil {
		t.Fatalf("submit %T: %v", body, err)
	}
	return events
}

func order(id string, acc engine.AccountID, side engine.Side, price, qty int64) engine.PlaceOrder {
	return engine.PlaceOrder{
		Order: engine.OrderID(id), Account: acc, Market: "mkt_m", Side: side,
		OrderTp: engine.OrderTypeLimit, Price: engine.Price(price), Qty: engine.Qty(qty),
		TIF: engine.TIFGTC,
	}
}

// cross rests a sell and takes it, returning the At the trade carries: the IssuedAt of the taker's
// command, which is what the window filters on.
func cross(t *testing.T, c *gateway.Gateway, n int, price int64) int64 {
	t.Helper()
	submit(t, c, order(fmt.Sprintf("ord_m%d", n), "acc_maker", engine.SideSell, price, 1))
	events := submit(t, c, order(fmt.Sprintf("ord_t%d", n), "acc_taker", engine.SideBuy, price, 1))
	for _, ev := range events {
		if ev.Kind() == engine.EvTrade {
			return ev.At
		}
	}
	t.Fatalf("the cross at %d minted no trade", price)
	return 0
}

func wide() meter.Window {
	return meter.Window{From: time.Unix(0, 0).UTC(), To: time.Now().UTC().Add(time.Hour)}
}

// The count is of matches, and the window is half open on the trade's own timestamp.
func TestRunCountsMatchesInTheWindow(t *testing.T) {
	c, dir := meterCell(t)
	first := cross(t, c, 1, 50)
	second := cross(t, c, 2, 51)
	third := cross(t, c, 3, 52)
	if err := c.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	res, err := meter.Run(context.Background(), dir, wide())
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if !res.Covered {
		t.Fatalf("a whole log did not cover its own window: %s", res.Coverage)
	}
	if res.Total != 3 {
		t.Fatalf("three crosses counted %d trades, want 3", res.Total)
	}
	if len(res.Tenants) != 1 || res.Tenants[0].Tenant != meterTenant || res.Tenants[0].Trades != 3 {
		t.Fatalf("per tenant counts: %+v", res.Tenants)
	}

	// Half open on the nanosecond: a window that ends exactly at the third trade's timestamp
	// excludes it, and one that ends a nanosecond later includes it. An invoice boundary is a
	// month boundary, and this is what makes it exact instead of approximately right.
	upTo := meter.Window{From: time.Unix(0, 0).UTC(), To: time.Unix(0, third).UTC()}
	res, err = meter.Run(context.Background(), dir, upTo)
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if res.Total != 2 {
		t.Fatalf("a window ending at the third trade counted %d, want 2", res.Total)
	}
	including := meter.Window{From: time.Unix(0, 0).UTC(), To: time.Unix(0, third+1).UTC()}
	res, err = meter.Run(context.Background(), dir, including)
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if res.Total != 3 {
		t.Fatalf("a window ending one nanosecond later counted %d, want 3", res.Total)
	}

	// And from the other end: a window that opens after the first trade leaves it out.
	after := meter.Window{From: time.Unix(0, first+1).UTC(), To: time.Now().UTC().Add(time.Hour)}
	res, err = meter.Run(context.Background(), dir, after)
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if res.Total != 2 {
		t.Fatalf("a window opening after the first trade counted %d, want 2", res.Total)
	}
	_ = second
}

// The retry that the engine answers from its idempotency record must not be counted again: its
// events are the original's, and the original is already in the total.
func TestRunCountsAnIdempotentReplayOnce(t *testing.T) {
	c, dir := meterCell(t)
	submit(t, c, order("ord_m1", "acc_maker", engine.SideSell, 50, 1))
	taker := engine.Command{
		Tenant: meterTenant, IdemKey: "key_retry", RequestHash: [32]byte{9},
		Body: order("ord_t1", "acc_taker", engine.SideBuy, 50, 1),
	}
	if _, err := c.Submit(context.Background(), taker); err != nil {
		t.Fatalf("first submit: %v", err)
	}
	// The repeat journals too (two racing requests with one key both journal; the engine
	// arbitrates on apply), so the replay is really in the log the meter reads.
	if _, err := c.Submit(context.Background(), taker); err == nil {
		t.Fatal("the repeat was applied a second time instead of being replayed")
	}
	if err := c.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	res, err := meter.Run(context.Background(), dir, wide())
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if res.Total != 1 {
		t.Fatalf("one match with a retry behind it counted %d, want 1", res.Total)
	}
}

// The same window counted from two different starting points has to produce the same digest: ours
// stands on a snapshot the cell left behind, a customer's replays their copy from the origin, and
// the whole claim of "recomputable by both sides" is that those two agree.
func TestDigestIsTheSameFromDifferentPrefixes(t *testing.T) {
	c, dir := meterCell(t)
	before := cross(t, c, 1, 50)
	if _, err := c.LocalCell().Snapshot(); err != nil {
		t.Fatalf("snapshot: %v", err)
	}
	cross(t, c, 2, 51)
	cross(t, c, 3, 52)
	if err := c.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	// A window that opens after the first trade, so a snapshot taken between them is a bridge
	// the meter can stand on.
	w := meter.Window{From: time.Unix(0, before+1).UTC(), To: time.Now().UTC().Add(time.Hour)}
	stood, err := meter.Run(context.Background(), dir, w)
	if err != nil {
		t.Fatalf("run on the cell's own directory: %v", err)
	}
	if stood.StoodOn == 0 {
		t.Fatalf("the run replayed from the origin, so this test is not comparing two prefixes")
	}
	if stood.Total != 2 {
		t.Fatalf("the window counted %d trades, want 2", stood.Total)
	}

	// The customer's copy: the same log with no snapshots at all, replayed from the origin.
	copyDir := t.TempDir()
	copyJournalWithoutSnapshots(t, dir, copyDir)
	origin, err := meter.Run(context.Background(), copyDir, w)
	if err != nil {
		t.Fatalf("run on the copy: %v", err)
	}
	if origin.StoodOn != 0 {
		t.Fatalf("the copy stood on snapshot %d, so it is not the origin replay this test needs", origin.StoodOn)
	}
	if origin.Total != stood.Total {
		t.Fatalf("the two prefixes disagree on the count: %d and %d", stood.Total, origin.Total)
	}
	if origin.Digest() != stood.Digest() {
		t.Fatalf("the two prefixes disagree on the digest:\n  from the snapshot: %s\n  from the origin:   %s",
			stood.Digest(), origin.Digest())
	}
	// The replayed spans differ, which is the point: the digest commits to the answer, not to
	// the work.
	if origin.FirstSeq == stood.FirstSeq {
		t.Fatalf("both runs replayed from sequence %d, so the prefixes were not actually different", origin.FirstSeq)
	}
}

// A directory whose log starts above the window and holds no snapshot that predates it cannot
// answer, and says so instead of counting what it happens to hold.
func TestRunReportsAnUncoveredWindow(t *testing.T) {
	// Small segments, so the log rotates and there is an earliest segment to take away.
	defer journal.SetMaxSegmentForTests(8 << 10)()
	c, dir := meterCell(t)
	for i := 1; i <= 200; i++ {
		cross(t, c, i, int64(40+i%20))
	}
	if err := c.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	// Local retention took the first segment, which is the ordinary state of a box that has been
	// running for a while, and no snapshot below the window survived with it.
	trimmed := t.TempDir()
	copyJournalWithoutSnapshots(t, dir, trimmed)
	segs, err := filepath.Glob(filepath.Join(trimmed, "*.jrnl"))
	if err != nil || len(segs) == 0 {
		t.Fatalf("globbing segments: %v (%d found)", err, len(segs))
	}
	if err := os.Remove(segs[0]); err != nil {
		t.Fatalf("removing the first segment: %v", err)
	}
	if floor, ferr := journal.FloorSeq(trimmed); ferr != nil || floor <= 1 {
		t.Fatalf("the trimmed directory still starts at %d (err %v), so the setup did not build the floor this test is about", floor, ferr)
	}

	res, err := meter.Run(context.Background(), trimmed, wide())
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if res.Covered {
		t.Fatalf("a directory missing the window's start reported itself covered, total %d", res.Total)
	}
	if res.Coverage == "" {
		t.Fatal("an uncovered result carries no explanation, so an operator has nothing to act on")
	}
}

// copyJournalWithoutSnapshots copies a cell directory's segments and leaves its snapshots behind,
// which is how this file builds "the same log, replayed from the origin".
func copyJournalWithoutSnapshots(t *testing.T, src, dst string) {
	t.Helper()
	entries, err := os.ReadDir(src)
	if err != nil {
		t.Fatalf("reading %s: %v", src, err)
	}
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		data, rerr := os.ReadFile(filepath.Join(src, e.Name()))
		if rerr != nil {
			t.Fatalf("reading %s: %v", e.Name(), rerr)
		}
		if werr := os.WriteFile(filepath.Join(dst, e.Name()), data, 0o644); werr != nil {
			t.Fatalf("writing %s: %v", e.Name(), werr)
		}
	}
}
