package router

import (
	"maps"

	"github.com/clobberhq/clobber/controlplane/routing"
	"github.com/clobberhq/clobber/internal/ratelimit"
)

// The per-tenant rate ceiling (CLO-227). A tenant is normally metered at its plan's row of the
// contract's table, which assembly.go installs once with WithPlans because those rates are
// constants. A tenant's OWN ceiling is not a constant: it lives in the routing table, so it
// arrives and changes with every publish, and this file is what keeps the limiter's copy of it
// in step with the table the router holds.
//
// Why an exception exists at all is on the card: the only other way to give a tenant a different
// ceiling is to move it to another plan, which also moves its bill, the box the contract
// promises it, and what the price list says it bought.

// tenantRates projects a table's per-tenant ceilings into what a Limiter takes: for each tenant
// with an override, the TENANT scope of both classes at its own rate.
//
// The bucket depth is ratelimit.PlanRate's, the same PlanBurstSeconds a plan row gets, so an
// exception differs from a plan in its number and in nothing else. Only the Tenant field of each
// ClassRates is read by the limiter (WithTenantRates), so the key and account scopes are left at
// the zero value here rather than spelled out.
func tenantRates(t routing.Table) map[string]ratelimit.ClassRates {
	if len(t.RateLimits) == 0 {
		return nil
	}
	out := make(map[string]ratelimit.ClassRates, len(t.RateLimits))
	for tenant, rl := range t.RateLimits {
		out[string(tenant)] = ratelimit.ClassRates{
			Orders: ratelimit.Rates{Tenant: ratelimit.PlanRate(rl.OrdersPerSecond)},
			Other:  ratelimit.Rates{Tenant: ratelimit.PlanRate(rl.OtherPerSecond)},
		}
	}
	return out
}

// InstallTenantRates keeps limiter's per-tenant ceilings in step with holder's table: it
// registers an observer that reinstalls them whenever a published table changes them, and
// nothing else. Register it BEFORE the first Set, the way flip.go and the hold are registered,
// so the static table and the first fetched table both go through it.
//
// The comparison is the point, not an optimisation. Installing drops the buckets already open
// under the old overrides and a dropped bucket comes back full, so reinstalling on every publish
// would hand every tenant with an exception a fresh allowance every time anyone minted a key.
// Tables publish for reasons that have nothing to do with rates; this reacts only to the rates.
//
// A nil limiter is the operator's "no edge limiting", and then there is nothing to keep in step.
func InstallTenantRates(limiter *ratelimit.Limiter, holder *Holder) {
	if limiter == nil {
		return
	}
	holder.OnSet(func(old, incoming routing.Table) {
		if maps.Equal(old.RateLimits, incoming.RateLimits) {
			return
		}
		limiter.WithTenantRates(tenantRates(incoming))
	})
}
