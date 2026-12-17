package ship_test

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/clobberhq/clobber/blob"
	"github.com/clobberhq/clobber/engine"
	"github.com/clobberhq/clobber/gateway"
	"github.com/clobberhq/clobber/journal"
	"github.com/clobberhq/clobber/journal/ship"
)

// The shadow (CLO-190): a second shipper on a filesystem store, running ahead of the bucket's,
// that never touches the local files and prunes its own store instead. A restore from the
// shadow alone hashes like the source, which is the property the Pro tier's "RPO on instance
// death" stands on.
func TestShadowShipsRestoresAndPrunesItsStoreNotTheDisk(t *testing.T) {
	defer journal.SetMaxSegmentForTests(4 << 10)()
	ctx := context.Background()
	bucket := blob.NewMem()
	shadowStore, err := blob.NewFS(filepath.Join(t.TempDir(), "shadow"))
	if err != nil {
		t.Fatalf("fs store: %v", err)
	}

	src := t.TempDir()
	c, err := gateway.Open(src)
	if err != nil {
		t.Fatalf("cell: %v", err)
	}
	toBucket, err := ship.New(ctx, bucket, "cells/drill", src, "bucket")
	if err != nil {
		t.Fatalf("bucket shipper: %v", err)
	}
	shadow, err := ship.New(ctx, shadowStore, "cells/drill", src, "shadow")
	if err != nil {
		t.Fatalf("shadow shipper: %v", err)
	}
	shadow.KeepLocal()
	shadow.SetCadence(ship.ShadowCadence)
	if shadow.Cadence() != ship.ShadowCadence {
		t.Fatalf("cadence = %s", shadow.Cadence())
	}
	epoch := fmt.Sprintf("cells/drill/e%010d", shadow.Epoch())

	// Life, with the shadow cutting more often than the bucket: two snapshots, several
	// rotations, chunks of the active segment on every shadow pass.
	seedTraffic(t, c, 100)
	shadow.Tick(ctx)
	if _, err := c.LocalCell().Snapshot(); err != nil {
		t.Fatalf("snapshot 1: %v", err)
	}
	seedTraffic2(t, c, 50)
	shadow.Tick(ctx)
	toBucket.Tick(ctx)
	if _, err := c.LocalCell().Snapshot(); err != nil {
		t.Fatalf("snapshot 2: %v", err)
	}
	for i := 0; i < 40; i++ { // more log past the second snapshot, under ids nothing else used
		if _, err := c.Submit(ctx, engine.Command{
			Tenant: "t_drill", ID: engine.CommandID("cmd_s" + itoa(i)),
			Body: engine.Credit{Account: "acc_a", Currency: "USDC", Amount: 1},
		}); err != nil {
			t.Fatalf("traffic3 %d: %v", i, err)
		}
	}
	before, _ := journal.Segments(src)
	shadow.Tick(ctx)
	shadow.Tick(ctx)
	after, _ := journal.Segments(src)
	if len(after) != len(before) {
		t.Fatalf("the shadow touched the local disk: %d segments before, %d after", len(before), len(after))
	}

	// The store pruned what the newest two snapshots and the whole segments make redundant:
	// no chunk directory for a segment held whole, at most two snapshots.
	wholeSegs, _ := shadowStore.List(ctx, epoch+"/segments/")
	if len(wholeSegs) == 0 {
		t.Fatal("no whole segment in the shadow store")
	}
	for _, o := range wholeSegs {
		base := filepath.Base(o.Key)
		chunks, _ := shadowStore.List(ctx, epoch+"/chunks/"+base+"/")
		if len(chunks) != 0 {
			t.Fatalf("chunks of a whole segment survived the prune: %s has %d", base, len(chunks))
		}
	}
	snaps, _ := shadowStore.List(ctx, epoch+"/snapshots/")
	if len(snaps) > 2 {
		t.Fatalf("shadow keeps %d snapshots, want at most 2", len(snaps))
	}
	activeChunks, _ := shadowStore.List(ctx, epoch+"/chunks/")
	if len(activeChunks) == 0 {
		t.Fatal("the active segment's chunks are the last second of acks and must stay")
	}
	for _, o := range activeChunks {
		if strings.HasPrefix(filepath.Base(o.Key), ".put-") {
			t.Fatalf("a temp file is listed as an object: %s", o.Key)
		}
	}

	want := cellHash(t, c)
	if err := c.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	// The instance dies: the local directory is never read again. The shadow volume alone
	// brings the cell back with the identical ledger.
	dest := t.TempDir()
	snapSeq, lastSeq, err := ship.Restore(ctx, shadowStore, "cells/drill", dest)
	if err != nil {
		t.Fatalf("restore from the shadow: %v", err)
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
		t.Fatal("the ledger restored from the shadow does not hash like the source")
	}
}
