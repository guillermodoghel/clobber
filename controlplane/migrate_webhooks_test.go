package controlplane

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/clobberhq/clobber/controlplane/routing"
	"github.com/clobberhq/clobber/engine"
	"github.com/clobberhq/clobber/gateway"
	"github.com/clobberhq/clobber/store"
	"github.com/clobberhq/clobber/store/storetest"
)

// CLO-38, end to end: a migration must hand a tenant's pending webhook deliveries to the target
// instead of letting the evict cancel them.
//
// The chain the card describes is real and each link is exercised here rather than stubbed: the
// projector enqueues rows stamped with the source's cell, the source's dispatcher owns them by
// that stamp, it rechecks the registration against its own engine state before every send, and
// the migration's evict step removes exactly that state. Before the fix the last link turned
// every row in backoff into "cancelled"; the contract promises 24 hours of retries.
//
// Needs a Postgres (storetest skips without one), because the queue IS the projection.

const migrationWebhookRoot = "migration-webhook-root"

// projectedCell is a real cell plus the projection half a webhook queue needs: a store, a
// projector on the cell's own journal, and a dispatcher scoped to the cell's id, wired the way
// cmd/clobberd wires them.
type projectedCell struct {
	id       string
	cell     *gateway.Gateway
	pubURL   string
	adminURL string
	st       *store.Store
	proj     *store.Projector
}

func newProjectedCell(t *testing.T, dsn, id string) *projectedCell {
	t.Helper()
	dir := t.TempDir()
	cell, err := gateway.Open(dir)
	if err != nil {
		t.Fatalf("new cell %s: %v", id, err)
	}
	t.Cleanup(func() { cell.Close() })

	st, err := store.Open(context.Background(), dsn)
	if err != nil {
		t.Fatalf("open store for %s: %v", id, err)
	}
	t.Cleanup(st.Close)

	pub := gateway.NewServer(cell)
	gateway.RegisterV1(pub, cell, gateway.WithHistory(st),
		gateway.WithWebhooks([]byte(migrationWebhookRoot)))
	pubSrv := httptest.NewServer(pub)
	t.Cleanup(pubSrv.Close)

	admin, err := gateway.NewAdminServer(cell, "op-token", gateway.NewHealth(cell).Handler(),
		gateway.WithWebhookHandover(func(ctx context.Context, tn engine.TenantID, to string) (int64, error) {
			return st.HandOverDeliveries(ctx, tn, id, to)
		}))
	if err != nil {
		t.Fatalf("new admin server for %s: %v", id, err)
	}
	adminSrv := httptest.NewServer(admin)
	t.Cleanup(adminSrv.Close)

	return &projectedCell{
		id: id, cell: cell, pubURL: pubSrv.URL, adminURL: adminSrv.URL,
		st: st, proj: store.NewProjector(st, dir, id),
	}
}

// dispatcher builds this cell's dispatcher, asking its own engine whether a registration is
// still there: that read is what makes an evicted tenant's queue get cancelled, so the test uses
// the real one rather than a stub.
func (c *projectedCell) dispatcher(t *testing.T, client *http.Client) *store.Dispatcher {
	t.Helper()
	d := store.NewDispatcher(c.st, c.id)
	d.Client = client
	d.Client.Transport = &migrationSchemeRewriter{base: http.DefaultTransport}
	d.Sign = func(tn engine.TenantID, wh engine.WebhookID, ts int64, body []byte) string {
		return gateway.SignWebhookPayload(
			gateway.DeriveWebhookSecret([]byte(migrationWebhookRoot), tn, wh), ts, body)
	}
	d.StillRegistered = func(tn engine.TenantID, wh engine.WebhookID) bool {
		alive := false
		if err := c.cell.LocalCell().Read(func(st *engine.State) {
			_, alive = st.WebhookByID(tn, wh)
		}); err != nil {
			return true
		}
		return alive
	}
	return d
}

// migrationSchemeRewriter downgrades https to http: the contract only accepts https endpoints
// and an httptest server serves plain http.
type migrationSchemeRewriter struct{ base http.RoundTripper }

func (s *migrationSchemeRewriter) RoundTrip(r *http.Request) (*http.Response, error) {
	r.URL.Scheme = "http"
	return s.base.RoundTrip(r)
}

func TestMigrationHandsOverPendingWebhookDeliveries(t *testing.T) {
	dsn := storetest.ScratchDB(t)
	source := newProjectedCell(t, dsn, "cell-src")
	target := newProjectedCell(t, dsn, "cell-tgt")

	key, err := source.cell.Bootstrap(engine.TenantID("t_hooked"))
	if err != nil {
		t.Fatalf("bootstrap: %v", err)
	}
	if _, err := source.cell.Submit(context.Background(), engine.Command{
		Tenant: "t_hooked",
		Body:   engine.ConfigureCurrency{Code: "USDC", Scale: 2},
	}); err != nil {
		t.Fatalf("configure USDC: %v", err)
	}

	// A customer endpoint that is down, so the deliveries land in backoff instead of being
	// delivered before the migration starts. That backoff is the whole exposure window.
	var (
		mu      sync.Mutex
		got     int
		failing = true
	)
	endpoint := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if failing {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		got++
	}))
	t.Cleanup(endpoint.Close)
	hookURL := "https://" + strings.TrimPrefix(endpoint.URL, "http://")

	if code, body := httpJSON(t, "POST", source.pubURL+"/v1/webhooks", key, "",
		`{"url":"`+hookURL+`","events":["order.filled"],"description":"handover"}`); code != http.StatusCreated {
		t.Fatalf("register webhook: %d %s", code, body)
	}
	if code, body := httpJSON(t, "POST", source.pubURL+"/v1/markets", key, "", `{
		"symbol": "HOOK-MKT", "kind": "binary", "tick_size": "0.01", "settlement_currency": "USDC"
	}`); code != http.StatusCreated {
		t.Fatalf("market: %d %s", code, body)
	}
	accounts := make([]string, 2)
	for i, ref := range []string{"alice", "bob"} {
		_, body := httpJSON(t, "POST", source.pubURL+"/v1/accounts", key, "", `{"reference":"`+ref+`"}`)
		var acct struct {
			ID string `json:"id"`
		}
		if err := json.Unmarshal(body, &acct); err != nil {
			t.Fatalf("decoding account %s: %v", ref, err)
		}
		accounts[i] = acct.ID
		if code, b := httpJSON(t, "POST", source.pubURL+"/v1/accounts/"+acct.ID+"/credits", key, "",
			`{"currency":"USDC","amount":"500.00"}`); code != http.StatusCreated {
			t.Fatalf("credit %s: %d %s", ref, code, b)
		}
	}
	for i, side := range []string{"buy", "sell"} {
		if code, body := httpJSON(t, "POST", source.pubURL+"/v1/orders", key, accounts[i],
			`{"market":"HOOK-MKT","side":"`+side+`","type":"limit","price":"0.61","qty":"10"}`); code != http.StatusCreated {
			t.Fatalf("%s order: %d %s", side, code, body)
		}
	}

	ctx := context.Background()
	if err := source.proj.CatchUp(ctx); err != nil {
		t.Fatalf("projecting the source: %v", err)
	}
	// One attempt against the dead endpoint: now the rows are pending, in backoff, owned by
	// cell-src. This is the state a deploy finds a tenant in.
	srcDisp := source.dispatcher(t, endpoint.Client())
	if n, err := srcDisp.Tick(ctx, time.Now()); err != nil || n != 0 {
		t.Fatalf("source tick against a dead endpoint: delivered=%d err=%v", n, err)
	}
	pending := pendingDeliveries(t, dsn, "t_hooked", "cell-src")
	if pending == 0 {
		t.Fatal("no pending deliveries on the source, so this test would prove nothing")
	}

	tokens := map[string]string{"SRC_TOKEN": "op-token", "TGT_TOKEN": "op-token"}
	mem := NewMemStore()
	for _, c := range []struct {
		id, ref string
		cell    *projectedCell
	}{{"cell-src", "SRC_TOKEN", source}, {"cell-tgt", "TGT_TOKEN", target}} {
		if err := mem.PutCell(ctx, CellRecord{
			Cell: routing.Cell{ID: routing.CellID(c.id), Region: "us-east-1", Kind: routing.CellShared,
				APIURL: c.cell.pubURL, RouterURL: c.cell.pubURL, FeedURL: c.cell.pubURL},
			AdminURL:      c.cell.adminURL,
			AdminTokenRef: c.ref,
		}); err != nil {
			t.Fatalf("PutCell %s: %v", c.id, err)
		}
	}
	if err := mem.PutTenant(ctx, Tenant{ID: "t_hooked", Cell: "cell-src", Kind: TenantSandbox,
		Tier: TierShared, Region: "us-east-1"}); err != nil {
		t.Fatalf("PutTenant: %v", err)
	}

	srv, err := NewServer(mem, "dash-token", "router-token", testSigningKey(t),
		withResolveToken(stubResolveToken(tokens)))
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	w := doJSON(t, srv, http.MethodPost, "/cp/v1/migrations", postMigrationRequest{
		Env: "t_hooked", TargetCell: "cell-tgt", When: "now",
	})
	if w.Code != http.StatusCreated {
		t.Fatalf("POST migrations: %d %s", w.Code, w.Body.String())
	}
	var dto migrationDTO
	if err := json.Unmarshal(w.Body.Bytes(), &dto); err != nil {
		t.Fatalf("decoding migration: %v", err)
	}
	if dto.State != "succeeded" {
		t.Fatalf("migration state %q (detail %q, steps %+v)", dto.State, dto.Detail, dto.Steps)
	}
	if dto.Detail != "" {
		t.Fatalf("a clean migration left a warning: %q", dto.Detail)
	}
	var hookStep *migrationStepDTO
	for i := range dto.Steps {
		if dto.Steps[i].Step == "webhooks" {
			hookStep = &dto.Steps[i]
		}
	}
	if hookStep == nil {
		t.Fatalf("no webhooks step in the choreography: %+v", dto.Steps)
	}
	if !hookStep.OK {
		t.Fatalf("webhooks step failed: %s", hookStep.Detail)
	}

	// The rows belong to the target now, and none of them was cancelled on the way.
	if n := pendingDeliveries(t, dsn, "t_hooked", "cell-src"); n != 0 {
		t.Fatalf("pending rows still owned by the source: %d", n)
	}
	if n := pendingDeliveries(t, dsn, "t_hooked", "cell-tgt"); n != pending {
		t.Fatalf("pending rows on the target: got %d, want %d", n, pending)
	}
	if n := cancelledDeliveries(t, dsn, "t_hooked"); n != 0 {
		t.Fatalf("the migration cancelled %d deliveries, which is the bug this test is about", n)
	}

	// The source ticks again, evicted. That tick is the bug: its StillRegistered reads engine
	// state the evict removed, so it used to mark every row in backoff cancelled. Now it does
	// not see them at all.
	if n, err := srcDisp.Tick(ctx, time.Now().Add(2*time.Hour)); err != nil || n != 0 {
		t.Fatalf("evicted source tick: delivered=%d err=%v", n, err)
	}
	if n := cancelledDeliveries(t, dsn, "t_hooked"); n != 0 {
		t.Fatalf("the evicted source cancelled %d deliveries after the move", n)
	}

	// And the target's dispatcher delivers them: its own engine holds the registration the
	// merge carried, so StillRegistered says yes on the cell the tenant now lives on.
	mu.Lock()
	failing = false
	mu.Unlock()
	tgtDisp := target.dispatcher(t, endpoint.Client())
	n, err := tgtDisp.Tick(ctx, time.Now().Add(2*time.Hour))
	if err != nil {
		t.Fatalf("target tick: %v", err)
	}
	if n != pending {
		t.Fatalf("the target delivered %d of the %d rows it was handed", n, pending)
	}
	mu.Lock()
	defer mu.Unlock()
	if got != pending {
		t.Fatalf("the customer endpoint received %d deliveries, want %d", got, pending)
	}
}

// The queue's own table, read straight from Postgres: what a row's cell says and whether
// anything was cancelled is exactly what this test is about, and neither is on the Store's API.
func countDeliveries(t *testing.T, dsn, sql string, args ...any) int {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatalf("connecting to the projection: %v", err)
	}
	defer conn.Close(ctx)
	var n int
	if err := conn.QueryRow(ctx, sql, args...).Scan(&n); err != nil {
		t.Fatalf("counting deliveries: %v", err)
	}
	return n
}

func pendingDeliveries(t *testing.T, dsn, tenant, cell string) int {
	t.Helper()
	return countDeliveries(t, dsn,
		`SELECT count(*) FROM webhook_deliveries WHERE tenant_id = $1 AND cell = $2 AND status = 'pending'`,
		tenant, cell)
}

func cancelledDeliveries(t *testing.T, dsn, tenant string) int {
	t.Helper()
	return countDeliveries(t, dsn,
		`SELECT count(*) FROM webhook_deliveries WHERE tenant_id = $1 AND status = 'cancelled'`, tenant)
}
