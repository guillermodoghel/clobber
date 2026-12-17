// Package router implements clobber-router: the stateless REST proxy in front of the cells
// (docs/MILESTONES.md "M5.2 Routing layer"). A router holds no per-request state; it verifies and
// caches the control plane's signed routing.Table, uses it to resolve each request's tenant and
// cell, and forwards the request to that cell over the cell's router listener.
package router

import (
	"strconv"
	"sync"

	"github.com/clobberhq/clobber/controlplane/routing"
	"github.com/clobberhq/clobber/engine"
)

// Holder stores the current verified routing.Table behind a RWMutex. It is the one place a
// router keeps state, and that state is a cache of what the control plane published, not
// anything the router itself decided: any router can hold any table and serve any tenant.
type Holder struct {
	mu    sync.RWMutex
	have  bool
	table routing.Table

	obsMu     sync.Mutex
	observers []func(old, incoming routing.Table)
}

// NewHolder returns an empty Holder. Lookups against an empty Holder always miss.
func NewHolder() *Holder {
	return &Holder{}
}

// Set installs t as the current table, refusing it if it is not newer than the table already
// held (routing.IsStale): a stale signed table is still validly signed, just stale, and a router
// must never move backwards. The first Set on an empty Holder always succeeds.
//
// Every accepted Set notifies the observers registered with OnSet, with the table that was held
// before and the one just installed, so a component like the migration flip (router/flip.go) can
// react to what changed without polling. Observers run after the lock is released, so they may
// call back into the Holder.
func (h *Holder) Set(t routing.Table) error {
	h.mu.Lock()
	old := h.table
	if h.have && routing.IsStale(h.table, t) {
		h.mu.Unlock()
		return &StaleTableError{Have: h.table.Version, Incoming: t.Version}
	}
	h.table = t
	h.have = true
	h.mu.Unlock()

	h.notify(old, t)
	return nil
}

// OnSet registers an observer called after every accepted Set, with the table held before the
// call and the one just installed. Observers are called in registration order, synchronously,
// on the goroutine that called Set.
func (h *Holder) OnSet(fn func(old, incoming routing.Table)) {
	h.obsMu.Lock()
	defer h.obsMu.Unlock()
	h.observers = append(h.observers, fn)
}

func (h *Holder) notify(old, incoming routing.Table) {
	h.obsMu.Lock()
	observers := make([]func(old, incoming routing.Table), len(h.observers))
	copy(observers, h.observers)
	h.obsMu.Unlock()
	for _, fn := range observers {
		fn(old, incoming)
	}
}

// StaleTableError reports that Set refused a table because its Version was not strictly greater
// than the one already held.
type StaleTableError struct {
	Have     uint64
	Incoming uint64
}

func (e *StaleTableError) Error() string {
	return "router: table version " + strconv.FormatUint(e.Incoming, 10) +
		" is not newer than the held version " + strconv.FormatUint(e.Have, 10)
}

// Version returns the version of the table currently held, or 0 if none has been set.
func (h *Holder) Version() uint64 {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return h.table.Version
}

// CellCount returns the number of cells in the table currently held.
func (h *Holder) CellCount() int {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return len(h.table.Cells)
}

// TenantByKeyHash returns the tenant a secret key's sha256 hash belongs to.
func (h *Holder) TenantByKeyHash(hash [32]byte) (engine.TenantID, bool) {
	h.mu.RLock()
	defer h.mu.RUnlock()
	tenant, ok := h.table.Keys[hash]
	return tenant, ok
}

// TenantByPublishableKey returns the tenant a pk_ string belongs to.
func (h *Holder) TenantByPublishableKey(key string) (engine.TenantID, bool) {
	h.mu.RLock()
	defer h.mu.RUnlock()
	tenant, ok := h.table.PublishableKeys[key]
	return tenant, ok
}

// CellIDForTenant returns the cell a tenant is currently pinned to.
func (h *Holder) CellIDForTenant(tenant engine.TenantID) (routing.CellID, bool) {
	h.mu.RLock()
	defer h.mu.RUnlock()
	id, ok := h.table.Tenants[tenant]
	return id, ok
}

// Cell returns the cell record for an id.
func (h *Holder) Cell(id routing.CellID) (routing.Cell, bool) {
	h.mu.RLock()
	defer h.mu.RUnlock()
	for _, cell := range h.table.Cells {
		if cell.ID == id {
			return cell, true
		}
	}
	return routing.Cell{}, false
}

// MigratingCount returns the number of tenants currently recorded in Migrating in the table this
// Holder holds: the router's /healthz "migrating" gauge.
func (h *Holder) MigratingCount() int {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return len(h.table.Migrating)
}

// Migration returns the in-flight migration for a tenant, if any.
func (h *Holder) Migration(tenant engine.TenantID) (routing.Migration, bool) {
	h.mu.RLock()
	defer h.mu.RUnlock()
	m, ok := h.table.Migrating[tenant]
	return m, ok
}

// CellForTenant resolves a tenant all the way to the cell it should be routed to. It answers
// false when the tenant has no cell (never placed, or placement removed) or when the tenant is
// mid-migration away with no target chosen yet (routing.Migration.To empty): both are the
// "cell_unavailable" case at the auth layer, not "invalid_api_key".
//
// A tenant recorded in Migrating routes to the target cell, not Table.Tenants' still-source
// entry: this is the migration flip's rule (1) (docs/DECISIONS.md "A migration is nine recorded
// steps and two table versions") that new requests go to the target the moment the first of the
// two publishes lands, without waiting for the second publish to move Table.Tenants itself.
func (h *Holder) CellForTenant(tenant engine.TenantID) (routing.Cell, bool) {
	cellID, ok := h.CellIDForTenant(tenant)
	if !ok {
		return routing.Cell{}, false
	}
	if m, migrating := h.Migration(tenant); migrating {
		if m.To == "" {
			return routing.Cell{}, false
		}
		cellID = m.To
	}
	return h.Cell(cellID)
}
