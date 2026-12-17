package engine

import (
	"bytes"
	"crypto/sha256"
	"reflect"
	"testing"

	stderrors "errors"
	"fmt"
	"github.com/clobberhq/clobber/errors"
	"runtime"
)

// The engine's idempotency arbitration, per docs/DECISIONS.md M1 slice 3: the record is tenant
// state written by the command that succeeded, a repeat with the same request hash answers with
// the stored events and the ErrIdemReplay sentinel, a repeat with a different hash is the
// contract's idempotency_key_reused, and neither repeat consumes a sequence or moves anything.

func idemCmd(id CommandID, at int64, key string, hash [32]byte, body CommandBody) Command {
	c := cmd(tenant, id, at, body)
	c.IdemKey = key
	c.RequestHash = hash
	return c
}

func TestIdempotencyArbitration(t *testing.T) {
	s := NewState()
	mustApply(t, s, cmd(tenant, "req_a", 1, CreateAccount{Account: alice, Reference: "user_alice"}))

	hash := sha256.Sum256([]byte("POST /credits body"))
	original := mustApply(t, s, idemCmd("req_1", 2, "key-1", hash,
		Credit{Account: alice, Currency: usdc, Amount: 100000}))
	balance := s.Ledger().Balance(tenant, alice, Cash(usdc)).Total

	// Same key, same hash: the stored events come back under the sentinel, nothing re-executes.
	replayed, err := s.Apply(idemCmd("req_2", 3, "key-1", hash,
		Credit{Account: alice, Currency: usdc, Amount: 100000}))
	if err != ErrIdemReplay {
		t.Fatalf("duplicate apply returned %v, want ErrIdemReplay", err)
	}
	if !reflect.DeepEqual(replayed, original) {
		t.Errorf("replayed events differ from the stored ones:\n got %#v\nwant %#v", replayed, original)
	}
	if got := s.Ledger().Balance(tenant, alice, Cash(usdc)).Total; got != balance {
		t.Errorf("a replay moved money: %d, want %d", got, balance)
	}

	// Same key, different hash: the contract's 409, and still nothing moves.
	otherHash := sha256.Sum256([]byte("POST /credits a different body"))
	if _, err := s.Apply(idemCmd("req_3", 4, "key-1", otherHash,
		Credit{Account: alice, Currency: usdc, Amount: 999999})); errors.CodeOf(err) != errors.CodeIdempotencyKeyReused {
		t.Fatalf("hash mismatch returned %v, want idempotency_key_reused", err)
	}
	if got := s.Ledger().Balance(tenant, alice, Cash(usdc)).Total; got != balance {
		t.Errorf("a reused key moved money: %d, want %d", got, balance)
	}

	// Neither outcome consumed a sequence: the next real command follows the original directly.
	next := mustApply(t, s, cmd(tenant, "req_4", 5, Credit{Account: alice, Currency: usdc, Amount: 1}))
	if want := original[0].Seq + 1; next[0].Seq != want {
		t.Errorf("seq after arbitration = %d, want %d: a rejection or replay consumed a sequence",
			next[0].Seq, want)
	}
}

// Only successful commands record: a retry after a rejection must re-execute honestly rather
// than replay the stale error at a caller who fixed their balance.
func TestFailedCommandsRecordNothing(t *testing.T) {
	s := NewState()
	mustApply(t, s, cmd(tenant, "req_a", 1, CreateAccount{Account: alice, Reference: "user_alice"}))

	hash := sha256.Sum256([]byte("debit"))
	if _, err := s.Apply(idemCmd("req_1", 2, "key-1", hash,
		Credit{Account: alice, Currency: usdc, Amount: -50})); err == nil {
		t.Fatal("an overdraft succeeded")
	}

	// The caller funds the account and retries the identical request: it executes.
	mustApply(t, s, cmd(tenant, "req_2", 3, Credit{Account: alice, Currency: usdc, Amount: 100}))
	if _, err := s.Apply(idemCmd("req_3", 4, "key-1", hash,
		Credit{Account: alice, Currency: usdc, Amount: -50})); err != nil {
		t.Fatalf("retry after a rejection did not re-execute: %v", err)
	}
	if got := s.Ledger().Balance(tenant, alice, Cash(usdc)).Total; got != 50 {
		t.Errorf("balance = %d, want 50", got)
	}
}

// The record is part of tenant state, so a snapshot carries it and a restored cell arbitrates a
// journaled duplicate exactly as the original would: the migration-window promise.
func TestIdempotencyRecordsSurviveASnapshot(t *testing.T) {
	s := busyState(t)

	restored := roundTripState(t, s)
	// busyState placed the crossing buy under key idem-cross; the restored cell must replay it.
	events, err := restored.Apply(idemCmd("req_dup", 99, "idem-cross", idemCrossHash,
		place(PlaceOrder{Order: "o2", Account: alice, Side: SideBuy, Price: 40, Qty: 100})))
	if err != ErrIdemReplay {
		t.Fatalf("restored cell answered a duplicate with %v, want ErrIdemReplay", err)
	}
	want, werr := s.Apply(idemCmd("req_dup", 99, "idem-cross", idemCrossHash,
		place(PlaceOrder{Order: "o2", Account: alice, Side: SideBuy, Price: 40, Qty: 100})))
	if werr != ErrIdemReplay || !reflect.DeepEqual(events, want) {
		t.Errorf("restored replay differs from the original's:\n got %#v\nwant %#v", events, want)
	}

	// And a mismatched hash is refused on both, identically.
	bad := sha256.Sum256([]byte("not the original request"))
	if _, err := restored.Apply(idemCmd("req_bad", 100, "idem-cross", bad,
		Credit{Account: alice, Currency: usdc, Amount: 1})); errors.CodeOf(err) != errors.CodeIdempotencyKeyReused {
		t.Errorf("restored cell answered a mismatch with %v, want idempotency_key_reused", err)
	}
}

func roundTripState(t *testing.T, s *State) *State {
	t.Helper()
	restored, _, err := RestoreState(bytes.NewReader(snapshotBytes(t, s, 1)))
	if err != nil {
		t.Fatalf("restore: %v", err)
	}
	return restored
}

// The 2026-08-17 OOM's fence, part one: the record must hold its events ENCODED, byte for byte
// what EncodeEvent produces, and give back equal events on replay. If the decoded object graph
// ever sneaks back into the record, this fails before the sandbox falls over.
func TestIdemRecordsHoldTheirEventsEncoded(t *testing.T) {
	s := tradingState(t, quickstartMarket())
	mustApply(t, s, cmd(tenant, "req_maker", 10, place(PlaceOrder{
		Order: "ord_maker", Account: alice, Side: SideBuy, Price: 61, Qty: 50,
	})))
	events := mustApply(t, s, idemCmd("req_cross", 11, "key_cross", [32]byte{1}, place(PlaceOrder{
		Order: "ord_cross", Account: bob, Side: SideSell, Price: 61, Qty: 50,
	})))
	if len(events) < 3 {
		t.Fatalf("the cross produced %d events, expected a rich set", len(events))
	}

	ts := s.tenants[tenant]
	rec, ok := ts.idem[hashIdemKey("key_cross")]
	if !ok {
		t.Fatal("no record for key_cross")
	}
	var want []byte
	var err error
	for _, ev := range events {
		if want, err = EncodeEvent(want, ev); err != nil {
			t.Fatalf("encode: %v", err)
		}
	}
	if got := ts.span(rec); !bytes.Equal(got, want) || rec.NumEvents != uint32(len(events)) {
		t.Fatalf("record holds %d bytes for %d events, want the exact %d byte encoding of %d",
			len(got), rec.NumEvents, len(want), len(events))
	}

	// And the replay hit returns the same events, decoded fresh.
	replayed, err := s.Apply(idemCmd("req_cross", 12, "key_cross", [32]byte{1}, place(PlaceOrder{
		Order: "ord_cross", Account: bob, Side: SideSell, Price: 61, Qty: 50,
	})))
	if !stderrors.Is(err, ErrIdemReplay) {
		t.Fatalf("replay gave %v, want ErrIdemReplay", err)
	}
	if !reflect.DeepEqual(replayed, events) {
		t.Fatalf("replayed events differ:\n got %+v\nwant %+v", replayed, events)
	}
}

// Part two: what a record COSTS. The sandbox died holding a day of bot orders as live object
// graphs; this measures the marginal heap of keeping records at all (the same command stream
// with and without idempotency keys) and pins it under a ceiling. Measured on 2026-08-17 with
// the encoded form: ~810 bytes per crossing-order record. The fence sits at 1500: the object
// graph form cannot fit under it by construction, every string field and interface body being
// its own allocation across a dozen events per record.
func TestIdemRecordFootprintStaysFlat(t *testing.T) {
	if testing.Short() {
		t.Skip("memory measurement, not for -short")
	}
	const n = 8000
	run := func(withKeys bool) float64 {
		s := tradingState(t, quickstartMarket())
		// The stream crosses n times at 0.61: fund both sides far past what tradingState gives.
		mustApply(t, s, cmd(tenant, "req_fund_a", 5, Credit{Account: alice, Currency: usdc, Amount: 100_000_000}))
		mustApply(t, s, cmd(tenant, "req_fund_b", 6, Credit{Account: bob, Currency: usdc, Amount: 100_000_000}))
		runtime.GC()
		var before runtime.MemStats
		runtime.ReadMemStats(&before)
		for i := 0; i < n; i++ {
			maker := cmd(tenant, CommandID(fmt.Sprintf("req_m%d", i)), int64(10+2*i), place(PlaceOrder{
				Order: OrderID(fmt.Sprintf("ord_m%d", i)), Account: alice,
				Side: SideBuy, Price: 61, Qty: 1,
			}))
			taker := cmd(tenant, CommandID(fmt.Sprintf("req_t%d", i)), int64(11+2*i), place(PlaceOrder{
				Order: OrderID(fmt.Sprintf("ord_t%d", i)), Account: bob,
				Side: SideSell, Price: 61, Qty: 1,
			}))
			if withKeys {
				maker.IdemKey, maker.RequestHash = fmt.Sprintf("key_m%d", i), [32]byte{byte(i)}
				taker.IdemKey, taker.RequestHash = fmt.Sprintf("key_t%d", i), [32]byte{byte(i), 1}
			}
			mustApply(t, s, maker)
			mustApply(t, s, taker)
		}
		runtime.GC()
		var after runtime.MemStats
		runtime.ReadMemStats(&after)
		runtime.KeepAlive(s)
		return float64(after.HeapAlloc) - float64(before.HeapAlloc)
	}

	perRecord := (run(true) - run(false)) / (2 * n)
	t.Logf("marginal cost per idempotency record: %.0f bytes", perRecord)
	if perRecord > 1500 {
		t.Fatalf("a record costs %.0f bytes of heap, over the 1500 byte fence: "+
			"are events being kept as structs again?", perRecord)
	}
}

// Part three: what a record costs the COLLECTOR, which is a different question from what it
// costs the heap and the one that actually took the sandbox down on 2026-08-28. Mark work is
// paid per object found and greyed, not per byte: 1.2 million records holding a string key and
// a slice of encoded events each were four million tiny objects, and marking them pinned both
// cores of a cell that was answering fourteen commands a second. The heap fence above was green
// throughout, because bytes were never the problem.
//
// So this measures live objects (mallocs minus frees) the same way, and pins the marginal cost
// of a record near zero. It can be near zero because the window is pointer free: the map keys
// its records by hash, the records name their events by arena coordinates, and a megabyte of
// chunk holds a thousand of them. The old shape cannot pass this by construction.
func TestIdemWindowCostsTheCollectorNothing(t *testing.T) {
	if testing.Short() {
		t.Skip("memory measurement, not for -short")
	}
	const n = 8000
	run := func(withKeys bool) float64 {
		s := tradingState(t, quickstartMarket())
		mustApply(t, s, cmd(tenant, "req_fund_a", 5, Credit{Account: alice, Currency: usdc, Amount: 100_000_000}))
		mustApply(t, s, cmd(tenant, "req_fund_b", 6, Credit{Account: bob, Currency: usdc, Amount: 100_000_000}))
		runtime.GC()
		var before runtime.MemStats
		runtime.ReadMemStats(&before)
		for i := 0; i < n; i++ {
			maker := cmd(tenant, CommandID(fmt.Sprintf("req_m%d", i)), int64(10+2*i), place(PlaceOrder{
				Order: OrderID(fmt.Sprintf("ord_m%d", i)), Account: alice,
				Side: SideBuy, Price: 61, Qty: 1,
			}))
			taker := cmd(tenant, CommandID(fmt.Sprintf("req_t%d", i)), int64(11+2*i), place(PlaceOrder{
				Order: OrderID(fmt.Sprintf("ord_t%d", i)), Account: bob,
				Side: SideSell, Price: 61, Qty: 1,
			}))
			if withKeys {
				maker.IdemKey, maker.RequestHash = fmt.Sprintf("key_m%d", i), [32]byte{byte(i)}
				taker.IdemKey, taker.RequestHash = fmt.Sprintf("key_t%d", i), [32]byte{byte(i), 1}
			}
			mustApply(t, s, maker)
			mustApply(t, s, taker)
		}
		runtime.GC()
		var after runtime.MemStats
		runtime.ReadMemStats(&after)
		runtime.KeepAlive(s)
		return float64(after.Mallocs-after.Frees) - float64(before.Mallocs-before.Frees)
	}

	perRecord := (run(true) - run(false)) / (2 * n)
	t.Logf("marginal live objects per idempotency record: %.3f", perRecord)
	// A chunk per thousand records, plus the map's own growth, is the whole cost. The string
	// key and the per record slice were two objects each on their own.
	if perRecord > 0.2 {
		t.Fatalf("a record costs %.3f live objects, over the 0.2 fence: is the window holding "+
			"pointers again (a string key, a slice per record)?", perRecord)
	}
}

// And the same property structurally, so it fails at the moment someone writes the pointer
// rather than at the next measurement: neither half of the window may contain a pointer, or the
// collector starts walking it again. A map whose key and value are both pointer free is a map
// the mark phase skips entirely, which is the whole trick.
func TestIdemWindowIsPointerFree(t *testing.T) {
	for _, typ := range []reflect.Type{reflect.TypeOf(idemRecord{}), reflect.TypeOf(idemEntry{})} {
		if path := findPointer(typ, typ.Name()); path != "" {
			t.Fatalf("%s is not pointer free: %s. The garbage collector walks every live "+
				"record on every mark, and there are millions of them.", typ.Name(), path)
		}
	}
}

// findPointer names the first field the collector would have to follow, or "" if there is none.
func findPointer(typ reflect.Type, path string) string {
	switch typ.Kind() {
	case reflect.Pointer, reflect.Slice, reflect.Map, reflect.String,
		reflect.Interface, reflect.Chan, reflect.Func, reflect.UnsafePointer:
		return path + " is a " + typ.Kind().String()
	case reflect.Array:
		return findPointer(typ.Elem(), path+"[]")
	case reflect.Struct:
		for i := 0; i < typ.NumField(); i++ {
			f := typ.Field(i)
			if p := findPointer(f.Type, path+"."+f.Name); p != "" {
				return p
			}
		}
	}
	return ""
}

// clobber_idem_records and clobber_idem_bytes (CLO-17) are read straight off this state, so the
// reader has to agree with a window built by hand: N keys is N records, and the bytes are exactly
// the sum of what EncodeEvent wrote for each one, not an estimate.
func TestIdemStatsMatchAHandBuiltWindow(t *testing.T) {
	s := NewState()
	mustApply(t, s, cmd(tenant, "req_a", 1, CreateAccount{Account: alice, Reference: "user_alice"}))

	if records, bytesUsed := s.IdemStats(tenant); records != 0 || bytesUsed != 0 {
		t.Fatalf("empty window reads (%d, %d), want (0, 0)", records, bytesUsed)
	}

	const n = 5
	var wantBytes int
	for i := 0; i < n; i++ {
		hash := sha256.Sum256([]byte(fmt.Sprintf("credit %d", i)))
		events := mustApply(t, s, idemCmd(CommandID(fmt.Sprintf("req_%d", i)), int64(2+i),
			fmt.Sprintf("key-%d", i), hash, Credit{Account: alice, Currency: usdc, Amount: 1}))
		var enc []byte
		var err error
		for _, ev := range events {
			if enc, err = EncodeEvent(enc, ev); err != nil {
				t.Fatalf("encode: %v", err)
			}
		}
		wantBytes += len(enc)
	}

	records, bytesUsed := s.IdemStats(tenant)
	if records != n {
		t.Errorf("records = %d, want %d", records, n)
	}
	if bytesUsed != wantBytes {
		t.Errorf("bytes = %d, want %d (the sum of what EncodeEvent wrote for each record)", bytesUsed, wantBytes)
	}

	if records, bytesUsed := s.IdemStats("no_such_tenant"); records != 0 || bytesUsed != 0 {
		t.Errorf("unknown tenant reads (%d, %d), want (0, 0)", records, bytesUsed)
	}
}

// The arena has to give memory back, or the window is a leak with extra steps. Records are
// appended in queue order and the sweep drains that queue from the front, so the chunks die in
// order too and each one goes back to the allocator whole, without copying a byte of the
// survivors. The records that outlive the sweep must still answer their retries afterwards.
func TestIdemArenaGivesChunksBackAsTheWindowSweeps(t *testing.T) {
	s := tradingState(t, quickstartMarket())
	// Small chunks, so the hot window's worth of records spans several and there is
	// something to give back long before anything expires.
	s.tenants[tenant].arena.chunkBytes = 16 << 10
	mustApply(t, s, cmd(tenant, "req_fund_a", 5, Credit{Account: alice, Currency: usdc, Amount: 100_000_000}))
	mustApply(t, s, cmd(tenant, "req_fund_b", 6, Credit{Account: bob, Currency: usdc, Amount: 100_000_000}))

	// Crossing pairs, a second apart, so the records are the fat ones a real cell holds and the
	// whole run sits well inside the 24 hour window, and well past the hot one: the run is
	// over an hour long, so by its end most records have cooled and let their chunks go.
	const n = 2000
	const second = int64(1_000_000_000)
	for i := 0; i < n; i++ {
		maker := cmd(tenant, CommandID(fmt.Sprintf("req_m%d", i)), int64(2*i)*second, place(PlaceOrder{
			Order: OrderID(fmt.Sprintf("ord_m%d", i)), Account: alice,
			Side: SideBuy, Price: 61, Qty: 1,
		}))
		taker := cmd(tenant, CommandID(fmt.Sprintf("req_t%d", i)), int64(2*i+1)*second, place(PlaceOrder{
			Order: OrderID(fmt.Sprintf("ord_t%d", i)), Account: bob,
			Side: SideSell, Price: 61, Qty: 1,
		}))
		maker.IdemKey, maker.RequestHash = fmt.Sprintf("key_m%d", i), [32]byte{byte(i), byte(i >> 8)}
		taker.IdemKey, taker.RequestHash = fmt.Sprintf("key_t%d", i), [32]byte{byte(i), byte(i >> 8), 1}
		mustApply(t, s, maker)
		mustApply(t, s, taker)
	}
	ts := s.tenants[tenant]
	filled, base := ts.arena.liveChunks(), ts.arena.firstChunk()
	if filled < 2 {
		t.Fatalf("%d records filled %d chunks; the test needs more than one to have "+
			"anything to reclaim", n, filled)
	}
	if len(ts.idem) != 2*n {
		t.Fatalf("the window holds %d records, want %d", len(ts.idem), 2*n)
	}
	// Cooling already gave chunks back: the records older than the hot window are all still
	// here, arbitrating, and the chunks that held only their bytes are gone.
	if base == 0 {
		t.Fatal("an hour of records cooled and the arena gave nothing back")
	}
	if ts.idemHot == 0 || ts.idemHot >= len(ts.idemQueue) {
		t.Fatalf("hot head at %d of %d; want a cold prefix and a hot tail", ts.idemHot, len(ts.idemQueue))
	}
	for i, entry := range ts.idemQueue {
		rec := ts.idem[entry.key]
		if cold := ts.cold(rec); cold != (i < ts.idemHot) {
			t.Fatalf("record %d: cold=%v with the hot head at %d", i, cold, ts.idemHot)
		}
	}
	if l := s.IdemLookup(tenant, "key_m0"); !l.Found || !l.Cold {
		t.Fatalf("the oldest record: %+v, want found and cold", l)
	}
	if l := s.IdemLookup(tenant, fmt.Sprintf("key_t%d", n-1)); !l.Found || l.Cold || len(l.Events) == 0 {
		t.Fatalf("the newest record: %+v, want found, hot, with events", l)
	}

	// One command a day later expires every one of them, and the arena goes back whole: the
	// only chunk left is the one this command's own record opened.
	last := cmd(tenant, "req_last", int64(2*n)*second+idemWindowNanos, place(PlaceOrder{
		Order: "ord_last", Account: alice, Side: SideBuy, Price: 61, Qty: 1,
	}))
	last.IdemKey, last.RequestHash = "key_last", [32]byte{9, 9}
	mustApply(t, s, last)
	if len(ts.idem) != 1 || len(ts.idemQueue) != 1 {
		t.Fatalf("after the sweep the window holds %d records in a queue of %d, want 1 and 1",
			len(ts.idem), len(ts.idemQueue))
	}
	if got := ts.arena.liveChunks(); got != 1 {
		t.Fatalf("the arena kept %d chunks for one record, want 1", got)
	}
	if got := ts.arena.firstChunk(); got != base+uint32(filled) {
		t.Fatalf("the arena dropped %d chunks, want the %d that died", got-base, filled)
	}

	// The survivor still replays, out of the chunk the sweep left standing.
	evs, hash, ok := s.IdemRecord(tenant, "key_last")
	if !ok || len(evs) == 0 || hash != [32]byte{9, 9} {
		t.Fatalf("the surviving record does not answer: %d events, ok=%v", len(evs), ok)
	}
}

// The arena's layout is derived state and must never reach the snapshot: two states holding the
// same window in different chunkings write the same bytes, hash the same, report the same stats
// and replay the same events, and a restore, which repacks the bytes into fresh chunks, writes
// those same bytes again. That is the property CLO-69 has to keep when the chunks move to a
// mapped file, stated here while the heap is the only backing so the file has something to be
// held to.
func TestIdemArenaLayoutNeverReachesTheSnapshot(t *testing.T) {
	const n = 300
	const second = int64(1_000_000_000)
	build := func(chunkBytes int) *State {
		s := tradingState(t, quickstartMarket())
		s.tenants[tenant].arena.chunkBytes = chunkBytes
		mustApply(t, s, cmd(tenant, "req_fund_a", 5, Credit{Account: alice, Currency: usdc, Amount: 100_000_000}))
		mustApply(t, s, cmd(tenant, "req_fund_b", 6, Credit{Account: bob, Currency: usdc, Amount: 100_000_000}))
		for i := 0; i < n; i++ {
			maker := cmd(tenant, CommandID(fmt.Sprintf("req_m%d", i)), int64(2*i+10)*second, place(PlaceOrder{
				Order: OrderID(fmt.Sprintf("ord_m%d", i)), Account: alice,
				Side: SideBuy, Price: 61, Qty: 1,
			}))
			taker := cmd(tenant, CommandID(fmt.Sprintf("req_t%d", i)), int64(2*i+11)*second, place(PlaceOrder{
				Order: OrderID(fmt.Sprintf("ord_t%d", i)), Account: bob,
				Side: SideSell, Price: 61, Qty: 1,
			}))
			maker.IdemKey, maker.RequestHash = fmt.Sprintf("key_m%d", i), [32]byte{byte(i), byte(i >> 8)}
			taker.IdemKey, taker.RequestHash = fmt.Sprintf("key_t%d", i), [32]byte{byte(i), byte(i >> 8), 1}
			mustApply(t, s, maker)
			mustApply(t, s, taker)
		}
		return s
	}
	big := build(0)         // the production 1 MiB chunks
	small := build(4 << 10) // 4 KiB chunks: the same records spread over many
	if a, b := big.tenants[tenant].arena.liveChunks(), small.tenants[tenant].arena.liveChunks(); a >= b {
		t.Fatalf("the two layouts do not differ: %d chunks against %d, so this test proves nothing", a, b)
	}

	snap := func(s *State) []byte {
		var buf bytes.Buffer
		if err := s.Snapshot(&buf, 42); err != nil {
			t.Fatalf("snapshot: %v", err)
		}
		return buf.Bytes()
	}
	sb, ss := snap(big), snap(small)
	if !bytes.Equal(sb, ss) {
		t.Fatalf("the chunk layout reached the snapshot: %d bytes hashing %x against %d bytes hashing %x",
			len(sb), sha256.Sum256(sb), len(ss), sha256.Sum256(ss))
	}
	// The record count is layout free. The byte count is physical (what the live chunks
	// hold) and the run is longer than the hot window, so the big layout keeps the cold
	// bytes that share a chunk with the hot tail while the small one has given them back:
	// they may differ by at most one production chunk, never by more.
	if rb, bb := big.IdemStats(tenant); true {
		if rs, bs := small.IdemStats(tenant); rb != rs || bb < bs || bb-bs > idemChunkBytes {
			t.Fatalf("IdemStats differ across layouts: (%d, %d) against (%d, %d)", rb, bb, rs, bs)
		}
	}
	if hb, hs := big.Ledger().TenantHash(tenant), small.Ledger().TenantHash(tenant); hb != hs {
		t.Fatalf("the tenant hash differs across layouts: %x against %x", hb, hs)
	}

	restored, _, err := RestoreState(bytes.NewReader(sb))
	if err != nil {
		t.Fatalf("restore: %v", err)
	}
	if got := snap(restored); !bytes.Equal(got, sb) {
		t.Fatalf("a restore repacked the arena and wrote a different snapshot: %x against %x",
			sha256.Sum256(got), sha256.Sum256(sb))
	}

	for i := 0; i < n; i++ {
		for _, key := range []string{fmt.Sprintf("key_m%d", i), fmt.Sprintf("key_t%d", i)} {
			evB, hB, okB := big.IdemRecord(tenant, key)
			evS, hS, okS := small.IdemRecord(tenant, key)
			evR, hR, okR := restored.IdemRecord(tenant, key)
			if !okB || !okS || !okR {
				t.Fatalf("%s: found in big=%v small=%v restored=%v, want all three", key, okB, okS, okR)
			}
			if hB != hS || hB != hR {
				t.Fatalf("%s: request hash differs across arenas", key)
			}
			if !reflect.DeepEqual(evB, evS) || !reflect.DeepEqual(evB, evR) {
				t.Fatalf("%s: the replayed events differ across arenas", key)
			}
		}
	}
}
