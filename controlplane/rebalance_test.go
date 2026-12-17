package controlplane

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/clobberhq/clobber/controlplane/routing"
	"github.com/clobberhq/clobber/engine"
	"github.com/clobberhq/clobber/errors"
)

// rebalanceBaseMinute anchors every fixture's 10-minute window, so tests never depend on the wall
// clock.
var rebalanceBaseMinute = time.Date(2026, 8, 28, 0, 0, 0, 0, time.UTC)

// healthyCapacity is a cell_minutes reading comfortably under every threshold: plenty of headroom,
// a quiet queue, a fast fsync path and a fast quiet-tenant p99.
func healthyCapacity(t *testing.T, headroomBytes int64) []byte {
	t.Helper()
	b, err := json.Marshal(Capacity{
		IngressQueueDepthTotal: 10,
		FsyncBatchSaturation:   0.1,
		MemoryHeadroomBytes:    headroomBytes,
		P99AckMsQuiet:          5,
	})
	if err != nil {
		t.Fatalf("marshaling healthy capacity: %v", err)
	}
	return b
}

func marshalCapacity(t *testing.T, c Capacity) []byte {
	t.Helper()
	b, err := json.Marshal(c)
	if err != nil {
		t.Fatalf("marshaling capacity: %v", err)
	}
	return b
}

// putCellMinutes writes n consecutive, reachable cell_minutes rows for id starting at
// rebalanceBaseMinute, one per minute, with capacity produced by capFn(i).
func putCellMinutes(t *testing.T, m *MemStore, id routing.CellID, n int, capFn func(i int) []byte) {
	t.Helper()
	ctx := context.Background()
	for i := 0; i < n; i++ {
		if err := m.PutCellMinute(ctx, CellMinute{
			CellID:    id,
			Minute:    rebalanceBaseMinute.Add(time.Duration(i) * time.Minute),
			Reachable: true,
			Capacity:  capFn(i),
		}); err != nil {
			t.Fatalf("PutCellMinute(%s, %d): %v", id, i, err)
		}
	}
}

// putHealthyCell registers a shared cell in region and gives it rebalanceWindowMinutes of healthy
// history, so it qualifies as a rebalance target with headroomBytes of headroom.
func putHealthyCell(t *testing.T, m *MemStore, id routing.CellID, region string, headroomBytes int64) {
	t.Helper()
	ctx := context.Background()
	if err := m.PutCell(ctx, CellRecord{Cell: routing.Cell{ID: id, Region: region, Kind: routing.CellShared}}); err != nil {
		t.Fatalf("PutCell(%s): %v", id, err)
	}
	putCellMinutes(t, m, id, rebalanceWindowMinutes, func(int) []byte { return healthyCapacity(t, headroomBytes) })
}

// putTenantWithEngineNanos places tenant on cellID and gives it one usage_minutes row inside the
// rebalance window carrying engineNanos of engine time (and, when nonzero, commands).
func putTenantWithEngineNanos(t *testing.T, m *MemStore, tenant engine.TenantID, cellID routing.CellID, region string, engineNanos, commands int64) {
	t.Helper()
	ctx := context.Background()
	if err := m.PutTenant(ctx, Tenant{ID: tenant, Cell: cellID, Kind: TenantProduction, Tier: TierShared, Region: region}); err != nil {
		t.Fatalf("PutTenant(%s): %v", tenant, err)
	}
	if err := m.PutUsageMinute(ctx, UsageMinute{
		Tenant:      tenant,
		Minute:      rebalanceBaseMinute.Add(3 * time.Minute),
		CellID:      cellID,
		EngineNanos: engineNanos,
		Commands:    commands,
	}); err != nil {
		t.Fatalf("PutUsageMinute(%s): %v", tenant, err)
	}
}

func newRebalanceFixtureServer(t *testing.T, m *MemStore, opts ...ServerOption) *Server {
	t.Helper()
	priv := testSigningKey(t)
	s, err := NewServer(m, "dash-token", "router-token", priv, opts...)
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	return s
}

func onlyProposal(t *testing.T, m *MemStore) RebalanceProposal {
	t.Helper()
	proposals, err := m.RebalanceProposals(context.Background(), "")
	if err != nil {
		t.Fatalf("RebalanceProposals: %v", err)
	}
	if len(proposals) != 1 {
		t.Fatalf("proposals: got %d, want exactly 1: %+v", len(proposals), proposals)
	}
	return proposals[0]
}

// --- the four over-threshold conditions: each on its own fixture, each producing exactly one
// proposal targeting the region's healthiest candidate cell. ---

func TestRebalanceProposesOnFsyncBatchSaturation(t *testing.T) {
	m := NewMemStore()
	putCellMinutes(t, m, "cell-a", rebalanceWindowMinutes, func(int) []byte {
		return marshalCapacity(t, Capacity{IngressQueueDepthTotal: 10, FsyncBatchSaturation: 0.9, MemoryHeadroomBytes: 4 << 30, P99AckMsQuiet: 5})
	})
	if err := m.PutCell(context.Background(), CellRecord{Cell: routing.Cell{ID: "cell-a", Region: "us-east-1", Kind: routing.CellShared}}); err != nil {
		t.Fatalf("PutCell: %v", err)
	}
	putHealthyCell(t, m, "cell-b", "us-east-1", 1<<30)  // lower headroom
	putHealthyCell(t, m, "cell-c", "us-east-1", 8<<30)  // highest headroom: wins
	putHealthyCell(t, m, "cell-d", "eu-west-1", 16<<30) // wrong region: never a candidate
	putTenantWithEngineNanos(t, m, "t1", "cell-a", "us-east-1", 1000, 0)

	s := newRebalanceFixtureServer(t, m)
	s.EvaluateRebalanceOnce(context.Background())

	p := onlyProposal(t, m)
	if p.CellID != "cell-a" || p.Tenant != "t1" {
		t.Fatalf("proposal: got cell=%q tenant=%q, want cell-a/t1", p.CellID, p.Tenant)
	}
	if p.TargetCell != "cell-c" {
		t.Fatalf("target: got %q, want cell-c (the most headroom in region)", p.TargetCell)
	}
	if p.Reason != "fsync_batch_saturation" {
		t.Fatalf("reason: got %q, want fsync_batch_saturation", p.Reason)
	}
	if p.State != "proposed" {
		t.Fatalf("state: got %q, want proposed", p.State)
	}
}

func TestRebalanceProposesOnMemoryHeadroom(t *testing.T) {
	m := NewMemStore()
	if err := m.PutCell(context.Background(), CellRecord{Cell: routing.Cell{ID: "cell-a", Region: "us-east-1", Kind: routing.CellShared}}); err != nil {
		t.Fatalf("PutCell: %v", err)
	}
	putCellMinutes(t, m, "cell-a", rebalanceWindowMinutes, func(int) []byte {
		return marshalCapacity(t, Capacity{IngressQueueDepthTotal: 10, FsyncBatchSaturation: 0.1, MemoryHeadroomBytes: 100 << 20, P99AckMsQuiet: 5})
	})
	putHealthyCell(t, m, "cell-b", "us-east-1", 2<<30)
	putTenantWithEngineNanos(t, m, "t1", "cell-a", "us-east-1", 1000, 0)

	s := newRebalanceFixtureServer(t, m)
	s.EvaluateRebalanceOnce(context.Background())

	p := onlyProposal(t, m)
	if p.Reason != "memory_headroom" {
		t.Fatalf("reason: got %q, want memory_headroom", p.Reason)
	}
	if p.TargetCell != "cell-b" {
		t.Fatalf("target: got %q, want cell-b", p.TargetCell)
	}
}

func TestRebalanceProposesOnIngressQueueDepth(t *testing.T) {
	m := NewMemStore()
	if err := m.PutCell(context.Background(), CellRecord{Cell: routing.Cell{ID: "cell-a", Region: "us-east-1", Kind: routing.CellShared}}); err != nil {
		t.Fatalf("PutCell: %v", err)
	}
	putCellMinutes(t, m, "cell-a", rebalanceWindowMinutes, func(int) []byte {
		return marshalCapacity(t, Capacity{IngressQueueDepthTotal: rebalanceIngressQueueDepthThreshold + 1, FsyncBatchSaturation: 0.1, MemoryHeadroomBytes: 4 << 30, P99AckMsQuiet: 5})
	})
	putHealthyCell(t, m, "cell-b", "us-east-1", 2<<30)
	putTenantWithEngineNanos(t, m, "t1", "cell-a", "us-east-1", 1000, 0)

	s := newRebalanceFixtureServer(t, m)
	s.EvaluateRebalanceOnce(context.Background())

	p := onlyProposal(t, m)
	if p.Reason != "ingress_queue_depth" {
		t.Fatalf("reason: got %q, want ingress_queue_depth", p.Reason)
	}
}

func TestRebalanceProposesOnP99AckMs(t *testing.T) {
	m := NewMemStore()
	if err := m.PutCell(context.Background(), CellRecord{Cell: routing.Cell{ID: "cell-a", Region: "us-east-1", Kind: routing.CellShared}}); err != nil {
		t.Fatalf("PutCell: %v", err)
	}
	putCellMinutes(t, m, "cell-a", rebalanceWindowMinutes, func(int) []byte {
		return marshalCapacity(t, Capacity{IngressQueueDepthTotal: 10, FsyncBatchSaturation: 0.1, MemoryHeadroomBytes: 4 << 30, P99AckMsQuiet: rebalanceP99AckMsSLO + 1})
	})
	putHealthyCell(t, m, "cell-b", "us-east-1", 2<<30)
	putTenantWithEngineNanos(t, m, "t1", "cell-a", "us-east-1", 1000, 0)

	s := newRebalanceFixtureServer(t, m)
	s.EvaluateRebalanceOnce(context.Background())

	p := onlyProposal(t, m)
	if p.Reason != "p99_ack_ms" {
		t.Fatalf("reason: got %q, want p99_ack_ms", p.Reason)
	}
}

// --- the negatives: below threshold, and 7-of-10 (not 8) minutes over. ---

func TestRebalanceNoneBelowThreshold(t *testing.T) {
	m := NewMemStore()
	if err := m.PutCell(context.Background(), CellRecord{Cell: routing.Cell{ID: "cell-a", Region: "us-east-1", Kind: routing.CellShared}}); err != nil {
		t.Fatalf("PutCell: %v", err)
	}
	putCellMinutes(t, m, "cell-a", rebalanceWindowMinutes, func(int) []byte { return healthyCapacity(t, 4<<30) })
	putHealthyCell(t, m, "cell-b", "us-east-1", 2<<30)
	putTenantWithEngineNanos(t, m, "t1", "cell-a", "us-east-1", 1000, 0)

	s := newRebalanceFixtureServer(t, m)
	s.EvaluateRebalanceOnce(context.Background())

	proposals, err := m.RebalanceProposals(context.Background(), "")
	if err != nil {
		t.Fatalf("RebalanceProposals: %v", err)
	}
	if len(proposals) != 0 {
		t.Fatalf("proposals: got %d, want 0 (every minute is under threshold)", len(proposals))
	}
}

func TestRebalanceNoneWhenOnlySevenOfTenMinutesOver(t *testing.T) {
	m := NewMemStore()
	if err := m.PutCell(context.Background(), CellRecord{Cell: routing.Cell{ID: "cell-a", Region: "us-east-1", Kind: routing.CellShared}}); err != nil {
		t.Fatalf("PutCell: %v", err)
	}
	putCellMinutes(t, m, "cell-a", rebalanceWindowMinutes, func(i int) []byte {
		fsync := 0.9
		if i < 3 {
			fsync = 0.1 // 3 of the 10 minutes are healthy, so only 7 are over
		}
		return marshalCapacity(t, Capacity{IngressQueueDepthTotal: 10, FsyncBatchSaturation: fsync, MemoryHeadroomBytes: 4 << 30, P99AckMsQuiet: 5})
	})
	putHealthyCell(t, m, "cell-b", "us-east-1", 2<<30)
	putTenantWithEngineNanos(t, m, "t1", "cell-a", "us-east-1", 1000, 0)

	s := newRebalanceFixtureServer(t, m)
	s.EvaluateRebalanceOnce(context.Background())

	proposals, err := m.RebalanceProposals(context.Background(), "")
	if err != nil {
		t.Fatalf("RebalanceProposals: %v", err)
	}
	if len(proposals) != 0 {
		t.Fatalf("proposals: got %d, want 0 (only 7 of 10 minutes are over, need 8)", len(proposals))
	}
}

// --- the largest-share pick. ---

func TestRebalanceLargestSharePick(t *testing.T) {
	m := NewMemStore()
	if err := m.PutCell(context.Background(), CellRecord{Cell: routing.Cell{ID: "cell-a", Region: "us-east-1", Kind: routing.CellShared}}); err != nil {
		t.Fatalf("PutCell: %v", err)
	}
	putCellMinutes(t, m, "cell-a", rebalanceWindowMinutes, func(int) []byte {
		return marshalCapacity(t, Capacity{IngressQueueDepthTotal: 10, FsyncBatchSaturation: 0.9, MemoryHeadroomBytes: 4 << 30, P99AckMsQuiet: 5})
	})
	putHealthyCell(t, m, "cell-b", "us-east-1", 2<<30)
	putTenantWithEngineNanos(t, m, "small", "cell-a", "us-east-1", 500, 0)
	putTenantWithEngineNanos(t, m, "big", "cell-a", "us-east-1", 50_000, 0)

	s := newRebalanceFixtureServer(t, m)
	s.EvaluateRebalanceOnce(context.Background())

	p := onlyProposal(t, m)
	if p.Tenant != "big" {
		t.Fatalf("tenant: got %q, want big (the largest engine_nanos share)", p.Tenant)
	}
}

func TestRebalanceLargestShareFallsBackToCommands(t *testing.T) {
	m := NewMemStore()
	if err := m.PutCell(context.Background(), CellRecord{Cell: routing.Cell{ID: "cell-a", Region: "us-east-1", Kind: routing.CellShared}}); err != nil {
		t.Fatalf("PutCell: %v", err)
	}
	putCellMinutes(t, m, "cell-a", rebalanceWindowMinutes, func(int) []byte {
		return marshalCapacity(t, Capacity{IngressQueueDepthTotal: 10, FsyncBatchSaturation: 0.9, MemoryHeadroomBytes: 4 << 30, P99AckMsQuiet: 5})
	})
	putHealthyCell(t, m, "cell-b", "us-east-1", 2<<30)
	// Every tenant's engine_nanos is zero: the pick must fall back to commands.
	putTenantWithEngineNanos(t, m, "small", "cell-a", "us-east-1", 0, 10)
	putTenantWithEngineNanos(t, m, "big", "cell-a", "us-east-1", 0, 9_000)

	s := newRebalanceFixtureServer(t, m)
	s.EvaluateRebalanceOnce(context.Background())

	p := onlyProposal(t, m)
	if p.Tenant != "big" {
		t.Fatalf("tenant: got %q, want big (the largest commands share, engine_nanos fallback)", p.Tenant)
	}
}

// --- the no-headroom reason. ---

func TestRebalanceNoHeadroomReason(t *testing.T) {
	m := NewMemStore()
	if err := m.PutCell(context.Background(), CellRecord{Cell: routing.Cell{ID: "cell-a", Region: "us-east-1", Kind: routing.CellShared}}); err != nil {
		t.Fatalf("PutCell: %v", err)
	}
	putCellMinutes(t, m, "cell-a", rebalanceWindowMinutes, func(int) []byte {
		return marshalCapacity(t, Capacity{IngressQueueDepthTotal: 10, FsyncBatchSaturation: 0.9, MemoryHeadroomBytes: 4 << 30, P99AckMsQuiet: 5})
	})
	// The only other cell in the region is itself over threshold, so it never qualifies.
	if err := m.PutCell(context.Background(), CellRecord{Cell: routing.Cell{ID: "cell-b", Region: "us-east-1", Kind: routing.CellShared}}); err != nil {
		t.Fatalf("PutCell: %v", err)
	}
	putCellMinutes(t, m, "cell-b", rebalanceWindowMinutes, func(int) []byte {
		return marshalCapacity(t, Capacity{IngressQueueDepthTotal: 10, FsyncBatchSaturation: 0.9, MemoryHeadroomBytes: 4 << 30, P99AckMsQuiet: 5})
	})
	putTenantWithEngineNanos(t, m, "t1", "cell-a", "us-east-1", 1000, 0)

	s := newRebalanceFixtureServer(t, m)
	s.EvaluateRebalanceOnce(context.Background())

	p := onlyProposal(t, m)
	if p.TargetCell != "" {
		t.Fatalf("target: got %q, want empty (no headroom)", p.TargetCell)
	}
	if p.Reason != "no headroom" {
		t.Fatalf("reason: got %q, want \"no headroom\"", p.Reason)
	}
}

// --- at most one open proposal per tenant. ---

func TestRebalanceOneOpenProposalPerTenant(t *testing.T) {
	m := NewMemStore()
	if err := m.PutCell(context.Background(), CellRecord{Cell: routing.Cell{ID: "cell-a", Region: "us-east-1", Kind: routing.CellShared}}); err != nil {
		t.Fatalf("PutCell: %v", err)
	}
	putCellMinutes(t, m, "cell-a", rebalanceWindowMinutes, func(int) []byte {
		return marshalCapacity(t, Capacity{IngressQueueDepthTotal: 10, FsyncBatchSaturation: 0.9, MemoryHeadroomBytes: 4 << 30, P99AckMsQuiet: 5})
	})
	putHealthyCell(t, m, "cell-b", "us-east-1", 2<<30)
	putTenantWithEngineNanos(t, m, "t1", "cell-a", "us-east-1", 1000, 0)

	s := newRebalanceFixtureServer(t, m)
	s.EvaluateRebalanceOnce(context.Background())
	s.EvaluateRebalanceOnce(context.Background())
	s.EvaluateRebalanceOnce(context.Background())

	proposals, err := m.RebalanceProposals(context.Background(), "")
	if err != nil {
		t.Fatalf("RebalanceProposals: %v", err)
	}
	if len(proposals) != 1 {
		t.Fatalf("proposals: got %d across three passes, want 1 (one open proposal per tenant)", len(proposals))
	}

	// Once dismissed, the tenant is free to be proposed against again.
	proposals[0].State = "dismissed"
	if err := m.PutRebalanceProposal(context.Background(), proposals[0]); err != nil {
		t.Fatalf("PutRebalanceProposal: %v", err)
	}
	s.EvaluateRebalanceOnce(context.Background())
	proposals, err = m.RebalanceProposals(context.Background(), "")
	if err != nil {
		t.Fatalf("RebalanceProposals: %v", err)
	}
	if len(proposals) != 2 {
		t.Fatalf("proposals: got %d after dismissing the first, want 2", len(proposals))
	}
}

// --- shadow mode never calls the migrate entry point; execute mode does. ---

type rebalanceMigrateCounter struct {
	calls int
	when  []string
}

func (c *rebalanceMigrateCounter) wrap(s *Server) func(ctx context.Context, env string, targetCell routing.CellID, when string) (Migration, *errors.Error) {
	return func(ctx context.Context, env string, targetCell routing.CellID, when string) (Migration, *errors.Error) {
		c.calls++
		c.when = append(c.when, when)
		return s.CreateMigration(ctx, env, targetCell, when)
	}
}

func newOverThresholdFixture(t *testing.T) *MemStore {
	t.Helper()
	m := NewMemStore()
	if err := m.PutCell(context.Background(), CellRecord{Cell: routing.Cell{ID: "cell-a", Region: "us-east-1", Kind: routing.CellShared}}); err != nil {
		t.Fatalf("PutCell: %v", err)
	}
	putCellMinutes(t, m, "cell-a", rebalanceWindowMinutes, func(int) []byte {
		return marshalCapacity(t, Capacity{IngressQueueDepthTotal: 10, FsyncBatchSaturation: 0.9, MemoryHeadroomBytes: 4 << 30, P99AckMsQuiet: 5})
	})
	putHealthyCell(t, m, "cell-b", "us-east-1", 2<<30)
	putTenantWithEngineNanos(t, m, "t1", "cell-a", "us-east-1", 1000, 0)
	return m
}

func TestRebalanceShadowModeNeverCallsMigrate(t *testing.T) {
	m := newOverThresholdFixture(t)
	counter := &rebalanceMigrateCounter{}
	var s *Server
	s = newRebalanceFixtureServer(t, m,
		withRebalanceMode(RebalanceShadow),
		withRebalanceMigrateFunc(func(ctx context.Context, env string, targetCell routing.CellID, when string) (Migration, *errors.Error) {
			return counter.wrap(s)(ctx, env, targetCell, when)
		}),
	)

	s.EvaluateRebalanceOnce(context.Background())

	if counter.calls != 0 {
		t.Fatalf("migrate calls in shadow mode: got %d, want 0", counter.calls)
	}
	p := onlyProposal(t, m)
	if p.State != "proposed" {
		t.Fatalf("state in shadow mode: got %q, want proposed", p.State)
	}
	migs, err := m.Migrations(context.Background(), "")
	if err != nil {
		t.Fatalf("Migrations: %v", err)
	}
	if len(migs) != 0 {
		t.Fatalf("migrations in shadow mode: got %d, want 0", len(migs))
	}
}

func TestRebalanceExecuteModeCallsMigrateWithWindow(t *testing.T) {
	m := newOverThresholdFixture(t)
	counter := &rebalanceMigrateCounter{}
	var s *Server
	s = newRebalanceFixtureServer(t, m,
		withRebalanceMode(RebalanceExecute),
		withRebalanceMigrateFunc(func(ctx context.Context, env string, targetCell routing.CellID, when string) (Migration, *errors.Error) {
			return counter.wrap(s)(ctx, env, targetCell, when)
		}),
	)

	s.EvaluateRebalanceOnce(context.Background())

	if counter.calls != 1 {
		t.Fatalf("migrate calls in execute mode: got %d, want 1", counter.calls)
	}
	if len(counter.when) != 1 || counter.when[0] != "window" {
		t.Fatalf("migrate when: got %v, want [\"window\"]", counter.when)
	}
	p := onlyProposal(t, m)
	if p.State != "executed" {
		t.Fatalf("state in execute mode: got %q, want executed", p.State)
	}
	migs, err := m.Migrations(context.Background(), "")
	if err != nil {
		t.Fatalf("Migrations: %v", err)
	}
	if len(migs) != 1 || migs[0].When != "window" || migs[0].State != "scheduled" {
		t.Fatalf("migration: got %+v, want one, when=window, state=scheduled (a window migration waits for the scheduler)", migs)
	}
}
