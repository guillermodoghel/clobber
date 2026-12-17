package engine

import (
	"bytes"
	"crypto/sha256"
	"reflect"
	"testing"
)

// The hot window: a record keeps its events for idemHotNanos and its key for the whole
// contract window. Inside the hot window a retry replays from the engine; past it the engine
// still says "this already happened" (ErrIdemReplayCold) and holds no bytes for it; past the
// contract window the key is gone and the request re-executes. See docs/DECISIONS.md, "La
// ventana guarda sus claves en el engine y sus respuestas en la proyeccion".
func TestIdemRecordsCoolAfterTheHotWindow(t *testing.T) {
	s := NewState()
	t0 := int64(1_000_000_000_000_000_000)
	const minute = int64(60 * 1_000_000_000)
	mustApply(t, s, cmd(tenant, "req_a", t0, CreateAccount{Account: alice, Reference: "user_alice"}))

	hash := sha256.Sum256([]byte("POST /credits body"))
	first := mustApply(t, s, idemCmd("req_1", t0+1, "key-hot", hash,
		Credit{Account: alice, Currency: usdc, Amount: 100000}))
	if records, bytesUsed := s.IdemStats(tenant); records != 1 || bytesUsed == 0 {
		t.Fatalf("after the original: %d records, %d bytes; want 1 record holding bytes", records, bytesUsed)
	}

	// Four minutes later, from the engine, with the events.
	events, err := s.Apply(idemCmd("req_2", t0+4*minute, "key-hot", hash,
		Credit{Account: alice, Currency: usdc, Amount: 100000}))
	if err != ErrIdemReplay || !reflect.DeepEqual(events, first) {
		t.Fatalf("4 minute retry: err=%v, %d events; want ErrIdemReplay with the original %d", err, len(events), len(first))
	}

	// An unrelated successful command six minutes in sweeps the record cold: key kept, bytes
	// gone, the arena empty but for the sweeping command's own (keyless) nothing.
	mustApply(t, s, cmd(tenant, "req_3", t0+6*minute, Credit{Account: alice, Currency: usdc, Amount: 1}))
	if records, bytesUsed := s.IdemStats(tenant); records != 1 || bytesUsed != 0 {
		t.Fatalf("after cooling: %d records, %d bytes; want the record kept and no bytes", records, bytesUsed)
	}
	events, err = s.Apply(idemCmd("req_4", t0+6*minute+1, "key-hot", hash,
		Credit{Account: alice, Currency: usdc, Amount: 100000}))
	if err != ErrIdemReplayCold || events != nil {
		t.Fatalf("cold retry: err=%v, %d events; want ErrIdemReplayCold and none", err, len(events))
	}
	if l := s.IdemLookup(tenant, "key-hot"); !l.Found || !l.Cold || l.Events != nil || l.RequestHash != hash {
		t.Fatalf("cold lookup: %+v", l)
	}
	// A cold record still refuses a different body under the same key: arbitration is the
	// key's job, not the bytes'.
	other := sha256.Sum256([]byte("a different body"))
	if _, err := s.Apply(idemCmd("req_5", t0+6*minute+2, "key-hot", other,
		Credit{Account: alice, Currency: usdc, Amount: 1})); err == nil || err == ErrIdemReplay || err == ErrIdemReplayCold {
		t.Fatalf("cold record with a different hash answered %v, want the contract's 409", err)
	}
	// Nothing re-executed: one credit of 100000 and one of 1.
	if got := s.Ledger().Balance(tenant, alice, Cash(usdc)).Total; got != 100001 {
		t.Fatalf("balance %d, want 100001: a cold replay must not re-execute", got)
	}

	// Past the contract window the key is gone and the same request executes again.
	mustApply(t, s, cmd(tenant, "req_6", t0+25*hourNanos, Credit{Account: alice, Currency: usdc, Amount: 1}))
	if l := s.IdemLookup(tenant, "key-hot"); l.Found {
		t.Fatalf("the record survived the window: %+v", l)
	}
	if _, err := s.Apply(idemCmd("req_7", t0+25*hourNanos+1, "key-hot", hash,
		Credit{Account: alice, Currency: usdc, Amount: 100000})); err != nil {
		t.Fatalf("post-window retry did not re-execute: %v", err)
	}
}

// A snapshot carries the hot and cold halves as they are: the cold record comes back cold
// (its count, no bytes), the hot one comes back with its events, the restored state writes the
// same bytes again, and both answer exactly as the state that wrote it.
func TestColdRecordsSurviveASnapshotAsCold(t *testing.T) {
	s := NewState()
	t0 := int64(1_000_000_000_000_000_000)
	const minute = int64(60 * 1_000_000_000)
	mustApply(t, s, cmd(tenant, "req_a", t0, CreateAccount{Account: alice, Reference: "user_alice"}))
	hCold := sha256.Sum256([]byte("cold"))
	hHot := sha256.Sum256([]byte("hot"))
	mustApply(t, s, idemCmd("req_c", t0+1, "key-cold", hCold, Credit{Account: alice, Currency: usdc, Amount: 10}))
	// The hot one is written after the cold one has aged out: its own success sweeps.
	hotEvents := mustApply(t, s, idemCmd("req_h", t0+10*minute, "key-hot", hHot, Credit{Account: alice, Currency: usdc, Amount: 20}))
	if l := s.IdemLookup(tenant, "key-cold"); !l.Found || !l.Cold {
		t.Fatalf("the first record did not cool: %+v", l)
	}

	var buf bytes.Buffer
	if err := s.Snapshot(&buf, 7); err != nil {
		t.Fatalf("snapshot: %v", err)
	}
	restored, _, err := RestoreState(bytes.NewReader(buf.Bytes()))
	if err != nil {
		t.Fatalf("restore: %v", err)
	}
	var again bytes.Buffer
	if err := restored.Snapshot(&again, 7); err != nil {
		t.Fatalf("snapshot of the restore: %v", err)
	}
	if !bytes.Equal(buf.Bytes(), again.Bytes()) {
		t.Fatal("the restored state wrote a different snapshot")
	}
	if l := restored.IdemLookup(tenant, "key-cold"); !l.Found || !l.Cold || l.Events != nil {
		t.Fatalf("restored cold record: %+v", l)
	}
	if l := restored.IdemLookup(tenant, "key-hot"); !l.Found || l.Cold || !reflect.DeepEqual(l.Events, hotEvents) {
		t.Fatalf("restored hot record: %+v, want the original %d events", l, len(hotEvents))
	}
	if _, err := restored.Apply(idemCmd("req_c2", t0+10*minute+1, "key-cold", hCold,
		Credit{Account: alice, Currency: usdc, Amount: 10})); err != ErrIdemReplayCold {
		t.Fatalf("restored cold retry: %v, want ErrIdemReplayCold", err)
	}
	if _, err := restored.Apply(idemCmd("req_h2", t0+10*minute+2, "key-hot", hHot,
		Credit{Account: alice, Currency: usdc, Amount: 20})); err != ErrIdemReplay {
		t.Fatalf("restored hot retry: %v, want ErrIdemReplay", err)
	}
	// The keys-only reader sees both as cold, which is all it ever needed.
	keys, _, err := RestoreStateKeysOnly(bytes.NewReader(buf.Bytes()))
	if err != nil {
		t.Fatalf("keys-only restore: %v", err)
	}
	for _, key := range []string{"key-cold", "key-hot"} {
		if l := keys.IdemLookup(tenant, key); !l.Found || !l.Cold {
			t.Fatalf("keys-only %s: %+v, want found and cold", key, l)
		}
	}
}

// EncodeEvents and DecodeEvents are the pair the projection stores a response with; they must
// round trip exactly what the engine emitted.
func TestEventsRoundTripThroughTheCodecPair(t *testing.T) {
	s := NewState()
	t0 := int64(1_000_000_000_000_000_000)
	mustApply(t, s, cmd(tenant, "req_a", t0, CreateAccount{Account: alice, Reference: "user_alice"}))
	events := mustApply(t, s, cmd(tenant, "req_b", t0+1, Credit{Account: alice, Currency: usdc, Amount: 5}))
	enc, err := EncodeEvents(events)
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	back, err := DecodeEvents(enc, len(events))
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	if !reflect.DeepEqual(back, events) {
		t.Fatalf("round trip differs: %+v against %+v", back, events)
	}
	if _, err := DecodeEvents(append(enc, 0), len(events)); err == nil {
		t.Fatal("trailing bytes were accepted")
	}
	// No events is an empty slice, never nil: the projection stores it in a NOT NULL column.
	none, err := EncodeEvents(nil)
	if err != nil || none == nil || len(none) != 0 {
		t.Fatalf("EncodeEvents(nil) = %v, %v; want an empty, non-nil slice", none, err)
	}
	if back, err := DecodeEvents(none, 0); err != nil || len(back) != 0 {
		t.Fatalf("DecodeEvents of nothing: %v, %v", back, err)
	}
}
