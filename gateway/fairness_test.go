package gateway

import (
	stderrors "errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/clobberhq/clobber/engine"
	"github.com/clobberhq/clobber/errors"
)

// req builds a submission for a tenant. The command body does not matter here: the scheduler never
// looks inside one, which is the point of it living upstream of the engine.
func req(tenant engine.TenantID, id string) *Request {
	return &Request{Command: engine.Command{Tenant: tenant, ID: engine.CommandID(id)}}
}

// drain pulls n requests and returns the tenants in the order they were served, releasing each
// one immediately after: the real pump always does, in the appender goroutine's defer, once the
// journal append finishes (gateway/cell.go). Without that release the overBudgetInFlight cap in
// takeLocked would block an over-budget tenant's own drain (see TestSchedulerCapsOverBudgetInFlight
// for the test that exercises the cap on purpose, without releasing).
func drain(t *testing.T, s *Scheduler, n int) []engine.TenantID {
	t.Helper()
	var got []engine.TenantID
	for i := 0; i < n; i++ {
		r, ok := s.Next()
		if !ok {
			t.Fatalf("scheduler closed after %d of %d", i, n)
		}
		got = append(got, r.Command.Tenant)
		s.Release(r.Command.Tenant)
	}
	return got
}

// A tenant alone on the cell is served in the order it submitted. Fairness must not reorder one
// tenant's own commands: the contract's price-time priority depends on arrival order surviving.
func TestSchedulerPreservesPerTenantOrder(t *testing.T) {
	s := NewScheduler(0)
	for i := 0; i < 50; i++ {
		if err := s.Submit(req("a", fmt.Sprint(i))); err != nil {
			t.Fatalf("submit %d: %v", i, err)
		}
	}
	for i := 0; i < 50; i++ {
		r, ok := s.Next()
		if !ok {
			t.Fatal("closed early")
		}
		if r.Command.ID != engine.CommandID(fmt.Sprint(i)) {
			t.Fatalf("command %d served out of order: got %q", i, r.Command.ID)
		}
	}
}

// The behaviour the whole thing exists for: a tenant with a thousand commands waiting does not put
// them all ahead of a tenant with one.
func TestSchedulerAlternatesBetweenTenants(t *testing.T) {
	s := NewScheduler(0)
	for i := 0; i < 100; i++ {
		if err := s.Submit(req("noisy", fmt.Sprint(i))); err != nil {
			t.Fatalf("submit: %v", err)
		}
	}
	if err := s.Submit(req("quiet", "q")); err != nil {
		t.Fatalf("submit: %v", err)
	}

	// The quiet tenant's single command must be served within one round, not after a hundred.
	served := drain(t, s, 4)
	found := -1
	for i, tn := range served {
		if tn == "quiet" {
			found = i
		}
	}
	if found < 0 {
		t.Fatalf("the quiet tenant waited behind a full backlog: served %v", served)
	}
}

// Weights buy a share of each round, and the share has to be roughly what was asked for.
//
// Measured with the rate budget off, because the two mechanisms answer different questions and
// mixing them here would measure neither. See TestSchedulerBudgetOutranksWeight.
func TestSchedulerHonoursWeights(t *testing.T) {
	s := NewScheduler(4096)
	s.SetWeight("heavy", WeightScale)
	s.SetWeight("light", WeightBasic)
	s.SetRate("heavy", RateUnmetered)
	s.SetRate("light", RateUnmetered)
	for i := 0; i < 2000; i++ {
		if err := s.Submit(req("heavy", fmt.Sprint(i))); err != nil {
			t.Fatalf("submit heavy: %v", err)
		}
		if err := s.Submit(req("light", fmt.Sprint(i))); err != nil {
			t.Fatalf("submit light: %v", err)
		}
	}

	counts := map[engine.TenantID]int{}
	for _, tn := range drain(t, s, 1000) {
		counts[tn]++
	}
	ratio := float64(counts["heavy"]) / float64(counts["light"])
	want := float64(WeightScale) / float64(WeightBasic)
	if ratio < want*0.9 || ratio > want*1.1 {
		t.Fatalf("weight %d against %d should serve about %.1fx as many commands, got %.2fx (%v)",
			WeightScale, WeightBasic, want, ratio, counts)
	}
}

// A full queue is one tenant's problem, and it says so with a code the caller can branch on.
func TestSchedulerBackpressureIsPerTenant(t *testing.T) {
	const depth = 8
	s := NewScheduler(depth)
	for i := 0; i < depth; i++ {
		if err := s.Submit(req("noisy", fmt.Sprint(i))); err != nil {
			t.Fatalf("submit %d should fit: %v", i, err)
		}
	}

	err := s.Submit(req("noisy", "overflow"))
	if !stderrors.Is(err, errors.Sentinel(errors.CodeRateLimited)) {
		t.Fatalf("a full queue should return rate_limited, got %v", err)
	}
	// The neighbour is untouched, which is the entire claim of the design.
	if err := s.Submit(req("quiet", "q")); err != nil {
		t.Fatalf("one tenant filling its queue must not refuse another: %v", err)
	}
	if got := s.Depth("noisy"); got != depth {
		t.Fatalf("depth: got %d, want %d", got, depth)
	}
}

// A tenant that goes quiet leaves the rotation, so a round costs what the busy tenants cost rather
// than what every tenant that ever existed costs. Without this a cell with a thousand idle tenants
// would spend its round walking past them.
func TestSchedulerDropsIdleTenants(t *testing.T) {
	s := NewScheduler(0)
	for i := 0; i < 500; i++ {
		if err := s.Submit(req(engine.TenantID(fmt.Sprintf("t%d", i)), "x")); err != nil {
			t.Fatalf("submit: %v", err)
		}
	}
	drain(t, s, 500)

	s.mu.Lock()
	rotation := len(s.order)
	s.mu.Unlock()
	if rotation != 0 {
		t.Fatalf("%d drained tenants are still in the rotation", rotation)
	}
}

// Close drains what was accepted and then reports done, which is what a graceful shutdown needs:
// commands already acknowledged as queued still reach the engine.
func TestSchedulerCloseDrains(t *testing.T) {
	s := NewScheduler(0)
	for i := 0; i < 10; i++ {
		if err := s.Submit(req("a", fmt.Sprint(i))); err != nil {
			t.Fatalf("submit: %v", err)
		}
	}
	s.Close()

	if err := s.Submit(req("a", "late")); err == nil {
		t.Fatal("a closed scheduler must refuse new work")
	}
	drain(t, s, 10)
	if _, ok := s.Next(); ok {
		t.Fatal("Next should report done once closed and drained")
	}
}

// Many submitters, one consumer, everything arrives exactly once. Run with -race this is the check
// that the lock discipline holds.
func TestSchedulerConcurrentSubmit(t *testing.T) {
	s := NewScheduler(1 << 16)
	const tenants, each = 8, 500

	// The check is the lock discipline, not the budget: every tenant gets the pro row's rate so
	// its 500 commands at one instant sit inside one second of it. On the default rate (the
	// basic row, 250/s since 2026-09-06) half of them would be over budget, and the over-budget
	// path waits for a Release that this consumer never sends.
	for tn := 0; tn < tenants; tn++ {
		s.SetRate(engine.TenantID(fmt.Sprintf("t%d", tn)), RatePro)
	}

	var wg sync.WaitGroup
	for tn := 0; tn < tenants; tn++ {
		wg.Add(1)
		go func(tn int) {
			defer wg.Done()
			for i := 0; i < each; i++ {
				if err := s.Submit(req(engine.TenantID(fmt.Sprintf("t%d", tn)), fmt.Sprint(i))); err != nil {
					t.Errorf("submit: %v", err)
					return
				}
			}
		}(tn)
	}

	done := make(chan map[engine.TenantID]int, 1)
	go func() {
		counts := map[engine.TenantID]int{}
		for i := 0; i < tenants*each; i++ {
			r, ok := s.Next()
			if !ok {
				break
			}
			counts[r.Command.Tenant]++
		}
		done <- counts
	}()

	wg.Wait()
	counts := <-done
	for tn := 0; tn < tenants; tn++ {
		id := engine.TenantID(fmt.Sprintf("t%d", tn))
		if counts[id] != each {
			t.Fatalf("tenant %s: got %d commands, want %d", id, counts[id], each)
		}
	}
}

// A tenant alone on the cell is never held back by its plan rate. This is the half of the clamp
// that is easy to get wrong in the safe-looking direction: throttling a lone tenant to 500 commands
// a second would be refusing to use capacity the customer already paid for, in the name of a
// fairness question that has no second party.
func TestSchedulerDoesNotThrottleALoneTenant(t *testing.T) {
	s := NewScheduler(0)
	s.SetRate("solo", RateSandbox) // 50/s: at a hard clamp, 500 commands would take ten seconds

	start := time.Now()
	for i := 0; i < 500; i++ {
		if err := s.Submit(req("solo", fmt.Sprint(i))); err != nil {
			t.Fatalf("submit: %v", err)
		}
	}
	drain(t, s, 500)
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("a tenant with no neighbours waited %v for 500 commands: the clamp is not work conserving", elapsed)
	}
}

// The case the whole design is for: one tenant inside its plan rate, one far outside it. The
// compliant tenant must be served on demand, and the flood must fill the gaps rather than the
// other way round.
func TestSchedulerPrefersTheCompliantTenant(t *testing.T) {
	s := NewScheduler(1 << 16)
	s.SetRate("noisy", RateBasic)
	s.SetRate("quiet", RateBasic)

	// The noisy tenant arrives with a full backlog and immediately spends its budget.
	for i := 0; i < 20_000; i++ {
		if err := s.Submit(req("noisy", fmt.Sprint(i))); err != nil {
			t.Fatalf("submit noisy: %v", err)
		}
	}
	drain(t, s, RateBasic*budgetBurst+1) // burn the burst

	// Now the quiet tenant asks for one command at a time, well inside its own rate.
	for i := 0; i < 20; i++ {
		if err := s.Submit(req("quiet", fmt.Sprint(i))); err != nil {
			t.Fatalf("submit quiet: %v", err)
		}
		r, ok := s.Next()
		if !ok {
			t.Fatal("closed early")
		}
		if r.Command.Tenant != "quiet" {
			t.Fatalf("command %d: an over-budget neighbour was served ahead of a compliant tenant "+
				"(got %s)", i, r.Command.Tenant)
		}
	}
}

// When every tenant is over budget nobody is compliant, so the fallback pass runs, and it has to
// still honour weights. Without the ordering fix in rotateLocked this returns 1:1.
func TestSchedulerWeightsSurviveTheFallbackPass(t *testing.T) {
	s := NewScheduler(1 << 16)
	s.SetWeight("heavy", WeightScale)
	s.SetWeight("light", WeightBasic)
	for i := 0; i < 20_000; i++ {
		if err := s.Submit(req("heavy", fmt.Sprint(i))); err != nil {
			t.Fatalf("submit heavy: %v", err)
		}
		if err := s.Submit(req("light", fmt.Sprint(i))); err != nil {
			t.Fatalf("submit light: %v", err)
		}
	}
	drain(t, s, RateBasic*budgetBurst*2+2) // burn both bursts

	counts := map[engine.TenantID]int{}
	for _, tn := range drain(t, s, 4000) {
		counts[tn]++
	}
	ratio := float64(counts["heavy"]) / float64(counts["light"])
	want := float64(WeightScale) / float64(WeightBasic)
	if ratio < want*0.9 || ratio > want*1.1 {
		t.Fatalf("weights must still apply when everyone is over budget: wanted about %.1fx, got %.2fx (%v)",
			want, ratio, counts)
	}
}

// The rate budget outranks the weight, and this pins it because it looks like a bug from the
// outside: two tenants on the same plan rate, one weighted four times the other, both flooding, and
// they come out even for as long as both are inside that rate.
//
// It is the right answer. A weight is a share of contended capacity, not a licence to consume more
// than the plan sold. While both tenants are inside their rate neither is being starved, so there
// is nothing for the weight to arbitrate; it starts mattering exactly when the budgets run out,
// which is what TestSchedulerWeightsSurviveTheFallbackPass measures. A heavier plan buys a higher
// rate as well as a higher weight, so in production the two move together.
func TestSchedulerBudgetOutranksWeight(t *testing.T) {
	s := NewScheduler(1 << 16)
	s.SetWeight("heavy", WeightScale)
	s.SetWeight("light", WeightBasic)
	s.SetRate("heavy", RateBasic)
	s.SetRate("light", RateBasic)
	for i := 0; i < 2000; i++ {
		if err := s.Submit(req("heavy", fmt.Sprint(i))); err != nil {
			t.Fatalf("submit heavy: %v", err)
		}
		if err := s.Submit(req("light", fmt.Sprint(i))); err != nil {
			t.Fatalf("submit light: %v", err)
		}
	}

	counts := map[engine.TenantID]int{}
	// Both bursts are one second of the plan rate, so this stays inside the in-budget regime.
	for _, tn := range drain(t, s, RateBasic*budgetBurst*2) {
		counts[tn]++
	}
	ratio := float64(counts["heavy"]) / float64(counts["light"])
	if ratio < 0.9 || ratio > 1.1 {
		t.Fatalf("inside their rate, two tenants should be served evenly whatever their weights: got %.2fx (%v)",
			ratio, counts)
	}
}

// take is takeLocked with the locking a caller outside the package cannot do for itself: it lets a
// test tell "the scheduler has nothing eligible right now" (nil, no blocking) apart from "the
// scheduler would serve something if we waited", which s.Next alone cannot do without a timeout
// goroutine.
func take(s *Scheduler) *Request {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.takeLocked()
}

// W8-G2b: pump releases a served request to its own appender goroutine and moves on before that
// append finishes (so concurrent appends batch into one fsync), which means the first two rules in
// takeLocked only choose ORDER; without a third rule an over-budget tenant with nothing in its way
// could still hold most of pump's release window on its own. This pins that rule: an over-budget
// tenant is served, but never holds more than overBudgetInFlight requests unreleased at once, and a
// tenant within its rate is never capped by it.
func TestSchedulerCapsOverBudgetInFlight(t *testing.T) {
	t.Run("over-budget tenant capped", func(t *testing.T) {
		s := NewScheduler(1 << 16)
		s.SetRate("flood", RateBasic)

		burst := RateBasic*budgetBurst + 1
		for i := 0; i < burst; i++ {
			if err := s.Submit(req("flood", fmt.Sprintf("burn%d", i))); err != nil {
				t.Fatalf("submit: %v", err)
			}
		}
		// Burn the tenant's burst and release each serve immediately, so it ends up over its rate
		// with no in-flight requests of its own left to account for.
		for i := 0; i < burst; i++ {
			r := take(s)
			if r == nil {
				t.Fatalf("burn %d: expected a request", i)
			}
			s.Release(r.Command.Tenant)
		}

		for i := 0; i < overBudgetInFlight+2; i++ {
			if err := s.Submit(req("flood", fmt.Sprintf("over%d", i))); err != nil {
				t.Fatalf("submit: %v", err)
			}
		}

		for i := 0; i < overBudgetInFlight; i++ {
			if r := take(s); r == nil {
				t.Fatalf("serve %d: expected a request within the cap of %d", i, overBudgetInFlight)
			}
		}
		if r := take(s); r != nil {
			t.Fatalf("an over-budget tenant held more than overBudgetInFlight=%d unreleased requests, got %s",
				overBudgetInFlight, r.Command.ID)
		}

		// Releasing one in-flight request frees exactly one slot.
		s.Release("flood")
		if r := take(s); r == nil {
			t.Fatal("a release should free a slot for another over-budget serve")
		}
		if r := take(s); r != nil {
			t.Fatalf("one release should free exactly one slot, got a second request %s", r.Command.ID)
		}
	})

	t.Run("within-rate tenant is never capped", func(t *testing.T) {
		s := NewScheduler(1 << 16)
		s.SetRate("quiet", RateBasic)
		n := overBudgetInFlight + 3
		for i := 0; i < n; i++ {
			if err := s.Submit(req("quiet", fmt.Sprint(i))); err != nil {
				t.Fatalf("submit: %v", err)
			}
		}
		for i := 0; i < n; i++ {
			if r := take(s); r == nil {
				t.Fatalf("serve %d: a within-rate tenant must never be capped by overBudgetInFlight", i)
			}
		}
	})
}

// CLO-182: the plan rides the request. A Submit carrying Request.Plan puts the tenant's queue on
// that plan's budget before the command is queued, an empty Plan leaves the queue exactly as it
// was (the admin surface and the gateway's own commands know nothing about the plan), and a
// request repeating the plan the queue already has is a comparison, not a reset: refilling the
// bucket on every request would be no budget at all.
func TestSchedulerAppliesThePlanOnTheRequest(t *testing.T) {
	s := NewScheduler(0)
	submit := func(tenant engine.TenantID, plan, id string) {
		t.Helper()
		r := req(tenant, id)
		r.Plan = plan
		if err := s.Submit(r); err != nil {
			t.Fatalf("submit %s/%s: %v", tenant, id, err)
		}
	}
	rate := func(tenant engine.TenantID) int {
		t.Helper()
		got, ok := schedulerRate(s, tenant)
		if !ok {
			t.Fatalf("%s has no queue", tenant)
		}
		return got
	}

	submit("sb", "sandbox", "1")
	submit("pr", "production", "1")
	submit("dd", "dedicated", "1")
	submit("none", "", "1")
	submit("odd", "gold", "1")
	drain(t, s, 5)
	for tenant, want := range map[engine.TenantID]int{
		"sb": RateSandbox, "pr": RateBasic, "dd": RatePro,
		"none": RateBasic, "odd": RateBasic,
	} {
		if got := rate(tenant); got != want {
			t.Errorf("%s: rate %d, want %d", tenant, got, want)
		}
	}

	// A plan-less submit after the router has spoken leaves the budget where the router put it.
	submit("sb", "", "2")
	drain(t, s, 1)
	if got := rate("sb"); got != RateSandbox {
		t.Errorf("an empty Plan reset a sandbox tenant to %d", got)
	}

	// The same plan again does not refill the bucket: spend some of the sandbox allowance, submit
	// with the plan the queue already has, and the debt is still there.
	for i := 0; i < 10; i++ {
		submit("sb", "sandbox", fmt.Sprintf("spend%d", i))
	}
	drain(t, s, 10)
	s.mu.Lock()
	spent := s.queues["sb"].allowance
	s.mu.Unlock()
	if spent >= s.queues["sb"].ceiling {
		t.Fatalf("draining ten commands left the allowance full (%v), the test cannot see a reset", spent)
	}
	submit("sb", "sandbox", "same-plan")
	s.mu.Lock()
	after := s.queues["sb"].allowance
	s.mu.Unlock()
	if after > spent {
		t.Errorf("a request repeating the queue's plan refilled the bucket: %v before, %v after", spent, after)
	}

	// A different plan does reconfigure it: the router's table moved, so the budget moves.
	submit("sb", "production", "moved")
	if got := rate("sb"); got != RateBasic {
		t.Errorf("a changed plan on the request left the rate at %d, want %d", got, RateBasic)
	}
}
