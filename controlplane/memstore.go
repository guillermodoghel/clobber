package controlplane

import (
	"context"
	"sync"
	"time"

	"github.com/clobberhq/clobber/controlplane/routing"
	"github.com/clobberhq/clobber/engine"
)

// maxCellMinutesPerCell bounds MemStore's per-cell health history: one hour at the scraper's
// one-row-per-minute rate, plenty for tests and `-all-in-one`, since a real deployment reads this
// history from Postgres, not from memory (W6-B2, "memstore keeps a bounded slice").
const maxCellMinutesPerCell = 60

// MemStore is the in-memory Store: tests and `clobberd -all-in-one` (P2). Every method takes the
// same mutex, so Publish is trivially atomic against itself and against every other method.
type MemStore struct {
	mu sync.Mutex

	cells       map[routing.CellID]CellRecord
	tenants     map[engine.TenantID]Tenant
	keys        map[[32]byte]keyRecord
	keyIDs      map[string][32]byte
	pubKeys     map[string]engine.TenantID
	cellMinutes map[routing.CellID][]CellMinute

	// usageMinutes and usageDaily hold W6-B5's rows per tenant, oldest first; Put upserts by
	// (Tenant, Minute) / (Tenant, Day), same one-row-per-key discipline as cellMinutes above.
	usageMinutes map[engine.TenantID][]UsageMinute
	usageDaily   map[engine.TenantID][]UsageDaily

	// migrations and migrationSteps hold W7-B6's rows: one migration per id, its steps in the
	// order they ran (PutMigrationStep upserts by Step within the migration's slice).
	migrations     map[string]Migration
	migrationSteps map[string][]MigrationStep

	// rebalanceProposals holds W8-B7's rows, one per id, upserted by PutRebalanceProposal.
	rebalanceProposals map[string]RebalanceProposal

	current   routing.Signed
	hasSigned bool
	// version is the last version handed out by Publish, tracked separately from current in
	// case a future implementation needs to distinguish "never published" from "version 0
	// published" (0 is never used: the first publish is version 1).
	version uint64
}

// NewMemStore returns an empty MemStore, ready to use.
func NewMemStore() *MemStore {
	return &MemStore{
		cells:       make(map[routing.CellID]CellRecord),
		tenants:     make(map[engine.TenantID]Tenant),
		keys:        make(map[[32]byte]keyRecord),
		keyIDs:      make(map[string][32]byte),
		pubKeys:     make(map[string]engine.TenantID),
		cellMinutes: make(map[routing.CellID][]CellMinute),

		usageMinutes: make(map[engine.TenantID][]UsageMinute),
		usageDaily:   make(map[engine.TenantID][]UsageDaily),

		migrations:     make(map[string]Migration),
		migrationSteps: make(map[string][]MigrationStep),

		rebalanceProposals: make(map[string]RebalanceProposal),
	}
}

func (m *MemStore) Close() error { return nil }

func (m *MemStore) PutCell(_ context.Context, cell CellRecord) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.cells[cell.Cell.ID] = cell
	return nil
}

func (m *MemStore) DeleteCell(_ context.Context, id routing.CellID) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.cells[id]; !ok {
		return ErrNotFound
	}
	delete(m.cells, id)
	return nil
}

func (m *MemStore) Cell(_ context.Context, id routing.CellID) (CellRecord, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	c, ok := m.cells[id]
	if !ok {
		return CellRecord{}, ErrNotFound
	}
	return c, nil
}

func (m *MemStore) Cells(_ context.Context) ([]CellRecord, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]CellRecord, 0, len(m.cells))
	for _, c := range m.cells {
		out = append(out, c)
	}
	return out, nil
}

func (m *MemStore) PutCellMinute(_ context.Context, cm CellMinute) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	rows := m.cellMinutes[cm.CellID]
	replaced := false
	for i, r := range rows {
		if r.Minute.Equal(cm.Minute) {
			rows[i] = cm
			replaced = true
			break
		}
	}
	if !replaced {
		rows = append(rows, cm)
		if len(rows) > maxCellMinutesPerCell {
			rows = rows[len(rows)-maxCellMinutesPerCell:]
		}
	}
	m.cellMinutes[cm.CellID] = rows
	return nil
}

func (m *MemStore) CellMinutes(_ context.Context, id routing.CellID) ([]CellMinute, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	rows := m.cellMinutes[id]
	out := make([]CellMinute, len(rows))
	copy(out, rows)
	return out, nil
}

func (m *MemStore) PutTenant(_ context.Context, t Tenant) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.tenants[t.ID] = copyTenant(t)
	return nil
}

// copyTenant deep copies the one field of a Tenant that is a pointer, so that a MemStore is a
// value store like the PGStore it stands in for: without this a caller could reach through
// RateLimit and change a stored tenant's ceiling without a Put, which no test should be able to
// do by accident and no PGStore would allow.
func copyTenant(t Tenant) Tenant {
	if t.RateLimit != nil {
		rl := *t.RateLimit
		t.RateLimit = &rl
	}
	return t
}

func (m *MemStore) DeleteTenant(_ context.Context, id engine.TenantID) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.tenants[id]; !ok {
		return ErrNotFound
	}
	delete(m.tenants, id)
	return nil
}

func (m *MemStore) Tenants(_ context.Context) ([]Tenant, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]Tenant, 0, len(m.tenants))
	for _, t := range m.tenants {
		out = append(out, copyTenant(t))
	}
	return out, nil
}

// keyRecord is MemStore's row shape for one key: the tenant it belongs to, plus the id
// gateway/admin.go's mintKey hands back (W6-B4), so a revoke by id can find the hash to drop.
type keyRecord struct {
	tenant engine.TenantID
	id     string
}

func (m *MemStore) PutKey(_ context.Context, hash [32]byte, keyID string, tenant engine.TenantID) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if old, ok := m.keys[hash]; ok && old.id != keyID {
		delete(m.keyIDs, old.id)
	}
	m.keys[hash] = keyRecord{tenant: tenant, id: keyID}
	m.keyIDs[keyID] = hash
	return nil
}

func (m *MemStore) DeleteKey(_ context.Context, hash [32]byte) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	rec, ok := m.keys[hash]
	if !ok {
		return ErrNotFound
	}
	delete(m.keys, hash)
	delete(m.keyIDs, rec.id)
	return nil
}

func (m *MemStore) DeleteKeyByID(_ context.Context, keyID string) ([32]byte, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	hash, ok := m.keyIDs[keyID]
	if !ok {
		return [32]byte{}, ErrNotFound
	}
	delete(m.keys, hash)
	delete(m.keyIDs, keyID)
	return hash, nil
}

func (m *MemStore) Keys(_ context.Context) (map[[32]byte]engine.TenantID, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make(map[[32]byte]engine.TenantID, len(m.keys))
	for h, rec := range m.keys {
		out[h] = rec.tenant
	}
	return out, nil
}

func (m *MemStore) PutPublishableKey(_ context.Context, key string, tenant engine.TenantID) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.pubKeys[key] = tenant
	return nil
}

func (m *MemStore) DeletePublishableKey(_ context.Context, key string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.pubKeys[key]; !ok {
		return ErrNotFound
	}
	delete(m.pubKeys, key)
	return nil
}

func (m *MemStore) PublishableKeys(_ context.Context) (map[string]engine.TenantID, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make(map[string]engine.TenantID, len(m.pubKeys))
	for k, t := range m.pubKeys {
		out[k] = t
	}
	return out, nil
}

// cloneCommandsByKind copies a UsageMinute's per-kind breakdown so a caller's later mutation of
// the map it passed in can never reach back into the store, same discipline as every other Put
// in this file taking its argument by value.
func cloneCommandsByKind(in map[string]int64) map[string]int64 {
	if in == nil {
		return nil
	}
	out := make(map[string]int64, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

func (m *MemStore) PutUsageMinute(_ context.Context, um UsageMinute) error {
	um.CommandsByKind = cloneCommandsByKind(um.CommandsByKind)
	m.mu.Lock()
	defer m.mu.Unlock()
	rows := m.usageMinutes[um.Tenant]
	for i, r := range rows {
		if r.Minute.Equal(um.Minute) {
			rows[i] = um
			m.usageMinutes[um.Tenant] = rows
			return nil
		}
	}
	rows = append(rows, um)
	sortUsageMinutes(rows)
	m.usageMinutes[um.Tenant] = rows
	return nil
}

func sortUsageMinutes(rows []UsageMinute) {
	for i := 1; i < len(rows); i++ {
		for j := i; j > 0 && rows[j].Minute.Before(rows[j-1].Minute); j-- {
			rows[j], rows[j-1] = rows[j-1], rows[j]
		}
	}
}

func (m *MemStore) UsageMinutes(_ context.Context, tenant engine.TenantID, from, to time.Time) ([]UsageMinute, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []UsageMinute
	for _, r := range m.usageMinutes[tenant] {
		if !r.Minute.Before(from) && r.Minute.Before(to) {
			out = append(out, r)
		}
	}
	return out, nil
}

func (m *MemStore) PutUsageDaily(_ context.Context, ud UsageDaily) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	rows := m.usageDaily[ud.Tenant]
	for i, r := range rows {
		if r.Day.Equal(ud.Day) {
			rows[i] = ud
			m.usageDaily[ud.Tenant] = rows
			return nil
		}
	}
	rows = append(rows, ud)
	sortUsageDaily(rows)
	m.usageDaily[ud.Tenant] = rows
	return nil
}

func sortUsageDaily(rows []UsageDaily) {
	for i := 1; i < len(rows); i++ {
		for j := i; j > 0 && rows[j].Day.Before(rows[j-1].Day); j-- {
			rows[j], rows[j-1] = rows[j-1], rows[j]
		}
	}
}

func (m *MemStore) UsageDailies(_ context.Context, tenant engine.TenantID, from, to time.Time) ([]UsageDaily, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []UsageDaily
	for _, r := range m.usageDaily[tenant] {
		if !r.Day.Before(from) && r.Day.Before(to) {
			out = append(out, r)
		}
	}
	return out, nil
}

func (m *MemStore) PutMigration(_ context.Context, mig Migration) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.migrations[mig.ID] = mig
	return nil
}

func (m *MemStore) Migration(_ context.Context, id string) (Migration, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	mig, ok := m.migrations[id]
	if !ok {
		return Migration{}, ErrNotFound
	}
	return mig, nil
}

func (m *MemStore) Migrations(_ context.Context, env string) ([]Migration, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]Migration, 0, len(m.migrations))
	for _, mig := range m.migrations {
		if env != "" && string(mig.Env) != env {
			continue
		}
		out = append(out, mig)
	}
	return out, nil
}

func (m *MemStore) PutMigrationStep(_ context.Context, step MigrationStep) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	rows := m.migrationSteps[step.MigrationID]
	for i, r := range rows {
		if r.Step == step.Step {
			rows[i] = step
			m.migrationSteps[step.MigrationID] = rows
			return nil
		}
	}
	m.migrationSteps[step.MigrationID] = append(rows, step)
	return nil
}

func (m *MemStore) MigrationSteps(_ context.Context, migrationID string) ([]MigrationStep, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	rows := m.migrationSteps[migrationID]
	out := make([]MigrationStep, len(rows))
	copy(out, rows)
	return out, nil
}

func (m *MemStore) Current(_ context.Context) (routing.Signed, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.hasSigned {
		return routing.Signed{}, false, nil
	}
	return m.current, true, nil
}

func (m *MemStore) Publish(
	_ context.Context,
	build func(prev routing.Table) routing.Table,
	sign func(routing.Table) (routing.Signed, error),
) (routing.Signed, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	var prev routing.Table
	if m.hasSigned {
		decoded, err := routing.Decode(m.current.Bytes)
		if err != nil {
			return routing.Signed{}, err
		}
		prev = decoded
	}

	next := build(prev)
	next.Version = m.version + 1

	signed, err := sign(next)
	if err != nil {
		return routing.Signed{}, err
	}

	m.version = next.Version
	m.current = signed
	m.hasSigned = true
	return signed, nil
}

// cloneRebalanceMetrics copies a proposal's Metrics bytes, same by-value discipline as
// cloneCommandsByKind above.
func cloneRebalanceMetrics(in []byte) []byte {
	if in == nil {
		return nil
	}
	out := make([]byte, len(in))
	copy(out, in)
	return out
}

func (m *MemStore) PutRebalanceProposal(_ context.Context, p RebalanceProposal) error {
	p.Metrics = cloneRebalanceMetrics(p.Metrics)
	m.mu.Lock()
	defer m.mu.Unlock()
	m.rebalanceProposals[p.ID] = p
	return nil
}

func (m *MemStore) RebalanceProposal(_ context.Context, id string) (RebalanceProposal, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	p, ok := m.rebalanceProposals[id]
	if !ok {
		return RebalanceProposal{}, ErrNotFound
	}
	return p, nil
}

func (m *MemStore) RebalanceProposals(_ context.Context, state string) ([]RebalanceProposal, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]RebalanceProposal, 0, len(m.rebalanceProposals))
	for _, p := range m.rebalanceProposals {
		if state != "" && p.State != state {
			continue
		}
		out = append(out, p)
	}
	sortRebalanceProposalsNewestFirst(out)
	return out, nil
}

// sortRebalanceProposalsNewestFirst is a small insertion sort, same style as sortUsageMinutes
// above: these slices are never large enough to justify sort.Slice's overhead here, and the
// package already has the pattern.
func sortRebalanceProposalsNewestFirst(rows []RebalanceProposal) {
	for i := 1; i < len(rows); i++ {
		for j := i; j > 0 && rows[j].CreatedAt.After(rows[j-1].CreatedAt); j-- {
			rows[j], rows[j-1] = rows[j-1], rows[j]
		}
	}
}
