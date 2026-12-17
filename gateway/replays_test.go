package gateway

import (
	"context"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/clobberhq/clobber/engine"
)

// The whole path, on a cell without a projection: an order placed with a key, the engine's hot
// window passing (the cell's clock moves and a later success sweeps), and the retry answered
// byte-identical from the in-process reader, replay header and all. The engine holds the key
// and no bytes at that point (IdemLookup says cold), which is the property the memory model
// depends on.
func TestColdReplayIsByteIdenticalFromTheReader(t *testing.T) {
	cell, s := cellServer(t)
	key, acc := fundedAliceMarket(t, cell, s)
	now := time.Now()
	cell.clock = func() time.Time { return now }

	first := callIdem(s, "POST", "/v1/orders", key, acc, "key-cold-1", bidBody)
	if first.Code != http.StatusCreated {
		t.Fatalf("first placement: %d %s", first.Code, first.Body.String())
	}

	// Six minutes on, an unrelated keyed success sweeps the first record cold.
	now = now.Add(6 * time.Minute)
	if w := callIdem(s, "POST", "/v1/accounts/"+acc+"/credits", key, "", "key-sweep",
		`{ "currency": "USDC", "amount": "1.00" }`); w.Code != http.StatusCreated {
		t.Fatalf("sweeping credit: %d %s", w.Code, w.Body.String())
	}
	var look engine.IdemLookup
	if err := cell.LocalCell().Read(func(st *engine.State) {
		look = st.IdemLookup(engine.TenantID("ten_idem"), "key-cold-1")
	}); err != nil {
		t.Fatal(err)
	}
	if !look.Found || !look.Cold || look.Events != nil {
		t.Fatalf("after the sweep the engine holds %+v; want the key, cold, no events", look)
	}

	second := callIdem(s, "POST", "/v1/orders", key, acc, "key-cold-1", bidBody)
	if second.Code != http.StatusCreated {
		t.Fatalf("cold replay status %d, want the original 201: %s", second.Code, second.Body.String())
	}
	if second.Header().Get("Clobber-Idempotent-Replay") != "true" {
		t.Error("a cold replay must carry Clobber-Idempotent-Replay: true")
	}
	if second.Body.String() != first.Body.String() {
		t.Errorf("cold replay is not byte-identical:\n got %s\nwant %s", second.Body.String(), first.Body.String())
	}
	// Nothing re-executed: the book holds one resting bid, not two.
	if w := call(s, "GET", "/v1/markets/WILL-IT-RAIN-BA/book", key, "", ""); w.Code != http.StatusOK ||
		strings.Count(w.Body.String(), `"0.61"`) != 1 {
		t.Fatalf("book after the cold replay: %d %s", w.Code, w.Body.String())
	}
	// A different body under the cold key is still the contract's 409.
	if w := callIdem(s, "POST", "/v1/orders", key, acc, "key-cold-1",
		strings.Replace(bidBody, `"250"`, `"251"`, 1)); w.Code != http.StatusConflict {
		t.Fatalf("cold key with a different body: %d, want 409: %s", w.Code, w.Body.String())
	}
}

// lateReader answers not-yet for the first n reads, then with the events it was given: the
// projector's ordinary lag, seen from a replay.
type lateReader struct {
	events []engine.Event
	misses int32
	reads  atomic.Int32
}

func (r *lateReader) IdemReplay(context.Context, engine.TenantID, [32]byte) ([]engine.Event, bool, error) {
	if r.reads.Add(1) <= r.misses {
		return nil, false, nil
	}
	return r.events, r.events != nil, nil
}

// With a projection named as the reader, a cold replay waits for it (briefly) and answers from
// it; a reader that never has the row gets the catalog's internal error, whose remedy is the
// retry with the same key, and never a re-execution.
func TestColdReplayWaitsForTheProjectionThenGivesUp(t *testing.T) {
	late := &lateReader{misses: 3}
	cell, err := Open(t.TempDir())
	if err != nil {
		t.Fatalf("new cell: %v", err)
	}
	t.Cleanup(func() { cell.Close() })
	s := NewServer(cell)
	RegisterV1(s, cell, WithReplayReader(late))
	key, acc := fundedAliceMarket(t, cell, s)
	now := time.Now()
	cell.clock = func() time.Time { return now }

	first := callIdem(s, "POST", "/v1/orders", key, acc, "key-late", bidBody)
	if first.Code != http.StatusCreated {
		t.Fatalf("first placement: %d %s", first.Code, first.Body.String())
	}
	// The reader will serve what the engine produced, once it stops missing.
	if err := cell.LocalCell().Read(func(st *engine.State) {
		late.events = st.IdemLookup(engine.TenantID("ten_idem"), "key-late").Events
	}); err != nil {
		t.Fatal(err)
	}
	now = now.Add(6 * time.Minute)
	if w := callIdem(s, "POST", "/v1/accounts/"+acc+"/credits", key, "", "key-sweep-2",
		`{ "currency": "USDC", "amount": "1.00" }`); w.Code != http.StatusCreated {
		t.Fatalf("sweeping credit: %d %s", w.Code, w.Body.String())
	}

	second := callIdem(s, "POST", "/v1/orders", key, acc, "key-late", bidBody)
	if second.Code != http.StatusCreated || second.Body.String() != first.Body.String() {
		t.Fatalf("cold replay through a lagging reader: %d %s", second.Code, second.Body.String())
	}
	if got := late.reads.Load(); got < 4 {
		t.Fatalf("the replay read the projection %d times, want the misses waited out", got)
	}

	// A reader that never has it: the documented internal error, and still no second order.
	late.events, late.misses = nil, 1<<30
	late.reads.Store(0)
	third := callIdem(s, "POST", "/v1/orders", key, acc, "key-late", bidBody)
	if third.Code != http.StatusInternalServerError || !strings.Contains(third.Body.String(), `"internal"`) ||
		!strings.Contains(third.Body.String(), "retry with the same idempotency key") {
		t.Fatalf("cold replay with no row: %d %s", third.Code, third.Body.String())
	}
	if w := call(s, "GET", "/v1/markets/WILL-IT-RAIN-BA/book", key, "", ""); strings.Count(w.Body.String(), `"0.61"`) != 1 {
		t.Fatalf("a failed cold replay re-executed: %s", w.Body.String())
	}
}

// The in-process reader forgets a response after the window plus its grace, and never a
// moment before: a second put under the same key is a no-op.
func TestMemReplaysKeepsTheWindowAndNoMore(t *testing.T) {
	m := newMemReplays()
	tenant := engine.TenantID("ten_mem")
	var k1, k2 [32]byte
	k1[0], k2[0] = 1, 2
	ev := []engine.Event{{Seq: 7}}
	m.put(tenant, k1, ev)
	m.put(tenant, k1, nil) // a duplicate put changes nothing
	if got, ok, _ := m.IdemReplay(context.Background(), tenant, k1); !ok || len(got) != 1 || got[0].Seq != 7 {
		t.Fatalf("read back %+v ok=%v", got, ok)
	}
	if _, ok, _ := m.IdemReplay(context.Background(), tenant, k2); ok {
		t.Fatal("an unknown key answered")
	}
	// Age the first entry past the keep and put another: the sweep on put drops it.
	m.queue[0].at = time.Now().Add(-memReplayKeep - time.Second)
	m.put(tenant, k2, ev)
	if _, ok, _ := m.IdemReplay(context.Background(), tenant, k1); ok {
		t.Fatal("an entry past the window survived the sweep")
	}
	if _, ok, _ := m.IdemReplay(context.Background(), tenant, k2); !ok {
		t.Fatal("the fresh entry is missing")
	}
}
