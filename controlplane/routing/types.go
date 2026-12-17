package routing

import "github.com/clobberhq/clobber/engine"

// CellID identifies one cell (one clobberd process pinned to one region, per the single-home
// rule): the unit a tenant is placed on and a router sends requests to.
type CellID string

// CellKind is a cell's tenancy model: shared cells hold many tenants behind the fair scheduler,
// dedicated cells hold exactly one.
//
// This vocabulary is deliberately NOT renamed by the 2026-09-06 plan rename. "dedicated" here says
// how many tenants a cell holds, not which plan the tenant bought: a Pro environment sits on a
// dedicated cell, and so does a Basic one, since every paid plan is now one environment alone on
// its own box. Renaming it to match a plan would make the field mean something it does not, and it
// is also the one string of this family that IS persisted, in the control plane's cells table and
// in the registration API's accepted values (controlplane/cells.go), so a rename here would buy a
// store migration for a word that is still exactly right.
type CellKind string

const (
	CellShared    CellKind = "shared"
	CellDedicated CellKind = "dedicated"
)

// Cell is one entry in a Table's cell list: everything a router needs to reach it.
type Cell struct {
	ID CellID
	// Region is the cell's pinned region, informational to the router (placement, not routing:
	// a router does not choose a region, it follows Table.Tenants).
	Region string
	Kind   CellKind
	// APIURL is the cell's public REST/admin listener.
	APIURL string
	// RouterURL is the cell's second, mTLS-only listener a router dials (P5: -router-listen).
	RouterURL string
	// FeedURL is the cell's WS feed listener.
	FeedURL string
}

// Migration records a tenant in flight from one cell to another. While Migrating holds an entry
// for a tenant, a router should treat both From and To as candidates per the live-migration
// protocol; this package only carries the fact, it does not implement the protocol.
type Migration struct {
	From CellID
	// To is empty while the move is announced but the target is not yet serving the tenant
	// (the control plane publishes that shape before halting the source, CLO-71): a router holds
	// the tenant's requests on it, or, without the hold, answers cell_unavailable.
	To CellID
	// StartedAt is a timestamp string (RFC 3339), set by the control plane. Not read by the
	// engine, so it travels as a string rather than a scaled integer the engine would own.
	StartedAt string
	// HoldDeadlineMs bounds how long a router holds this tenant's REST while the move is in
	// flight (router/flip.go, MigrationHold), in milliseconds. Zero means the router's own
	// default. The control plane sets it per migration from the request that created it
	// (hold_deadline_ms on POST /cp/v1/migrations) and carries it from the announce through the
	// drain publish, so a deploy moving a large tenant can ask for a hold sized to its state
	// move rather than to the 23 ms halt the default was measured against.
	HoldDeadlineMs int `json:"hold_deadline_ms,omitempty"`
}

// Table is the complete routing state the control plane publishes and every router holds. It is
// the whole answer to "where does this request go and is this key real": the cell list, which
// cell each tenant lives on, the key index (a key's sha256 hash to its tenant, so a router never
// needs a key's plaintext or the tenant's secret), the publishable key index (for browser-facing
// reads), and which tenants are mid-migration.
//
// A Table is a value: nothing in it does IO, and copying it copies the routing state at that
// instant. See Sign, Verify, Diff and IsStale for what a router and the control plane do with one.
type Table struct {
	// Version increases by exactly one on every publish. A router refuses a Table whose Version
	// is not greater than the one it already holds; see IsStale.
	Version uint64
	Cells   []Cell
	// Tenants maps a tenant to the one cell it is pinned to (the single-home rule: a tenant
	// never spans cells except for the duration named by a Migrating entry).
	Tenants map[engine.TenantID]CellID
	// Keys maps a secret key's sha256 hash to its tenant. The control plane sees a key's
	// plaintext exactly once, at mint; everywhere else, including here, only the hash travels.
	Keys map[[32]byte]engine.TenantID
	// PublishableKeys maps a publishable key's literal string (these are not secret, so no
	// hashing) to its tenant.
	PublishableKeys map[string]engine.TenantID
	// Migrating holds one entry per tenant currently moving cells.
	Migrating map[engine.TenantID]Migration
	// Plans maps a tenant to the plan the router meters it at (PlanSandbox, PlanBasic, PlanPro),
	// derived by the control plane from the tenant's kind and tier with PlanFor; no new fact is
	// stored. A tenant absent here is on PlanBasic, and the canonical encoding omits the field
	// when empty, so a table with no plans encodes to the bytes it did before the field existed
	// and an older router reading a newer table keeps working.
	//
	// A LIVE table may still carry the pre 2026-09-06 spellings, so never compare against these
	// values directly: read it through TenantPlan, which applies both the default and
	// CanonicalPlan.
	Plans map[engine.TenantID]string
	// RateLimits maps a tenant to a rate ceiling of its own, which REPLACES the one its plan
	// sells for the tenant scope of both classes. A tenant absent here is metered at its plan's
	// row, which is every tenant unless someone deliberately gave it an exception, and the
	// canonical encoding omits the fields when there is none, so a table with no override
	// encodes to the bytes it did before the field existed.
	//
	// Presence in this map is the whole switch, and that is deliberate: ratelimit.Unmetered is
	// 0, so a zero VALUE already means "no ceiling on this class" and cannot also mean "no
	// override". Read it through TenantRateLimit, which reports presence separately.
	RateLimits map[engine.TenantID]RateLimit
}

// RateLimit is one tenant's own ceiling, in sustained requests per second per class, the same
// units and the same two classes as the plan rows in internal/ratelimit. Both fields travel
// together: an override names a whole ceiling, never one class of one, so that reading a
// tenant's rate is one lookup rather than a merge of two sources.
//
// Zero is ratelimit.Unmetered, a class switched off, NOT "use the plan". The way to go back to
// the plan is to have no entry at all.
type RateLimit struct {
	OrdersPerSecond int
	OtherPerSecond  int
}

// The plans the contract sells (docs/api-contract.md, "Rate limits"): the value a Table.Plans
// entry carries and the router keys its per-plan rate table on.
//
// Renamed on 2026-09-06, when the ladder became Sandbox / Basic / Pro / Enterprise. Enterprise has
// no constant here on purpose: it is priced per contract, its shape is market shards rather than a
// named box, and there is nothing measured to give it a rate row or a ceiling yet.
const (
	PlanSandbox = "sandbox"
	PlanBasic   = "basic"
	PlanPro     = "pro"

	// PlanLegacyBasic and PlanLegacyPro are the pre 2026-09-06 spellings. They are read, never
	// written: the plan string is DERIVED at publish time from the tenant's kind and tier
	// (PlanFor) and nothing persists it, so there is no stored value to migrate and the next
	// publish emits the new names on its own.
	//
	// What is live, and what these exist for, is the table already published: every router holds
	// a signed snapshot in memory, and the one on sandbox-1 right now says "production" and
	// "dedicated". Across any deploy there is a window where a router serves from that table, or
	// where an old router proxies to a new cell. So the reading side accepts both spellings
	// FOREVER rather than on a flag day, and CanonicalPlan is the single place that folds one
	// into the other.
	PlanLegacyBasic = "production"
	PlanLegacyPro   = "dedicated"
)

// CanonicalPlan folds a plan string, in either vocabulary, to the current name. Anything it does
// not recognise, the empty string included, comes back as PlanBasic, which is the same default
// TenantPlan applies and the same one the gateway's scheduler falls back to, so a tenant nobody
// can name is metered identically at every layer.
func CanonicalPlan(plan string) string {
	switch plan {
	case PlanSandbox:
		return PlanSandbox
	case PlanPro, PlanLegacyPro:
		return PlanPro
	default:
		return PlanBasic
	}
}

// PlanFor derives a tenant's plan from the two facts the control plane already stores: a
// sandbox-kind tenant is on the sandbox plan wherever it sits; otherwise a dedicated TIER (the
// cell's tenancy model, not a plan name) makes the Pro plan; everything else is Basic. Arguments
// are the tenants table's kind and tier strings, whose own vocabulary is unchanged.
func PlanFor(kind, tier string) string {
	switch {
	case kind == "sandbox":
		return PlanSandbox
	case tier == string(CellDedicated):
		return PlanPro
	default:
		return PlanBasic
	}
}

// TenantPlan is the plan the router meters tenant at, in the current vocabulary: its Plans entry
// folded through CanonicalPlan, or PlanBasic when the table carries none for it (a table from
// before the field existed, or a tenant the control plane never placed).
//
// Canonicalising on READ rather than rewriting Plans is deliberate. The table is hashed and
// signed, and Signed carries the bytes the control plane published; rewriting a value in place
// would either invalidate that signature or make the verified bytes and the in-memory table
// disagree. This way the signature stays over exactly what was published, and every consumer
// downstream sees one vocabulary.
func (t Table) TenantPlan(tenant engine.TenantID) string {
	if plan, ok := t.Plans[tenant]; ok && plan != "" {
		return CanonicalPlan(plan)
	}
	return PlanBasic
}

// TenantRateLimit is the ceiling the router meters tenant at when the table gives it one of its
// own, and ok reports whether it does. A false ok means the tenant is metered at its plan's row
// (TenantPlan), which is the normal case; it is NOT the same as a RateLimit of zero, which is a
// deliberate "no ceiling" on both classes.
//
// Reporting presence separately rather than returning a zero value is what keeps the two apart,
// for the reason Table.RateLimits gives: ratelimit.Unmetered is 0.
func (t Table) TenantRateLimit(tenant engine.TenantID) (RateLimit, bool) {
	rl, ok := t.RateLimits[tenant]
	return rl, ok
}

// IsStale reports whether incoming is not newer than have: the case a router must refuse per the
// package doc. A Table equal to or older than the one already held is stale.
func IsStale(have, incoming Table) bool {
	return incoming.Version <= have.Version
}
