package router

// The migration flip (docs/BACKLOG.md W7-C4, docs/MILESTONES.md "M5.2 Rules" "Migration flip",
// docs/DECISIONS.md "A migration is nine recorded steps and two table versions"). A migration is
// two Holder.Set publishes: the first records Migration{From, To} for the tenant with
// Table.Tenants still pointing at the source; the second clears Migrating and moves
// Table.Tenants to the target. Between those two publishes, and until any WS client of the
// tenant has reconnected, three things must be true of every router holding the table:
//
//  1. New REST requests for the tenant go to the target. Holder.CellForTenant already does this
//     on its own: it prefers Migration.To the moment the first publish lands, so nothing here
//     needs to steer a request, only react to the fact that the steering happened.
//  2. Requests already dispatched to the source before the flip are left alone; Flipper only
//     tracks, via InFlightTracker, how long it takes them to actually finish, up to Grace.
//  3. Every WebSocket the tenant has open is closed 4040 "migrating, reconnect" (WSRegistry,
//     router/ws.go) so the client reconnects and is re-authenticated against the table that is
//     now current, landing on the target through the same Holder.CellForTenant.
//
// Since 2026-09-01 (CLO-71) the control plane publishes one table version before any of that:
// Migrating{From, To: ""}, the "no target yet" shape Holder.CellForTenant already refuses with
// cell_unavailable, ahead of halting the source. MigrationHold (below) reads that entry, and the
// {From, To} one that follows, as "hold this tenant's REST", and releases it on the publish that
// clears Migrating, which the control plane lands only after the target has resumed. So a
// request that arrives during the move waits instead of failing. Flipper ignores the announce:
// the tenant has not moved yet, so there is nothing to disconnect or drain until the target is
// named.
//
// A tenant that appears in Migrating and then disappears with Table.Tenants unchanged from
// Migration.From is an aborted migration (docs/DECISIONS.md, the same entry, "the abort rule"):
// the tenant never left the source, so there is nothing to drain and nothing to reconnect. Flip
// only logs it.

import (
	"context"
	"log"
	"sync"
	"sync/atomic"
	"time"

	"github.com/clobberhq/clobber/controlplane/routing"
	"github.com/clobberhq/clobber/engine"
)

// flipGrace is the default grace a Flipper gives a tenant's in-flight REST requests against the
// source cell to finish, matching docs/MILESTONES.md M5.2's "grace 10s".
const flipGrace = 10 * time.Second

// InFlightTracker counts REST requests currently in flight per tenant. router/proxy.go's Handler
// increments it when it starts proxying a request and decrements it when the request returns; a
// Flipper polls it to know when a tenant's traffic to a source cell has actually drained rather
// than assuming a fixed delay is enough.
type InFlightTracker struct {
	mu     sync.Mutex
	counts map[engine.TenantID]*int64
}

// NewInFlightTracker returns an empty InFlightTracker.
func NewInFlightTracker() *InFlightTracker {
	return &InFlightTracker{counts: make(map[engine.TenantID]*int64)}
}

func (t *InFlightTracker) counter(tenant engine.TenantID) *int64 {
	t.mu.Lock()
	defer t.mu.Unlock()
	c, ok := t.counts[tenant]
	if !ok {
		c = new(int64)
		t.counts[tenant] = c
	}
	return c
}

// Inc records the start of one request for tenant. Every Inc must be matched by a Dec, typically
// via defer.
func (t *InFlightTracker) Inc(tenant engine.TenantID) {
	atomic.AddInt64(t.counter(tenant), 1)
}

// Dec records the end of one request for tenant.
func (t *InFlightTracker) Dec(tenant engine.TenantID) {
	atomic.AddInt64(t.counter(tenant), -1)
}

// Count returns the number of requests currently in flight for tenant.
func (t *InFlightTracker) Count(tenant engine.TenantID) int64 {
	return atomic.LoadInt64(t.counter(tenant))
}

// Wait blocks until tenant's in-flight count reaches zero or grace elapses, whichever comes
// first: the drain a migration flip gives the source cell before moving on.
func (t *InFlightTracker) Wait(tenant engine.TenantID, grace time.Duration) {
	deadline := time.Now().Add(grace)
	for {
		if t.Count(tenant) <= 0 {
			return
		}
		if time.Now().After(deadline) {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// Flipper is the Holder.OnSet observer that carries out the migration flip. Register it once,
// with Holder.OnSet(flipper.Handle), against the same Holder the REST proxy and the WS handler
// read from.
type Flipper struct {
	// InFlight tracks REST requests in flight per tenant (router/proxy.go's Handler.InFlight).
	// Nil disables the drain wait: WS connections still close, nothing waits on the source.
	InFlight *InFlightTracker
	// WS closes a tenant's live WebSocket connections (router/ws.go's WSHandler.Registry). Nil
	// disables WS closing entirely.
	WS *WSRegistry
	// Grace overrides how long Wait gives a tenant's in-flight requests to drain. Zero means
	// flipGrace.
	Grace time.Duration
	// Logf receives one line for every aborted migration and, if Wait times out, one line
	// reporting that. Nil disables logging. Defaults to log.Printf via NewFlipper.
	Logf func(format string, args ...any)
}

// NewFlipper builds a Flipper wired to inFlight and ws, logging through the standard logger.
// Either may be nil to disable that half of the flip (tests exercise both).
func NewFlipper(inFlight *InFlightTracker, ws *WSRegistry) *Flipper {
	return &Flipper{InFlight: inFlight, WS: ws, Grace: flipGrace, Logf: log.Printf}
}

// Handle is the Holder.OnSet observer. For every tenant affected by the transition from old to
// incoming, it closes the tenant's live WebSockets 4040 and starts a background wait for the
// tenant's REST traffic to drain from the source, up to Grace. It returns immediately; the drain
// wait runs on its own goroutine so Set is never slowed down by a slow source cell.
func (f *Flipper) Handle(old, incoming routing.Table) {
	grace := f.Grace
	if grace <= 0 {
		grace = flipGrace
	}
	for tenant := range tenantsOf(old, incoming) {
		if m, aborted := abortedMigration(old, incoming, tenant); aborted {
			if f.Logf != nil {
				f.Logf("router: migration for tenant %s aborted, still on cell %s", tenant, m.From)
			}
			continue
		}
		if !flipped(old, incoming, tenant) {
			continue
		}
		if f.WS != nil {
			f.WS.CloseTenant(tenant, wsCloseMigrating, wsMigratingReason)
		}
		if f.InFlight != nil {
			go func(tenant engine.TenantID) {
				f.InFlight.Wait(tenant, grace)
			}(tenant)
		}
	}
}

// tenantsOf returns every tenant named anywhere in old or incoming: its Tenants map or its
// Migrating map. A tenant that only ever appears in one of the two tables is included too, so a
// tenant placed for the first time, or fully evicted, is still considered (and, in practice,
// filtered back out by flipped/abortedMigration finding nothing to react to).
func tenantsOf(old, incoming routing.Table) map[engine.TenantID]struct{} {
	out := make(map[engine.TenantID]struct{})
	for t := range old.Tenants {
		out[t] = struct{}{}
	}
	for t := range incoming.Tenants {
		out[t] = struct{}{}
	}
	for t := range old.Migrating {
		out[t] = struct{}{}
	}
	for t := range incoming.Migrating {
		out[t] = struct{}{}
	}
	return out
}

// abortedMigration reports whether tenant's migration, recorded in old.Migrating, was abandoned
// in incoming with the tenant left on the same cell it started from (routing.Migration.From):
// docs/DECISIONS.md's abort rule, resuming the tenant on the source rather than completing the
// flip. m is the migration record that was aborted, for logging.
func abortedMigration(old, incoming routing.Table, tenant engine.TenantID) (routing.Migration, bool) {
	m, wasMigrating := old.Migrating[tenant]
	if !wasMigrating {
		return routing.Migration{}, false
	}
	if _, stillMigrating := incoming.Migrating[tenant]; stillMigrating {
		return routing.Migration{}, false
	}
	newID, ok := incoming.Tenants[tenant]
	if !ok || newID != m.From {
		return routing.Migration{}, false
	}
	return m, true
}

// flipped reports whether tenant is in Migrating with a target named, or its effective cell (the one
// Holder.CellForTenant would resolve, honoring Migration.To while a migration is in flight)
// moved between old and incoming. A tenant with no effective cell in either table (never placed,
// still placed) reports false: there is nothing to drain or disconnect.
func flipped(old, incoming routing.Table, tenant engine.TenantID) bool {
	if m, migrating := incoming.Migrating[tenant]; migrating {
		// No target yet is the control plane's announce, published before the source is
		// halted: the tenant is still served where it was, so nothing to disconnect or drain.
		// The flip proper is the publish that names the target.
		return m.To != ""
	}
	oldID, oldOK := effectiveCellID(old, tenant)
	newID, newOK := effectiveCellID(incoming, tenant)
	return oldOK && newOK && oldID != newID
}

// effectiveCellID resolves tenant's cell in t the same way Holder.CellForTenant does: the
// migration target while Migrating names one, Table.Tenants otherwise. ok is false when the
// tenant has no cell at all, or is mid-migration with no target chosen yet.
func effectiveCellID(t routing.Table, tenant engine.TenantID) (routing.CellID, bool) {
	id, ok := t.Tenants[tenant]
	if !ok {
		return "", false
	}
	if m, migrating := t.Migrating[tenant]; migrating {
		if m.To == "" {
			return "", false
		}
		return m.To, true
	}
	return id, true
}

// --- the hold: a migrating tenant's REST waits instead of bouncing (CLO-71) ---

// holdDeadline is how long a request is held for a migrating tenant before it goes through and
// takes whatever answer the cell gives. The M5 gate measured 23 ms of halt and 26.9 ms end to
// end for a tenant with 10,000 resting orders and 8 feed clients; the deadline is many times
// that, so a migration that overruns degrades to what the router did before the hold existed (a
// documented, retryable error from the table or the cell), never to a hang. It is the default:
// a table's Migrating entry may carry its own bound (routing.Migration.HoldDeadlineMs, set per
// move by the control plane from the operator's hold_deadline_ms), which wins for that tenant,
// because a 242 MB tenant's state move is not 23 ms and a request released at 250 ms would meet
// the halted source.
const holdDeadline = 250 * time.Millisecond

// holdQueueMax bounds how many of one tenant's requests wait at once. The router is the one
// component with no state worth protecting and it has to stay that way: past this many, a
// request goes straight through instead of joining the queue, so a stuck migration under a
// flood cannot turn the router into a memory problem.
const holdQueueMax = 1024

// MigrationHold parks a migrating tenant's REST requests until the table says the move is over,
// so a deploy costs the tenant latency rather than errors. Handler (router/proxy.go) calls Wait
// before it authenticates and proxies; Handle, registered with Holder.OnSet, releases the queue
// when the tenant's entry leaves Table.Migrating: the control plane's settling publish, landed
// after the target has resumed, or its retraction on an abort. Either way the table then names
// the cell that will answer, and the request resolves against it as if nothing had happened.
//
// The hold does not change what a request does, only when it runs: GET and POST, idempotent or
// not, are held alike, and a released request takes exactly the path it would have taken with
// no migration in flight. WebSocket upgrades are never held: /v1/feed is its own handler
// (router/assembly.go) and the feed's answer to a migration is close 4040 and resync, which the
// M5 gate proved converges.
type MigrationHold struct {
	// Deadline overrides holdDeadline. Zero means the default. A bound published on the
	// tenant's Migrating entry (routing.Migration.HoldDeadlineMs) overrides both.
	Deadline time.Duration
	// MaxWaiting overrides holdQueueMax, per tenant. Zero means the default.
	MaxWaiting int

	mu      sync.Mutex
	waiting map[engine.TenantID]*holdQueue

	held, released, expired, overflowed atomic.Int64
}

// holdQueue is one tenant's episode of waiting: the channel every waiter selects on, closed by
// release, and how many are waiting, for the bound.
type holdQueue struct {
	released chan struct{}
	n        int
}

// NewMigrationHold returns a MigrationHold with the default deadline and queue bound.
func NewMigrationHold() *MigrationHold {
	return &MigrationHold{waiting: make(map[engine.TenantID]*holdQueue)}
}

// HoldOutcome is what Wait decided. Every value means "proceed"; they differ in what the caller
// waited for.
type HoldOutcome int

const (
	// HoldNotNeeded: the tenant was not migrating, the request did not wait.
	HoldNotNeeded HoldOutcome = iota
	// HoldReleased: the request waited and a table publish released it.
	HoldReleased
	// HoldExpired: the request waited out the deadline and goes through regardless.
	HoldExpired
	// HoldOverflowed: the tenant's queue was full, the request goes through at once.
	HoldOverflowed
	// HoldCanceled: the request's context ended while it waited.
	HoldCanceled
)

// HoldStats is what a MigrationHold has decided so far, for tests and for a gauge.
type HoldStats struct {
	// Held counts every request that waited at all.
	Held int64
	// Released counts the held requests a table publish let go before their deadline.
	Released int64
	// Expired counts the held requests that went through on the deadline instead.
	Expired int64
	// Overflowed counts the requests that skipped the queue because it was full.
	Overflowed int64
}

// Stats returns the counters.
func (m *MigrationHold) Stats() HoldStats {
	return HoldStats{
		Held:       m.held.Load(),
		Released:   m.released.Load(),
		Expired:    m.expired.Load(),
		Overflowed: m.overflowed.Load(),
	}
}

// Waiting returns how many of tenant's requests are held right now.
func (m *MigrationHold) Waiting(tenant engine.TenantID) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	if q := m.waiting[tenant]; q != nil {
		return q.n
	}
	return 0
}

// WaitingByTenant returns a copy of the current waiting count per tenant, for a gauge. Tenants
// with nothing waiting right now are skipped rather than reported as zero, so a scrape's
// cardinality tracks the migrations actually in flight, not every tenant the process has ever
// seen.
func (m *MigrationHold) WaitingByTenant() map[engine.TenantID]int {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make(map[engine.TenantID]int, len(m.waiting))
	for tenant, q := range m.waiting {
		if q == nil || q.n == 0 {
			continue
		}
		out[tenant] = q.n
	}
	return out
}

// Wait holds the caller while h says tenant is migrating: until a publish releases it, the
// deadline passes, the tenant's queue is full, or ctx ends. It never refuses: every outcome
// means proceed, and the caller resolves the cell against the table as it stands afterwards.
func (m *MigrationHold) Wait(ctx context.Context, h *Holder, tenant engine.TenantID) HoldOutcome {
	mig, migrating := h.Migration(tenant)
	if !migrating {
		return HoldNotNeeded
	}
	deadline := m.Deadline
	if deadline <= 0 {
		deadline = holdDeadline
	}
	// The table's own bound for this move wins over the router's configuration: the control
	// plane put it there from what the operator asked for this tenant, and carries it from the
	// announce through the flip, so it is the same number for as long as the tenant is held.
	if mig.HoldDeadlineMs > 0 {
		deadline = time.Duration(mig.HoldDeadlineMs) * time.Millisecond
	}
	bound := m.MaxWaiting
	if bound <= 0 {
		bound = holdQueueMax
	}

	m.mu.Lock()
	q := m.waiting[tenant]
	if q == nil {
		q = &holdQueue{released: make(chan struct{})}
		m.waiting[tenant] = q
	}
	if q.n >= bound {
		m.mu.Unlock()
		m.overflowed.Add(1)
		return HoldOverflowed
	}
	q.n++
	m.mu.Unlock()
	m.held.Add(1)
	defer m.leave(tenant, q)

	// Read again now that this request is in the queue: a publish that landed between the
	// first read and the enqueue released a queue this request was not in yet. Holder.Set
	// installs the table before it notifies, so whichever order the two raced in, one of the
	// two reads or the channel sees it.
	if _, migrating := h.Migration(tenant); !migrating {
		m.released.Add(1)
		return HoldReleased
	}
	timer := time.NewTimer(deadline)
	defer timer.Stop()
	select {
	case <-q.released:
		m.released.Add(1)
		return HoldReleased
	case <-timer.C:
		m.expired.Add(1)
		return HoldExpired
	case <-ctx.Done():
		return HoldCanceled
	}
}

// HoldAndResolve is Wait, then Holder.CellForTenant, with the gap between the two closed:
// CLO-106 found that calling them as two separate reads of h (Wait to decide whether to park the
// request, CellForTenant afterward to pick its cell, the shape router/proxy.go's Handler used
// before this existed) lets the control plane's first migration publish, Migrating{To: ""}, land
// in the instant between them. Wait reads "not migrating" and returns at once; CellForTenant,
// a moment later, reads the announce and refuses: the exact cell_unavailable CLO-71's hold exists
// to prevent, reproduced deterministically (about 1 in 270 calls under a tight adversarial
// interleaving, see TestHoldAndResolveClosesTheAnnounceRace) even with no HTTP layer involved.
//
// The hold wins the tie: when CellForTenant refuses right after Wait said proceed, that refusal
// is trusted only once it is known to agree with a fresh read of Migration taken off the exact
// same table (Holder.Version(), read before and after the pair, unchanged: Holder.Set bumps
// Version by exactly one on every accepted publish, so an unchanged Version either side of the
// pair proves no Set landed between them, and CellForTenant and Migration therefore answered
// about the same table). A version mismatch means a publish landed mid-check, so the pair is
// retried, cheaply, on the same table generation the caller is about to see anyway; only a
// version-agreeing pair is trusted. If that trusted pair says migrating, Wait has simply not
// caught up yet, so this loops back into it, which will now find the entry and hold properly, up
// to its own deadline, instead of handing the caller a bounce for something the hold was built to
// absorb. A trusted pair that says not migrating and no cell is a genuine refusal, returned as
// CellForTenant would have.
func (m *MigrationHold) HoldAndResolve(ctx context.Context, h *Holder, tenant engine.TenantID) (routing.Cell, bool) {
	for {
		outcome := m.Wait(ctx, h, tenant)
		for {
			before := h.Version()
			cell, ok := h.CellForTenant(tenant)
			if ok {
				return cell, true
			}
			_, migrating := h.Migration(tenant)
			if h.Version() != before {
				// A publish landed mid-check: the two reads may not agree on the same table.
				// Retry the pair rather than trust it.
				continue
			}
			if !migrating {
				return cell, false
			}
			break // a trusted pair says migrating: fall through to Wait, which will hold.
		}
		if outcome == HoldCanceled || ctx.Err() != nil {
			return routing.Cell{}, false
		}
	}
}

// leave takes one waiter out of q, dropping the tenant's entry when it was the last and the
// entry is still this episode's (release may already have replaced it with nothing).
func (m *MigrationHold) leave(tenant engine.TenantID, q *holdQueue) {
	m.mu.Lock()
	defer m.mu.Unlock()
	q.n--
	if q.n == 0 && m.waiting[tenant] == q {
		delete(m.waiting, tenant)
	}
}

// Handle is the Holder.OnSet observer: every tenant whose entry left Migrating between old and
// incoming is released, whether the move completed (Tenants now names the target) or was
// retracted (Tenants unchanged). Register it on the same Holder the Handler reads from.
func (m *MigrationHold) Handle(old, incoming routing.Table) {
	for tenant := range old.Migrating {
		if _, still := incoming.Migrating[tenant]; !still {
			m.release(tenant)
		}
	}
}

func (m *MigrationHold) release(tenant engine.TenantID) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if q := m.waiting[tenant]; q != nil {
		close(q.released)
		delete(m.waiting, tenant)
	}
}
