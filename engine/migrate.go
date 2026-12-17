package engine

import (
	"bytes"
	"fmt"
	"io"
	"sort"

	"github.com/clobberhq/clobber/errors"
)

// Tenant migration, the engine's half: extract one tenant as a snapshot, merge it into another
// cell, evict it from the source. This is the primitive the M5.5 rebalancer and the commercial
// upgrade path (shared to Dedicated) both stand on, and the shape follows one rule: a cell's
// state must remain a pure function of its journal. Extraction is a read; the merge and the
// eviction are COMMANDS, with the tenant snapshot riding the merge command's payload, so a
// replayed or restored cell reproduces the migration at exactly the sequence it happened.
//
// The oracle for the whole move is hash equality: TenantHash on the source before, TenantHash
// on the target after, byte for byte, which is the same comparison the recovery measurements
// already trust.

// SnapshotTenant writes one tenant in the ordinary snapshot container: one tenant record plus
// exactly that tenant's ledger entries, trailer hash included, at the given journal sequence.
// RestoreState reads the result (it is simply a snapshot of a one-tenant cell), and MergeTenant
// splices it into a running state.
func (s *State) SnapshotTenant(w io.Writer, tenant TenantID, seq uint64) error {
	ts, ok := s.tenants[tenant]
	if !ok {
		return fmt.Errorf("engine: no such tenant: %s", tenant)
	}

	// Build a one-tenant state that shares the tenant's data, and a filtered ledger. Snapshot
	// encoding walks sorted keys, so sharing the maps is safe: nothing mutates.
	sub := &State{
		ledger:  NewLedger(),
		tenants: map[TenantID]*tenantState{tenant: ts},
	}
	for _, k := range s.ledger.Keys() {
		if k.Tenant == tenant {
			sub.ledger.balances[k] = s.ledger.balances[k]
		}
	}
	return sub.Snapshot(w, seq)
}

// PrepareTenantSnapshot restores a one-tenant snapshot for MergeTenant.Prepared, off the
// engine goroutine. It is exactly the decode applyMergeTenant would run itself, so a merge
// submitted with the result lands in the state a replay of the same bytes lands in.
func PrepareTenantSnapshot(snapshot []byte) (*State, error) {
	src, _, err := RestoreState(bytes.NewReader(snapshot))
	if err != nil {
		return nil, errors.New(errors.CodeInvalidRequest,
			"the tenant snapshot does not restore: %v", err).WithParam("snapshot")
	}
	return src, nil
}

// TenantHash fingerprints one tenant's ledger: same balances, same hash. It is the migration's
// verify step, cheap enough to run on both sides before the routing flip.
func (l *Ledger) TenantHash(t TenantID) [32]byte {
	sub := NewLedger()
	for _, k := range l.Keys() {
		if k.Tenant == t {
			sub.balances[k] = l.balances[k]
		}
	}
	return sub.Hash()
}

// applyMergeTenant splices a migrated tenant into this cell. The whole tenant snapshot rides
// the command, which is what makes the merge replayable: the journal holds everything the
// tenant was at the moment it arrived.
func (s *State) applyMergeTenant(cmd Command, body MergeTenant) ([]Event, error) {
	src := body.Prepared
	if src == nil {
		var err error
		src, err = PrepareTenantSnapshot(body.Snapshot)
		if err != nil {
			return nil, err
		}
	}
	if len(src.tenants) != 1 {
		return nil, errors.New(errors.CodeInvalidRequest,
			"a tenant snapshot holds exactly one tenant, this one holds %d", len(src.tenants)).
			WithParam("snapshot")
	}
	var id TenantID
	var ts *tenantState
	for id, ts = range src.tenants {
	}
	if _, exists := s.tenants[id]; exists {
		return nil, errors.New(errors.CodeAlreadyExists,
			"tenant %s already lives on this cell", id).WithParam("snapshot")
	}
	// Every ledger entry must belong to the tenant being merged: a snapshot carrying foreign
	// entries would let a migration smuggle value between tenants.
	for _, k := range src.ledger.Keys() {
		if k.Tenant != id {
			return nil, errors.New(errors.CodeInvalidRequest,
				"the tenant snapshot carries a ledger entry for %s", k.Tenant).WithParam("snapshot")
		}
	}

	s.tenants[id] = ts
	for _, k := range src.ledger.Keys() {
		s.ledger.balances[k] = src.ledger.balances[k]
	}
	// The merge is a position, not a question: it emits no market events and consumes no
	// market sequences (those continue exactly where the source left them, because they are
	// state and travelled). The one emission is tenant scoped, so the operator surface can see
	// when the tenant arrived.
	return []Event{s.event(cmd, ts, TenantMerged{Tenant: id})}, nil
}

// applyEvictTenant removes a migrated-away tenant from this cell: its state, its ledger
// entries, everything. The command exists so the removal has a position in the source's
// journal; the runbook orders it strictly after the target's merge verified.
func (s *State) applyEvictTenant(cmd Command, body EvictTenant) ([]Event, error) {
	if cmd.Tenant != body.Tenant {
		return nil, errors.New(errors.CodeInvalidRequest,
			"an eviction names its own tenant").WithParam("tenant")
	}
	ts, ok := s.tenants[body.Tenant]
	if !ok {
		return nil, errors.New(errors.CodeNotFound,
			"no such tenant: %s", body.Tenant).WithParam("tenant")
	}
	// The event is stamped before the state goes, so it carries the tenant's final sequence.
	ev := s.event(cmd, ts, TenantEvicted{Tenant: body.Tenant})

	var doomed []BalanceKey
	for _, k := range s.ledger.Keys() {
		if k.Tenant == body.Tenant {
			doomed = append(doomed, k)
		}
	}
	sort.Slice(doomed, func(i, j int) bool { return doomed[i].Account < doomed[j].Account })
	for _, k := range doomed {
		delete(s.ledger.balances, k)
	}
	delete(s.tenants, body.Tenant)
	return []Event{ev}, nil
}
