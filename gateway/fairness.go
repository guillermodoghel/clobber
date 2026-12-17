package gateway

import (
	"sync"
	"time"

	"github.com/clobberhq/clobber/engine"
	"github.com/clobberhq/clobber/errors"
	"github.com/clobberhq/clobber/internal/otlp"
)

// Deciding whose command goes next.
//
// The engine is one goroutine processing one totally ordered stream, and that is not negotiable:
// it is what makes the book correct and the log replayable. So fairness cannot come from running
// more engines. It comes from choosing what enters the stream.
//
// Without that choice, commands are served in arrival order, and a tenant that floods puts its
// commands ahead of everyone else's. Measured before this existed: a quiet tenant's p99 went from
// 17 microseconds to 4.6 milliseconds with a single flooding neighbour. The median barely moved,
// which is what makes it dangerous: invisible in an average, fatal in the number the contract
// actually promises.
//
// The fix is one queue per tenant, drained in weighted round robin. A tenant's burst waits in its
// own queue and nobody else's latency moves.
//
// Where this sits matters. It is upstream of the journal, so its decisions are not part of
// deterministic state: by the time a command is journaled the order is already fixed, and replay
// follows the log rather than rerunning the scheduler. That means the scheduler is free to use
// wall clock, locks and goroutines, none of which the engine may touch.

// Weights per plan. A higher weight means more commands per round, not a shorter wait when the
// cell is quiet: an idle cell serves everyone immediately regardless.
//
// The Scale tier was dropped before launch, so every shared tenant currently has weight one and
// this degenerates to plain round robin. The mechanism stays because a second shared tier would
// need it, and because a dedicated cell holds one tenant and never contends at all.
const (
	WeightBasic = 1
	WeightScale = 4
)

// Sustained command rates per plan, taken from the contract's rate limit table (the orders/sec
// column, internal/ratelimit's constants). A tenant inside its rate is in budget and is never
// held back by anything here.
//
// Pro used to be unmetered in the table, back when it was called Dedicated. Since 2026-09-06 every
// plan is a box with a measured ceiling, so the Pro budget is its own row's 5,000/s; it is still
// alone on its cell and has nobody to be fair to, so the budget only ever binds against the box
// itself. RateUnmetered (0, the off value) stays for the scheduler's own vocabulary.
const (
	RateSandbox   = 50
	RateBasic     = 250
	RatePro       = 5000
	RateUnmetered = 0
)

// PlanHeader is the one fact the router passes a cell about the tenant behind a request: its
// plan, as the routing table names it (controlplane/routing PlanSandbox, PlanBasic, PlanPro,
// derived by the control plane from the environment's kind and tier, CLO-177).
// router/proxy.go's Handler sets it on every proxied request from Holder.PlanForTenant, the same
// call its own edge buckets are charged from (CLO-180), so the two layers cannot read the plan
// from different places (CLO-182). The gateway honours it ONLY on its router-fed listener
// (WithRouterFed, withTrustedPlan in http.go); the public and admin listeners never read it, so a
// client cannot name its own plan. No header, or a value the table does not spell, is basic, the
// router's own default for a tenant it names no plan for.
//
// Why a header and not the routing table: the gateway does not hold the table today, and a
// control plane client inside it would be a new dependency and a new way for a cell to be wrong
// (stale table, cp unreachable at connect). The router already resolved the tenant's plan to
// authenticate and meter this very request; one header carries the answer the rest of the way.
const PlanHeader = "Clobber-Plan"

// rateForPlan maps a plan to the scheduler budget the contract's rate table assigns it: the
// orders/sec column, the constants above. It lives beside them so a fourth plan cannot appear
// here without a queue behaviour to go with it. Anything it does not recognise, the empty string
// included, is basic, matching the router's default (routing.Table.TenantPlan) so that a tenant
// unknown to both is metered at the same rate on both.
//
// It accepts the pre 2026-09-06 spellings as well as the current ones, and that is not tidiness.
// The header is set by whichever router proxied the request, from a routing table that router is
// already holding, so during any deploy there is a window where an old router (or a new one still
// on the table it fetched before the control plane republished) sends "production" or "dedicated"
// to a cell running this code. Reading only the new names would silently drop every Pro tenant in
// that window to the basic budget, which is a fairness regression nobody would see in a log.
//
// The plan strings are spelled here rather than imported from controlplane/routing, the same
// choice and for the same reason as internal/ratelimit: the gateway does not hold a routing table
// and must not grow a dependency on the control plane to read one header.
//
// The weight is not a function of the plan today: every plan carries WeightBasic (see the
// WeightScale comment), so nothing here touches it.
func rateForPlan(plan string) int {
	switch plan {
	case "sandbox":
		return RateSandbox
	case "pro", "dedicated":
		return RatePro
	default:
		return RateBasic
	}
}

// budgetBurst is how much unused allowance a tenant may bank, expressed in commands. The contract
// says buckets "refill continuously rather than at a fixed boundary, so short bursts above the
// steady rate are fine as long as the average holds", which is a token bucket, and this is its
// depth: one second of the plan rate.
const budgetBurst = 1

// defaultDepth is how many commands a tenant may have waiting before it is told to slow down.
//
// It has to be deep enough to absorb an ordinary burst and shallow enough that a tenant which is
// permanently over its rate finds out quickly rather than building a queue nobody can drain. A
// full queue is not a cell in trouble, it is one tenant asking faster than its plan allows, and it
// answers 429 with Retry-After while every other tenant is untouched.
const defaultDepth = 1024

// overBudgetInFlight bounds how many of one over-rate tenant's requests may sit released to the
// journal at once, unreleased.
//
// The scheduler decides who ENTERS the journal next, but pump (gateway/cell.go) releases up to
// ingressInFlight requests to their own appender goroutines so the journal can batch concurrent
// callers into one fsync (group commit). Before this cap, an over-budget tenant's fallback serves
// could fill most of that window on their own, so every fsync a quiet neighbour then waited on was
// a big one, carrying the flood along with it. Capping how many unreleased appends one over-budget
// tenant may hold leaves the rest of the window free for tenants inside their rate, without making
// the flood tenant wait on anything but its own appends: it is still served, just never more than
// this many at once. Tenants within their rate are never capped by this rule (see takeLocked).
const overBudgetInFlight = 4

// Request is one command waiting its turn, with somewhere to put the answer.
type Request struct {
	Command engine.Command
	// Result receives the outcome once the engine has processed it. Buffered by the submitter, so
	// the engine loop never blocks on a caller that has gone away. Bidirectional (not chan<-)
	// because the ingress pump (gateway.Cell) sometimes has to drain the engine's real answer and
	// substitute its own, on the durability-unknown path; see Cell.journalAndEnqueue.
	Result chan Result
	// Span is the submit span, when the request was sampled at the edge, so the journal append
	// and the engine's own turn can be timed under it even though both now happen on the pump
	// goroutine rather than on the caller's. Nil is fine: every Span method is a no-op on nil.
	Span *otlp.Span
	// Plan is the tenant's plan as the router carried it on this request (PlanHeader), read on
	// the router-fed listener and nowhere else. Submit applies it to the tenant's budget before
	// queueing, so the budget is right from the first request a fresh or restarted gateway sees
	// and there is nothing to recover at connect (CLO-103, CLO-182). Empty leaves the budget as
	// it is: a command from the admin surface or from the gateway itself says nothing about the
	// plan, and must not reset a tenant the router has already described.
	Plan string
}

// Result is what the engine made of a command.
type Result struct {
	Events []engine.Event
	Err    error
}

// Scheduler holds one queue per tenant and decides which one is served next.
//
// It is safe for concurrent use: many request goroutines push, one engine goroutine pulls.
type Scheduler struct {
	mu   sync.Mutex
	cond *sync.Cond

	queues map[engine.TenantID]*tenantQueue
	// order is the rotation. A tenant is in it exactly while it has work, which is what keeps the
	// cost of a round proportional to the tenants that are actually busy rather than to every
	// tenant that has ever existed.
	order  []engine.TenantID
	cursor int

	depth int
	// defaultRate is the plan rate a tenant gets before anything says otherwise, in commands per
	// second. Production, because that is the shared tier: a cell whose tenants are all unmetered
	// by default would have no fairness at all until someone remembered to configure it.
	defaultRate int
	closed      bool
}

type tenantQueue struct {
	pending []*Request
	weight  int
	// credit is what is left of this tenant's allowance in the current round. Deficit round robin:
	// each turn adds the weight, and commands are served while credit remains. With uniform
	// command cost this is weighted round robin, and the shape generalises to charging real engine
	// time per command when that is worth doing.
	credit int
	// queued marks membership of the rotation, so a tenant is never added twice.
	queued bool

	// The rate budget, as a token bucket kept in units of time rather than of tokens: allowance is
	// how much service the tenant has banked, cost is what one command draws, and ceiling is the
	// burst. Integers throughout, which is not the engine's hard no-floats rule (this is upstream
	// of the journal and not deterministic state) but is worth keeping so nobody copies a float
	// accumulator from here into somewhere it would be a correctness bug.
	//
	// cost of zero means unmetered.
	allowance, cost, ceiling time.Duration
	lastFill                 time.Time
	// rate is the commands per second the bucket was last configured from, zero for unmetered,
	// kept so a request carrying the plan the queue already has is a comparison, not a reset:
	// setRate refills the bucket, and refilling it on every request would be no budget at all.
	rate int

	// inFlight counts this tenant's requests that Next has served but that have not yet reached
	// Release: handed to an appender goroutine, journaled or not. Rule three in takeLocked reads
	// this to cap an over-budget tenant at overBudgetInFlight; a tenant within its rate is never
	// capped, but the count is kept for every tenant so a plan change mid-flight sees an accurate
	// number.
	inFlight int
}

// NewScheduler returns an empty scheduler. A depth of zero uses the default.
func NewScheduler(depth int) *Scheduler {
	if depth <= 0 {
		depth = defaultDepth
	}
	s := &Scheduler{
		queues:      make(map[engine.TenantID]*tenantQueue),
		depth:       depth,
		defaultRate: RateBasic,
	}
	s.cond = sync.NewCond(&s.mu)
	return s
}

// SetWeight sets a tenant's share of each round. Called when a plan changes.
func (s *Scheduler) SetWeight(tenant engine.TenantID, weight int) {
	if weight < 1 {
		weight = 1
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.queueFor(tenant).weight = weight
}

// SetRate sets a tenant's sustained command rate in commands per second, which is its plan's row in
// the contract's rate limit table. Zero is unmetered, which is what a Dedicated cell uses. In
// production nothing calls it: the rate arrives on each request as Request.Plan, set by the
// router (PlanHeader), and Submit applies it. It stays for tests and for a tenant the router has
// not described yet.
//
// This is not the edge rate limiter the contract documents, and it does not return 429 on its own.
// It decides who yields when two tenants want the engine at the same moment: over-budget work still
// runs, just behind everyone who is inside their plan.
func (s *Scheduler) SetRate(tenant engine.TenantID, perSecond int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.queueFor(tenant).setRate(perSecond)
}

// Submit puts a command in its tenant's queue. It does not wait for the engine.
//
// A full queue is refused immediately rather than blocking the caller, because blocking would turn
// one tenant's backlog into every caller's latency, which is the problem this exists to prevent.
func (s *Scheduler) Submit(r *Request) error {
	tenant := r.Command.Tenant

	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return errors.New(errors.CodeRateLimited, "the cell is shutting down")
	}

	q := s.queueFor(tenant)
	if r.Plan != "" {
		if rate := rateForPlan(r.Plan); rate != q.rate {
			q.setRate(rate)
		}
	}
	if len(q.pending) >= s.depth {
		return errors.New(errors.CodeRateLimited,
			"%d commands are already queued for this environment, which is its limit; "+
				"retry after the queue drains", len(q.pending))
	}

	q.pending = append(q.pending, r)
	if !q.queued {
		q.queued = true
		q.credit = q.weight
		s.order = append(s.order, tenant)
	}
	s.cond.Signal()
	return nil
}

// Next returns the next command to process, blocking until there is one. It reports false once the
// scheduler is closed and drained, which is how the engine loop learns to stop.
//
// This is the only place the rotation moves.
func (s *Scheduler) Next() (*Request, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()

	for {
		if r := s.takeLocked(); r != nil {
			return r, true
		}
		if s.closed {
			return nil, false
		}
		s.cond.Wait()
	}
}

// takeLocked picks the next request, or nil if every queue is empty.
//
// One walk of the rotation, and three rules layered on it.
//
// Deficit round robin decides the share: each tenant gets its weight in commands before the turn
// passes on. The rate budget decides precedence: a tenant inside its plan rate is served ahead of
// one that is outside it, and an over-budget tenant is only ever passed over, never stalled.
//
// That second rule has to be work conserving, and it matters in both directions. A tenant alone on
// a quiet cell is harming nobody, so holding it to its plan rate would refuse capacity the customer
// already paid for to settle a fairness question with no second party. Under contention the same
// rule hands the cell to the compliant tenant almost completely, which is what the gate measures.
//
// The third rule caps how many of an over-budget tenant's served requests may sit unreleased at
// once (overBudgetInFlight): the first two rules alone choose ORDER, but pump releases a served
// request to its own appender goroutine and moves on to the next Next() call before that append
// finishes, so an over-budget tenant with nothing else in its way could still fill most of pump's
// release window on its own and turn a compliant neighbour's fsync into a big one. A tenant that is
// over its rate and already at the cap is skipped for this walk; the walk moves on to the next
// tenant, and if nobody else is eligible takeLocked returns nil and Next blocks until a Release or
// a new Submit wakes it. A tenant within its rate is never capped by this rule.
//
// Only a serve moves the cursor. A walk that ends up serving nobody must leave the rotation exactly
// as it found it: an earlier version advanced the cursor while merely looking, and the resulting
// jitter quietly turned a weight of four into a weight of about one and a half.
func (s *Scheduler) takeLocked() *Request {
	now := time.Now()
	for {
		if len(s.order) == 0 {
			return nil
		}
		if s.cursor >= len(s.order) {
			s.cursor = 0
		}

		// Twice around, so a tenant whose quantum ran out on the first look gets a second one with
		// its credit topped up.
		fallback, empty := -1, -1
		n := len(s.order)
		for scanned := 0; scanned < n*2; scanned++ {
			idx := (s.cursor + scanned) % n
			q := s.queues[s.order[idx]]

			if len(q.pending) == 0 {
				// Should not happen: a queue is dropped from the rotation as it empties. Handled
				// rather than asserted, because a stuck rotation is a worse outcome than a slow one.
				empty = idx
				break
			}
			if q.credit <= 0 {
				// This tenant has had its turn. Top it up so the next round can spend it, which is
				// what makes a heavier weight mean more commands per round rather than priority
				// over everyone else.
				q.credit = q.weight
				continue
			}
			if !q.withinRate(now) {
				if q.inFlight >= overBudgetInFlight {
					// Already holding as many unreleased appends as an over-budget tenant is
					// allowed; pass over it for this walk rather than let it own the rest of
					// pump's release window.
					continue
				}
				if fallback < 0 {
					fallback = idx
				}
				continue
			}
			return s.serveLocked(idx, now)
		}

		if empty >= 0 {
			s.cursor = empty
			s.dropLocked(s.queues[s.order[empty]])
			continue
		}
		if fallback >= 0 {
			// Nobody is inside their rate, so the cell would otherwise sit idle with work waiting.
			return s.serveLocked(fallback, now)
		}
		return nil
	}
}

// serveLocked hands out the first request of the tenant at idx and charges it.
func (s *Scheduler) serveLocked(idx int, now time.Time) *Request {
	s.cursor = idx
	q := s.queues[s.order[idx]]
	q.spend(now)
	q.inFlight++

	r := q.pending[0]
	q.pending[0] = nil // do not pin a served request through the backing array
	q.pending = q.pending[1:]
	q.credit--

	if len(q.pending) == 0 {
		// Leave on the way out rather than on the next pass. A cell holds far more idle tenants
		// than busy ones, and a rotation that keeps them costs a walk past every tenant that has
		// ever traded.
		s.dropLocked(q)
	}
	return r
}

// refill brings the allowance up to date. Time only ever adds allowance, so a tenant that has been
// quiet arrives with a full burst.
func (q *tenantQueue) refill(now time.Time) {
	if q.cost == 0 {
		return
	}
	if q.lastFill.IsZero() {
		q.lastFill = now
		q.allowance = q.ceiling
		return
	}
	if elapsed := now.Sub(q.lastFill); elapsed > 0 {
		q.lastFill = now
		q.allowance += elapsed
		if q.allowance > q.ceiling {
			q.allowance = q.ceiling
		}
	}
}

// withinRate reports whether the tenant can pay for one more command out of its plan rate.
func (q *tenantQueue) withinRate(now time.Time) bool {
	if q.cost == 0 {
		return true
	}
	q.refill(now)
	return q.allowance >= q.cost
}

// spend charges one command. It is allowed to go negative, which is what records the debt an
// over-budget tenant runs up when it is served by the fallback pass: it has to earn that back
// before it counts as compliant again.
func (q *tenantQueue) spend(now time.Time) {
	if q.cost == 0 {
		return
	}
	q.refill(now)
	q.allowance -= q.cost
	// Bound the debt. Without this a tenant that ran hot on an empty cell for a minute would be
	// held behind its neighbours for a minute afterwards, which punishes it for using capacity
	// that was going spare.
	if floor := -q.ceiling; q.allowance < floor {
		q.allowance = floor
	}
}

// Release records that a request Next served for tenant has left the appender goroutine, whether
// it was journaled or refused: the pump's defer calls it next to the append semaphore release. It
// frees one of the in-flight slots rule three of takeLocked counts against, and wakes Next in case
// that tenant, or anyone else, was waiting only on this.
func (s *Scheduler) Release(tenant engine.TenantID) {
	s.mu.Lock()
	if q, ok := s.queues[tenant]; ok && q.inFlight > 0 {
		q.inFlight--
	}
	s.mu.Unlock()
	s.cond.Signal()
}

// Depth is how many commands a tenant currently has waiting. Exposed for metrics and for the
// admission checks that will sit beside this.
func (s *Scheduler) Depth(tenant engine.TenantID) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	if q, ok := s.queues[tenant]; ok {
		return len(q.pending)
	}
	return 0
}

// Close stops accepting work and wakes the engine loop. Commands already queued are still served,
// so a drain is graceful.
func (s *Scheduler) Close() {
	s.mu.Lock()
	s.closed = true
	s.mu.Unlock()
	s.cond.Broadcast()
}

// dropLocked takes the tenant at the cursor out of the rotation. The cursor does not advance: the
// tenant that shifted into this position has not had its turn yet.
func (s *Scheduler) dropLocked(q *tenantQueue) {
	s.order = append(s.order[:s.cursor], s.order[s.cursor+1:]...)
	q.queued = false
	// Release the backing array. An empty queue that keeps a burst's worth of slots would make
	// idle tenants cost memory in proportion to their worst minute.
	q.pending = nil
}

func (s *Scheduler) queueFor(tenant engine.TenantID) *tenantQueue {
	q, ok := s.queues[tenant]
	if !ok {
		q = &tenantQueue{weight: WeightBasic}
		q.setRate(s.defaultRate)
		s.queues[tenant] = q
	}
	return q
}

// setRate configures the token bucket from a rate in commands per second. Zero means unmetered.
func (q *tenantQueue) setRate(perSecond int) {
	if perSecond <= 0 {
		q.rate = 0
		q.cost, q.ceiling, q.allowance = 0, 0, 0
		return
	}
	q.rate = perSecond
	q.cost = time.Second / time.Duration(perSecond)
	q.ceiling = q.cost * time.Duration(perSecond) * budgetBurst
	q.allowance = q.ceiling
	q.lastFill = time.Time{}
}
