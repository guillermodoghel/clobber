package router

// The migration hold (CLO-71): a migrating tenant's REST waits for the table to settle instead
// of meeting a halted cell. These drive the Handler through the three table versions the control
// plane publishes (announce with no target, flip with the target named, settle) with httptest
// cells on both ends, and check the four ways a held request can come out: released, past the
// deadline, past the queue bound, or released back to the source by an aborted move.

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/clobberhq/clobber/controlplane/routing"
	"github.com/clobberhq/clobber/engine"
	"github.com/clobberhq/clobber/gateway"
)

const holdTenant = engine.TenantID("env_flip")

// holdFx is a Handler with a hold and a flipper on one Holder, in front of a source cell and a
// target cell that each answer their name and count what they served.
type holdFx struct {
	holder  *Holder
	hold    *MigrationHold
	router  *httptest.Server
	source  *httptest.Server
	target  *httptest.Server
	served  map[string]*atomic.Int64
	version uint64
}

func newHoldFx(t *testing.T) *holdFx {
	t.Helper()
	fx := &holdFx{served: map[string]*atomic.Int64{"source": {}, "target": {}}}
	cell := func(name string) *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			fx.served[name].Add(1)
			io.WriteString(w, "from-"+name)
		}))
	}
	fx.source = cell("source")
	fx.target = cell("target")
	t.Cleanup(fx.source.Close)
	t.Cleanup(fx.target.Close)

	fx.holder = NewHolder()
	flipper := NewFlipper(NewInFlightTracker(), NewWSRegistry())
	flipper.Logf = t.Logf
	fx.holder.OnSet(flipper.Handle)
	fx.hold = NewMigrationHold()
	fx.holder.OnSet(fx.hold.Handle)

	handler := &Handler{Holder: fx.holder, Proxies: NewProxies(nil), Hold: fx.hold}
	fx.router = httptest.NewServer(handler)
	t.Cleanup(fx.router.Close)
	fx.publish(t, nil, "cell-source")
	return fx
}

// publish installs the next table version: the tenant on cell, and migrating as given (nil for
// not migrating).
func (fx *holdFx) publish(t *testing.T, migrating *routing.Migration, cell routing.CellID) {
	t.Helper()
	fx.version++
	table := restFlipTable(fx.version, fx.source.URL, fx.target.URL, migrating,
		map[engine.TenantID]routing.CellID{holdTenant: cell})
	if err := fx.holder.Set(table); err != nil {
		t.Fatalf("Set v%d: %v", fx.version, err)
	}
}

func (fx *holdFx) announce(t *testing.T) {
	fx.publish(t, &routing.Migration{From: "cell-source"}, "cell-source")
}

func (fx *holdFx) flip(t *testing.T) {
	fx.publish(t, &routing.Migration{From: "cell-source", To: "cell-target"}, "cell-source")
}

func (fx *holdFx) settle(t *testing.T) {
	fx.publish(t, nil, "cell-target")
}

func (fx *holdFx) retract(t *testing.T) {
	fx.publish(t, nil, "cell-source")
}

// holdResult is one request as the client saw it.
type holdResult struct {
	status int
	body   string
	took   time.Duration
	err    error
}

// fire sends one request with the tenant's key and reports what came back.
func (fx *holdFx) fire(method, path string) holdResult {
	start := time.Now()
	req, err := http.NewRequest(method, fx.router.URL+path, strings.NewReader(`{}`))
	if err != nil {
		return holdResult{err: err}
	}
	req.Header.Set("Authorization", "Bearer "+restFlipKey)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return holdResult{err: err, took: time.Since(start)}
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return holdResult{status: resp.StatusCode, body: string(b), took: time.Since(start)}
}

// waitWaiting polls until n of the tenant's requests are held, or fails after a second.
func (fx *holdFx) waitWaiting(t *testing.T, n int) {
	t.Helper()
	deadline := time.Now().Add(time.Second)
	for fx.hold.Waiting(holdTenant) != n {
		if time.Now().After(deadline) {
			t.Fatalf("waiting: got %d, want %d", fx.hold.Waiting(holdTenant), n)
		}
		time.Sleep(time.Millisecond)
	}
}

func TestHoldReleasesOnSettleAndLandsOnTarget(t *testing.T) {
	fx := newHoldFx(t)
	fx.announce(t)

	// Five requests, GET and POST alike, arrive while the move is announced.
	results := make(chan holdResult, 5)
	for i := 0; i < 5; i++ {
		method := http.MethodGet
		if i%2 == 1 {
			method = http.MethodPost
		}
		go func() { results <- fx.fire(method, "/v1/orders") }()
	}
	fx.waitWaiting(t, 5)

	// The flip names the target; the target is not serving yet, so they stay held.
	fx.flip(t)
	time.Sleep(20 * time.Millisecond)
	if got := fx.hold.Waiting(holdTenant); got != 5 {
		t.Fatalf("waiting after the flip: got %d, want 5 (the flip does not release)", got)
	}
	if got := fx.served["target"].Load(); got != 0 {
		t.Fatalf("the target served %d requests before the table settled", got)
	}

	// The settle releases them, onto the target, and none of them saw an error.
	fx.settle(t)
	for i := 0; i < 5; i++ {
		select {
		case r := <-results:
			if r.err != nil || r.status != http.StatusOK || r.body != "from-target" {
				t.Fatalf("held request came back %d %q err=%v, want 200 from-target", r.status, r.body, r.err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("a held request never came back after the settle")
		}
	}
	if got := fx.served["source"].Load(); got != 0 {
		t.Fatalf("the source served %d requests during the move", got)
	}
	st := fx.hold.Stats()
	if st.Held != 5 || st.Released != 5 || st.Expired != 0 || st.Overflowed != 0 {
		t.Fatalf("stats: %+v, want 5 held, 5 released", st)
	}
	if got := fx.hold.Waiting(holdTenant); got != 0 {
		t.Fatalf("waiting after release: got %d, want 0", got)
	}
}

func TestHoldDeadlineLetsTheRequestThrough(t *testing.T) {
	fx := newHoldFx(t)
	fx.hold.Deadline = 30 * time.Millisecond

	// Announced with no target: past the deadline the request takes what the table gives it,
	// which for a tenant with no reachable cell is cell_unavailable, exactly as before the hold.
	fx.announce(t)
	r := fx.fire(http.MethodGet, "/v1/markets")
	if r.err != nil || r.status != http.StatusServiceUnavailable {
		t.Fatalf("announced, no target, past the deadline: got %d err=%v, want 503", r.status, r.err)
	}
	if r.took < 30*time.Millisecond {
		t.Fatalf("the request came back in %s, before the 30ms deadline", r.took)
	}

	// Flipped with the target named and never settled: past the deadline it goes to the target
	// and takes the target's answer.
	fx.flip(t)
	r = fx.fire(http.MethodGet, "/v1/markets")
	if r.err != nil || r.status != http.StatusOK || r.body != "from-target" {
		t.Fatalf("flipped, past the deadline: got %d %q err=%v, want 200 from-target", r.status, r.body, r.err)
	}
	if r.took < 30*time.Millisecond {
		t.Fatalf("the request came back in %s, before the 30ms deadline", r.took)
	}
	if st := fx.hold.Stats(); st.Expired != 2 || st.Released != 0 {
		t.Fatalf("stats: %+v, want 2 expired", st)
	}
}

func TestHoldQueueBoundSendsTheOverflowStraightThrough(t *testing.T) {
	fx := newHoldFx(t)
	fx.hold.MaxWaiting = 2
	fx.flip(t)

	results := make(chan holdResult, 3)
	for i := 0; i < 3; i++ {
		go func() { results <- fx.fire(http.MethodGet, "/v1/markets") }()
	}
	// One of the three does not wait: the queue is full, so it goes to the target at once.
	select {
	case r := <-results:
		if r.err != nil || r.status != http.StatusOK || r.body != "from-target" {
			t.Fatalf("overflow: got %d %q err=%v, want 200 from-target", r.status, r.body, r.err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("no request overflowed the bound of 2")
	}
	fx.waitWaiting(t, 2)
	if st := fx.hold.Stats(); st.Overflowed != 1 || st.Held != 2 {
		t.Fatalf("stats: %+v, want 1 overflowed, 2 held", st)
	}

	fx.settle(t)
	for i := 0; i < 2; i++ {
		select {
		case r := <-results:
			if r.err != nil || r.status != http.StatusOK || r.body != "from-target" {
				t.Fatalf("held: got %d %q err=%v, want 200 from-target", r.status, r.body, r.err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("a held request never came back after the settle")
		}
	}
}

func TestHoldRetractedMigrationReleasesToTheSource(t *testing.T) {
	fx := newHoldFx(t)
	fx.announce(t)

	results := make(chan holdResult, 1)
	go func() { results <- fx.fire(http.MethodPost, "/v1/orders") }()
	fx.waitWaiting(t, 1)

	// The abort rule's publish: Migrating cleared, Tenants unchanged. The request lands where
	// the tenant still is.
	fx.retract(t)
	select {
	case r := <-results:
		if r.err != nil || r.status != http.StatusOK || r.body != "from-source" {
			t.Fatalf("retracted: got %d %q err=%v, want 200 from-source", r.status, r.body, r.err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("the held request never came back after the retraction")
	}
	if st := fx.hold.Stats(); st.Released != 1 {
		t.Fatalf("stats: %+v, want 1 released", st)
	}
}

func TestHoldNotMigratingDoesNotWait(t *testing.T) {
	fx := newHoldFx(t)
	r := fx.fire(http.MethodGet, "/v1/markets")
	if r.err != nil || r.status != http.StatusOK || r.body != "from-source" {
		t.Fatalf("got %d %q err=%v, want 200 from-source", r.status, r.body, r.err)
	}
	if st := fx.hold.Stats(); st.Held != 0 {
		t.Fatalf("stats: %+v, want nothing held", st)
	}
	if got := fx.hold.Wait(context.Background(), fx.holder, holdTenant); got != HoldNotNeeded {
		t.Fatalf("Wait: got %d, want HoldNotNeeded", got)
	}
}

func TestHoldCanceledContextStopsWaiting(t *testing.T) {
	fx := newHoldFx(t)
	fx.announce(t)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan HoldOutcome, 1)
	go func() { done <- fx.hold.Wait(ctx, fx.holder, holdTenant) }()
	fx.waitWaiting(t, 1)
	cancel()
	select {
	case got := <-done:
		if got != HoldCanceled {
			t.Fatalf("Wait: got %d, want HoldCanceled", got)
		}
	case <-time.After(time.Second):
		t.Fatal("Wait did not return on a canceled context")
	}
	if got := fx.hold.Waiting(holdTenant); got != 0 {
		t.Fatalf("waiting after cancel: got %d, want 0", got)
	}
}

// The flipper must not treat the announce as the flip: nothing has moved yet.
func TestFlipIgnoresTheAnnounceAndFiresOnTheTarget(t *testing.T) {
	v1 := restFlipTable(1, "http://s", "http://t", nil, map[engine.TenantID]routing.CellID{holdTenant: "cell-source"})
	v2 := restFlipTable(2, "http://s", "http://t", &routing.Migration{From: "cell-source"}, map[engine.TenantID]routing.CellID{holdTenant: "cell-source"})
	v3 := restFlipTable(3, "http://s", "http://t", &routing.Migration{From: "cell-source", To: "cell-target"}, map[engine.TenantID]routing.CellID{holdTenant: "cell-source"})
	v4 := restFlipTable(4, "http://s", "http://t", nil, map[engine.TenantID]routing.CellID{holdTenant: "cell-target"})
	if flipped(v1, v2, holdTenant) {
		t.Fatal("the announce (no target) counted as a flip")
	}
	if !flipped(v2, v3, holdTenant) {
		t.Fatal("naming the target did not count as the flip")
	}
	if flipped(v3, v4, holdTenant) {
		t.Fatal("the settle counted as a second flip")
	}
	if _, aborted := abortedMigration(v2, v1, holdTenant); !aborted {
		t.Fatal("retracting the announce did not read as an aborted migration")
	}
}

// TestHoldHonoursTheTablesDeadlineForTheTenant: a Migrating entry carrying HoldDeadlineMs bounds
// the hold for that tenant instead of holdDeadline. A request stays held well past the 250 ms
// default, through the drain publish that carries the same bound, and is released by the settle
// rather than by the timer.
func TestHoldHonoursTheTablesDeadlineForTheTenant(t *testing.T) {
	fx := newHoldFx(t)
	fx.publish(t, &routing.Migration{From: "cell-source", HoldDeadlineMs: 2000}, "cell-source")

	results := make(chan holdResult, 1)
	go func() { results <- fx.fire(http.MethodPost, "/v1/orders") }()
	fx.waitWaiting(t, 1)

	// Well past the router's own default: still held, nothing served.
	time.Sleep(400 * time.Millisecond)
	if got := fx.hold.Waiting(holdTenant); got != 1 {
		t.Fatalf("waiting after 400ms: got %d, want 1 (the table's 2000 ms bound, not the 250 ms default)", got)
	}
	select {
	case r := <-results:
		t.Fatalf("the request came back after %s with %d %q, want it still held", r.took, r.status, r.body)
	default:
	}

	// The drain publish carries the bound over; still held.
	fx.publish(t, &routing.Migration{From: "cell-source", To: "cell-target", HoldDeadlineMs: 2000}, "cell-source")
	time.Sleep(20 * time.Millisecond)
	if got := fx.hold.Waiting(holdTenant); got != 1 {
		t.Fatalf("waiting after the flip: got %d, want 1", got)
	}
	if got := fx.served["target"].Load(); got != 0 {
		t.Fatalf("the target served %d requests before the table settled", got)
	}

	// The settle releases it onto the target, well before the 2 s bound.
	fx.settle(t)
	select {
	case r := <-results:
		if r.err != nil || r.status != http.StatusOK || r.body != "from-target" {
			t.Fatalf("released: got %d %q err=%v, want 200 from-target", r.status, r.body, r.err)
		}
		if r.took < 400*time.Millisecond || r.took >= 2*time.Second {
			t.Fatalf("the request took %s, want between the 400 ms it was held and the 2 s bound", r.took)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("the held request never came back after the settle")
	}
	if st := fx.hold.Stats(); st.Held != 1 || st.Released != 1 || st.Expired != 0 {
		t.Fatalf("stats: %+v, want 1 held, 1 released, 0 expired", st)
	}
}

// TestHoldTablesDeadlineShorterThanTheDefaultExpiresSooner: the table's bound is the bound in
// both directions, so a move that asks for less than 250 ms gets less.
func TestHoldTablesDeadlineShorterThanTheDefaultExpiresSooner(t *testing.T) {
	fx := newHoldFx(t)
	fx.publish(t, &routing.Migration{From: "cell-source", To: "cell-target", HoldDeadlineMs: 30}, "cell-source")

	r := fx.fire(http.MethodGet, "/v1/markets")
	if r.err != nil || r.status != http.StatusOK || r.body != "from-target" {
		t.Fatalf("past the table's deadline: got %d %q err=%v, want 200 from-target", r.status, r.body, r.err)
	}
	if r.took < 30*time.Millisecond || r.took >= 250*time.Millisecond {
		t.Fatalf("the request took %s, want at least the table's 30 ms and under the 250 ms default", r.took)
	}
	if st := fx.hold.Stats(); st.Expired != 1 || st.Released != 0 {
		t.Fatalf("stats: %+v, want 1 expired", st)
	}
}

// TestHoldCellWideHoldsTheHeldTenantsAndReleasesThemTogether is the shape the control plane
// publishes for a whole cell (CLO-144, controlplane/hold.go): one table carrying
// Migrating{From: c, To: ""} for two of a cell's three tenants, then one table without the
// entries. Both held tenants' REST waits, the third tenant's does not wait at all, and the one
// publish releases both queues onto the cell they never left. The held tenants' WebSockets
// are closed with the migrating close code by the flipper (flip.go) and resync; that path is
// unchanged by the cell-wide hold and not exercised here.
func TestHoldCellWideHoldsTheHeldTenantsAndReleasesThemTogether(t *testing.T) {
	fx := newHoldFx(t)
	keys := map[engine.TenantID]string{
		"env_a": "ck_test_aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa01",
		"env_b": "ck_test_bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb01",
		"env_c": "ck_test_cccccccccccccccccccccccccccccccc01",
	}
	publish := func(migrating map[engine.TenantID]routing.Migration) {
		t.Helper()
		fx.version++
		tbl := routing.Table{
			Version:   fx.version,
			Cells:     []routing.Cell{{ID: "cell-source", Region: "us-east", Kind: routing.CellShared, RouterURL: fx.source.URL}},
			Tenants:   map[engine.TenantID]routing.CellID{},
			Keys:      map[[32]byte]engine.TenantID{},
			Migrating: migrating,
		}
		for tenant, key := range keys {
			tbl.Tenants[tenant] = "cell-source"
			tbl.Keys[gateway.HashKey(key)] = tenant
		}
		if err := fx.holder.Set(tbl); err != nil {
			t.Fatalf("Set v%d: %v", fx.version, err)
		}
	}
	fire := func(key string) holdResult {
		start := time.Now()
		req, err := http.NewRequest(http.MethodPost, fx.router.URL+"/v1/orders", strings.NewReader(`{}`))
		if err != nil {
			return holdResult{err: err}
		}
		req.Header.Set("Authorization", "Bearer "+key)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return holdResult{err: err, took: time.Since(start)}
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return holdResult{status: resp.StatusCode, body: string(b), took: time.Since(start)}
	}
	waiting := func(tenant engine.TenantID, n int) {
		t.Helper()
		deadline := time.Now().Add(time.Second)
		for fx.hold.Waiting(tenant) != n {
			if time.Now().After(deadline) {
				t.Fatalf("waiting for %s: got %d, want %d", tenant, fx.hold.Waiting(tenant), n)
			}
			time.Sleep(time.Millisecond)
		}
	}

	publish(map[engine.TenantID]routing.Migration{})

	// The hold: two tenants, the cell they sit on as From, no target, one version.
	publish(map[engine.TenantID]routing.Migration{
		"env_a": {From: "cell-source", HoldDeadlineMs: 15000},
		"env_b": {From: "cell-source", HoldDeadlineMs: 15000},
	})
	held := make(chan holdResult, 2)
	go func() { held <- fire(keys["env_a"]) }()
	go func() { held <- fire(keys["env_b"]) }()
	waiting("env_a", 1)
	waiting("env_b", 1)

	// The third tenant on the same cell is not in the hold and does not wait.
	r := fire(keys["env_c"])
	if r.err != nil || r.status != http.StatusOK || r.body != "from-source" {
		t.Fatalf("the unheld tenant: got %d %q err=%v, want 200 from-source", r.status, r.body, r.err)
	}
	if got := fx.hold.Waiting("env_c"); got != 0 {
		t.Fatalf("the unheld tenant has %d requests waiting", got)
	}
	if st := fx.hold.Stats(); st.Held != 2 {
		t.Fatalf("stats before the release: %+v, want 2 held", st)
	}

	// The release: the entries gone, Tenants as they were, one version. Both queues open.
	publish(map[engine.TenantID]routing.Migration{})
	for i := 0; i < 2; i++ {
		select {
		case r := <-held:
			if r.err != nil || r.status != http.StatusOK || r.body != "from-source" {
				t.Fatalf("a held request came back %d %q err=%v, want 200 from-source", r.status, r.body, r.err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("a held request never came back after the release")
		}
	}
	st := fx.hold.Stats()
	if st.Held != 2 || st.Released != 2 || st.Expired != 0 || st.Overflowed != 0 {
		t.Fatalf("stats: %+v, want 2 held, 2 released", st)
	}
	if got := fx.served["source"].Load(); got != 3 {
		t.Fatalf("the cell served %d requests, want 3", got)
	}
}
