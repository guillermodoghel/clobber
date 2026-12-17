package router

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/clobberhq/clobber/controlplane/routing"
	"github.com/clobberhq/clobber/engine"
	"github.com/clobberhq/clobber/feed"
	"github.com/clobberhq/clobber/gateway"
	"github.com/clobberhq/clobber/internal/ratelimit"
)

// wsFx is one cell with a real feed.Server behind an httptest server, plus a routing table that
// points the router at it. It mirrors feed/feed_test.go's fx, exported surface only: this
// package cannot reach feed's unexported test helpers.
type wsFx struct {
	t       *testing.T
	cell    *gateway.Gateway
	tenant  engine.TenantID
	admin   gateway.KeyMaterial
	pk      gateway.KeyMaterial
	feedHT  *httptest.Server
	feedURL string

	holder *Holder
	nextID int
}

func newWSFx(t *testing.T, feedOpts ...feed.Option) *wsFx {
	t.Helper()
	cell, err := gateway.Open(t.TempDir())
	if err != nil {
		t.Fatalf("cell: %v", err)
	}
	t.Cleanup(func() { cell.Close() })

	tenant := engine.TenantID("t_ws")
	admin, err := cell.CreateTenant(context.Background(), tenant)
	if err != nil {
		t.Fatalf("tenant: %v", err)
	}
	if _, err := cell.Submit(context.Background(), engine.Command{
		Tenant: tenant,
		Body:   engine.ConfigureCurrency{Code: "USDC", Scale: 2, Name: "USD Coin"},
	}); err != nil {
		t.Fatalf("configure currency: %v", err)
	}
	pk, err := cell.MintPublishableKey(context.Background(), tenant, false)
	if err != nil {
		t.Fatalf("mint publishable key: %v", err)
	}

	srv := feed.NewServer(cell, cell, feedOpts...)
	ht := httptest.NewServer(srv)
	t.Cleanup(ht.Close)

	holder := NewHolder()
	table := routing.Table{
		Version: 1,
		Cells: []routing.Cell{
			{ID: "cell-1", Region: "us-east", Kind: routing.CellShared, FeedURL: "ws" + strings.TrimPrefix(ht.URL, "http")},
		},
		Tenants: map[engine.TenantID]routing.CellID{tenant: "cell-1"},
		Keys:    map[[32]byte]engine.TenantID{gateway.HashKey(admin.Secret): tenant},
		PublishableKeys: map[string]engine.TenantID{
			pk.Secret: tenant,
		},
	}
	if err := holder.Set(table); err != nil {
		t.Fatalf("Set: %v", err)
	}

	return &wsFx{
		t: t, cell: cell, tenant: tenant, admin: admin, pk: pk,
		feedHT: ht, feedURL: "ws" + strings.TrimPrefix(ht.URL, "http"),
		holder: holder,
	}
}

func (f *wsFx) id(prefix string) string {
	f.nextID++
	return prefix + "_" + intToStr(f.nextID)
}

func intToStr(n int) string {
	// small helper, no strconv import churn for a one line need
	if n == 0 {
		return "0"
	}
	digits := ""
	for n > 0 {
		digits = string(rune('0'+n%10)) + digits
		n /= 10
	}
	return digits
}

func (f *wsFx) market(symbol string) engine.MarketID {
	f.t.Helper()
	id := engine.MarketID(f.id("mkt"))
	if _, err := f.cell.Submit(context.Background(), engine.Command{
		Tenant: f.tenant,
		Body: engine.CreateMarket{
			Market: id, Symbol: symbol, MarketKd: engine.MarketKindBinary,
			Status: engine.MarketStatusOpen, SettlementCurrency: "USDC",
			TickSize: 1, LotSize: 1, QtyScale: 0, MinPrice: 0, MaxPrice: 100,
		},
	}); err != nil {
		f.t.Fatalf("create market: %v", err)
	}
	return id
}

// routerHandler builds a WSHandler wired to f's holder, behind its own httptest server, and
// returns its ws:// URL.
func (f *wsFx) routerHandler(opts ...func(*WSHandler)) *httptest.Server {
	f.t.Helper()
	h := NewWSHandler(f.holder, nil, "")
	for _, opt := range opts {
		opt(h)
	}
	ht := httptest.NewServer(h)
	f.t.Cleanup(ht.Close)
	return ht
}

func routerWSURL(ht *httptest.Server) string {
	return "ws" + strings.TrimPrefix(ht.URL, "http")
}

// --- a minimal raw client, mirroring feed/feed_test.go's wsc for this package ---

type rawClient struct {
	t   *testing.T
	c   *websocket.Conn
	ctx context.Context
}

func rawDial(t *testing.T, url string) *rawClient {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	t.Cleanup(cancel)
	c, _, err := websocket.Dial(ctx, url, nil)
	if err != nil {
		t.Fatalf("dial %s: %v", url, err)
	}
	c.SetReadLimit(1 << 24)
	t.Cleanup(func() { c.CloseNow() })
	return &rawClient{t: t, c: c, ctx: ctx}
}

func (r *rawClient) send(v any) {
	r.t.Helper()
	data, err := json.Marshal(v)
	if err != nil {
		r.t.Fatalf("marshal: %v", err)
	}
	if err := r.c.Write(r.ctx, websocket.MessageText, data); err != nil {
		r.t.Fatalf("write: %v", err)
	}
}

func (r *rawClient) read() map[string]any {
	r.t.Helper()
	ctx, cancel := context.WithTimeout(r.ctx, 5*time.Second)
	defer cancel()
	_, data, err := r.c.Read(ctx)
	if err != nil {
		r.t.Fatalf("read: %v", err)
	}
	var m map[string]any
	if err := json.Unmarshal(data, &m); err != nil {
		r.t.Fatalf("frame is not JSON: %s", data)
	}
	return m
}

func (r *rawClient) readUntil(pred func(map[string]any) bool) map[string]any {
	r.t.Helper()
	for i := 0; i < 200; i++ {
		m := r.read()
		if pred(m) {
			return m
		}
	}
	r.t.Fatal("readUntil: no matching frame in 200 reads")
	return nil
}

func (r *rawClient) expectClose(code int) {
	r.t.Helper()
	ctx, cancel := context.WithTimeout(r.ctx, 10*time.Second)
	defer cancel()
	for {
		_, _, err := r.c.Read(ctx)
		if err == nil {
			continue
		}
		if got := websocket.CloseStatus(err); got != websocket.StatusCode(code) {
			r.t.Fatalf("close code: got %d (%v), want %d", got, err, code)
		}
		return
	}
}

func (r *rawClient) auth(fields map[string]any) {
	r.t.Helper()
	fields["op"] = "auth"
	r.send(fields)
	m := r.read()
	if m["type"] != "authenticated" {
		r.t.Fatalf("expected authenticated, got %v", m)
	}
}

func (r *rawClient) subscribe(channels, markets []string) map[string]any {
	r.t.Helper()
	req := map[string]any{"op": "subscribe", "channels": channels}
	if markets != nil {
		req["markets"] = markets
	}
	r.send(req)
	return r.readUntil(func(m map[string]any) bool { return m["type"] == "subscribed" })
}

// --- tests ---

func TestWSSubscribeMatchesDirectConnection(t *testing.T) {
	f := newWSFx(t)
	mkt := f.market("ROUTED")

	direct := rawDial(t, f.feedURL)
	direct.auth(map[string]any{"key": f.admin.Secret})
	directSub := direct.subscribe([]string{"book"}, []string{string(mkt)})

	ht := f.routerHandler()
	routed := rawDial(t, routerWSURL(ht))
	routed.auth(map[string]any{"key": f.admin.Secret})
	routedSub := routed.subscribe([]string{"book"}, []string{string(mkt)})

	if directSub["type"] != routedSub["type"] {
		t.Errorf("subscribed ack type: direct %v, routed %v", directSub["type"], routedSub["type"])
	}

	// A book snapshot follows the ack on both connections; they must agree exactly, except
	// as_of, which each connection's own cell call stamps independently.
	directSnap := direct.readUntil(func(m map[string]any) bool { return m["type"] == "snapshot" })
	routedSnap := routed.readUntil(func(m map[string]any) bool { return m["type"] == "snapshot" })
	delete(directSnap, "as_of")
	delete(routedSnap, "as_of")
	directJSON, _ := json.Marshal(directSnap)
	routedJSON, _ := json.Marshal(routedSnap)
	if string(directJSON) != string(routedJSON) {
		t.Errorf("snapshot mismatch:\n direct: %s\n routed: %s", directJSON, routedJSON)
	}

	// Place an order directly against the engine; both connections should see the same delta.
	acc := engine.AccountID(f.id("acc"))
	if _, err := f.cell.Submit(context.Background(), engine.Command{
		Tenant: f.tenant, Body: engine.CreateAccount{Account: acc, Reference: string(acc)},
	}); err != nil {
		t.Fatalf("create account: %v", err)
	}
	if _, err := f.cell.Submit(context.Background(), engine.Command{
		Tenant: f.tenant, Body: engine.Credit{Account: acc, Currency: "USDC", Amount: 100000},
	}); err != nil {
		t.Fatalf("credit: %v", err)
	}
	if _, err := f.cell.Submit(context.Background(), engine.Command{
		Tenant: f.tenant,
		Body: engine.PlaceOrder{
			Order: engine.OrderID(f.id("ord")), Account: acc, Market: mkt,
			Side: engine.SideBuy, OrderTp: engine.OrderTypeLimit, Price: 42, Qty: 5, TIF: engine.TIFGTC,
		},
	}); err != nil {
		t.Fatalf("place order: %v", err)
	}

	directDelta := direct.readUntil(func(m map[string]any) bool { return m["channel"] == "book" && m["type"] != "snapshot" })
	routedDelta := routed.readUntil(func(m map[string]any) bool { return m["channel"] == "book" && m["type"] != "snapshot" })
	directJSON, _ = json.Marshal(directDelta)
	routedJSON, _ = json.Marshal(routedDelta)
	if string(directJSON) != string(routedJSON) {
		t.Errorf("delta mismatch:\n direct: %s\n routed: %s", directJSON, routedJSON)
	}
}

func TestWSUnknownCredentialGets4001(t *testing.T) {
	f := newWSFx(t)
	ht := f.routerHandler()
	w := rawDial(t, routerWSURL(ht))
	w.send(map[string]any{"op": "auth", "key": "ck_test_doesnotexist00000000000000000000"})
	w.expectClose(4001)
}

func TestWSGarbageFirstFrameGets4001(t *testing.T) {
	f := newWSFx(t)
	ht := f.routerHandler()
	w := rawDial(t, routerWSURL(ht))
	w.send(map[string]any{"hello": "world"})
	w.expectClose(4001)
}

func TestWSNeverAuthenticatingTimesOut4001(t *testing.T) {
	f := newWSFx(t)
	ht := f.routerHandler(func(h *WSHandler) { h.AuthTimeout = 300 * time.Millisecond })
	w := rawDial(t, routerWSURL(ht))
	w.expectClose(4001)
}

func TestWSPublishableKeyRoutes(t *testing.T) {
	f := newWSFx(t)
	mkt := f.market("PKROUTE")
	ht := f.routerHandler()
	w := rawDial(t, routerWSURL(ht))
	w.auth(map[string]any{"key": f.pk.Secret})
	ack := w.subscribe([]string{"book"}, []string{string(mkt)})
	if ack["type"] != "subscribed" {
		t.Fatalf("expected subscribed, got %v", ack)
	}
}

func TestWSFeedTokenRoutes(t *testing.T) {
	secret := []byte("test-feed-token-secret")
	f := newWSFx(t, feed.WithFeedTokenSecret(secret))
	mkt := f.market("FTROUTE")

	token := feed.MintFeedToken(secret, f.tenant, mkt, gateway.HashKey(f.admin.Secret), time.Now().Add(15*time.Minute))

	ht := f.routerHandler()
	w := rawDial(t, routerWSURL(ht))
	w.auth(map[string]any{"feed_token": token})
	ack := w.subscribe([]string{"book"}, []string{string(mkt)})
	if ack["type"] != "subscribed" {
		t.Fatalf("expected subscribed, got %v", ack)
	}
}

func TestWSSlowConsumerPropagates4009(t *testing.T) {
	f := newWSFx(t, feed.WithSlowConsumer(4, 1<<20, 10*time.Second))
	mkt := f.market("SLOWROUTE")

	acc := engine.AccountID(f.id("acc"))
	if _, err := f.cell.Submit(context.Background(), engine.Command{
		Tenant: f.tenant, Body: engine.CreateAccount{Account: acc, Reference: string(acc)},
	}); err != nil {
		t.Fatalf("create account: %v", err)
	}
	if _, err := f.cell.Submit(context.Background(), engine.Command{
		Tenant: f.tenant, Body: engine.Credit{Account: acc, Currency: "USDC", Amount: 1000000},
	}); err != nil {
		t.Fatalf("credit: %v", err)
	}
	for p := engine.Price(1); p <= 90; p++ {
		if _, err := f.cell.Submit(context.Background(), engine.Command{
			Tenant: f.tenant,
			Body: engine.PlaceOrder{
				Order: engine.OrderID(f.id("ord")), Account: acc, Market: mkt,
				Side: engine.SideBuy, OrderTp: engine.OrderTypeLimit, Price: p, Qty: 20, TIF: engine.TIFGTC,
			},
		}); err != nil {
			t.Fatalf("place order: %v", err)
		}
	}

	ht := f.routerHandler()
	w := rawDial(t, routerWSURL(ht))
	w.auth(map[string]any{"key": f.pk.Secret})

	sub, _ := json.Marshal(map[string]any{
		"op": "subscribe", "channels": []string{"book"}, "markets": []string{string(mkt)},
	})
	for i := 0; i < 1000; i++ {
		if err := w.c.Write(w.ctx, websocket.MessageText, sub); err != nil {
			break // the router (relaying the cell's own close) already ended it
		}
	}
	time.Sleep(time.Second)
	w.expectClose(4009)
}

func TestWSDedicatedHostnameIdentifiesWithoutAuthFrame(t *testing.T) {
	f := newWSFx(t, feed.WithHostTenant(func(host string) (engine.TenantID, bool) {
		return tenantFromHost(host, ".clobberhq.com")
	}))
	mkt := f.market("HOSTROUTE")

	h := NewWSHandler(f.holder, nil, ".clobberhq.com")
	ht := httptest.NewServer(h)
	t.Cleanup(ht.Close)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	c, _, err := websocket.Dial(ctx, routerWSURL(ht), &websocket.DialOptions{
		Host: "t_ws.clobberhq.com",
	})
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	c.SetReadLimit(1 << 24)
	defer c.CloseNow()
	w := &rawClient{t: t, c: c, ctx: ctx}
	ack := w.subscribe([]string{"book"}, []string{string(mkt)})
	if ack["type"] != "subscribed" {
		t.Fatalf("expected subscribed, got %v", ack)
	}
}

// feed-sandbox.clobberhq.com sits under the Dedicated suffix like every shared hostname. The
// router must not read "feed-sandbox" as a tenant (it would close every feed 1013
// cell_unavailable, which is what the tunnel's first move onto the router would have done on
// 2026-09-01): the host is unknown to the table, so the first frame identifies the environment.
func TestWSSharedHostnameUnderTheSuffixFallsThroughToTheAuthFrame(t *testing.T) {
	f := newWSFx(t)
	mkt := f.market("SHAREDHOST")

	h := NewWSHandler(f.holder, nil, ".clobberhq.com")
	ht := httptest.NewServer(h)
	t.Cleanup(ht.Close)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	c, _, err := websocket.Dial(ctx, routerWSURL(ht), &websocket.DialOptions{
		Host: "feed-sandbox.clobberhq.com",
	})
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	c.SetReadLimit(1 << 24)
	defer c.CloseNow()
	w := &rawClient{t: t, c: c, ctx: ctx}
	w.auth(map[string]any{"key": f.admin.Secret})
	ack := w.subscribe([]string{"book"}, []string{string(mkt)})
	if ack["type"] != "subscribed" {
		t.Fatalf("expected subscribed through the shared hostname, got %v", ack)
	}
}

// A WS upgrade charges the tenant bucket, so a flood of upgrades cannot dodge the ceiling by
// never sending a REST request. It charges the key and the tenant only: an upgrade names no
// account. Concurrent CONNECTION caps are a different mechanism and live in feed/.
func TestWSUpgradeChargesTheTenantBucket(t *testing.T) {
	f := newWSFx(t)
	lim := ratelimit.New(ratelimit.ClassRates{Other: ratelimit.Rates{
		Key:    ratelimit.Rate{PerSecond: 1, Burst: 50}, // generous, so it is never what binds
		Tenant: ratelimit.Rate{PerSecond: 1, Burst: 1},
	}})
	ht := f.routerHandler(func(h *WSHandler) { h.Limiter = lim })

	c := rawDial(t, routerWSURL(ht))
	c.auth(map[string]any{"key": f.admin.Secret})

	// A WS upgrade is not the order path (CLO-76), so it drew from the "other" class.
	d := lim.Take(ratelimit.Identity{Tenant: string(f.tenant)}, ratelimit.ClassOther, time.Now())
	if d.OK {
		t.Fatal("the upgrade charged no tenant token: upgrades are a free path past the ceiling")
	}
	if d.Binding != ratelimit.ScopeTenant {
		t.Fatalf("binding scope %v, want tenant", d.Binding)
	}
}

// The end to end shape of CLO-117: a browser dials the feed HOSTNAME, which means the root path,
// with nothing but a publishable key sent after the upgrade. Through the router's real mux, not
// the WSHandler alone, because the mux is where it broke: the feed answered fine on /v1/feed the
// whole time the public demo's book sat dead.
func TestWSPublishableKeyRoutesAtTheHostRoot(t *testing.T) {
	f := newWSFx(t)
	mkt := f.market("ROOTROUTE")

	ws := NewWSHandler(f.holder, nil, "")
	// A REST handler that fails the test if it is ever reached: before the fix, this is what
	// answered the upgrade, with 401 invalid_api_key.
	rest := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("the upgrade at %q reached the REST handler", r.URL.Path)
		http.Error(w, "rest", http.StatusUnauthorized)
	})
	healthz := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {})
	ht := httptest.NewServer(newMux(ws, rest, healthz))
	t.Cleanup(ht.Close)

	w := rawDial(t, routerWSURL(ht))
	w.auth(map[string]any{"key": f.pk.Secret})
	ack := w.subscribe([]string{"book"}, []string{string(mkt)})
	if ack["type"] != "subscribed" {
		t.Fatalf("expected subscribed, got %v", ack)
	}
}
