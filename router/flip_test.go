package router

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/clobberhq/clobber/controlplane/routing"
	"github.com/clobberhq/clobber/engine"
	"github.com/clobberhq/clobber/feed"
	"github.com/clobberhq/clobber/gateway"
)

// --- REST: grace and new-request-to-target ---

// slowEchoCell starts an httptest cell that blocks every request until release is closed, then
// answers with body, so a test can hold a request open across a flip.
func slowEchoCell(t *testing.T, body string, entered chan<- struct{}, release <-chan struct{}) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if entered != nil {
			entered <- struct{}{}
		}
		if release != nil {
			<-release
		}
		w.Write([]byte(body))
	}))
}

// restFlipKey is the ck_ secret restFlipTable indexes to "env_flip", so a request against a
// Handler built on that table authenticates the same way a real gateway client would.
const restFlipKey = "ck_test_flipflipflipflipflipflipflipflip01"

func restFlipTable(version uint64, sourceURL, targetURL string, migrating *routing.Migration, tenants map[engine.TenantID]routing.CellID) routing.Table {
	t := routing.Table{
		Version: version,
		Cells: []routing.Cell{
			{ID: "cell-source", Region: "us-east", Kind: routing.CellShared, RouterURL: sourceURL},
			{ID: "cell-target", Region: "us-east", Kind: routing.CellShared, RouterURL: targetURL},
		},
		Tenants:   tenants,
		Keys:      map[[32]byte]engine.TenantID{gateway.HashKey(restFlipKey): "env_flip"},
		Migrating: map[engine.TenantID]routing.Migration{},
	}
	if migrating != nil {
		t.Migrating["env_flip"] = *migrating
	}
	return t
}

// getWithKey issues an authenticated GET against url, the way router.Authenticate expects.
func getWithKey(url string) (*http.Response, error) {
	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+restFlipKey)
	return http.DefaultClient.Do(req)
}

func TestFlipRESTRequestStartedBeforeFlipCompletesOnSource(t *testing.T) {
	entered := make(chan struct{})
	release := make(chan struct{})
	source := slowEchoCell(t, "from-source", entered, release)
	defer source.Close()
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("from-target"))
	}))
	defer target.Close()

	holder := NewHolder()
	inFlight := NewInFlightTracker()
	wsRegistry := NewWSRegistry()
	flipper := NewFlipper(inFlight, wsRegistry)
	flipper.Logf = t.Logf
	holder.OnSet(flipper.Handle)

	v1 := restFlipTable(1, source.URL, target.URL, nil, map[engine.TenantID]routing.CellID{"env_flip": "cell-source"})
	if err := holder.Set(v1); err != nil {
		t.Fatalf("Set v1: %v", err)
	}

	handler := &Handler{Holder: holder, Proxies: NewProxies(nil), InFlight: inFlight}
	routerHT := httptest.NewServer(handler)
	defer routerHT.Close()

	var resp *http.Response
	var getErr error
	done := make(chan struct{})
	go func() {
		defer close(done)
		resp, getErr = getWithKey(routerHT.URL + "/whoami")
	}()

	// Wait until the request has actually reached the source cell (in flight, counted), then
	// flip the table: rule (1) starts sending NEW requests to the target, rule (2) leaves this
	// one alone.
	<-entered
	if got := inFlight.Count("env_flip"); got != 1 {
		t.Fatalf("in-flight count before flip: got %d, want 1", got)
	}

	v2 := restFlipTable(2, source.URL, target.URL,
		&routing.Migration{From: "cell-source", To: "cell-target"},
		map[engine.TenantID]routing.CellID{"env_flip": "cell-source"})
	if err := holder.Set(v2); err != nil {
		t.Fatalf("Set v2: %v", err)
	}

	close(release)
	<-done
	if getErr != nil {
		t.Fatalf("get: %v", getErr)
	}
	defer resp.Body.Close()
	var buf [64]byte
	n, _ := resp.Body.Read(buf[:])
	if got := string(buf[:n]); got != "from-source" {
		t.Fatalf("body: got %q, want from-source (the in-flight request must finish on the source)", got)
	}
}

func TestFlipRESTNewRequestLandsOnTarget(t *testing.T) {
	source := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("from-source"))
	}))
	defer source.Close()
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("from-target"))
	}))
	defer target.Close()

	holder := NewHolder()
	inFlight := NewInFlightTracker()
	wsRegistry := NewWSRegistry()
	flipper := NewFlipper(inFlight, wsRegistry)
	holder.OnSet(flipper.Handle)

	v1 := restFlipTable(1, source.URL, target.URL, nil, map[engine.TenantID]routing.CellID{"env_flip": "cell-source"})
	if err := holder.Set(v1); err != nil {
		t.Fatalf("Set v1: %v", err)
	}
	v2 := restFlipTable(2, source.URL, target.URL,
		&routing.Migration{From: "cell-source", To: "cell-target"},
		map[engine.TenantID]routing.CellID{"env_flip": "cell-source"})
	if err := holder.Set(v2); err != nil {
		t.Fatalf("Set v2: %v", err)
	}

	handler := &Handler{Holder: holder, Proxies: NewProxies(nil), InFlight: inFlight}
	routerHT := httptest.NewServer(handler)
	defer routerHT.Close()

	resp, err := getWithKey(routerHT.URL + "/whoami")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	defer resp.Body.Close()
	var buf [64]byte
	n, _ := resp.Body.Read(buf[:])
	if got := string(buf[:n]); got != "from-target" {
		t.Fatalf("body: got %q, want from-target (a request issued after the flip must land on the target)", got)
	}
}

// --- WebSocket: 4040 close, reconnect, land on target ---

// flipWSFx is two real cells, source and target, both serving the same tenant, plus a Holder
// wired to a Flipper so a table transition drives real closes.
type flipWSFx struct {
	t      *testing.T
	tenant engine.TenantID
	pk     string

	sourceCell *gateway.Gateway
	targetCell *gateway.Gateway
	sourceHT   *httptest.Server
	targetHT   *httptest.Server
	sourceMkt  string
	targetMkt  string

	holder     *Holder
	wsRegistry *WSRegistry
	inFlight   *InFlightTracker
}

func newFlipWSFx(t *testing.T) *flipWSFx {
	t.Helper()
	tenant := engine.TenantID("t_flip")
	pk := "pk_test_sharedacrosscellsformigrationflip01"

	setUp := func(dir, symbol string) (*gateway.Gateway, *httptest.Server) {
		cell, err := gateway.Open(dir)
		if err != nil {
			t.Fatalf("cell: %v", err)
		}
		t.Cleanup(func() { cell.Close() })
		if _, err := cell.CreateTenant(context.Background(), tenant); err != nil {
			t.Fatalf("create tenant: %v", err)
		}
		// The pk key is minted with the same literal secret on both cells: a stand-in for the
		// migration's merge step, which replicates a tenant's credentials onto the target before
		// the flip ever runs (docs/DECISIONS.md "A migration is nine recorded steps...").
		if _, err := cell.Submit(context.Background(), engine.Command{
			Tenant: tenant,
			Body: engine.CreateAPIKey{
				Key: engine.KeyID("key_shared_pk"), Hash: gateway.HashKey(pk), Role: engine.KeyRoleReadOnly,
			},
		}); err != nil {
			t.Fatalf("create shared pk key: %v", err)
		}
		if _, err := cell.Submit(context.Background(), engine.Command{
			Tenant: tenant,
			Body:   engine.ConfigureCurrency{Code: "USDC", Scale: 2, Name: "USD Coin"},
		}); err != nil {
			t.Fatalf("configure currency: %v", err)
		}
		if _, err := cell.Submit(context.Background(), engine.Command{
			Tenant: tenant,
			Body: engine.CreateMarket{
				Market: engine.MarketID(symbol), Symbol: symbol, MarketKd: engine.MarketKindBinary,
				Status: engine.MarketStatusOpen, SettlementCurrency: "USDC",
				TickSize: 1, LotSize: 1, QtyScale: 0, MinPrice: 0, MaxPrice: 100,
			},
		}); err != nil {
			t.Fatalf("create market: %v", err)
		}
		srv := feed.NewServer(cell, cell)
		ht := httptest.NewServer(srv)
		t.Cleanup(ht.Close)
		return cell, ht
	}

	sourceCell, sourceHT := setUp(t.TempDir(), "SRCMKT")
	targetCell, targetHT := setUp(t.TempDir(), "TGTMKT")

	holder := NewHolder()
	wsRegistry := NewWSRegistry()
	inFlight := NewInFlightTracker()
	flipper := NewFlipper(inFlight, wsRegistry)
	flipper.Logf = t.Logf
	holder.OnSet(flipper.Handle)

	return &flipWSFx{
		t: t, tenant: tenant, pk: pk,
		sourceCell: sourceCell, targetCell: targetCell,
		sourceHT: sourceHT, targetHT: targetHT,
		sourceMkt: "SRCMKT", targetMkt: "TGTMKT",
		holder: holder, wsRegistry: wsRegistry, inFlight: inFlight,
	}
}

func (f *flipWSFx) feedURL(ht *httptest.Server) string {
	return "ws" + strings.TrimPrefix(ht.URL, "http")
}

func (f *flipWSFx) table(version uint64, migrating *routing.Migration, cell routing.CellID) routing.Table {
	tbl := routing.Table{
		Version: version,
		Cells: []routing.Cell{
			{ID: "cell-source", Region: "us-east", Kind: routing.CellShared, FeedURL: f.feedURL(f.sourceHT)},
			{ID: "cell-target", Region: "us-east", Kind: routing.CellShared, FeedURL: f.feedURL(f.targetHT)},
		},
		Tenants:         map[engine.TenantID]routing.CellID{f.tenant: cell},
		PublishableKeys: map[string]engine.TenantID{f.pk: f.tenant},
		Migrating:       map[engine.TenantID]routing.Migration{},
	}
	if migrating != nil {
		tbl.Migrating[f.tenant] = *migrating
	}
	return tbl
}

func (f *flipWSFx) wsHandler() *httptest.Server {
	f.t.Helper()
	h := NewWSHandler(f.holder, nil, "")
	h.Registry = f.wsRegistry
	ht := httptest.NewServer(h)
	f.t.Cleanup(ht.Close)
	return ht
}

func TestFlipWSClosesWithMigratingCodeAndReconnectLandsOnTarget(t *testing.T) {
	f := newFlipWSFx(t)

	v1 := f.table(1, nil, "cell-source")
	if err := f.holder.Set(v1); err != nil {
		t.Fatalf("Set v1: %v", err)
	}

	routerHT := f.wsHandler()
	client := rawDial(t, routerWSURL(routerHT))
	client.auth(map[string]any{"key": f.pk})
	sub := client.subscribe([]string{"book"}, []string{f.sourceMkt})
	if markets, _ := sub["markets"].([]any); len(markets) != 1 {
		t.Fatalf("initial subscribe against source: markets = %v, want [%s]", sub["markets"], f.sourceMkt)
	}
	client.readUntil(func(m map[string]any) bool { return m["type"] == "snapshot" })

	v2 := f.table(2, &routing.Migration{From: "cell-source", To: "cell-target"}, "cell-source")
	if err := f.holder.Set(v2); err != nil {
		t.Fatalf("Set v2: %v", err)
	}

	client.expectClose(4040)

	// Reconnect: a fresh table lookup lands on the target through the same Holder.
	reconnected := rawDial(t, routerWSURL(routerHT))
	reconnected.auth(map[string]any{"key": f.pk})
	sub2 := reconnected.subscribe([]string{"book"}, []string{f.targetMkt})
	markets, _ := sub2["markets"].([]any)
	if len(markets) != 1 || markets[0] != f.targetMkt {
		t.Fatalf("post-reconnect subscribe: markets = %v, want [%s] (must land on the target)", sub2["markets"], f.targetMkt)
	}
	snap := reconnected.readUntil(func(m map[string]any) bool { return m["type"] == "snapshot" })
	if snap["market"] != f.targetMkt {
		t.Fatalf("snapshot market: got %v, want %s (the snapshot must come from the target)", snap["market"], f.targetMkt)
	}

	v3 := f.table(3, nil, "cell-target")
	if err := f.holder.Set(v3); err != nil {
		t.Fatalf("Set v3: %v", err)
	}
}

// TestFlipAbortedMigrationClosesNothing checks docs/DECISIONS.md's abort rule at the router: a
// tenant that appears in Migrating and then disappears with Table.Tenants unchanged from
// Migration.From must not have its WebSocket closed.
func TestFlipAbortedMigrationClosesNothing(t *testing.T) {
	f := newFlipWSFx(t)

	v1 := f.table(1, nil, "cell-source")
	if err := f.holder.Set(v1); err != nil {
		t.Fatalf("Set v1: %v", err)
	}
	v2 := f.table(2, &routing.Migration{From: "cell-source", To: "cell-target"}, "cell-source")
	if err := f.holder.Set(v2); err != nil {
		t.Fatalf("Set v2: %v", err)
	}

	routerHT := f.wsHandler()
	client := rawDial(t, routerWSURL(routerHT))
	client.auth(map[string]any{"key": f.pk})

	// Draining v2's close reaches this connection first (opened after v2, so it is already on
	// the target); now abort: Migrating clears, Tenants reverts to the source.
	v3 := f.table(3, nil, "cell-source")
	if err := f.holder.Set(v3); err != nil {
		t.Fatalf("Set v3: %v", err)
	}

	// No close should follow. Prove it by completing a normal round trip instead.
	sub := client.subscribe([]string{"book"}, []string{f.targetMkt})
	if markets, _ := sub["markets"].([]any); len(markets) != 1 {
		t.Fatalf("subscribe after abort: markets = %v, want [%s] (the connection must still be open on the target)", sub["markets"], f.targetMkt)
	}
}

func TestHolderOnSetFiresWithOldAndNewTables(t *testing.T) {
	holder := NewHolder()
	var mu sync.Mutex
	var calls []struct{ oldV, newV uint64 }
	holder.OnSet(func(old, incoming routing.Table) {
		mu.Lock()
		defer mu.Unlock()
		calls = append(calls, struct{ oldV, newV uint64 }{old.Version, incoming.Version})
	})

	v1 := routing.Table{Version: 1, Tenants: map[engine.TenantID]routing.CellID{}, Migrating: map[engine.TenantID]routing.Migration{}}
	v2 := routing.Table{Version: 2, Tenants: map[engine.TenantID]routing.CellID{}, Migrating: map[engine.TenantID]routing.Migration{}}
	if err := holder.Set(v1); err != nil {
		t.Fatalf("Set v1: %v", err)
	}
	if err := holder.Set(v2); err != nil {
		t.Fatalf("Set v2: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(calls) != 2 {
		t.Fatalf("observer calls: got %d, want 2", len(calls))
	}
	if calls[0].oldV != 0 || calls[0].newV != 1 {
		t.Fatalf("first call: got old=%d new=%d, want old=0 new=1", calls[0].oldV, calls[0].newV)
	}
	if calls[1].oldV != 1 || calls[1].newV != 2 {
		t.Fatalf("second call: got old=%d new=%d, want old=1 new=2", calls[1].oldV, calls[1].newV)
	}
}

func TestHealthzMigratingCount(t *testing.T) {
	holder := NewHolder()
	tbl := routing.Table{
		Version: 1,
		Tenants: map[engine.TenantID]routing.CellID{"env_a": "cell-1", "env_b": "cell-1"},
		Migrating: map[engine.TenantID]routing.Migration{
			"env_a": {From: "cell-1", To: "cell-2"},
		},
	}
	if err := holder.Set(tbl); err != nil {
		t.Fatalf("Set: %v", err)
	}
	if got := holder.MigratingCount(); got != 1 {
		t.Fatalf("MigratingCount: got %d, want 1", got)
	}
}

// CLO-158: WaitingByTenant is the read hook the router's hold gauge polls. It reports only
// tenants with something waiting right now, and it stops reporting a tenant once its queue
// drains, the same way Waiting(tenant) already did per tenant.
func TestMigrationHoldWaitingByTenant(t *testing.T) {
	holder := NewHolder()
	hold := NewMigrationHold()
	holder.OnSet(hold.Handle)

	tenantA := engine.TenantID("env_wait_a")
	tenantB := engine.TenantID("env_wait_b")

	if err := holder.Set(routing.Table{
		Version: 1,
		Tenants: map[engine.TenantID]routing.CellID{tenantA: "cell-1", tenantB: "cell-1"},
		Migrating: map[engine.TenantID]routing.Migration{
			tenantA: {From: "cell-1", To: "cell-2"},
			tenantB: {From: "cell-1", To: "cell-2"},
		},
	}); err != nil {
		t.Fatalf("Set migrating: %v", err)
	}

	if got := hold.WaitingByTenant(); len(got) != 0 {
		t.Fatalf("before any Wait call: WaitingByTenant = %v, want empty", got)
	}

	started := make(chan struct{}, 2)
	done := make(chan struct{}, 2)
	waitOn := func(tenant engine.TenantID) {
		started <- struct{}{}
		hold.Wait(context.Background(), holder, tenant)
		done <- struct{}{}
	}
	go waitOn(tenantA)
	go waitOn(tenantA)
	go waitOn(tenantB)
	<-started
	<-started
	<-started

	// Both waiters on tenantA and the one on tenantB han llamado a Wait; hay que darle un momento
	// al mutex para que sus entradas lleguen al mapa antes de leerlo.
	//
	// El Sleep no es decorativo. Esto era un spin de mil vueltas sin ceder el procesador, y un
	// spin sin yield no es una espera: es una goroutine peleando por el mismo core que necesitan
	// las tres que tiene que esperar. En una maquina con cores de sobra sale bien por accidente,
	// porque los waiters corren en otro lado. Con dos cores el que gira se queda con uno y los
	// waiters no llegan a ser agendados, y el test falla sin que haya nada roto.
	//
	// Se vio el 2026-09-15, cuando el fast lane se mudo a una caja de dos cores: fallaba en el
	// paso sin -race y pasaba en el de -race, que es la pista, porque el race detector agrega
	// justamente los puntos de agendado que al spin le faltaban.
	var got map[engine.TenantID]int
	for i := 0; i < 1000; i++ {
		got = hold.WaitingByTenant()
		if got[tenantA] == 2 && got[tenantB] == 1 {
			break
		}
		time.Sleep(time.Millisecond)
	}
	if got[tenantA] != 2 {
		t.Fatalf("WaitingByTenant[tenantA] = %d, want 2", got[tenantA])
	}
	if got[tenantB] != 1 {
		t.Fatalf("WaitingByTenant[tenantB] = %d, want 1", got[tenantB])
	}
	if len(got) != 2 {
		t.Fatalf("WaitingByTenant = %v, want exactly the two waiting tenants", got)
	}

	// Settling releases every waiter; the tenant then drops out of the map entirely rather than
	// reporting a zero-length queue.
	if err := holder.Set(routing.Table{
		Version:   2,
		Tenants:   map[engine.TenantID]routing.CellID{tenantA: "cell-2", tenantB: "cell-2"},
		Migrating: map[engine.TenantID]routing.Migration{},
	}); err != nil {
		t.Fatalf("Set settled: %v", err)
	}
	<-done
	<-done
	<-done

	if got := hold.WaitingByTenant(); len(got) != 0 {
		t.Fatalf("after release: WaitingByTenant = %v, want empty", got)
	}
}
