package router

import (
	"testing"
	"time"

	"github.com/clobberhq/clobber/controlplane/routing"
	"github.com/clobberhq/clobber/engine"
	"github.com/clobberhq/clobber/internal/ratelimit"
)

// rateTable is a minimal table at version v carrying the given per-tenant exceptions. Only the
// fields this file's observer reads have to be real.
func rateTable(v uint64, limits map[engine.TenantID]routing.RateLimit) routing.Table {
	return routing.Table{
		Version:    v,
		Tenants:    map[engine.TenantID]routing.CellID{"env_a": "cell-a"},
		RateLimits: limits,
	}
}

// TestTenantRatesFollowTheTableButSurviveAnUnrelatedPublish (CLO-227) is the whole contract of
// rates.go in one pass:
//
//   - a table's exception is metered as soon as the table is installed;
//   - a publish that changes something ELSE does not touch the buckets, which is the reason the
//     observer compares before it installs: installing drops open buckets and a dropped bucket
//     comes back full, so a tenant would get a fresh allowance every time anybody minted a key;
//   - a publish that DOES change the exception is picked up.
func TestTenantRatesFollowTheTableButSurviveAnUnrelatedPublish(t *testing.T) {
	holder := NewHolder()
	limiter := ratelimit.New(ratelimit.ClassRates{
		Other: ratelimit.Rates{Tenant: ratelimit.Rate{PerSecond: 1, Burst: 2}},
	})
	InstallTenantRates(limiter, holder)
	now := time.Now()
	who := ratelimit.Identity{Tenant: "env_a"}

	// v1 raises env_a to 100/s, which is a bucket of 200 by the PlanBurstSeconds convention.
	if err := holder.Set(rateTable(1, map[engine.TenantID]routing.RateLimit{
		"env_a": {OrdersPerSecond: 300, OtherPerSecond: 100},
	})); err != nil {
		t.Fatalf("set v1: %v", err)
	}
	if d := limiter.Take(who, ratelimit.ClassOther, now); !d.OK || d.Limit != 200 || d.Remaining != 199 {
		t.Fatalf("after v1: %+v, want the exception's bucket of 200 with 199 left", d)
	}

	// v2 changes the tenant's cell and nothing about its rate. The bucket must keep counting
	// down from where it was.
	v2 := rateTable(2, map[engine.TenantID]routing.RateLimit{
		"env_a": {OrdersPerSecond: 300, OtherPerSecond: 100},
	})
	v2.Tenants["env_a"] = "cell-b"
	if err := holder.Set(v2); err != nil {
		t.Fatalf("set v2: %v", err)
	}
	if d := limiter.Take(who, ratelimit.ClassOther, now); !d.OK || d.Limit != 200 || d.Remaining != 198 {
		t.Fatalf("after an unrelated publish: %+v, want the SAME bucket at 198, not a refilled one", d)
	}

	// v3 lowers the exception. That is a change, so it is installed, and the fresh bucket is
	// the new ceiling.
	if err := holder.Set(rateTable(3, map[engine.TenantID]routing.RateLimit{
		"env_a": {OrdersPerSecond: 300, OtherPerSecond: 50},
	})); err != nil {
		t.Fatalf("set v3: %v", err)
	}
	if d := limiter.Take(who, ratelimit.ClassOther, now); !d.OK || d.Limit != 100 || d.Remaining != 99 {
		t.Fatalf("after the rate changed: %+v, want the new bucket of 100 with 99 left", d)
	}

	// v4 drops the exception entirely: back to the fallback the operator's flags built.
	if err := holder.Set(rateTable(4, nil)); err != nil {
		t.Fatalf("set v4: %v", err)
	}
	if d := limiter.Take(who, ratelimit.ClassOther, now); !d.OK || d.Limit != 2 {
		t.Fatalf("after the exception was dropped: %+v, want the fallback's 2", d)
	}
}

// TestTenantRatesOnAnUnmeteredRouterDoNothing (CLO-227): a router whose operator turned the edge
// limiter off has a nil Limiter, and installing must be a no-op rather than a panic on the first
// published table.
func TestTenantRatesOnAnUnmeteredRouterDoNothing(t *testing.T) {
	holder := NewHolder()
	InstallTenantRates(nil, holder)
	if err := holder.Set(rateTable(1, map[engine.TenantID]routing.RateLimit{
		"env_a": {OrdersPerSecond: 1, OtherPerSecond: 1},
	})); err != nil {
		t.Fatalf("set: %v", err)
	}
}

// TestTenantRatesProjectsTheContractsBurstConvention (CLO-227): an exception gets the same
// two-seconds-of-rate bucket a plan row gets, so the only thing that differs between a plan and
// an exception is the number, and a zero stays zero (Unmetered) rather than becoming a bucket.
func TestTenantRatesProjectsTheContractsBurstConvention(t *testing.T) {
	got := tenantRates(rateTable(1, map[engine.TenantID]routing.RateLimit{
		"env_a": {OrdersPerSecond: 200, OtherPerSecond: 0},
	}))
	rates, ok := got["env_a"]
	if !ok {
		t.Fatalf("no entry for env_a in %v", got)
	}
	if want := ratelimit.PlanRate(200); rates.Orders.Tenant != want {
		t.Fatalf("orders: got %+v, want %+v", rates.Orders.Tenant, want)
	}
	if rates.Other.Tenant != (ratelimit.Rate{}) {
		t.Fatalf("a ceiling of zero must project to the zero Rate, got %+v", rates.Other.Tenant)
	}
	if tenantRates(rateTable(1, nil)) != nil {
		t.Fatalf("a table with no exception must project to nil")
	}
}
