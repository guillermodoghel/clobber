package controlplane

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"sync"
	"testing"
	"time"

	"github.com/clobberhq/clobber/controlplane/routing"
	"github.com/clobberhq/clobber/engine"
)

func testSigningKey(t *testing.T) ed25519.PrivateKey {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	return priv
}

func signWith(priv ed25519.PrivateKey) func(routing.Table) (routing.Signed, error) {
	return func(t routing.Table) (routing.Signed, error) { return routing.Sign(priv, t) }
}

func TestMemStoreCellsCRUD(t *testing.T) {
	ctx := context.Background()
	m := NewMemStore()

	cell := CellRecord{
		Cell:          routing.Cell{ID: "cell0", Region: "us-east-1", Kind: routing.CellShared, APIURL: "https://a", RouterURL: "https://r", FeedURL: "https://f"},
		AdminURL:      "https://a-admin",
		AdminTokenRef: "CELL0_ADMIN_TOKEN",
	}
	if err := m.PutCell(ctx, cell); err != nil {
		t.Fatalf("PutCell: %v", err)
	}
	cells, err := m.Cells(ctx)
	if err != nil || len(cells) != 1 || cells[0] != cell {
		t.Fatalf("Cells: %v %+v", err, cells)
	}
	got, err := m.Cell(ctx, "cell0")
	if err != nil || got != cell {
		t.Fatalf("Cell: %v %+v", err, got)
	}
	if err := m.DeleteCell(ctx, "cell0"); err != nil {
		t.Fatalf("DeleteCell: %v", err)
	}
	if err := m.DeleteCell(ctx, "cell0"); err != ErrNotFound {
		t.Fatalf("DeleteCell of missing cell: got %v, want ErrNotFound", err)
	}
	if _, err := m.Cell(ctx, "cell0"); err != ErrNotFound {
		t.Fatalf("Cell of missing cell: got %v, want ErrNotFound", err)
	}
}

func TestMemStoreCellMinutesBounded(t *testing.T) {
	ctx := context.Background()
	m := NewMemStore()

	base := time.Date(2026, 8, 28, 0, 0, 0, 0, time.UTC)
	for i := 0; i < maxCellMinutesPerCell+5; i++ {
		cm := CellMinute{CellID: "cell0", Minute: base.Add(time.Duration(i) * time.Minute), Reachable: true}
		if err := m.PutCellMinute(ctx, cm); err != nil {
			t.Fatalf("PutCellMinute %d: %v", i, err)
		}
	}
	rows, err := m.CellMinutes(ctx, "cell0")
	if err != nil {
		t.Fatalf("CellMinutes: %v", err)
	}
	if len(rows) != maxCellMinutesPerCell {
		t.Fatalf("CellMinutes: got %d rows, want the bound %d", len(rows), maxCellMinutesPerCell)
	}
	if !rows[0].Minute.Equal(base.Add(5 * time.Minute)) {
		t.Fatalf("CellMinutes: oldest kept row is %v, want the 6th minute written (bound eviction)", rows[0].Minute)
	}

	// same (cell, minute) overwrites in place rather than growing the slice.
	last := rows[len(rows)-1]
	overwrite := last
	overwrite.Reachable = false
	if err := m.PutCellMinute(ctx, overwrite); err != nil {
		t.Fatalf("PutCellMinute overwrite: %v", err)
	}
	rows, err = m.CellMinutes(ctx, "cell0")
	if err != nil || len(rows) != maxCellMinutesPerCell || rows[len(rows)-1].Reachable {
		t.Fatalf("CellMinutes after overwrite: %v %+v", err, rows[len(rows)-1])
	}
}

func TestMemStoreTenantsCRUD(t *testing.T) {
	ctx := context.Background()
	m := NewMemStore()

	tenant := Tenant{ID: "tenant_a", Cell: "cell0", Kind: TenantProduction, Region: "us-east-1", MaintenanceWindow: "sun 03:00-04:00"}
	if err := m.PutTenant(ctx, tenant); err != nil {
		t.Fatalf("PutTenant: %v", err)
	}
	tenants, err := m.Tenants(ctx)
	if err != nil || len(tenants) != 1 || tenants[0] != tenant {
		t.Fatalf("Tenants: %v %+v", err, tenants)
	}
	if err := m.DeleteTenant(ctx, "tenant_a"); err != nil {
		t.Fatalf("DeleteTenant: %v", err)
	}
	if err := m.DeleteTenant(ctx, "tenant_a"); err != ErrNotFound {
		t.Fatalf("DeleteTenant of missing tenant: got %v, want ErrNotFound", err)
	}
}

func TestMemStoreKeysCRUD(t *testing.T) {
	ctx := context.Background()
	m := NewMemStore()

	var hash [32]byte
	hash[0] = 0xAB
	if err := m.PutKey(ctx, hash, "key_a", "tenant_a"); err != nil {
		t.Fatalf("PutKey: %v", err)
	}
	keys, err := m.Keys(ctx)
	if err != nil || keys[hash] != "tenant_a" {
		t.Fatalf("Keys: %v %+v", err, keys)
	}
	if err := m.PutPublishableKey(ctx, "pk_test_x", "tenant_a"); err != nil {
		t.Fatalf("PutPublishableKey: %v", err)
	}
	pks, err := m.PublishableKeys(ctx)
	if err != nil || pks["pk_test_x"] != "tenant_a" {
		t.Fatalf("PublishableKeys: %v %+v", err, pks)
	}
	gotHash, err := m.DeleteKeyByID(ctx, "key_a")
	if err != nil || gotHash != hash {
		t.Fatalf("DeleteKeyByID: err=%v gotHash=%x wantHash=%x", err, gotHash, hash)
	}
	if _, err := m.DeleteKeyByID(ctx, "key_a"); err != ErrNotFound {
		t.Fatalf("DeleteKeyByID of missing key: got %v, want ErrNotFound", err)
	}
	if err := m.DeletePublishableKey(ctx, "pk_test_x"); err != nil {
		t.Fatalf("DeletePublishableKey: %v", err)
	}
}

func TestMemStorePublishBumpsVersionByOne(t *testing.T) {
	ctx := context.Background()
	m := NewMemStore()
	priv := testSigningKey(t)

	if _, ok, err := m.Current(ctx); err != nil || ok {
		t.Fatalf("Current before any publish: ok=%v err=%v, want ok=false", ok, err)
	}

	build := func(prev routing.Table) routing.Table {
		return routing.Table{
			Cells:   append([]routing.Cell{}, prev.Cells...),
			Tenants: map[engine.TenantID]routing.CellID{},
		}
	}
	signed1, err := m.Publish(ctx, build, signWith(priv))
	if err != nil {
		t.Fatalf("Publish 1: %v", err)
	}
	t1, err := routing.Decode(signed1.Bytes)
	if err != nil || t1.Version != 1 {
		t.Fatalf("first publish version: got %d err=%v, want 1", t1.Version, err)
	}

	signed2, err := m.Publish(ctx, build, signWith(priv))
	if err != nil {
		t.Fatalf("Publish 2: %v", err)
	}
	t2, err := routing.Decode(signed2.Bytes)
	if err != nil || t2.Version != 2 {
		t.Fatalf("second publish version: got %d err=%v, want 2", t2.Version, err)
	}

	cur, ok, err := m.Current(ctx)
	if err != nil || !ok {
		t.Fatalf("Current after publish: ok=%v err=%v", ok, err)
	}
	curT, err := routing.Decode(cur.Bytes)
	if err != nil || curT.Version != 2 {
		t.Fatalf("Current version: got %d err=%v, want 2", curT.Version, err)
	}
}

// TestMemStorePublishConcurrentNeverDuplicatesVersion is the card's own test requirement: a
// Publish that races another Publish must not produce two tables with the same version.
func TestMemStorePublishConcurrentNeverDuplicatesVersion(t *testing.T) {
	ctx := context.Background()
	m := NewMemStore()
	priv := testSigningKey(t)

	const n = 50
	versions := make([]uint64, n)
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			build := func(prev routing.Table) routing.Table {
				return routing.Table{Tenants: map[engine.TenantID]routing.CellID{}}
			}
			signed, err := m.Publish(ctx, build, signWith(priv))
			if err != nil {
				t.Errorf("Publish: %v", err)
				return
			}
			tbl, err := routing.Decode(signed.Bytes)
			if err != nil {
				t.Errorf("Decode: %v", err)
				return
			}
			versions[i] = tbl.Version
		}(i)
	}
	wg.Wait()

	seen := make(map[uint64]bool, n)
	for _, v := range versions {
		if v == 0 {
			t.Fatalf("a publish never recorded a version")
		}
		if seen[v] {
			t.Fatalf("version %d handed out twice", v)
		}
		seen[v] = true
	}
	if len(seen) != n {
		t.Fatalf("got %d distinct versions, want %d", len(seen), n)
	}
}
