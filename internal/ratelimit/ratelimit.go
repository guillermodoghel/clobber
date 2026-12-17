// Package ratelimit is the token bucket the contract's Rate limits section documents: continuous
// refill, Clobber-RateLimit-Limit / -Remaining / -Reset on every response, and a 429 with
// rate_limited plus Retry-After when a bucket is empty.
//
// It meters THREE SCOPES, not one. Until 2026-09-02 there was one bucket per API key hash, which
// meant a tenant could raise the ceiling it had paid for by minting a second key: the contract
// sells a per-environment allowance and the code enforced a per-credential one. A key bucket is
// still useful (it bounds one leaked credential), but it cannot be the thing that meters the
// plan. So a request now charges its key, its account and its tenant in one pass, and the tenant
// bucket is the one that means what the price list says.
//
// It also meters TWO CLASSES, since 2026-09-02: the contract's table gives the order path (place,
// cancel, batch, cancel_all) a wider budget than every other request, "deliberately given the most
// room". Classify names the exact split; every scope above holds one bucket per class, so an order
// flood and a read flood never share a ceiling.
//
// And since 2026-09-05 (CLO-180) the tenant scope is charged at the PLAN's rate: the routing table
// names each tenant's plan (controlplane/routing, CLO-177), the router passes it on Identity.Plan,
// and a Limiter built with NewWithPlans holds one tenant-scope rate per plan (ContractPlanRates is
// the contract's table) over the flag-built rates, which stay as the key scope everywhere and as
// every scope for a tenant whose plan is unknown.
//
// It is shared between gateway (the cell's public listener, still limiting for the Dedicated
// direct path) and router (docs/MILESTONES.md M5.2: "edge rate limiting... moves here", W7-C3)
// so the two produce byte-identical headers and 429 bodies for the same bucket state. Neither
// caller's other limiter is this: the per-tenant ingress queueing in gateway's fairness.go
// decides whose journaled command the engine serves next, this refuses excess requests before
// they cost anything. Classification has the same requirement: the router sees a raw URL, not a
// parsed chi route, so Classify is the one function both callers classify a request with, rather
// than a chi middleware on one side and a string compare on the other.
package ratelimit

import (
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

// DefaultRatePerSecond and DefaultRateBurst are the edge rate both gateway and router fall back
// to absent an explicit configuration, for the "other" class: 100 sustained requests per second
// with a burst of 200. A placeholder founder call; since CLO-180 it is the per-KEY rate on every
// plan and the fallback for a tenant whose plan the routing table does not name, while the tenant
// scope of a named plan is charged the contract's table below (20 to 1000 other REST requests per
// second depending on plan, which brackets this).
const (
	DefaultRatePerSecond = 100
	DefaultRateBurst     = 200
)

// DefaultOrdersRatePerSecond and DefaultOrdersRateBurst are the edge rate for the "orders" class
// absent explicit configuration: wider than the "other" default, mirroring the contract table
// giving the order path more room on every plan row (50 vs 20 sandbox, 250 vs 100 basic, 5,000
// vs 1,000 pro). They follow the basic row. Also a placeholder pending the control plane's
// per-plan rates.
const (
	DefaultOrdersRatePerSecond = 250
	DefaultOrdersRateBurst     = 500
)

// Unmetered is the per-second value that switches a bucket off: 0 is how this package (and
// gateway/fairness.go's RateUnmetered) spells "no ceiling". A disabled scope never refuses and
// never appears as binding. No row of the contract's table uses it since 2026-09-06: the plan is
// the box, and every box has a ceiling that is measured.
const Unmetered = 0

// The contract's per-plan table (docs/api-contract.md, "Rate limits"), sustained requests per
// second for the tenant scope, by plan and class. These are the numbers the price list sells,
// so they are constants here rather than flags: a flag is an operator's placeholder, and the
// placeholders above stay as the fallback for a tenant whose plan the routing table does not
// name. WS connection caps from the same table are a different mechanism (feed/), not here.
//
// The cap is what the plan's box holds with snapshots, shipping and deploys running, never the
// box's ceiling: Basic is a t4g.medium measured deploy-safe at 333 req/s
// (docs/measurements/2026-09-06-deploy-safe-sandbox.md); Pro is an im4gn NVMe box at a quarter of
// its 19,895 req/s lower bound (2026-08-27), provisional until CLO-161 measures it under deploys
// and raises it.
const (
	SandboxOrdersPerSecond = 50
	SandboxOtherPerSecond  = 20
	BasicOrdersPerSecond   = 250
	BasicOtherPerSecond    = 100
	ProOrdersPerSecond     = 5000
	ProOtherPerSecond      = 1000
)

// PlanBurstSeconds is how deep a plan bucket is, in seconds of its sustained rate: two, the
// convention the Default* pairs above already use (100/200, 250/500). The sandbox other bucket
// is therefore 40 deep, and that 40 is what Clobber-RateLimit-Limit reads on a sandbox tenant.
const PlanBurstSeconds = 2

// The plan names a routing table carries on a tenant entry (controlplane/routing, PlanFor). This
// package does not import that one (it is a leaf both gateway and router share), so the strings
// are spelled here too; the router passes routing.Table.TenantPlan's value straight through.
//
// PlanLegacyBasic and PlanLegacyPro are the pre 2026-09-06 spellings, and ContractPlanRates gives
// them the same rates as the names that replaced them. That is not decoration: the plan reaching
// Take comes from a routing table, a live one still says "production" and "dedicated", and a plan
// a Limiter has no rates for silently falls back to the operator's flags. A tenant whose ceiling
// quietly drops to a placeholder because a word changed is the exact deploy-day failure this
// rename has to avoid.
const (
	PlanSandbox = "sandbox"
	PlanBasic   = "basic"
	PlanPro     = "pro"

	PlanLegacyBasic = "production"
	PlanLegacyPro   = "dedicated"
)

// PlanRate is one plan bucket from its sustained rate: PlanBurstSeconds deep. Unmetered gives a
// disabled Rate.
func PlanRate(perSecond int) Rate {
	return Rate{PerSecond: perSecond, Burst: perSecond * PlanBurstSeconds}
}

// ContractPlanRates is the contract's table as the PlanRates a Limiter takes: for each plan, the
// TENANT scope's rate per class. Only the Tenant field of each ClassRates is read when a plan is
// applied (see NewWithPlans): the key scope stays on the fallback, so a runaway key is contained
// at the operator's number whatever plan it belongs to, and the account scope stays off until
// CLO-78 decides what one end user may take of its environment's allowance.
func ContractPlanRates() map[string]ClassRates {
	tenant := func(orders, other int) ClassRates {
		return ClassRates{
			Orders: Rates{Tenant: PlanRate(orders)},
			Other:  Rates{Tenant: PlanRate(other)},
		}
	}
	basic := tenant(BasicOrdersPerSecond, BasicOtherPerSecond)
	pro := tenant(ProOrdersPerSecond, ProOtherPerSecond)
	return map[string]ClassRates{
		PlanSandbox: tenant(SandboxOrdersPerSecond, SandboxOtherPerSecond),
		PlanBasic:   basic,
		PlanPro:     pro,
		// The pre 2026-09-06 names, keyed to the same rates. See the constants above.
		PlanLegacyBasic: basic,
		PlanLegacyPro:   pro,
	}
}

// Inherit is the flag value that means "the same as the key scope". It exists so that
// -rate-limit-tenant can default to whatever -rate-limit was set to, which flag defaults cannot
// express because they are fixed before parsing. It is what keeps a single-key tenant behaving
// exactly as it did before the tenant bucket existed.
const Inherit = -1

// SameKeyAndTenant is one rate on the key AND the tenant bucket, account off, applied identically
// to both classes. It is what gateway.WithRateLimit means, and it is what a caller wants when it
// has a single number: for a tenant with one key the two buckets drain together and the behaviour
// is identical to the per-key limiter this replaced, while a tenant with two keys is capped at the
// number it bought instead of twice it. Giving the order class the same rate as the other class
// here is deliberate: this shorthand is for callers that have not named per-plan numbers, and
// treating every path alike is a safer default than inventing a ratio nobody asked for.
//
// It exists as one function because gateway and router must configure identically or their 429s
// stop matching, and a byte-identical 429 from either is the reason they share this package.
func SameKeyAndTenant(perSecond, burst int) ClassRates {
	r := Rates{
		Key:    Rate{PerSecond: perSecond, Burst: burst},
		Tenant: Rate{PerSecond: perSecond, Burst: burst},
	}
	return ClassRates{Orders: r, Other: r}
}

// ScopeRatesFromFlags resolves the six edge rate flags both binaries carry for ONE class. It lives
// here rather than in each main so the two cannot drift: the whole reason gateway and router share
// this package is that a caller must see the same 429 whichever of them refused it, and that is
// only true if they also configure the buckets the same way.
//
// The account scope is off unless asked for, deliberately: turning it on is a product call about
// what one end user may take of its environment's allowance, and it has its own card.
func ScopeRatesFromFlags(keyPerSecond, keyBurst, tenantPerSecond, tenantBurst, accountPerSecond, accountBurst int) Rates {
	if tenantPerSecond == Inherit {
		tenantPerSecond = keyPerSecond
	}
	if tenantBurst == Inherit {
		tenantBurst = keyBurst
	}
	if accountBurst == Inherit {
		accountBurst = keyBurst
	}
	return Rates{
		Key:     Rate{PerSecond: keyPerSecond, Burst: keyBurst},
		Tenant:  Rate{PerSecond: tenantPerSecond, Burst: tenantBurst},
		Account: Rate{PerSecond: accountPerSecond, Burst: accountBurst},
	}
}

// RatesFromFlags pairs the two classes' already-resolved Rates (each built by ScopeRatesFromFlags)
// into the ClassRates New wants. It lives here, not in each main, for the same reason
// ScopeRatesFromFlags does: gateway and router must build the pair the same way or their 429s stop
// matching.
func RatesFromFlags(orders, other Rates) ClassRates {
	return ClassRates{Orders: orders, Other: other}
}

// Class is which of the contract table's two request columns a request draws its budget from.
//
// ClassOrders is exactly: placing an order (POST /v1/orders), cancelling one
// (DELETE /v1/orders/{id}), submitting a batch (POST /v1/orders/batch), and cancelling every open
// order (POST /v1/orders/cancel_all). This is the write path a trader hammers, "deliberately given
// the most room" per the contract's Rate limits section.
//
// ClassOther is everything else, including reads of orders and fills (GET /v1/orders,
// GET /v1/orders/{id}, GET /v1/fills, and every other documented endpoint).
type Class uint8

const (
	ClassOther Class = iota
	ClassOrders
)

func (c Class) String() string {
	switch c {
	case ClassOther:
		return "other"
	case ClassOrders:
		return "orders"
	}
	return "unknown"
}

// Classify reports which class a request belongs to, from its method and path alone, with no
// dependency on a parsed route: gateway sees a chi route, router sees a raw URL, and the two must
// agree exactly on every request or they produce different headers for the same bucket state,
// which is the property this package exists to protect. See the Class doc comment for the exact
// set that counts as ClassOrders; path is expected with or without a leading "/v1".
func Classify(method, path string) Class {
	path = strings.TrimPrefix(path, "/v1")
	if path != "/orders" && !strings.HasPrefix(path, "/orders/") {
		return ClassOther
	}
	rest := strings.TrimPrefix(path, "/orders")
	switch {
	case rest == "" && method == http.MethodPost:
		return ClassOrders // place an order
	case rest == "/cancel_all" && method == http.MethodPost:
		return ClassOrders
	case rest == "/batch" && method == http.MethodPost:
		return ClassOrders
	case method == http.MethodDelete:
		return ClassOrders // cancel one order by id
	default:
		return ClassOther // GET /orders, GET /orders/{id}: reads, not the write path
	}
}

// Scope is which bucket a decision is about. The order is deliberate and load bearing: it is
// widest last, and ties between equally short buckets resolve to the widest, because "the
// environment is at its ceiling" is a more useful thing to tell a customer than "this key is",
// when both are true.
type Scope uint8

const (
	ScopeKey Scope = iota
	ScopeAccount
	ScopeTenant
)

func (s Scope) String() string {
	switch s {
	case ScopeKey:
		return "key"
	case ScopeAccount:
		return "account"
	case ScopeTenant:
		return "tenant"
	}
	return "unknown"
}

// Rate is one bucket's configuration. PerSecond <= 0 disables that scope ENTIRELY, which is not
// the same as a capacity of zero: a disabled scope never refuses and never appears as the
// binding one. That is the convention New already used for the Dedicated unmetered row.
type Rate struct{ PerSecond, Burst int }

// Rates is the three scopes for ONE class. Any subset may be disabled; all three disabled means no
// limiting for that class.
type Rates struct{ Key, Account, Tenant Rate }

// ClassRates is both classes' Rates. Any subset of either class's scopes may be disabled; every
// scope of both classes disabled means no limiting at all (New returns nil).
type ClassRates struct{ Orders, Other Rates }

// Identity is what one request charges. Key and Tenant are present on any authenticated request.
// Account is empty when the request named none, and an empty Account charges no account bucket.
//
// Plan is the tenant's plan as the routing table names it (PlanSandbox, PlanBasic, PlanPro, or
// the legacy spellings above), and it selects which tenant-scope rate the request is charged at when the
// Limiter carries per-plan rates (NewWithPlans). Empty, or a plan the Limiter has no rates for,
// charges the fallback rates New was built with: the gateway's own limiter, which knows no plan,
// behaves exactly as before the field existed.
//
// A Tenant the Limiter holds an OVERRIDE for (WithTenantRates) is charged that instead, and Plan
// is not read for it. No field is added here for that: the override travels on the Limiter, not
// on the request, so the hot path stays one map lookup on a string it already carries.
type Identity struct {
	Key     [32]byte
	Tenant  string
	Account string
	Plan    string
}

// Decision is one Take, described from the binding bucket: the scope with the least left, which
// is the one a client has to respect and therefore the one the headers should describe.
type Decision struct {
	OK         bool
	Binding    Scope
	Limit      int
	Remaining  int
	ResetAfter time.Duration
	RetryAfter time.Duration
}

// Limiter holds one token bucket per (class, scope, subject). One mutex over the whole thing: the
// critical section is a few integer operations over at most three buckets, far cheaper than
// contending goroutines would notice at the request rates a single cell or router serves, and no
// goroutine runs per bucket.
type Limiter struct {
	mu sync.Mutex
	// classes is the fallback: the rates New was given (the operator's flags), per class. It is
	// every scope of a request whose plan is unknown, and the key and account scopes of every
	// request whatever its plan.
	classes [2]*classLimiter
	// plans is the per-plan tenant scope, by plan name (NewWithPlans, WithPlans). A plan present
	// here replaces the fallback's tenant scope for requests carrying that plan, including
	// replacing it with nothing when the plan's rate is Unmetered. Nil when no plans were given.
	plans map[string]*planLimiter
	// overrides is the per-TENANT ceiling (WithTenantRates), by tenant id, and it wins over
	// plans for the tenant scope: a tenant the routing table gives a ceiling of its own is
	// metered at that one whatever its plan says. Nil when no overrides were given, which is
	// every tenant nobody wrote an exception for.
	overrides map[string]*planLimiter

	// writes counts charged passes since the last eviction sweep. See sweep.
	writes int
}

// classLimiter is one class's three scopes, or nil when every scope of that class is disabled.
type classLimiter struct {
	scopes [3]*scopeLimiter
}

// planLimiter is one plan's tenant scope per class; an entry is nil where the plan is unmetered
// for that class (the Dedicated orders row).
type planLimiter struct {
	tenant [2]*scopeLimiter
}

// metered reports whether the plan meters anything at all.
func (p *planLimiter) metered() bool {
	return p.tenant[ClassOrders] != nil || p.tenant[ClassOther] != nil
}

// scopeLimiter is one (class, scope)'s configuration and its buckets.
//
// cost is what one request draws, ceiling what a full bucket holds. Token arithmetic in units of
// time, integers throughout, same shape as the fairness budget: floats near money or metering are
// banned even where determinism does not demand it (CLAUDE.md).
type scopeLimiter struct {
	cost    time.Duration
	ceiling time.Duration
	burst   int
	buckets map[string]*bucket
}

type bucket struct {
	allowance time.Duration
	last      time.Time
}

// sweepEvery is how many charged passes go by between eviction sweeps. A sweep walks every map,
// so doing it on every request would put an O(buckets) walk on the hot path, which is a worse
// problem than the one eviction solves. Amortised over this many requests it is free, and the
// only cost of the delay is buckets that could have been dropped sooner sitting in a map.
const sweepEvery = 1024

func newScope(r Rate) *scopeLimiter {
	if r.PerSecond <= 0 {
		return nil
	}
	if r.Burst < 1 {
		r.Burst = 1
	}
	cost := time.Second / time.Duration(r.PerSecond)
	return &scopeLimiter{
		cost:    cost,
		ceiling: cost * time.Duration(r.Burst),
		burst:   r.Burst,
		buckets: make(map[string]*bucket),
	}
}

// newClass builds one class's scopes, or nil when every one of them is disabled.
func newClass(r Rates) *classLimiter {
	cl := &classLimiter{}
	cl.scopes[ScopeKey] = newScope(r.Key)
	cl.scopes[ScopeAccount] = newScope(r.Account)
	cl.scopes[ScopeTenant] = newScope(r.Tenant)
	if cl.scopes[ScopeKey] == nil && cl.scopes[ScopeAccount] == nil && cl.scopes[ScopeTenant] == nil {
		return nil
	}
	return cl
}

// New builds a limiter, or nil when every scope of every class is disabled, which disables edge
// limiting entirely (the Dedicated "unmetered" row still metered the other class, so this is only
// nil when nothing at all is configured). It carries no per-plan rates: every request is charged
// r, whatever Identity.Plan says. This is what the gateway's own limiter is.
func New(r ClassRates) *Limiter {
	return NewWithPlans(r, nil)
}

// NewWithPlans is New with a tenant-scope rate per plan on top of the fallback: a request whose
// Identity.Plan names a key of plans has its TENANT scope charged at that plan's rate (per class,
// from the plan's Orders.Tenant and Other.Tenant; the Key and Account fields of a plan entry are
// not read), while its key and account scopes stay on fallback. A request whose plan is empty or
// not in plans is charged fallback in every scope. An Unmetered plan rate is a tenant scope
// switched off for that plan and class, not a fallback to the flags: the Dedicated orders row
// means "no tenant ceiling", and the key scope is what still contains a runaway key there.
//
// The result is nil only when nothing at all is metered: fallback fully off and no plan metering
// any class. The plan names are the routing table's, see ContractPlanRates.
func NewWithPlans(fallback ClassRates, plans map[string]ClassRates) *Limiter {
	l := &Limiter{}
	l.classes[ClassOrders] = newClass(fallback.Orders)
	l.classes[ClassOther] = newClass(fallback.Other)
	l.plans = newPlans(plans)
	if l.classes[ClassOrders] == nil && l.classes[ClassOther] == nil && !anyPlanMetered(l.plans) {
		return nil
	}
	return l
}

// WithPlans installs plans on an existing limiter, replacing any it held, and returns it, so a
// caller handed a limiter it did not build (router/assembly.go receives cmd/clobber-router's)
// can put the contract's table on it in one line. Nil in, nil out: a limiter that was nil because
// the fallback was fully off stays off, since the operator asked for no edge limiting at all.
// Buckets already open under the old plans are dropped with them; a full bucket is what the next
// request rebuilds, so nothing a client could observe changes except the ceiling it asked for.
func (l *Limiter) WithPlans(plans map[string]ClassRates) *Limiter {
	if l == nil {
		return nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.plans = newPlans(plans)
	return l
}

// WithTenantRates installs per-tenant ceilings on an existing limiter, replacing any it held,
// and returns it. An entry's Orders.Tenant and Other.Tenant are read, exactly as a plan entry's
// are; the Key and Account scopes are untouched, so a runaway key stays contained at the
// operator's number whatever exception its tenant carries.
//
// Nil in, nil out, the same as WithPlans and for the same reason: a limiter that is nil because
// the operator turned edge limiting off entirely stays off, and an exception is not a way to
// turn it back on.
//
// CALL IT ONLY WHEN THE RATES CHANGED. Installing drops the buckets open under the old
// overrides, and a dropped bucket comes back full; a caller that reinstalled on every routing
// table publish would hand a tenant a fresh allowance on someone else's key mint. See
// router/assembly.go, which compares before it calls.
func (l *Limiter) WithTenantRates(rates map[string]ClassRates) *Limiter {
	if l == nil {
		return nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.overrides = newPlans(rates)
	return l
}

func newPlans(plans map[string]ClassRates) map[string]*planLimiter {
	if len(plans) == 0 {
		return nil
	}
	out := make(map[string]*planLimiter, len(plans))
	for name, r := range plans {
		p := &planLimiter{}
		p.tenant[ClassOrders] = newScope(r.Orders.Tenant)
		p.tenant[ClassOther] = newScope(r.Other.Tenant)
		out[name] = p
	}
	return out
}

func anyPlanMetered(plans map[string]*planLimiter) bool {
	for _, p := range plans {
		if p.metered() {
			return true
		}
	}
	return false
}

// scopesFor is the three scope limiters one request is charged against: the fallback class's,
// with the tenant scope replaced by the tenant's own ceiling when it has one, and otherwise by
// the plan's when the request names a plan the limiter knows. Any entry may be nil (disabled).
// Caller holds the mutex.
//
// The tenant override is tested FIRST and returns immediately: an exception written for one
// tenant is the most specific thing anyone said about it, so a plan must not be able to shadow
// it, and a tenant whose override switches a class off (Unmetered) must not fall through to its
// plan's ceiling, which is what a merge instead of a replace would do.
func (l *Limiter) scopesFor(class Class, plan, tenant string) [3]*scopeLimiter {
	var scopes [3]*scopeLimiter
	if cl := l.classes[class]; cl != nil {
		scopes = cl.scopes
	}
	if tenant != "" {
		if o, ok := l.overrides[tenant]; ok {
			scopes[ScopeTenant] = o.tenant[class]
			return scopes
		}
	}
	if plan != "" {
		if p, ok := l.plans[plan]; ok {
			scopes[ScopeTenant] = p.tenant[class]
		}
	}
	return scopes
}

// subject is what identifies a bucket within a scope. The account subject carries the tenant,
// because an account id is only unique inside its tenant: without the prefix two tenants that
// both call an account "acc_1" would share a bucket, which is the cross-tenant collision
// CLAUDE.md's "tenant_id is the first field of every key" exists to prevent.
func (id Identity) subject(s Scope) (string, bool) {
	switch s {
	case ScopeKey:
		return string(id.Key[:]), true
	case ScopeAccount:
		if id.Account == "" {
			return "", false
		}
		return id.Tenant + "\x00" + id.Account, true
	case ScopeTenant:
		return id.Tenant, true
	}
	return "", false
}

// Take charges one request of the given class to every applicable bucket if they can ALL afford
// one, and reports what the headers need either way. A class whose scopes are all disabled never
// refuses and reports Decision{OK: true}, exactly like a fully disabled Limiter did before classes
// existed.
//
// Nothing is charged unless everything can pay. The obvious implementation charges as it goes,
// so a request the tenant bucket refuses has already spent a token from the key bucket, and a
// client parked at one ceiling quietly drains buckets it never got to use. Refill all, test all,
// then charge all.
func (l *Limiter) Take(id Identity, class Class, now time.Time) Decision {
	l.mu.Lock()
	defer l.mu.Unlock()

	scopes := l.scopesFor(class, id.Plan, id.Tenant)

	type live struct {
		scope Scope
		sl    *scopeLimiter
		b     *bucket
	}
	var active [3]live
	n := 0

	for s := Scope(0); s < 3; s++ {
		sl := scopes[s]
		if sl == nil {
			continue
		}
		subj, ok := id.subject(s)
		if !ok {
			continue
		}
		b, exists := sl.buckets[subj]
		if !exists {
			b = &bucket{allowance: sl.ceiling, last: now}
			sl.buckets[subj] = b
		} else if elapsed := now.Sub(b.last); elapsed > 0 {
			b.allowance += elapsed
			if b.allowance > sl.ceiling {
				b.allowance = sl.ceiling
			}
			b.last = now
		}
		active[n] = live{scope: s, sl: sl, b: b}
		n++
	}

	if n == 0 {
		// Every applicable scope is disabled: nothing to meter, nothing to report.
		return Decision{OK: true}
	}

	affordable := true
	for i := 0; i < n; i++ {
		if active[i].b.allowance < active[i].sl.cost {
			affordable = false
			break
		}
	}

	// The binding bucket. On a refusal it is a bucket that could not pay; on success it is the
	// one with the least left. Either way ties go to the widest scope, which the loop gets for
	// free by scanning in Scope order and taking >= on the later, wider entries.
	binding := -1
	for i := 0; i < n; i++ {
		a := active[i]
		if !affordable && a.b.allowance >= a.sl.cost {
			continue // it could pay; it is not what refused the request
		}
		if binding < 0 {
			binding = i
			continue
		}
		// Compare in requests, not in duration: two scopes with different costs are only
		// comparable once expressed in what a client actually has left.
		if a.b.allowance/a.sl.cost <= active[binding].b.allowance/active[binding].sl.cost {
			binding = i
		}
	}

	if affordable {
		for i := 0; i < n; i++ {
			active[i].b.allowance -= active[i].sl.cost
		}
		l.writes++
		if l.writes >= sweepEvery {
			l.sweep(now)
			l.writes = 0
		}
	}

	bd := active[binding]
	d := Decision{
		OK:         affordable,
		Binding:    bd.scope,
		Limit:      bd.sl.burst,
		Remaining:  int(bd.b.allowance / bd.sl.cost),
		ResetAfter: bd.sl.ceiling - bd.b.allowance,
	}
	if !affordable {
		d.RetryAfter = bd.sl.cost - bd.b.allowance
	}
	return d
}

// sweep drops buckets that have gone idle long enough to have refilled from empty. A bucket at
// full allowance is indistinguishable from one that does not exist, so dropping it changes no
// answer and the next request rebuilds it full.
//
// It exists because of the account scope. Keys are few and a map of them was survivable; accounts
// are the tenant's end users, so a bucket per account is an unbounded map on the hot path.
// Caller holds the mutex.
func (l *Limiter) sweep(now time.Time) {
	for _, cl := range l.classes {
		if cl == nil {
			continue
		}
		for _, sl := range cl.scopes {
			sl.sweep(now)
		}
	}
	for _, p := range l.plans {
		for _, sl := range p.tenant {
			sl.sweep(now)
		}
	}
}

// sweep is Limiter.sweep for one scope; a nil (disabled) scope has nothing to drop.
func (sl *scopeLimiter) sweep(now time.Time) {
	if sl == nil {
		return
	}
	for subj, b := range sl.buckets {
		if now.Sub(b.last) >= sl.ceiling {
			delete(sl.buckets, subj)
		}
	}
}

// CeilSeconds rounds a duration up to whole seconds, never below zero.
func CeilSeconds(d time.Duration) int64 {
	if d <= 0 {
		return 0
	}
	return int64((d + time.Second - 1) / time.Second)
}

// The documented header names, per the contract's Rate limits section, plus the scope header this
// package added when one bucket became three: without it a client that hits a ceiling cannot tell
// whether to slow down, spread load across accounts, or buy a bigger plan. There is no separate
// header for class: a client already knows which endpoint it called, and the Limit/Remaining/Reset
// values themselves are the class's own bucket, per Take.
const (
	HeaderLimit      = "Clobber-RateLimit-Limit"
	HeaderRemaining  = "Clobber-RateLimit-Remaining"
	HeaderReset      = "Clobber-RateLimit-Reset"
	HeaderRetryAfter = "Retry-After"
	HeaderScope      = "Clobber-RateLimit-Scope"
)

// Message is the exact text carried in the rate_limited error body, shared verbatim between
// gateway and router so a caller sees a byte-identical 429 regardless of which one refused.
//
// It is deliberately NEUTRAL about which allowance was exceeded, rather than scope aware. It used
// to say "This API key has used its request allowance", which is now wrong more often than right:
// the binding scope varies per request, and a message that names the wrong one sends a client to
// mint another key, which is exactly the behaviour the tenant bucket exists to stop paying for.
// Clobber-RateLimit-Scope carries the detail, one value, machine readable.
const Message = "This request exceeded a rate limit; Clobber-RateLimit-Scope names which allowance, and Retry-After says when to try again. Add jitter."

// Check charges one request of the given class and stamps the documented headers on w either way.
// It reports whether the request is allowed and, when it is not, the whole-second Retry-After
// value already written to the header (at least 1, as the contract's "in seconds" requires).
// Callers that refuse still need to write the rate_limited error body themselves, in whatever
// envelope shape they use; Message is the text to put in it.
func (l *Limiter) Check(w http.ResponseWriter, id Identity, class Class, now time.Time) (allowed bool, retryAfterSeconds int64) {
	d := l.Take(id, class, now)
	h := w.Header()
	h.Set(HeaderLimit, strconv.Itoa(d.Limit))
	h.Set(HeaderRemaining, strconv.Itoa(d.Remaining))
	h.Set(HeaderReset, strconv.FormatInt(CeilSeconds(d.ResetAfter), 10))
	h.Set(HeaderScope, d.Binding.String())
	if !d.OK {
		retry := CeilSeconds(d.RetryAfter)
		if retry < 1 {
			retry = 1
		}
		h.Set(HeaderRetryAfter, strconv.FormatInt(retry, 10))
		return false, retry
	}
	return true, 0
}
