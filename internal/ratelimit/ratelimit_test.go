package ratelimit

import (
	"net/http/httptest"
	"strconv"
	"sync"
	"testing"
	"time"
)

// keyOnly is the shape the package had before it metered three scopes: only the key bucket
// configured, on the "other" class. Several tests below use it to show that the old behaviour is
// intact underneath, and use ClassOther throughout since they predate the class dimension.
func keyOnly(perSecond, burst int) ClassRates {
	return other(Rates{Key: Rate{PerSecond: perSecond, Burst: burst}})
}

// other wraps one class's Rates as a ClassRates with the order class left off, for tests that only
// care about one class's scopes.
func other(r Rates) ClassRates { return ClassRates{Other: r} }

func id(key byte, tenant, account string) Identity {
	var k [32]byte
	k[0] = key
	return Identity{Key: k, Tenant: tenant, Account: account}
}

func TestTakeCountsDownAndRefuses(t *testing.T) {
	// One token per second, three in the bucket: the whole test runs in microseconds, so no
	// meaningful refill happens between requests.
	l := New(keyOnly(1, 3))
	now := time.Now()

	for i, wantRemaining := range []int{2, 1, 0} {
		d := l.Take(id(0, "env_a", ""), ClassOther, now)
		if !d.OK {
			t.Fatalf("request %d: refused before the burst was spent", i+1)
		}
		if d.Remaining != wantRemaining {
			t.Fatalf("request %d: remaining %d, want %d", i+1, d.Remaining, wantRemaining)
		}
	}

	d := l.Take(id(0, "env_a", ""), ClassOther, now)
	if d.OK {
		t.Fatal("past the burst: still allowed")
	}
	if d.RetryAfter <= 0 {
		t.Fatalf("retryAfter %v, want positive", d.RetryAfter)
	}

	// A second key has its own bucket, untouched by the first key's flood.
	if d := l.Take(id(1, "env_a", ""), ClassOther, now); !d.OK || d.Remaining != 2 {
		t.Fatalf("key B: ok=%v remaining=%d, want a fresh bucket", d.OK, d.Remaining)
	}
}

// The bug this whole project exists for: before three scopes, a tenant raised the ceiling it had
// paid for by minting a second key.
func TestTwoKeysShareTheTenantAllowance(t *testing.T) {
	l := New(other(Rates{
		Key:    Rate{PerSecond: 1, Burst: 10}, // generous, so it is never the binding one
		Tenant: Rate{PerSecond: 1, Burst: 3},
	}))
	now := time.Now()

	// Three requests spread across two different keys of the same tenant.
	for i, k := range []byte{0, 1, 0} {
		if d := l.Take(id(k, "env_a", ""), ClassOther, now); !d.OK {
			t.Fatalf("request %d on key %d: refused inside the tenant's burst of 3", i+1, k)
		}
	}
	// The fourth is refused whichever key it arrives on: the allowance is the tenant's, not the
	// sum of its keys'.
	d := l.Take(id(1, "env_a", ""), ClassOther, now)
	if d.OK {
		t.Fatal("a second key bought a fourth request out of a tenant burst of 3")
	}
	if d.Binding != ScopeTenant {
		t.Fatalf("binding scope %v, want tenant", d.Binding)
	}
	// And a different tenant is untouched.
	if d := l.Take(id(0, "env_b", ""), ClassOther, now); !d.OK {
		t.Fatal("env_b was refused by env_a's traffic")
	}
}

// remainingIn reads one bucket without charging it. A white box read, because the property under
// test is about what was NOT charged, and Take can only report the binding bucket.
func remainingIn(t *testing.T, l *Limiter, s Scope, i Identity) int {
	t.Helper()
	subj, ok := i.subject(s)
	if !ok {
		t.Fatalf("scope %v does not apply to %+v", s, i)
	}
	b, exists := l.classes[ClassOther].scopes[s].buckets[subj]
	if !exists {
		t.Fatalf("no %v bucket for %+v", s, i)
	}
	return int(b.allowance / l.classes[ClassOther].scopes[s].cost)
}

func TestARefusalSpendsNothingInTheScopesThatWouldHaveAllowedIt(t *testing.T) {
	l := New(other(Rates{
		Key:    Rate{PerSecond: 1, Burst: 5},
		Tenant: Rate{PerSecond: 1, Burst: 1},
	}))
	now := time.Now()
	who := id(0, "env_a", "")

	if d := l.Take(who, ClassOther, now); !d.OK {
		t.Fatal("the first request was refused")
	}
	before := remainingIn(t, l, ScopeKey, who)
	if before != 4 {
		t.Fatalf("key bucket reads %d after one request out of 5, want 4", before)
	}

	// The tenant bucket is empty now. Three refusals must not touch the key bucket: a client
	// parked at one ceiling must not quietly drain the allowances it never got to use.
	for i := 0; i < 3; i++ {
		if d := l.Take(who, ClassOther, now); d.OK {
			t.Fatalf("refusal %d: allowed with an empty tenant bucket", i+1)
		}
		if d := l.Take(who, ClassOther, now); d.Binding != ScopeTenant {
			t.Fatalf("refusal %d bound on %v, want the bucket that could not pay", i+1, d.Binding)
		}
	}

	if after := remainingIn(t, l, ScopeKey, who); after != before {
		t.Fatalf("the key bucket went from %d to %d across refusals it never caused", before, after)
	}
}

func TestAnEmptyAccountChargesNoAccountBucket(t *testing.T) {
	l := New(other(Rates{Account: Rate{PerSecond: 1, Burst: 1}}))
	now := time.Now()

	// No account named: the account scope does not apply, so nothing limits these at all.
	for i := 0; i < 5; i++ {
		if d := l.Take(id(0, "env_a", ""), ClassOther, now); !d.OK {
			t.Fatalf("request %d with no account was refused by the account bucket", i+1)
		}
	}
	// Named, it binds after one.
	if d := l.Take(id(0, "env_a", "acc_1"), ClassOther, now); !d.OK {
		t.Fatal("the first request for acc_1 was refused")
	}
	if d := l.Take(id(0, "env_a", "acc_1"), ClassOther, now); d.OK {
		t.Fatal("acc_1 got a second request out of a burst of 1")
	}
}

// An account id is only unique inside its tenant. Without the tenant in the bucket subject, two
// tenants that both call an account "acc_1" would share an allowance, which is the cross-tenant
// collision CLAUDE.md's "tenant_id is the first field of every key" exists to prevent.
func TestTheSameAccountIdInTwoTenantsIsTwoBuckets(t *testing.T) {
	l := New(other(Rates{Account: Rate{PerSecond: 1, Burst: 1}}))
	now := time.Now()

	if d := l.Take(id(0, "env_a", "acc_1"), ClassOther, now); !d.OK {
		t.Fatal("env_a/acc_1 was refused")
	}
	if d := l.Take(id(0, "env_b", "acc_1"), ClassOther, now); !d.OK {
		t.Fatal("env_b/acc_1 was refused by env_a's account of the same name")
	}
}

func TestADisabledScopeIsAbsentNotEmpty(t *testing.T) {
	// Tenant disabled, key generous: nothing should ever refuse.
	l := New(other(Rates{Key: Rate{PerSecond: 1000, Burst: 1000}, Tenant: Rate{PerSecond: 0}}))
	now := time.Now()
	for i := 0; i < 20; i++ {
		d := l.Take(id(0, "env_a", ""), ClassOther, now)
		if !d.OK {
			t.Fatalf("request %d refused; a PerSecond<=0 scope must never refuse", i+1)
		}
		if d.Binding == ScopeTenant {
			t.Fatal("a disabled scope was reported as the binding one")
		}
	}
}

func TestNewDisabledReturnsNil(t *testing.T) {
	if l := New(ClassRates{}); l != nil {
		t.Fatal("every scope disabled must disable the limiter (nil), the Dedicated unmetered row")
	}
	if l := New(keyOnly(0, 0)); l != nil {
		t.Fatal("perSecond 0 must disable the limiter")
	}
	if l := New(keyOnly(-1, 10)); l != nil {
		t.Fatal("negative perSecond must disable the limiter")
	}
}

func TestHeadersDescribeTheBindingBucket(t *testing.T) {
	l := New(other(Rates{
		Key:    Rate{PerSecond: 1, Burst: 9},
		Tenant: Rate{PerSecond: 1, Burst: 2},
	}))
	now := time.Now()

	rec := httptest.NewRecorder()
	if ok, _ := l.Check(rec, id(0, "env_a", ""), ClassOther, now); !ok {
		t.Fatal("the first request was refused")
	}
	// Tenant has 1 left, key has 8: the tenant is binding and the headers are its numbers.
	if got := rec.Header().Get(HeaderScope); got != "tenant" {
		t.Fatalf("scope header %q, want tenant", got)
	}
	if got := rec.Header().Get(HeaderLimit); got != "2" {
		t.Fatalf("limit header %q, want the binding bucket's 2", got)
	}
	if got := rec.Header().Get(HeaderRemaining); got != "1" {
		t.Fatalf("remaining header %q, want 1", got)
	}

	l.Take(id(0, "env_a", ""), ClassOther, now) // spend the tenant's last one
	rec = httptest.NewRecorder()
	ok, retry := l.Check(rec, id(0, "env_a", ""), ClassOther, now)
	if ok {
		t.Fatal("allowed past the tenant burst")
	}
	if retry < 1 {
		t.Fatalf("Retry-After %d, want at least 1 as the contract requires", retry)
	}
	if got := rec.Header().Get(HeaderScope); got != "tenant" {
		t.Fatalf("scope header on refusal %q, want tenant", got)
	}
	if got := rec.Header().Get(HeaderRetryAfter); got == "" {
		t.Fatal("no Retry-After header on a refusal")
	}
}

// Ties go to the widest scope: telling a customer the environment is at its ceiling is more
// useful than telling it the key is, when both are equally true.
func TestATieResolvesToTheWidestScope(t *testing.T) {
	l := New(other(Rates{
		Key:    Rate{PerSecond: 1, Burst: 2},
		Tenant: Rate{PerSecond: 1, Burst: 2},
	}))
	now := time.Now()
	d := l.Take(id(0, "env_a", ""), ClassOther, now)
	if !d.OK {
		t.Fatal("refused")
	}
	if d.Binding != ScopeTenant {
		t.Fatalf("binding %v with both buckets equally short, want tenant", d.Binding)
	}
}

func TestIdleBucketsAreEvicted(t *testing.T) {
	l := New(other(Rates{Account: Rate{PerSecond: 1, Burst: 1}}))
	now := time.Now()

	// One request from each of many accounts, then enough traffic from one of them to trigger a
	// sweep. Time moves past the refill window, so the idle ones are droppable.
	for i := 0; i < 50; i++ {
		l.Take(Identity{Tenant: "env_a", Account: string(rune('a'+i%26)) + strconv.Itoa(i)}, ClassOther, now)
	}
	if n := len(l.classes[ClassOther].scopes[ScopeAccount].buckets); n != 50 {
		t.Fatalf("%d account buckets after 50 accounts, want 50", n)
	}

	later := now.Add(time.Hour)
	for i := 0; i < sweepEvery; i++ {
		l.Take(Identity{Tenant: "env_a", Account: "acc_hot"}, ClassOther, later.Add(time.Duration(i)*time.Second))
	}
	if n := len(l.classes[ClassOther].scopes[ScopeAccount].buckets); n > 2 {
		t.Fatalf("%d account buckets after the sweep, want the hot one and at most one more", n)
	}

	// And a request from a swept account behaves like a fresh bucket, not a refused one.
	if d := l.Take(Identity{Tenant: "env_a", Account: "a0"}, ClassOther, later.Add(2*time.Hour)); !d.OK {
		t.Fatal("an account whose bucket was swept came back refused")
	}
}

func TestTakeIsSafeUnderConcurrency(t *testing.T) {
	// Correctness under the race detector, and conservation: allowed plus refused equals sent,
	// and allowed never exceeds burst plus what the elapsed time could have refilled. Two keys
	// under one tenant, so the tenant bucket is contended by both.
	l := New(other(Rates{
		Key:    Rate{PerSecond: 1, Burst: 100},
		Tenant: Rate{PerSecond: 1, Burst: 50},
	}))
	const goroutines, each = 8, 25

	var wg sync.WaitGroup
	oks := make(chan bool, goroutines*each)
	for g := 0; g < goroutines; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			for i := 0; i < each; i++ {
				oks <- l.Take(id(byte(g%2), "env_a", ""), ClassOther, time.Now()).OK
			}
		}(g)
	}
	wg.Wait()
	close(oks)

	allowed, refused := 0, 0
	for ok := range oks {
		if ok {
			allowed++
		} else {
			refused++
		}
	}
	if allowed+refused != goroutines*each {
		t.Fatalf("responses %d, want %d", allowed+refused, goroutines*each)
	}
	// 50 in the tenant bucket, 1 per second refill: even a slow run adds a handful. Overshooting
	// this bound means a bucket double-spent under contention.
	if allowed > 60 {
		t.Fatalf("allowed %d requests from a tenant bucket of 50", allowed)
	}
	if refused == 0 {
		t.Fatal("nothing was refused, the limiter did not limit at all")
	}
}

func TestCeilSeconds(t *testing.T) {
	cases := []struct {
		d    time.Duration
		want int64
	}{
		{0, 0},
		{-time.Second, 0},
		{time.Millisecond, 1},
		{time.Second, 1},
		{time.Second + time.Millisecond, 2},
	}
	for _, c := range cases {
		if got := CeilSeconds(c.d); got != c.want {
			t.Errorf("CeilSeconds(%v) = %d, want %d", c.d, got, c.want)
		}
	}
}

// TestClassify is the table both gateway and router must agree on: the exact split named in the
// Class doc comment. CLO-76: the router sees a raw URL, gateway a parsed chi route, and the two
// must classify identically or they charge a request's budget to different buckets.
func TestClassify(t *testing.T) {
	cases := []struct {
		method, path string
		want         Class
	}{
		{"POST", "/v1/orders", ClassOrders},
		{"POST", "/orders", ClassOrders}, // no /v1 prefix: router forwards the raw path either way
		{"DELETE", "/v1/orders/ord_123", ClassOrders},
		{"POST", "/v1/orders/batch", ClassOrders},
		{"POST", "/v1/orders/cancel_all", ClassOrders},
		{"GET", "/v1/orders", ClassOther},
		{"GET", "/v1/orders/ord_123", ClassOther},
		{"GET", "/v1/fills", ClassOther},
		{"GET", "/v1/markets", ClassOther},
		{"POST", "/v1/markets", ClassOther},
		{"GET", "/v1/positions", ClassOther},
		{"GET", "/v1/orders/cancel_all", ClassOther}, // GET, not POST: a read shaped like the path
		{"PUT", "/v1/orders/ord_123", ClassOther},    // not a method the order class recognizes
	}
	for _, c := range cases {
		if got := Classify(c.method, c.path); got != c.want {
			t.Errorf("Classify(%q, %q) = %v, want %v", c.method, c.path, got, c.want)
		}
	}
}

// TestClassesHaveIndependentBuckets is CLO-76's core property: a flood of order placements must
// not exhaust the budget for GET /v1/markets, and the reverse.
func TestClassesHaveIndependentBuckets(t *testing.T) {
	l := New(ClassRates{
		Orders: Rates{Key: Rate{PerSecond: 1, Burst: 2}},
		Other:  Rates{Key: Rate{PerSecond: 1, Burst: 2}},
	})
	now := time.Now()
	who := id(0, "env_a", "")

	// Drain the orders class.
	for i := 0; i < 2; i++ {
		if d := l.Take(who, ClassOrders, now); !d.OK {
			t.Fatalf("orders request %d refused inside its burst of 2", i+1)
		}
	}
	if d := l.Take(who, ClassOrders, now); d.OK {
		t.Fatal("orders class was not exhausted by its own flood")
	}

	// The other class, same identity, is untouched.
	for i := 0; i < 2; i++ {
		if d := l.Take(who, ClassOther, now); !d.OK {
			t.Fatalf("other request %d refused by the orders class's flood", i+1)
		}
	}

	// And the reverse: draining "other" leaves "orders" refused (already spent above) but a fresh
	// identity's orders bucket untouched by either flood.
	if d := l.Take(id(1, "env_a", ""), ClassOrders, now); !d.OK {
		t.Fatal("a different key's orders bucket was refused by key 0's traffic on either class")
	}
}

// TestOneClassDisabledLeavesTheOtherMetered is the Dedicated "orders unmetered, other REST
// metered" row: disabling one class entirely must not disable the Limiter overall.
func TestOneClassDisabledLeavesTheOtherMetered(t *testing.T) {
	l := New(ClassRates{
		Other: Rates{Key: Rate{PerSecond: 1, Burst: 1}},
	})
	if l == nil {
		t.Fatal("New returned nil with the other class configured; only both classes disabled should do that")
	}
	now := time.Now()
	who := id(0, "env_a", "")

	for i := 0; i < 50; i++ {
		if d := l.Take(who, ClassOrders, now); !d.OK {
			t.Fatalf("orders request %d refused; the orders class was left disabled (unmetered)", i+1)
		}
	}
	if d := l.Take(who, ClassOther, now); !d.OK {
		t.Fatal("the first other-class request was refused")
	}
	if d := l.Take(who, ClassOther, now); d.OK {
		t.Fatal("the other class allowed a second request out of a burst of 1")
	}
}

// planned is an Identity carrying a plan, on a fresh key per tenant so the key scope never
// collides between the cases below.
func planned(key byte, tenant, plan string) Identity {
	i := id(key, tenant, "")
	i.Plan = plan
	return i
}

// TestPlanSelectsTheTenantRate (CLO-180): a request naming a plan the limiter knows has its
// tenant scope charged at that plan's rate; the key scope stays on the fallback; an empty or
// unknown plan is charged the fallback in every scope; and a plan entry's Key field is not read.
func TestPlanSelectsTheTenantRate(t *testing.T) {
	fallback := ClassRates{
		Orders: Rates{Key: Rate{PerSecond: 1, Burst: 1000}, Tenant: Rate{PerSecond: 1, Burst: 3}},
		Other:  Rates{Key: Rate{PerSecond: 1, Burst: 1000}, Tenant: Rate{PerSecond: 1, Burst: 2}},
	}
	l := NewWithPlans(fallback, map[string]ClassRates{
		"small": {
			Orders: Rates{Tenant: Rate{PerSecond: 1, Burst: 7}, Key: Rate{PerSecond: 1, Burst: 1}},
			Other:  Rates{Tenant: Rate{PerSecond: 1, Burst: 5}, Key: Rate{PerSecond: 1, Burst: 1}},
		},
	})
	now := time.Now()

	who := planned(0, "env_a", "small")
	if d := l.Take(who, ClassOther, now); !d.OK || d.Binding != ScopeTenant || d.Limit != 5 || d.Remaining != 4 {
		t.Fatalf("plan other: %+v, want the plan's tenant bucket of 5 binding with 4 left", d)
	}
	if d := l.Take(who, ClassOrders, now); !d.OK || d.Binding != ScopeTenant || d.Limit != 7 || d.Remaining != 6 {
		t.Fatalf("plan orders: %+v, want the plan's tenant bucket of 7 binding with 6 left", d)
	}
	// The plan entry named a key rate of 1; it was not read: the key scope is the fallback's
	// 1000 and a second request on the same key is fine.
	if d := l.Take(who, ClassOther, now); !d.OK || d.Binding != ScopeTenant {
		t.Fatalf("second plan other: %+v, want allowed with the tenant still binding (key stays on fallback)", d)
	}

	if d := l.Take(id(1, "env_b", ""), ClassOther, now); !d.OK || d.Binding != ScopeTenant || d.Limit != 2 {
		t.Fatalf("no plan: %+v, want the fallback tenant bucket of 2", d)
	}
	if d := l.Take(planned(2, "env_c", "gold"), ClassOther, now); !d.OK || d.Binding != ScopeTenant || d.Limit != 2 {
		t.Fatalf("unknown plan: %+v, want the fallback tenant bucket of 2", d)
	}
	if d := l.Take(planned(3, "env_d", "gold"), ClassOrders, now); !d.OK || d.Binding != ScopeTenant || d.Limit != 3 {
		t.Fatalf("unknown plan, orders: %+v, want the fallback tenant bucket of 3", d)
	}
}

// TestContractPlanRatesAreTheContractTable pins the numbers docs/api-contract.md sells and the
// two-seconds-of-rate burst convention: sandbox 50/20, Basic 250/100, Pro 5,000/1,000, on the
// tenant scope only.
//
// It also pins the compatibility half of CLO-207: the pre 2026-09-06 spellings are keys of this
// table too, on the same rates. A live routing table still names tenants "production" and
// "dedicated", and a plan this map has no entry for falls through to the operator's flag
// placeholder, so dropping the old keys would quietly re-meter every paid tenant on the first
// deploy.
func TestContractPlanRatesAreTheContractTable(t *testing.T) {
	plans := ContractPlanRates()
	sandbox := [2]Rate{{PerSecond: 50, Burst: 100}, {PerSecond: 20, Burst: 40}}
	basic := [2]Rate{{PerSecond: 250, Burst: 500}, {PerSecond: 100, Burst: 200}}
	pro := [2]Rate{{PerSecond: 5000, Burst: 10000}, {PerSecond: 1000, Burst: 2000}}
	want := map[string][2]Rate{
		PlanSandbox: sandbox,
		PlanBasic:   basic,
		PlanPro:     pro,

		PlanLegacyBasic: basic,
		PlanLegacyPro:   pro,
	}
	if len(plans) != len(want) {
		t.Fatalf("ContractPlanRates has %d plans, want %d", len(plans), len(want))
	}
	for plan, w := range want {
		r, ok := plans[plan]
		if !ok {
			t.Fatalf("plan %q missing", plan)
		}
		if r.Orders.Tenant != w[0] || r.Other.Tenant != w[1] {
			t.Errorf("%s: orders tenant %+v other tenant %+v, want %+v and %+v", plan, r.Orders.Tenant, r.Other.Tenant, w[0], w[1])
		}
		if r.Orders.Key != (Rate{}) || r.Other.Key != (Rate{}) || r.Orders.Account != (Rate{}) || r.Other.Account != (Rate{}) {
			t.Errorf("%s: key or account scope set in a plan entry; only the tenant scope is a plan's", plan)
		}
	}
	if ProOrdersPerSecond == Unmetered || Unmetered != 0 {
		t.Fatal("no plan row is Unmetered since 2026-09-06 (the plan is the box), and Unmetered must stay 0, the package's off value")
	}
}

// TestContractPlansRefuseAtTheirBurst (CLO-180's five cases, at one instant so no refill
// interferes): a sandbox tenant's 41st other request and 101st order are refused, a production
// tenant's 201st and 501st, a dedicated tenant's 2,001st other request and 10,001st order; a
// tenant with no plan is charged the fallback, here set apart from every contract number so the
// two cannot be confused.
func TestContractPlansRefuseAtTheirBurst(t *testing.T) {
	wide := Rate{PerSecond: 100000, Burst: 1000000}
	fallback := ClassRates{
		Orders: Rates{Key: wide, Tenant: Rate{PerSecond: 9, Burst: 18}},
		Other:  Rates{Key: wide, Tenant: Rate{PerSecond: 7, Burst: 14}},
	}
	l := NewWithPlans(fallback, ContractPlanRates())
	now := time.Now()

	cases := []struct {
		name    string
		plan    string
		class   Class
		allowed int
	}{
		{"sandbox other", PlanSandbox, ClassOther, 40},
		{"sandbox orders", PlanSandbox, ClassOrders, 100},
		{"production other", PlanBasic, ClassOther, 200},
		{"production orders", PlanBasic, ClassOrders, 500},
		{"dedicated other", PlanPro, ClassOther, 2000},
		{"dedicated orders", PlanPro, ClassOrders, 10000},
		{"no plan other", "", ClassOther, 14},
		{"no plan orders", "", ClassOrders, 18},
		{"unknown plan other", "gold", ClassOther, 14},
	}
	for i, c := range cases {
		who := planned(byte(i), "env_"+c.name, c.plan)
		for n := 1; n <= c.allowed; n++ {
			d := l.Take(who, c.class, now)
			if !d.OK {
				t.Fatalf("%s: request %d refused inside a burst of %d", c.name, n, c.allowed)
			}
			if d.Binding != ScopeTenant || d.Limit != c.allowed {
				t.Fatalf("%s: request %d: %+v, want the tenant bucket of %d binding", c.name, n, d, c.allowed)
			}
		}
		d := l.Take(who, c.class, now)
		if d.OK {
			t.Fatalf("%s: request %d allowed past a burst of %d", c.name, c.allowed+1, c.allowed)
		}
		if d.Binding != ScopeTenant || d.Limit != c.allowed || d.Remaining != 0 {
			t.Fatalf("%s: refusal %+v, want the tenant bucket of %d with nothing left", c.name, d, c.allowed)
		}
	}

	// Dedicated orders (the Pro row since 2026-09-06): the tenant bucket is the ceiling, 5,000/s
	// and 10,000 deep, and it binds even with no key scope configured at all.
	who := planned(100, "env_dedicated_orders", PlanPro)
	bare := NewWithPlans(ClassRates{Other: Rates{Key: wide}}, ContractPlanRates())
	if d := bare.Take(who, ClassOrders, now); !d.OK || d.Binding != ScopeTenant || d.Limit != 10000 {
		t.Fatalf("dedicated orders with no key scope: %+v, want the tenant bucket of 10000 binding", d)
	}
}

// TestNewWithPlansIsNilOnlyWhenNothingIsMetered, and WithPlans on an existing limiter puts the
// table on it in place (router/assembly.go's use).
func TestNewWithPlansIsNilOnlyWhenNothingIsMetered(t *testing.T) {
	if l := NewWithPlans(ClassRates{}, nil); l != nil {
		t.Fatal("no fallback, no plans: want nil")
	}
	if l := NewWithPlans(ClassRates{}, map[string]ClassRates{"x": {}}); l != nil {
		t.Fatal("no fallback, a plan metering nothing: want nil")
	}
	l := NewWithPlans(ClassRates{}, ContractPlanRates())
	if l == nil {
		t.Fatal("no fallback but the contract plans: want a limiter")
	}
	now := time.Now()
	if d := l.Take(planned(0, "env_a", PlanSandbox), ClassOther, now); !d.OK || d.Limit != 40 || d.Binding != ScopeTenant {
		t.Fatalf("sandbox on a fallback-less limiter: %+v, want the tenant bucket of 40", d)
	}
	if d := l.Take(id(1, "env_b", ""), ClassOther, now); d != (Decision{OK: true}) {
		t.Fatalf("no plan on a fallback-less limiter: %+v, want unmetered", d)
	}

	var nilLimiter *Limiter
	if got := nilLimiter.WithPlans(ContractPlanRates()); got != nil {
		t.Fatal("WithPlans on nil must stay nil: the operator switched edge limiting off")
	}
	withKey := New(keyOnly(1, 1000)).WithPlans(ContractPlanRates())
	if d := withKey.Take(planned(2, "env_c", PlanSandbox), ClassOther, now); !d.OK || d.Limit != 40 || d.Binding != ScopeTenant {
		t.Fatalf("WithPlans on a key-only limiter: %+v, want the sandbox tenant bucket of 40 binding", d)
	}
}

// TestPlanBucketsAreEvicted: the sweep walks the per-plan tenant buckets too, so a plan tenant
// that went idle does not sit in a map forever.
func TestPlanBucketsAreEvicted(t *testing.T) {
	l := NewWithPlans(keyOnly(1000, 100000), ContractPlanRates())
	now := time.Now()
	l.Take(planned(0, "env_idle", PlanSandbox), ClassOther, now)
	if got := len(l.plans[PlanSandbox].tenant[ClassOther].buckets); got != 1 {
		t.Fatalf("sandbox other buckets after one take: %d, want 1", got)
	}
	// An hour later a different tenant drives sweepEvery CHARGED passes (a dedicated tenant's
	// other class, 2,000 deep, so every one is affordable and counted); env_idle's bucket has
	// long since refilled and goes.
	later := now.Add(time.Hour)
	for i := 0; i < sweepEvery; i++ {
		if d := l.Take(planned(1, "env_busy", PlanPro), ClassOther, later); !d.OK {
			t.Fatalf("busy take %d refused; the sweep only runs on charged passes", i+1)
		}
	}
	if _, still := l.plans[PlanSandbox].tenant[ClassOther].buckets["env_idle"]; still {
		t.Fatal("env_idle's sandbox bucket survived a sweep it had refilled for")
	}
}

// TestATenantOverrideBeatsItsPlan (CLO-227): a tenant the limiter holds an exception for is
// charged that exception's tenant rate, whatever plan its request names, while every other
// tenant on the same plan is charged the plan's. The key scope stays on the fallback for both,
// which is what keeps one runaway key contained no matter how high an exception goes.
func TestATenantOverrideBeatsItsPlan(t *testing.T) {
	fallback := ClassRates{
		Orders: Rates{Key: Rate{PerSecond: 1, Burst: 1000}, Tenant: Rate{PerSecond: 1, Burst: 3}},
		Other:  Rates{Key: Rate{PerSecond: 1, Burst: 1000}, Tenant: Rate{PerSecond: 1, Burst: 2}},
	}
	l := NewWithPlans(fallback, map[string]ClassRates{
		"small": {
			Orders: Rates{Tenant: Rate{PerSecond: 1, Burst: 7}},
			Other:  Rates{Tenant: Rate{PerSecond: 1, Burst: 5}},
		},
	})
	// env_up is raised above its plan, env_down is held below it: an exception is a ceiling of
	// its own, not a floor and not a maximum, so both directions have to work.
	l.WithTenantRates(map[string]ClassRates{
		"env_up": {
			Orders: Rates{Tenant: Rate{PerSecond: 1, Burst: 40}, Key: Rate{PerSecond: 1, Burst: 1}},
			Other:  Rates{Tenant: Rate{PerSecond: 1, Burst: 30}},
		},
		"env_down": {
			Orders: Rates{Tenant: Rate{PerSecond: 1, Burst: 2}},
			Other:  Rates{Tenant: Rate{PerSecond: 1, Burst: 1}},
		},
	})
	now := time.Now()

	if d := l.Take(planned(0, "env_up", "small"), ClassOther, now); !d.OK || d.Binding != ScopeTenant || d.Limit != 30 {
		t.Fatalf("raised, other: %+v, want the exception's 30 rather than the plan's 5", d)
	}
	if d := l.Take(planned(0, "env_up", "small"), ClassOrders, now); !d.OK || d.Binding != ScopeTenant || d.Limit != 40 {
		t.Fatalf("raised, orders: %+v, want the exception's 40 rather than the plan's 7", d)
	}
	if d := l.Take(planned(1, "env_down", "small"), ClassOther, now); !d.OK || d.Binding != ScopeTenant || d.Limit != 1 {
		t.Fatalf("lowered, other: %+v, want the exception's 1 rather than the plan's 5", d)
	}
	// The exception's Key field is not read, exactly as a plan entry's is not: env_up named a
	// key burst of 1 and a second request on the same key still passes.
	if d := l.Take(planned(0, "env_up", "small"), ClassOther, now); !d.OK {
		t.Fatalf("second request on the raised tenant's key: %+v, want allowed (key stays on fallback)", d)
	}
	// A tenant on the same plan with no exception is untouched.
	if d := l.Take(planned(2, "env_plain", "small"), ClassOther, now); !d.OK || d.Binding != ScopeTenant || d.Limit != 5 {
		t.Fatalf("no exception: %+v, want the plan's 5", d)
	}
	// And so is a tenant with neither.
	if d := l.Take(id(3, "env_nothing", ""), ClassOther, now); !d.OK || d.Binding != ScopeTenant || d.Limit != 2 {
		t.Fatalf("no plan and no exception: %+v, want the fallback's 2", d)
	}
}

// TestAnOverrideOfZeroSwitchesTheTenantScopeOff (CLO-227): an exception REPLACES the plan's
// tenant scope rather than merging with it, so a ceiling of zero (Unmetered) leaves the tenant
// scope off and does not fall through to the plan's ceiling. This is the case that makes
// presence, not value, the switch: if zero fell back to the plan there would be no way to spell
// "this tenant is not metered at the tenant scope".
func TestAnOverrideOfZeroSwitchesTheTenantScopeOff(t *testing.T) {
	fallback := ClassRates{
		Other: Rates{Key: Rate{PerSecond: 1, Burst: 9}, Tenant: Rate{PerSecond: 1, Burst: 2}},
	}
	l := NewWithPlans(fallback, map[string]ClassRates{
		"small": {Other: Rates{Tenant: Rate{PerSecond: 1, Burst: 5}}},
	})
	l.WithTenantRates(map[string]ClassRates{
		"env_free": {Other: Rates{Tenant: PlanRate(Unmetered)}},
	})
	now := time.Now()

	// The tenant bucket is gone, so the key bucket is what binds: 9, not the plan's 5 and not
	// the fallback's 2.
	d := l.Take(planned(0, "env_free", "small"), ClassOther, now)
	if !d.OK || d.Binding != ScopeKey || d.Limit != 9 {
		t.Fatalf("unmetered exception: %+v, want the key scope binding at 9 with no tenant bucket", d)
	}
}

// TestWithTenantRatesOnANilLimiterStaysNil (CLO-227): the operator's "no edge limiting at all"
// wins over an exception, the same way it wins over the contract's plans. An exception raises or
// lowers a ceiling; it is not a way to turn metering back on.
func TestWithTenantRatesOnANilLimiterStaysNil(t *testing.T) {
	var off *Limiter
	if got := off.WithTenantRates(map[string]ClassRates{
		"env_a": {Other: Rates{Tenant: Rate{PerSecond: 1, Burst: 5}}},
	}); got != nil {
		t.Fatalf("WithTenantRates on a nil limiter: got %v, want nil", got)
	}
}
