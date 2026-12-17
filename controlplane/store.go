// Package controlplane is the control plane for a Clobber deployment: cell placement, the
// tenant to cell map, the API key index and the signed routing table every router holds. It is
// served by `clobberd -mode controlplane` (P2 in docs/BACKLOG.md, "Decisions this plan takes").
//
// The dashboard becomes a client of this package for cells, placement, the key index, routing
// and migrations; it keeps its own users, orgs, projects and environments in its own database
// (P2, P3). Every admin call to a cell is meant to go through here rather than straight to a
// cell's admin listener (P3); this card only builds the skeleton, the store and the signed
// routing table read path.
//
// Nothing in this package does its own IO for the wire format: encoding, signing and diffing a
// routing.Table are controlplane/routing's job, reused here, never redefined.
package controlplane

import (
	"context"
	"errors"
	"time"

	"github.com/clobberhq/clobber/controlplane/routing"
	"github.com/clobberhq/clobber/engine"
)

// ErrNotFound is returned by a Store's single-item reads when the id does not exist.
var ErrNotFound = errors.New("controlplane: not found")

// CellRecord is everything the control plane knows about one cell: the routing.Cell that gets
// projected into every published routing.Table (W6-B2 in docs/BACKLOG.md), plus the two fields a
// router must never see. routing.Cell itself cannot carry AdminURL or AdminTokenRef: it travels
// inside the signed table every router holds, and the whole point of the admin listener
// (gateway.NewAdminServer) is that a router has no business dialing it.
type CellRecord struct {
	Cell routing.Cell
	// AdminURL is the cell's admin listener, where the scraper polls /healthz and where
	// placement (W6-B3) and the key index (W6-B4) proxy their calls.
	AdminURL string
	// AdminTokenRef names an environment variable, or a file path (leading "/" or "./"), holding
	// the cell's admin bearer token. Never the token itself: this record is what the store
	// persists, and CLAUDE.md's ledger discipline aside, a secret has no business sitting in a
	// database row. ResolveAdminToken turns a ref into the live token at call time.
	AdminTokenRef string
	// MaxTenants is how many tenants placement will put on this cell (CLO-258). Read it through
	// TenantCeiling, never raw: 0 means the row never said and the fleet default applies, and a
	// negative number means no ceiling.
	MaxTenants int
}

// DefaultMaxTenants is the ceiling a cell gets when its record does not name one.
//
// A hundred, from what sandbox-1 measured on 2026-09-13 holding six tenants: 24 MB of cell state
// on disk, 136 MB of engine RSS against a 1792 MiB GOMEMLIMIT, and a data volume 10% full. A
// hundred sandboxes of the demo tenant's weight (the busiest thing on that box by far) is around
// 400 MB of state, which the engine holds with room to spare, and an idle sandbox weighs almost
// nothing. So this is not the number where the box dies: it is the number where somebody should
// be told, before the box is anywhere near the number where it does.
//
// Raising it is one POST /cp/v1/cells, not a deploy, which is the whole reason it is a column.
const DefaultMaxTenants = 100

// TenantCeiling resolves what a stored max_tenants means. Three cases, written here once so no
// caller invents a fourth: the row never said (0) takes the fleet default, a negative number is
// a cell somebody deliberately uncapped, and anything else is the number.
func TenantCeiling(stored int) (limit int, unlimited bool) {
	switch {
	case stored < 0:
		return 0, true
	case stored == 0:
		return DefaultMaxTenants, false
	default:
		return stored, false
	}
}

// CellMinute is one row of a cell's health history: the scraper's persisted, one-per-cell-
// per-minute record (W6-B2). Capacity is the raw JSON of the healthz "capacity" object (W5-A4),
// nil when the cell answered without one or did not answer at all.
type CellMinute struct {
	CellID    routing.CellID
	Minute    time.Time
	Reachable bool
	Capacity  []byte
}

// TenantKind mirrors the environment kinds CLAUDE.md's object model defines: sandbox, production
// or staging. A tenant never changes kind; kind is decided once, at environment creation.
type TenantKind string

const (
	TenantSandbox    TenantKind = "sandbox"
	TenantProduction TenantKind = "production"
	TenantStaging    TenantKind = "staging"
)

// Tier is which cell class a tenant is placed on (W6-B3 in docs/BACKLOG.md): shared, behind the
// fair scheduler with other tenants, or dedicated, alone on its cell. Tier is independent of
// TenantKind: a sandbox environment can be dedicated and a production one can be shared.
// Placement (controlplane/placement.go) keys its cell choice on Tier alone, never on Kind; see
// docs/DECISIONS.md, "Placement decides on tier, not on environment kind".
type Tier string

const (
	TierShared    Tier = "shared"
	TierDedicated Tier = "dedicated"
)

// Tenant is what the control plane knows about one tenant beyond the routing table's bare
// tenant -> cell entry: its kind (what the environment is for), its tier (which cell class it is
// placed on), its pinned region (the single-home rule, CLAUDE.md) and its maintenance window, a
// free-form string the dashboard reads and writes and this package never interprets.
type Tenant struct {
	ID                engine.TenantID
	Cell              routing.CellID
	Kind              TenantKind
	Tier              Tier
	Region            string
	MaintenanceWindow string
	// RateLimit is a ceiling of this tenant's own, published into routing.Table.RateLimits and
	// metered instead of its plan's row (CLO-227). Nil is the normal case, "meter it at its
	// plan", and is not the same as a zero RateLimit, which is a deliberate no ceiling: that is
	// why this is a pointer and the columns behind it are nullable.
	RateLimit *routing.RateLimit
}

// Store is everything the control plane persists: cells, tenants, the key index and the log of
// published routing tables. A memstore backs tests and `-all-in-one`; a pgstore backs a real
// deployment. Every method must be safe for concurrent use.
type Store interface {
	// PutCell creates or replaces one cell.
	PutCell(ctx context.Context, cell CellRecord) error
	// DeleteCell removes a cell. Deleting a cell that still has tenants pinned to it is a
	// caller error this package does not itself guard against (the HTTP handler in cells.go
	// enforces the 409); the routing table build func is where that invariant would be
	// enforced for a caller that bypasses the handler.
	DeleteCell(ctx context.Context, id routing.CellID) error
	// Cell returns one cell by id, or ErrNotFound.
	Cell(ctx context.Context, id routing.CellID) (CellRecord, error)
	// Cells lists every cell, in no particular order.
	Cells(ctx context.Context) ([]CellRecord, error)

	// PutCellMinute appends one health-history row for a cell (W6-B2's scraper). A second call
	// for the same CellID and Minute overwrites the first: the scraper writes at most once per
	// cell per minute, but a restart may retry the current minute.
	PutCellMinute(ctx context.Context, m CellMinute) error
	// CellMinutes returns a cell's health history, oldest first. Used by tests; the fleet view
	// (GET /cp/v1/fleet) reads the scraper's live in-memory state instead, not this history.
	CellMinutes(ctx context.Context, id routing.CellID) ([]CellMinute, error)

	// PutTenant creates or replaces one tenant's placement and metadata.
	PutTenant(ctx context.Context, t Tenant) error
	// DeleteTenant removes a tenant's placement record.
	DeleteTenant(ctx context.Context, id engine.TenantID) error
	// Tenants lists every tenant, in no particular order.
	Tenants(ctx context.Context) ([]Tenant, error)

	// PutKey indexes one secret key's hash and id to its tenant. The control plane sees a key's
	// plaintext exactly once, at mint (P3); everywhere else, including here, only the hash
	// travels, same as routing.Table.Keys. keyID is the id gateway/admin.go's mintKey hands back
	// (KeyMaterial.ID): a revoke call (DELETE .../keys/{id}, W6-B4) arrives with that id, not the
	// hash, so the store keeps both, next to each other, in the same additive row.
	PutKey(ctx context.Context, hash [32]byte, keyID string, tenant engine.TenantID) error
	// DeleteKey removes a key from the index by hash.
	DeleteKey(ctx context.Context, hash [32]byte) error
	// DeleteKeyByID removes a key from the index by its id, the shape a revoke call has to work
	// with, returning the hash removed so the caller can also drop it from the routing table's
	// Keys map. ErrNotFound if no key has that id.
	DeleteKeyByID(ctx context.Context, keyID string) (hash [32]byte, err error)
	// Keys returns the full hash -> tenant index.
	Keys(ctx context.Context) (map[[32]byte]engine.TenantID, error)

	// PutPublishableKey indexes one publishable key string (not secret, so no hashing) to its
	// tenant.
	PutPublishableKey(ctx context.Context, key string, tenant engine.TenantID) error
	// DeletePublishableKey removes a publishable key from the index.
	DeletePublishableKey(ctx context.Context, key string) error
	// PublishableKeys returns the full key -> tenant index.
	PublishableKeys(ctx context.Context) (map[string]engine.TenantID, error)

	// Current returns the latest signed routing table published, and false if nothing has ever
	// been published.
	Current(ctx context.Context) (routing.Signed, bool, error)

	// Publish builds and stores the next routing table version, atomically: build receives the
	// previous table (the zero Table, Version 0, if nothing was published yet) and returns the
	// next one; Publish itself sets the next Version (the store owns version numbering, never
	// the caller and never the server, per CLAUDE.md and this card) and calls sign over the
	// versioned table before persisting it. Two concurrent Publish calls must never produce two
	// tables with the same version: an implementation must serialise this method against
	// itself (memstore: a mutex; pgstore: a single-row lock or a serializable transaction).
	Publish(ctx context.Context, build func(prev routing.Table) routing.Table, sign func(routing.Table) (routing.Signed, error)) (routing.Signed, error)

	// PutUsageMinute writes or replaces one tenant's usage row for one minute (W6-B5's scraper).
	// A second call for the same Tenant and Minute overwrites the first, same discipline as
	// PutCellMinute: a restart may retry the current minute.
	PutUsageMinute(ctx context.Context, m UsageMinute) error
	// UsageMinutes returns tenant's usage_minutes rows with Minute in [from, to), oldest first.
	UsageMinutes(ctx context.Context, tenant engine.TenantID, from, to time.Time) ([]UsageMinute, error)

	// PutUsageDaily writes or replaces one tenant's rolled-up usage for one UTC day. A second
	// call for the same Tenant and Day overwrites the first: the roll is idempotent by design.
	PutUsageDaily(ctx context.Context, d UsageDaily) error
	// UsageDailies returns tenant's usage_daily rows with Day in [from, to), oldest first.
	UsageDailies(ctx context.Context, tenant engine.TenantID, from, to time.Time) ([]UsageDaily, error)

	// PutMigration creates or replaces one migration row (W7-B6, migrate.go).
	PutMigration(ctx context.Context, m Migration) error
	// Migration returns one migration by id, or ErrNotFound.
	Migration(ctx context.Context, id string) (Migration, error)
	// Migrations lists migration rows; env filters to one tenant's migrations when non-empty, in
	// no particular order otherwise (migrate.go's handlers do not depend on ordering).
	Migrations(ctx context.Context, env string) ([]Migration, error)

	// PutMigrationStep creates or replaces one step row of one migration's run, keyed by
	// (MigrationID, Step): a step that runs twice (it never does today, but the schema does not
	// forbid it) overwrites its own row rather than appending a duplicate.
	PutMigrationStep(ctx context.Context, step MigrationStep) error
	// MigrationSteps returns one migration's steps, oldest first by StartedAt: the runbook order
	// they actually ran in.
	MigrationSteps(ctx context.Context, migrationID string) ([]MigrationStep, error)

	// PutRebalanceProposal creates or replaces one rebalance_proposals row (W8-B7, rebalance.go),
	// keyed by ID: a second call for the same ID overwrites it, the discipline the rebalancer's
	// state transitions (proposed -> executed -> failed, or -> dismissed) rely on.
	PutRebalanceProposal(ctx context.Context, p RebalanceProposal) error
	// RebalanceProposal returns one proposal by id, or ErrNotFound.
	RebalanceProposal(ctx context.Context, id string) (RebalanceProposal, error)
	// RebalanceProposals lists proposals, newest first; state filters to one state
	// (proposed|executed|dismissed|failed) when non-empty.
	RebalanceProposals(ctx context.Context, state string) ([]RebalanceProposal, error)

	// Close releases whatever resources the store holds (a pgxpool for pgstore; a no-op for
	// memstore).
	Close() error
}
