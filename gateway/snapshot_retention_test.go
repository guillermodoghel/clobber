package gateway

import (
	"context"
	"testing"

	"github.com/clobberhq/clobber/engine"
	"github.com/clobberhq/clobber/journal"
)

// CLO-125: the shipper is what deletes old snapshots, and a cell with no bucket has no shipper,
// so before SetLocalSnapshotRetention nothing on such a cell ever deleted one. The measurement
// box of CLO-66 reached 21 snapshots and 28.6 GB on a 30 GB volume that way, and its snapshotter
// then failed for the rest of the run. What these two tests pin is the pair: a bucketless cell
// stops growing, and a cell that says nothing keeps every snapshot, because there the shipper
// owns the deleting and it alone knows what the bucket already holds.

func retentionSeed(t *testing.T, c *Gateway) engine.TenantID {
	t.Helper()
	tenant := engine.TenantID("t_retain")
	if _, err := c.CreateTenant(context.Background(), tenant); err != nil {
		t.Fatalf("tenant: %v", err)
	}
	if _, err := c.Submit(context.Background(), engine.Command{
		Tenant: tenant, Body: engine.CreateAccount{Account: "acc_a", Reference: "a"},
	}); err != nil {
		t.Fatalf("account: %v", err)
	}
	return tenant
}

// snapshotTimes writes n snapshots, each at a later sequence than the last, which is what makes
// them n files rather than one name written n times.
func snapshotTimes(t *testing.T, c *Gateway, tenant engine.TenantID, n int) {
	t.Helper()
	for i := 0; i < n; i++ {
		if _, err := c.Submit(context.Background(), engine.Command{
			Tenant: tenant, Body: engine.Credit{Account: "acc_a", Currency: "USDC", Amount: 1},
		}); err != nil {
			t.Fatalf("credit %d: %v", i, err)
		}
		if _, err := c.LocalCell().Snapshot(); err != nil {
			t.Fatalf("snapshot %d: %v", i, err)
		}
	}
}

func TestBucketlessCellPrunesItsOwnSnapshots(t *testing.T) {
	dir := t.TempDir()
	c, err := Open(dir)
	if err != nil {
		t.Fatalf("new cell: %v", err)
	}
	defer c.Close()
	c.LocalCell().SetLocalSnapshotRetention(journal.KeepSnapshots)
	tenant := retentionSeed(t, c)

	snapshotTimes(t, c, tenant, 5)

	snaps, err := journal.Snapshots(dir)
	if err != nil {
		t.Fatalf("snapshots: %v", err)
	}
	if len(snaps) != journal.KeepSnapshots {
		t.Fatalf("%d snapshots on disk after five, want %d", len(snaps), journal.KeepSnapshots)
	}
	// The newest survives, which is the one a restart stands on.
	newest, seq, ok, err := journal.LatestSnapshot(dir)
	if err != nil || !ok {
		t.Fatalf("latest snapshot: %v (ok %v)", err, ok)
	}
	if seq == 0 {
		t.Fatalf("newest snapshot %s declares seq 0", newest)
	}
	// And it still restores: pruning must leave a cell that comes back, not just a smaller disk.
	if err := c.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	again, err := Open(dir)
	if err != nil {
		t.Fatalf("restart after pruning: %v", err)
	}
	defer again.Close()
	var balance engine.Amount
	if err := again.LocalCell().Read(func(st *engine.State) {
		balance = st.Ledger().Balance(tenant, "acc_a", engine.Cash("USDC")).Total
	}); err != nil {
		t.Fatalf("read after restart: %v", err)
	}
	if balance != 5 {
		t.Fatalf("balance %d after restart, want the 5 credits the log carries", balance)
	}
}

func TestCellWithoutRetentionKeepsEverySnapshot(t *testing.T) {
	dir := t.TempDir()
	c, err := Open(dir)
	if err != nil {
		t.Fatalf("new cell: %v", err)
	}
	defer c.Close()
	tenant := retentionSeed(t, c)

	// No SetLocalSnapshotRetention: this is the shipping cell, where deleting is the shipper's
	// call because only it knows what S3 already holds.
	snapshotTimes(t, c, tenant, 4)

	snaps, err := journal.Snapshots(dir)
	if err != nil {
		t.Fatalf("snapshots: %v", err)
	}
	if len(snaps) != 4 {
		t.Fatalf("%d snapshots on disk, want all 4 left for the shipper", len(snaps))
	}
}
