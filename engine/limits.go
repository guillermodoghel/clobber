package engine

import (
	"sort"

	"github.com/clobberhq/clobber/errors"
)

// Per tenant resource caps, enforced at admission.
//
// The reason these exist is memory, and the reason memory is the concern is that a shared cell is
// one process with one heap. Open orders ARE book memory: 260 bytes each of live heap, measured,
// but the number these caps have to be sized against is what the machine pays, which is about 410
// bytes resident per order at default GOGC. The gap is not slack, it is the collector's working
// room, and a capacity table computed from live heap is optimistic by roughly 1.6x. Accounts are
// 294 bytes, markets about 500. Nothing in the engine reclaims them on a timer, because nothing in
// the engine may read a clock, so the only moment where a tenant's footprint can be bounded is the
// moment it asks to grow.
//
// Verified before this existed: one tenant created 5,000 markets and 5,000 accounts in a loop with
// nothing refusing it.
//
// Where these live is a decision worth stating. They are engine state, changed by a journaled
// command, not gateway configuration. The engine is the only thing that knows its own counts, and
// a rejection has to be part of the log: replaying a journal has to refuse exactly what the
// original run refused, or the replayed state is not the state customers were acked. A gateway
// side pre check is still worth having later, to save journal writes on an obvious refusal, but it
// can only ever be an optimisation over this.
type Limits struct {
	// MaxMarkets is how many markets the tenant may have, in any status. Resolved markets still
	// count: they hold their ledger history until the tenant deletes them, which no endpoint does
	// yet.
	MaxMarkets int
	// MaxAccounts is how many end user accounts the tenant may create.
	MaxAccounts int
	// MaxOpenOrders is how many orders the tenant may have resting across all its markets.
	MaxOpenOrders int
	// MaxOpenOrdersPerMarket bounds one book. A tenant can be inside its total and still have put
	// everything into one market, which is the book an operator has to halt and the one that makes
	// matching slow for everybody on the cell.
	MaxOpenOrdersPerMarket int
}

// Plan ceilings, one per rung of the ladder, each sized from what that plan's box actually holds.
//
// Since 2026-09-06 every paid plan is one environment alone on its own machine, so these caps no
// longer protect a neighbour: they protect the BOX, and they are what the M5.3 circuit breaker is
// built on (gateway/breaker.go halts a market that hits a cap a hundred times in ten seconds; with
// no cap there is no refusal, so there is no breaker). That is why Pro has a ceiling at all rather
// than the empty Limits it carried while it was called Dedicated.
//
// The derivation, so the next session can redo it instead of trusting it. Costs are measured, from
// docs/PERFORMANCE.md section 3 and docs/measurements/2026-09-01-memory-model.md section 1: a
// resting order is 245 B of live heap and 410 B RESIDENT at a million orders, a price level 52 B,
// a funded account 294 B, a market about 500 B, and the finished order window a bounded 2.4 MiB
// per tenant. Resident is about 1.6x live heap at default GOGC, so a table computed from live heap
// alone is optimistic by that much; the numbers below are resident throughout.
//
// The budget each plan's book is allowed is a quarter of what its box can give the cell process.
// The box's own ceiling comes from the deploy, not from steady state: a deploy on a paid box is
// the same box handover of two clobberd processes (memory model section 6b), which needs
//
//	RAM >= 2.3 x RSS + 400 MB of host overhead
//
// so the settled RSS a box can carry is (useful - 400) / 2.3. A quarter of that goes to the book
// and three quarters stay for the process base, the 24 hour idempotency key index (the term that
// grows with RATE, which no cap here can bound, and whose slope is still being measured in
// CLO-126), the snapshot buffer and the restore transient. A book allowed half the budget would
// leave the window nothing at the plan's own published rate cap.
//
//	                     box            useful   RSS ceiling   book budget   book at the caps
//	Basic   t4g.medium     4 GiB     3,831 MiB     1,491 MiB       372 MiB        350 MiB (23%)
//	Pro     im4gn.2xlarge 32 GiB    32,503 MiB    13,957 MiB     3,489 MiB      2,786 MiB (20%)
//
// Basic, at 500,000 orders, 250,000 accounts and 1,000 markets: 195 MiB of orders (500,000 x 410 B),
// 40 MiB of levels at the worst case of one level per order (500,000 x 52 B x 1.6), 112 MiB of
// accounts (250,000 x 294 B x 1.6), 1 MiB of markets and 2.4 MiB of window. Pro, at 4,000,000
// orders, 2,000,000 accounts and 8,000 markets: 1,564 + 317 + 896 + 6 + 2.4 MiB.
//
// Two properties the numbers were chosen against, and either one alone gives a useless cap.
// A ceiling a legitimate tenant reaches is a support ticket: Basic includes 250,000 trades a month
// and its whole book cap is twice that in RESTING orders, and the profiled tenant these caps
// replaced was 10,000 accounts, 20 markets and 5,000 resting. A ceiling the breaker never reaches
// is not a ceiling: at Basic's published 250 orders/s a runaway loop fills one market's 250,000 in
// about 17 minutes and then refuses at 250/s, which is 100 refusals in 0.4 s against a threshold of
// 100 in 10 s, so the market halts; on Pro, 5,000 orders/s fills 2,000,000 in under 7 minutes and
// then trips in 0.02 s. Per market is half the tenant total on both, so a genuinely runaway market
// hits its own cap first and the halt lands on the market that is running away rather than on
// whichever one happened to place the order that exhausted the total.
//
// What these caps do and do not do is worth being precise about, because it is easy to read them as
// a capacity guarantee and they are not one. They bound ONE tenant's blast radius on its own box.
// They are not a promise that the box holds every cap at once alongside a full idempotency window
// at the plan's full rate: the table above is why the book gets a quarter and not the whole budget.
var (
	// LimitsSandbox is the free tier, and the only rung whose caps still protect neighbours:
	// sandbox environments share sandbox-1 with the router, the control plane, the bots and the
	// projection. Small on purpose: it exists to be tried, not to be run on. Unchanged by the
	// 2026-09-06 rename.
	LimitsSandbox = Limits{
		MaxMarkets:             20,
		MaxAccounts:            1_000,
		MaxOpenOrders:          5_000,
		MaxOpenOrdersPerMarket: 2_000,
	}
	// LimitsBasic is one environment alone on a t4g.medium (2 vCPU, 4 GiB, gp3). It is also
	// defaultLimits, so it is what a tenant nobody configured is held to.
	LimitsBasic = Limits{
		MaxMarkets:             1_000,
		MaxAccounts:            250_000,
		MaxOpenOrders:          500_000,
		MaxOpenOrdersPerMarket: 250_000,
	}
	// LimitsPro is one environment alone on an im4gn.2xlarge (8 vCPU, 32 GiB, local NVMe). Eight
	// times Basic's box gets eight times Basic's order ceiling.
	//
	// It used to be Limits{}, which is the OFF value: no cap, therefore no refusal, therefore no
	// circuit breaker on the plan whose box is worth the most. That was defensible while the plan
	// was called Dedicated and meant "an operator watching a gauge", and it stopped being
	// defensible when the price sheet started pointing customers at this object.
	LimitsPro = Limits{
		MaxMarkets:             8_000,
		MaxAccounts:            2_000_000,
		MaxOpenOrders:          4_000_000,
		MaxOpenOrdersPerMarket: 2_000_000,
	}
)

// The preset names the admin API accepts, and the ONE place the old plan vocabulary is mapped to
// the new one. The ladder became Sandbox / Basic / Pro / Enterprise on 2026-09-06; "production"
// and "dedicated" are what every surface said before that, so they stay accepted forever as
// aliases rather than being migrated: a preset arrives in an operator's request or a runbook step,
// and a name that used to work and now 400s is an outage in the middle of an incident.
//
// Enterprise deliberately has no preset. It is priced per contract with market shards for
// unbounded rate and no box named yet, so there is no measurement to size a ceiling from, and a
// number invented here would be the exact failure this card exists to fix.
const (
	PresetSandbox = "sandbox"
	PresetBasic   = "basic"
	PresetPro     = "pro"

	// PresetLegacyBasic and PresetLegacyPro are the pre 2026-09-06 spellings. Accepted, never
	// emitted.
	PresetLegacyBasic = "production"
	PresetLegacyPro   = "dedicated"
)

// PresetNames is the accepted preset vocabulary in the order an error message should list it: the
// three current names first, the two aliases after.
var PresetNames = []string{PresetSandbox, PresetBasic, PresetPro, PresetLegacyBasic, PresetLegacyPro}

// LimitsForPreset resolves a preset name to its caps, accepting both the current names and the
// pre 2026-09-06 aliases. It reports false for anything else, so the caller writes the refusal in
// its own error shape.
func LimitsForPreset(name string) (Limits, bool) {
	switch name {
	case PresetSandbox:
		return LimitsSandbox, true
	case PresetBasic, PresetLegacyBasic:
		return LimitsBasic, true
	case PresetPro, PresetLegacyPro:
		return LimitsPro, true
	}
	return Limits{}, false
}

// Unlimited reports whether a limit is off. Zero means no limit, which is what makes a tenant that
// predates limits safe: its snapshot decodes with the zero value, so a cap arriving later never
// retroactively refuses something that used to work.
//
// No plan is the zero value any more. Pro was until this change, back when it was called Dedicated
// and "the machine is the limit" meant no number at all; it now carries a real ceiling, because a
// plan with no cap has no circuit breaker (see the derivation above). The off value stays, as the
// meaning of an explicit zero from an operator and as the decode default for an old snapshot.
func (l Limits) Unlimited(n int) bool { return n <= 0 }

// check refuses when a count has reached its cap. param names the public API field the caller can
// do something about, per the contract's error shape.
func (l Limits) check(count, cap int, what, param string) error {
	if l.Unlimited(cap) || count < cap {
		return nil
	}
	return errors.New(errors.CodeLimitExceeded,
		"this environment is at its limit of %d %s", cap, what).WithParam(param)
}

// SetLimits changes a tenant's caps. It is a command rather than configuration so that the limits
// in force at any point in the log are recoverable by replay: a plan upgrade has a position in the
// stream, and a command that was refused under the old limits stays refused when the log is
// replayed.
//
// Lowering a limit below what the tenant already holds is allowed and does not destroy anything.
// Existing markets, accounts and orders stay; the tenant simply cannot add more until it is back
// under the cap. The alternative, cancelling a customer's resting orders because someone edited a
// plan, is not a thing an exchange should do on its own.
type SetLimits struct {
	Limits Limits
}

func (SetLimits) Kind() CommandKind { return CmdSetLimits }
func (SetLimits) sealedCommand()    {}

// LimitsFor returns a tenant's caps.
func (s *State) LimitsFor(t TenantID) Limits {
	if ts, ok := s.tenants[t]; ok {
		return ts.limits
	}
	return defaultLimits
}

// TenantIDs lists every tenant this state holds, sorted. A read for the admin surface's
// enumeration (reconciliation needs to see what a cell actually holds); it exists because the
// alternative, an operator running strings over the journal, already happened once.
func (s *State) TenantIDs() []TenantID {
	out := make([]TenantID, 0, len(s.tenants))
	for id := range s.tenants {
		out = append(out, id)
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out
}

// defaultLimits is what a tenant gets before anything sets otherwise. Basic, because it is the
// smallest paid box: defaulting a cell to unlimited would mean every tenant is unprotected until
// somebody remembers to configure it, and the failure would be silent until the box fell over.
// Nothing in provisioning issues a SetLimits today, so this is not a fallback for the forgotten
// case, it is what almost every tenant actually runs on, which is why it has to be a plan's real
// ceiling and not a shared tier's leftovers.
//
// Why moving it is safe, since engine/limits.go promises that a tenant is never retroactively
// broken by a cap.
//
// It is read at tenant CREATION (State.tenant) and the value is copied into tenantState.limits,
// which is written to and read from the snapshot. So a tenant that already exists keeps the caps
// it was created with across this deploy: no live tenant's admission behaviour changes, and the
// promise is untouched for every tenant on every box today.
//
// For tenants created from here on, every cap is strictly LARGER than the value it replaces
// (200 -> 1,000 markets, 100,000 -> 250,000 accounts, 50,000 -> 500,000 orders, 25,000 -> 250,000
// per market). Raising a cap cannot refuse anything that used to be accepted, which is the
// direction the promise is about; defaultLimitsNeverShrink in the tests pins that so a later
// session cannot quietly reverse it.
//
// The one place a binary's value crosses into replayed state is a replay FROM GENESIS of a log
// written before this change: a tenant created in that log is recreated with the new, larger
// caps. That changes replayed state only if the original run actually refused a command on a
// limit, and it would surface as a state hash mismatch in difftest rather than silently. It is
// also why this variable exists at all rather than the caps being read per command: the value
// lands in journaled state once, at creation, so the log stays the thing that decides.
var defaultLimits = LimitsBasic

func (s *State) applySetLimits(cmd Command, body SetLimits) ([]Event, error) {
	for _, n := range []int{body.Limits.MaxMarkets, body.Limits.MaxAccounts,
		body.Limits.MaxOpenOrders, body.Limits.MaxOpenOrdersPerMarket} {
		if n < 0 {
			return nil, errors.New(errors.CodeInvalidRequest,
				"a limit cannot be negative; use zero for no limit").WithParam("limits")
		}
	}

	ts := s.tenant(cmd.Tenant)
	ts.limits = body.Limits
	return []Event{s.event(cmd, ts, LimitsChanged{Limits: body.Limits})}, nil
}

// OpenOrderCount is how many orders the tenant has resting across every market. Maintained
// incrementally because it is read on the order path, and checked against a full recount by the
// invariant checker in debug builds.
func (s *State) OpenOrderCount(t TenantID) int {
	if ts, ok := s.tenants[t]; ok {
		return ts.openOrders
	}
	return 0
}
