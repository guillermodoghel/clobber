package engine

import (
	"bytes"
	"crypto/sha256"
	"fmt"
	"testing"
)

// Idempotency expiry, behaviour version 2: records strictly older than 24 hours, measured
// against the IssuedAt of the command being applied, drain on every successful command. Time
// still enters the engine only on commands, so the sweep is a pure function of the log: replay
// and a restored snapshot evict the identical set at the identical points. The window exists
// because its absence was unbounded state, proven by the sandbox bots on 2026-08-11.

const hourNanos = int64(3_600_000_000_000)

func TestIdemRecordsExpireAfterTheWindow(t *testing.T) {
	s := NewState()
	t0 := int64(1_000_000_000_000_000_000)
	mustApply(t, s, cmd(tenant, "req_a", t0, CreateAccount{Account: alice, Reference: "user_alice"}))

	hash := sha256.Sum256([]byte("POST /credits body"))
	mustApply(t, s, idemCmd("req_1", t0+1, "key-exp", hash,
		Credit{Account: alice, Currency: usdc, Amount: 100000}))

	// Inside the window (23h later): still a replay, per the contract's promise.
	if _, err := s.Apply(idemCmd("req_2", t0+23*hourNanos, "key-exp", hash,
		Credit{Account: alice, Currency: usdc, Amount: 100000})); err != ErrIdemReplay {
		t.Fatalf("23h retry returned %v, want ErrIdemReplay", err)
	}

	// An unrelated successful command past the window sweeps the record out.
	mustApply(t, s, cmd(tenant, "req_3", t0+25*hourNanos,
		Credit{Account: alice, Currency: usdc, Amount: 1}))
	if _, _, found := s.IdemRecord(tenant, "key-exp"); found {
		t.Fatal("the record survived a sweep 25h after it was written")
	}

	// The same key now re-executes honestly: a second credit, not a replay.
	before := s.Ledger().Balance(tenant, alice, Cash(usdc)).Total
	events, err := s.Apply(idemCmd("req_4", t0+25*hourNanos+1, "key-exp", hash,
		Credit{Account: alice, Currency: usdc, Amount: 100000}))
	if err != nil || len(events) == 0 {
		t.Fatalf("post-expiry retry did not re-execute: %v", err)
	}
	if got := s.Ledger().Balance(tenant, alice, Cash(usdc)).Total; got != before+100000 {
		t.Fatalf("post-expiry retry moved %d, want a fresh credit of 100000", got-before)
	}
}

// The window is "at least 24 hours": at exactly 24h the record still arbitrates, because
// eviction requires strictly older. Its events are long cold by then (idemHotNanos), so the
// answer is the cold sentinel: same request, already happened, the projection has the response.
func TestIdemWindowIsAtLeast24Hours(t *testing.T) {
	s := NewState()
	t0 := int64(1_000_000_000_000_000_000)
	mustApply(t, s, cmd(tenant, "req_a", t0, CreateAccount{Account: alice, Reference: "user_alice"}))
	hash := sha256.Sum256([]byte("body"))
	mustApply(t, s, idemCmd("req_1", t0, "key-24", hash,
		Credit{Account: alice, Currency: usdc, Amount: 5}))

	// A sweep at exactly t0+24h must not evict the t0 record.
	mustApply(t, s, cmd(tenant, "req_2", t0+24*hourNanos,
		Credit{Account: alice, Currency: usdc, Amount: 1}))
	if _, err := s.Apply(idemCmd("req_3", t0+24*hourNanos, "key-24", hash,
		Credit{Account: alice, Currency: usdc, Amount: 5})); err != ErrIdemReplayCold {
		t.Fatalf("retry at exactly 24h returned %v, want ErrIdemReplayCold", err)
	}
	if l := s.IdemLookup(tenant, "key-24"); !l.Found || !l.Cold || l.Events != nil {
		t.Fatalf("lookup at 24h: %+v, want found and cold with no events", l)
	}
}

// A rejected command changes nothing, sweep included: expiry runs only on the success path.
func TestRejectionsDoNotSweep(t *testing.T) {
	s := NewState()
	t0 := int64(1_000_000_000_000_000_000)
	mustApply(t, s, cmd(tenant, "req_a", t0, CreateAccount{Account: alice, Reference: "user_alice"}))
	hash := sha256.Sum256([]byte("body"))
	mustApply(t, s, idemCmd("req_1", t0, "key-r", hash,
		Credit{Account: alice, Currency: usdc, Amount: 5}))

	// A failing command far past the window: the record must survive it.
	if _, err := s.Apply(cmd(tenant, "req_2", t0+48*hourNanos,
		Credit{Account: AccountID("acc_nope"), Currency: usdc, Amount: 1})); err == nil {
		t.Fatal("the setup command was supposed to fail")
	}
	if _, _, found := s.IdemRecord(tenant, "key-r"); !found {
		t.Fatal("a rejected command swept the record; rejections must change nothing")
	}
}

// Expiry is deterministic across replay and across a snapshot boundary: the same commands leave
// the same records, whether applied fresh or on a state restored mid-sequence.
func TestIdemExpirySurvivesSnapshotDeterministically(t *testing.T) {
	t0 := int64(1_000_000_000_000_000_000)
	build := func() []Command {
		cmds := []Command{cmd(tenant, "req_a", t0, CreateAccount{Account: alice, Reference: "user_alice"})}
		for i := 0; i < 30; i++ {
			hash := sha256.Sum256([]byte{byte(i)})
			cmds = append(cmds, idemCmd(CommandID(fmt.Sprintf("req_%d", i)),
				t0+int64(i)*2*hourNanos, fmt.Sprintf("key-%d", i), hash,
				Credit{Account: alice, Currency: usdc, Amount: 10}))
		}
		return cmds
	}
	cmds := build()

	// Straight through.
	full := NewState()
	for _, c := range cmds {
		mustApply(t, full, c)
	}

	// Snapshotted halfway, restored, continued.
	half := NewState()
	for _, c := range cmds[:15] {
		mustApply(t, half, c)
	}
	var buf bytes.Buffer
	if err := half.Snapshot(&buf, 15); err != nil {
		t.Fatalf("snapshot: %v", err)
	}
	restored, _, err := RestoreState(&buf)
	if err != nil {
		t.Fatalf("restore: %v", err)
	}
	for _, c := range cmds[15:] {
		mustApply(t, restored, c)
	}

	for i := 0; i < 30; i++ {
		key := fmt.Sprintf("key-%d", i)
		_, _, inFull := full.IdemRecord(tenant, key)
		_, _, inRestored := restored.IdemRecord(tenant, key)
		if inFull != inRestored {
			t.Fatalf("record %s: full=%v restored=%v; expiry diverged across the snapshot", key, inFull, inRestored)
		}
	}

	// And the survivors are exactly the window: the last command was at t0+58h, so keys written
	// before t0+34h are gone and later ones remain.
	if _, _, found := full.IdemRecord(tenant, "key-0"); found {
		t.Fatal("key-0 (58h old at the end) survived")
	}
	if _, _, found := full.IdemRecord(tenant, "key-29"); !found {
		t.Fatal("key-29 (the final command) was evicted")
	}
}

// The reason the window has an expiry at all: state stays bounded under exactly the traffic the
// docs tell clients to send.
func TestIdemStateIsBoundedUnderKeyedFlood(t *testing.T) {
	s := NewState()
	t0 := int64(1_000_000_000_000_000_000)
	mustApply(t, s, cmd(tenant, "req_a", t0, CreateAccount{Account: alice, Reference: "user_alice"}))
	for i := 0; i < 2000; i++ {
		hash := sha256.Sum256([]byte{byte(i), byte(i >> 8)})
		mustApply(t, s, idemCmd(CommandID(fmt.Sprintf("req_%d", i)),
			t0+int64(i)*hourNanos, fmt.Sprintf("key-%d", i), hash,
			Credit{Account: alice, Currency: usdc, Amount: 1}))
	}
	ts := s.tenants[tenant]
	if len(ts.idem) > 26 || len(ts.idemQueue) > 26 {
		t.Fatalf("after 2000 keyed commands one hour apart, %d records and %d queue entries remain; the window is not draining",
			len(ts.idem), len(ts.idemQueue))
	}
	if len(ts.idem) != len(ts.idemQueue) {
		t.Fatalf("map (%d) and queue (%d) drifted", len(ts.idem), len(ts.idemQueue))
	}
}
