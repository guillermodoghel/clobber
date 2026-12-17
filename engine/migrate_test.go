package engine

import (
	"bytes"
	"testing"

	"github.com/clobberhq/clobber/errors"
)

// The migration primitives, with the oracle the runbook trusts: TenantHash equality across the
// move, and the bystander tenants untouched to the byte.

// buildBusyTenant drives one tenant through enough life to make the move interesting: funded
// accounts, a market with resting orders and open interest, an idempotency record, a webhook,
// a client order id.
func buildBusyTenant(t *testing.T, s *State, tn TenantID, base int64) {
	t.Helper()
	apply := func(id string, body CommandBody) {
		t.Helper()
		c := cmd(tn, CommandID(id), base, body)
		base++
		if _, err := s.Apply(c); err != nil {
			t.Fatalf("%s %s: %v", tn, id, err)
		}
	}
	apply("m", quickstartMarket())
	for _, a := range []AccountID{alice, bob} {
		apply("a_"+string(a), CreateAccount{Account: a, Reference: string(a)})
		apply("c_"+string(a), Credit{Account: a, Currency: usdc, Amount: 100000})
	}
	apply("k", CreateAPIKey{Key: "key_mig", Hash: [32]byte{1}, Role: KeyRoleTrading})
	apply("w", CreateWebhook{Webhook: "wh_mig", URL: "https://example.com/h", Events: []string{"market.settled"}})
	apply("o1", place(PlaceOrder{Order: "o1", Account: alice, Side: SideBuy, Price: 61, Qty: 50, ClientOrderID: "mine-1"}))
	apply("o2", place(PlaceOrder{Order: "o2", Account: bob, Side: SideSell, Price: 61, Qty: 30}))
	apply("o3", place(PlaceOrder{Order: "o3", Account: bob, Side: SideSell, Price: 70, Qty: 10}))
	// One idempotent command, so the replay window travels too.
	c := cmd(tn, "idem_cmd", base, Credit{Account: alice, Currency: usdc, Amount: 7})
	c.IdemKey, c.RequestHash = "idem-key-1", [32]byte{9}
	if _, err := s.Apply(c); err != nil {
		t.Fatalf("idem credit: %v", err)
	}
}

func TestTenantMigrationRoundTrip(t *testing.T) {
	source := NewState()
	buildBusyTenant(t, source, "t_moving", 100)
	buildBusyTenant(t, source, "t_staying", 200)

	movingBefore := source.Ledger().TenantHash("t_moving")
	stayingBefore := source.Ledger().TenantHash("t_staying")
	movingSeq := func(s *State) uint64 {
		m, _ := s.Market("t_moving", market)
		return m.Seq()
	}(source)

	// Extract.
	var snap bytes.Buffer
	if err := source.SnapshotTenant(&snap, "t_moving", 42); err != nil {
		t.Fatalf("snapshot tenant: %v", err)
	}

	// Merge into a target that already serves someone else.
	target := NewState()
	buildBusyTenant(t, target, "t_resident", 300)
	residentBefore := target.Ledger().TenantHash("t_resident")

	events := mustApply(t, target, cmd("t_moving", "req_merge", 1000, MergeTenant{Snapshot: snap.Bytes()}))
	if len(events) != 1 {
		t.Fatalf("merge events: %+v", events)
	}
	if b, ok := events[0].Body.(TenantMerged); !ok || b.Tenant != "t_moving" {
		t.Fatalf("merge event: %+v", events[0])
	}

	// The oracle: the moved tenant hashes identically on the target, and the resident did not
	// move by a byte.
	if got := target.Ledger().TenantHash("t_moving"); got != movingBefore {
		t.Fatal("the moved tenant does not hash like the source")
	}
	if got := target.Ledger().TenantHash("t_resident"); got != residentBefore {
		t.Fatal("the merge disturbed the resident tenant")
	}

	// Life continues on the target: the resting orders trade, sequences continue with no gap,
	// the idempotency record replays, the webhook and the client order id are enforced.
	events = mustApply(t, target, cmd("t_moving", "req_x", 1001, place(PlaceOrder{
		Order: "o4", Account: alice, Side: SideBuy, Price: 70, Qty: 10,
	})))
	sawTrade := false
	for _, ev := range events {
		if _, ok := ev.Body.(Trade); ok {
			sawTrade = true
		}
		if ev.Market == market && ev.Seq <= movingSeq {
			t.Fatalf("seq went backwards after the merge: %d <= %d", ev.Seq, movingSeq)
		}
	}
	if !sawTrade {
		t.Fatalf("the migrated book did not trade: %+v", events)
	}
	c := cmd("t_moving", "idem_retry", 1002, Credit{Account: alice, Currency: usdc, Amount: 7})
	c.IdemKey, c.RequestHash = "idem-key-1", [32]byte{9}
	if _, err := target.Apply(c); err != ErrIdemReplay {
		t.Fatalf("the idempotency window did not travel: %v", err)
	}
	if _, err := target.Apply(cmd("t_moving", "req_dup", 1003, place(PlaceOrder{
		Order: "o5", Account: alice, Side: SideBuy, Price: 40, Qty: 1, ClientOrderID: "mine-1",
	}))); errors.CodeOf(err) != errors.CodeAlreadyExists {
		t.Fatalf("the client order index did not travel: %v", err)
	}
	if _, ok := target.WebhookByID("t_moving", "wh_mig"); !ok {
		t.Fatal("the webhook did not travel")
	}

	// Evict from the source: the tenant and its ledger go; the stayer is untouched.
	mustApply(t, source, cmd("t_moving", "req_evict", 2000, EvictTenant{Tenant: "t_moving"}))
	if _, ok := source.Market("t_moving", market); ok {
		t.Fatal("the evicted tenant's market survived")
	}
	if got := source.Ledger().TenantHash("t_moving"); got != NewLedger().Hash() {
		t.Fatal("the evicted tenant left ledger entries behind")
	}
	if got := source.Ledger().TenantHash("t_staying"); got != stayingBefore {
		t.Fatal("the eviction disturbed the staying tenant")
	}

	// A second merge of the same tenant is refused: it already lives here.
	if _, err := target.Apply(cmd("t_moving", "req_again", 3000, MergeTenant{Snapshot: snap.Bytes()})); errors.CodeOf(err) != errors.CodeAlreadyExists {
		t.Fatalf("double merge: %v", err)
	}
}

func TestMergeRefusesForeignLedgerEntries(t *testing.T) {
	// A hand-built two-tenant snapshot must be refused: SnapshotTenant cannot produce one, so
	// meeting it means someone is smuggling.
	s := NewState()
	buildBusyTenant(t, s, "t_a", 100)
	buildBusyTenant(t, s, "t_b", 200)
	var snap bytes.Buffer
	if err := s.Snapshot(&snap, 1); err != nil {
		t.Fatalf("snapshot: %v", err)
	}
	target := NewState()
	if _, err := target.Apply(cmd("t_a", "req", 1, MergeTenant{Snapshot: snap.Bytes()})); errors.CodeOf(err) != errors.CodeInvalidRequest {
		t.Fatalf("a two-tenant snapshot merged: %v", err)
	}
}
