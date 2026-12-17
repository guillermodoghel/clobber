package engine

import (
	"bytes"
	"reflect"
	"testing"
)

// A merge submitted with the snapshot already restored (MergeTenant.Prepared, decoded off the
// engine goroutine) lands in exactly the state a merge that decodes the bytes itself lands
// in, which is what a replay does: same events, same tenant hash, same snapshot bytes.
func TestPreparedMergeMatchesTheDecodingOne(t *testing.T) {
	source := NewState()
	buildBusyTenant(t, source, "t_moving", 100)
	var snap bytes.Buffer
	if err := source.SnapshotTenant(&snap, "t_moving", 5); err != nil {
		t.Fatalf("snapshot tenant: %v", err)
	}
	raw := snap.Bytes()

	decoding := NewState()
	buildBusyTenant(t, decoding, "t_staying", 50)
	prepared := NewState()
	buildBusyTenant(t, prepared, "t_staying", 50)

	evDecoding, err := decoding.Apply(Command{Tenant: "t_moving", ID: "cmd_merge", IssuedAt: 99,
		Body: MergeTenant{Snapshot: raw}})
	if err != nil {
		t.Fatalf("decoding merge: %v", err)
	}
	pre, err := PrepareTenantSnapshot(raw)
	if err != nil {
		t.Fatalf("prepare: %v", err)
	}
	evPrepared, err := prepared.Apply(Command{Tenant: "t_moving", ID: "cmd_merge", IssuedAt: 99,
		Body: MergeTenant{Snapshot: raw, Prepared: pre}})
	if err != nil {
		t.Fatalf("prepared merge: %v", err)
	}
	if !reflect.DeepEqual(evDecoding, evPrepared) {
		t.Fatalf("the two merges emitted different events:\n%+v\n%+v", evDecoding, evPrepared)
	}
	if a, b := decoding.Ledger().TenantHash("t_moving"), prepared.Ledger().TenantHash("t_moving"); a != b {
		t.Fatalf("tenant hash differs: %x against %x", a, b)
	}
	var sa, sb bytes.Buffer
	if err := decoding.Snapshot(&sa, 7); err != nil {
		t.Fatal(err)
	}
	if err := prepared.Snapshot(&sb, 7); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(sa.Bytes(), sb.Bytes()) {
		t.Fatal("the two merged states write different snapshots")
	}
	// A prepared state is used once: a second merge of the same tenant is refused the same
	// way with or without it.
	if _, err := prepared.Apply(Command{Tenant: "t_moving", ID: "cmd_again", IssuedAt: 100,
		Body: MergeTenant{Snapshot: raw, Prepared: pre}}); err == nil {
		t.Fatal("a second merge of a tenant that already lives here was accepted")
	}
	if _, err := PrepareTenantSnapshot([]byte("not a snapshot")); err == nil {
		t.Fatal("garbage prepared as a snapshot")
	}
}
