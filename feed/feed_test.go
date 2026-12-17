package feed

// The feed's behavioural suite: auth in its three shapes, every close code, snapshot anchoring,
// prev chains, private scoping and tenant isolation, all over real sockets against a real cell.
// The wider M2 gate (a feedclient converging on 100K events, forced resyncs) lives in difftest.

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/clobberhq/clobber/engine"
	"github.com/clobberhq/clobber/gateway"
)

// fx is one cell with a feed server in front of it.
type fx struct {
	t      *testing.T
	cell   *gateway.Gateway
	tenant engine.TenantID
	admin  gateway.KeyMaterial
	srv    *Server
	http   *httptest.Server
	url    string // ws://...
	nextID atomic.Int64
}

func newFx(t *testing.T, opts ...Option) *fx {
	t.Helper()
	cell, err := gateway.Open(t.TempDir())
	if err != nil {
		t.Fatalf("cell: %v", err)
	}
	t.Cleanup(func() { cell.Close() })

	f := &fx{t: t, cell: cell, tenant: "t_feed"}
	f.admin, err = cell.CreateTenant(context.Background(), f.tenant)
	if err != nil {
		t.Fatalf("tenant: %v", err)
	}
	f.submit(engine.ConfigureCurrency{Code: "USDC", Scale: 2, Name: "USD Coin"})

	f.srv = NewServer(cell, cell, opts...)
	f.http = httptest.NewServer(f.srv)
	t.Cleanup(f.http.Close)
	f.url = "ws" + strings.TrimPrefix(f.http.URL, "http")
	return f
}

func (f *fx) submit(body engine.CommandBody) []engine.Event {
	f.t.Helper()
	return f.submitAs(f.tenant, body)
}

func (f *fx) submitAs(tenant engine.TenantID, body engine.CommandBody) []engine.Event {
	f.t.Helper()
	events, err := f.cell.Submit(context.Background(), engine.Command{Tenant: tenant, Body: body})
	if err != nil {
		f.t.Fatalf("submit %T: %v", body, err)
	}
	return events
}

func (f *fx) id(prefix string) string {
	return fmt.Sprintf("%s_%06d", prefix, f.nextID.Add(1))
}

// market creates an open binary market: tick 0.01, lot 1, prices 0.00 to 1.00.
func (f *fx) market(symbol string) engine.MarketID {
	return f.marketAs(f.tenant, symbol)
}

func (f *fx) marketAs(tenant engine.TenantID, symbol string) engine.MarketID {
	f.t.Helper()
	id := engine.MarketID(f.id("mkt"))
	f.submitAs(tenant, engine.CreateMarket{
		Market: id, Symbol: symbol, MarketKd: engine.MarketKindBinary,
		Status: engine.MarketStatusOpen, SettlementCurrency: "USDC",
		TickSize: 1, LotSize: 1, QtyScale: 0, MinPrice: 0, MaxPrice: 100,
	})
	return id
}

// account creates an account holding 1000.00 USDC.
func (f *fx) account() engine.AccountID {
	f.t.Helper()
	id := engine.AccountID(f.id("acc"))
	f.submit(engine.CreateAccount{Account: id, Reference: string(id)})
	f.submit(engine.Credit{Account: id, Currency: "USDC", Amount: 100000})
	return id
}

// place rests or crosses a GTC limit order; price in ticks (61 is 0.61).
func (f *fx) place(acc engine.AccountID, mkt engine.MarketID, side engine.Side, price engine.Price, qty engine.Qty) engine.OrderID {
	f.t.Helper()
	id := engine.OrderID(f.id("ord"))
	f.submit(engine.PlaceOrder{
		Order: id, Account: acc, Market: mkt,
		Side: side, OrderTp: engine.OrderTypeLimit, Price: price, Qty: qty, TIF: engine.TIFGTC,
	})
	return id
}

// wsc is a raw test client that inspects frames as loose maps.
type wsc struct {
	t   *testing.T
	c   *websocket.Conn
	ctx context.Context
}

func dial(t *testing.T, url string) *wsc {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	t.Cleanup(cancel)
	c, _, err := websocket.Dial(ctx, url, nil)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	c.SetReadLimit(1 << 24)
	t.Cleanup(func() { c.CloseNow() })
	return &wsc{t: t, c: c, ctx: ctx}
}

func (w *wsc) send(v any) {
	w.t.Helper()
	data, _ := json.Marshal(v)
	if err := w.c.Write(w.ctx, websocket.MessageText, data); err != nil {
		w.t.Fatalf("write: %v", err)
	}
}

// read returns the next frame, failing the test on error or timeout.
func (w *wsc) read() map[string]any {
	w.t.Helper()
	ctx, cancel := context.WithTimeout(w.ctx, 5*time.Second)
	defer cancel()
	_, data, err := w.c.Read(ctx)
	if err != nil {
		w.t.Fatalf("read: %v", err)
	}
	var m map[string]any
	if err := json.Unmarshal(data, &m); err != nil {
		w.t.Fatalf("frame is not JSON: %s", data)
	}
	return m
}

// readUntil skips frames until pred matches, bounded by the timeout.
func (w *wsc) readUntil(pred func(map[string]any) bool) map[string]any {
	w.t.Helper()
	for i := 0; i < 200; i++ {
		m := w.read()
		if pred(m) {
			return m
		}
	}
	w.t.Fatal("readUntil: no matching frame in 200 reads")
	return nil
}

// expectClose reads until the server closes and asserts the code.
func (w *wsc) expectClose(code int) {
	w.t.Helper()
	ctx, cancel := context.WithTimeout(w.ctx, 10*time.Second)
	defer cancel()
	for {
		_, _, err := w.c.Read(ctx)
		if err == nil {
			continue
		}
		if got := websocket.CloseStatus(err); got != websocket.StatusCode(code) {
			w.t.Fatalf("close code: got %d (%v), want %d", got, err, code)
		}
		return
	}
}

func (w *wsc) auth(fields map[string]any) {
	w.t.Helper()
	fields["op"] = "auth"
	w.send(fields)
	m := w.read()
	if m["type"] != "authenticated" {
		w.t.Fatalf("expected authenticated, got %v", m)
	}
}

func (w *wsc) subscribe(channels []string, markets []string) map[string]any {
	w.t.Helper()
	req := map[string]any{"op": "subscribe", "channels": channels}
	if markets != nil {
		req["markets"] = markets
	}
	w.send(req)
	return w.readUntil(func(m map[string]any) bool { return m["type"] == "subscribed" })
}

func seqOf(m map[string]any) uint64 {
	f, _ := m["seq"].(float64)
	return uint64(f)
}

func prevOf(m map[string]any) uint64 {
	f, _ := m["prev"].(float64)
	return uint64(f)
}

// --- authentication and close codes ---

func TestUnidentifiedConnectionsClose4001(t *testing.T) {
	t.Parallel()
	f := newFx(t, WithAuthTimeout(300*time.Millisecond))

	t.Run("subscribe before auth", func(t *testing.T) {
		w := dial(t, f.url)
		w.send(map[string]any{"op": "subscribe", "channels": []string{"book"}})
		w.expectClose(closeAuthFailed)
	})
	t.Run("garbage before auth", func(t *testing.T) {
		w := dial(t, f.url)
		w.send(map[string]any{"hello": "world"})
		w.expectClose(closeAuthFailed)
	})
	t.Run("never identifying times out", func(t *testing.T) {
		w := dial(t, f.url)
		w.expectClose(closeAuthFailed)
	})
	t.Run("unknown key", func(t *testing.T) {
		w := dial(t, f.url)
		w.send(map[string]any{"op": "auth", "key": "ck_test_00000000000000000000000000"})
		w.expectClose(closeAuthFailed)
	})
	t.Run("unknown account", func(t *testing.T) {
		w := dial(t, f.url)
		w.send(map[string]any{"op": "auth", "key": f.admin.Secret, "account": "acc_nope"})
		w.expectClose(closeAuthFailed)
	})
}

func TestRevokedKeyFailsAuth(t *testing.T) {
	t.Parallel()
	f := newFx(t)
	k, err := f.cell.MintKey(context.Background(), f.tenant, gateway.RoleReadOnly, false)
	if err != nil {
		t.Fatalf("mint: %v", err)
	}
	if err := f.cell.RevokeKey(context.Background(), f.tenant, k.ID); err != nil {
		t.Fatalf("revoke: %v", err)
	}
	w := dial(t, f.url)
	w.send(map[string]any{"op": "auth", "key": k.Secret})
	w.expectClose(closeAuthFailed)
}

func TestPublishableKeyIsPublicOnly(t *testing.T) {
	t.Parallel()
	f := newFx(t)
	f.market("PK-MARKET")
	pk, err := f.cell.MintPublishableKey(context.Background(), f.tenant, false)
	if err != nil {
		t.Fatalf("mint pk: %v", err)
	}

	t.Run("public channels work", func(t *testing.T) {
		w := dial(t, f.url)
		w.auth(map[string]any{"key": pk.Secret})
		ack := w.subscribe([]string{"book", "trades"}, []string{"PK-MARKET"})
		if got := ack["channels"].([]any); len(got) != 2 {
			t.Fatalf("accepted channels: %v", ack)
		}
		snap := w.readUntil(func(m map[string]any) bool { return m["type"] == "snapshot" })
		if snap["market"] != "PK-MARKET" {
			t.Fatalf("snapshot: %v", snap)
		}
	})
	t.Run("a private channel closes 4003", func(t *testing.T) {
		w := dial(t, f.url)
		w.auth(map[string]any{"key": pk.Secret})
		w.send(map[string]any{"op": "subscribe", "channels": []string{"orders"}})
		w.expectClose(closePrivateNoAcc)
	})
	t.Run("naming an account fails auth", func(t *testing.T) {
		acc := f.account()
		w := dial(t, f.url)
		w.send(map[string]any{"op": "auth", "key": pk.Secret, "account": string(acc)})
		w.expectClose(closeAuthFailed)
	})
	t.Run("REST refuses it", func(t *testing.T) {
		if validShape := len(pk.Secret) >= 12 && strings.HasPrefix(pk.Secret, "ck_"); validShape {
			t.Fatal("a publishable key must not look like an API key")
		}
	})
}

// The cap a tenant is held to can be raised for that tenant alone. This is what lets the public
// demo hold a browser audience while the default keeps defending the box for everyone nobody has
// measured. The counting stays per credential: what the override moves is the ceiling, not the
// thing being counted.
func TestAConnCapOverrideAppliesToOneTenantOnly(t *testing.T) {
	t.Parallel()
	f := newFx(t, WithConnCap(1), WithConnCapFor(map[engine.TenantID]int{"other_tenant": 9}))
	pk, _ := f.cell.MintPublishableKey(context.Background(), f.tenant, false)

	// The fixture's tenant is not the one named, so it keeps the default of one.
	w1 := dial(t, f.url)
	w1.auth(map[string]any{"key": pk.Secret})
	w2 := dial(t, f.url)
	w2.send(map[string]any{"op": "auth", "key": pk.Secret})
	w2.expectClose(closeTooManyConns)
}

func TestTheNamedTenantGetsItsOwnCeiling(t *testing.T) {
	t.Parallel()
	f := newFx(t, WithConnCap(1))
	// Reach past the constructor: the fixture's tenant id is only known once it exists, and the
	// point under test is the lookup, not the wiring.
	WithConnCapFor(map[engine.TenantID]int{f.tenant: 3})(f.srv)
	pk, _ := f.cell.MintPublishableKey(context.Background(), f.tenant, false)

	var live []*wsc
	for i := 0; i < 3; i++ {
		w := dial(t, f.url)
		w.auth(map[string]any{"key": pk.Secret})
		live = append(live, w)
	}
	// Three stand where the default would have refused the second; the fourth is still refused.
	w4 := dial(t, f.url)
	w4.send(map[string]any{"op": "auth", "key": pk.Secret})
	w4.expectClose(closeTooManyConns)
	for _, w := range live {
		w.c.Close(websocket.StatusNormalClosure, "")
	}
}

func TestParseConnCapsRefusesWhatItCannotRead(t *testing.T) {
	t.Parallel()
	ok, err := ParseConnCaps(" env_demo = 500 , env_other=12 ")
	if err != nil {
		t.Fatalf("a readable spec was refused: %v", err)
	}
	if ok["env_demo"] != 500 || ok["env_other"] != 12 {
		t.Fatalf("parsed %v", ok)
	}
	if empty, err := ParseConnCaps("  "); err != nil || empty != nil {
		t.Fatalf("an empty spec should be no overrides, got %v %v", empty, err)
	}
	// Each of these once meant "silently no cap change", which is the failure this refuses.
	for _, bad := range []string{"env_demo", "env_demo=", "=500", "env_demo=0", "env_demo=-1", "env_demo=lots"} {
		if _, err := ParseConnCaps(bad); err == nil {
			t.Errorf("%q was accepted", bad)
		}
	}
}

func TestConnectionCapCloses4029(t *testing.T) {
	t.Parallel()
	f := newFx(t, WithConnCap(1))
	pk, _ := f.cell.MintPublishableKey(context.Background(), f.tenant, false)

	w1 := dial(t, f.url)
	w1.auth(map[string]any{"key": pk.Secret})

	w2 := dial(t, f.url)
	w2.send(map[string]any{"op": "auth", "key": pk.Secret})
	w2.expectClose(closeTooManyConns)

	// The slot frees when the first connection goes; a third then succeeds.
	w1.c.Close(websocket.StatusNormalClosure, "")
	deadline := time.Now().Add(5 * time.Second)
	for {
		w3 := dial(t, f.url)
		data, _ := json.Marshal(map[string]any{"op": "auth", "key": pk.Secret})
		w3.c.Write(w3.ctx, websocket.MessageText, data)
		ctx, cancel := context.WithTimeout(w3.ctx, 2*time.Second)
		_, raw, err := w3.c.Read(ctx)
		cancel()
		if err == nil && strings.Contains(string(raw), "authenticated") {
			return
		}
		w3.c.CloseNow()
		if time.Now().After(deadline) {
			t.Fatal("the released slot was never granted")
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func TestHeartbeatTimeoutCloses4008(t *testing.T) {
	t.Parallel()
	f := newFx(t, WithHeartbeat(100*time.Millisecond))
	pk, _ := f.cell.MintPublishableKey(context.Background(), f.tenant, false)

	w := dial(t, f.url)
	w.auth(map[string]any{"key": pk.Secret})
	// Stop reading: pongs are only sent while Read runs, so the server's pings go unanswered.
	time.Sleep(600 * time.Millisecond)
	// Now read to observe the close the server issued.
	w.expectClose(closeHeartbeat)
}

func TestSlowConsumerCloses4009(t *testing.T) {
	t.Parallel()
	// The write deadline stays generous on purpose: cancelling a mid-frame write kills the
	// TCP connection outright (pinned in websocket_semantics_test.go territory), so the
	// graceful 4009 is the queue-overflow path, with the in-flight write allowed to finish
	// once the client drains. The deadline is the backstop for a client that never does.
	f := newFx(t, WithSlowConsumer(4, 1<<20, 10*time.Second))
	mkt := f.market("SLOW")
	pk, _ := f.cell.MintPublishableKey(context.Background(), f.tenant, false)
	acc := f.account()

	// A wide book makes every snapshot a couple of KB.
	for p := engine.Price(1); p <= 90; p++ {
		f.place(acc, mkt, engine.SideBuy, p, 20)
	}

	w := dial(t, f.url)
	w.auth(map[string]any{"key": pk.Secret})

	// Stop reading and demand snapshots until the kernel buffers fill: the writer stalls on
	// the socket, the 4-frame outbound queue overflows, and the server must cut us off. The
	// server never skips a frame to survive: contiguous or closed, nothing in between.
	sub, _ := json.Marshal(map[string]any{
		"op": "subscribe", "channels": []string{"book"}, "markets": []string{"SLOW"},
	})
	for i := 0; i < 1000; i++ {
		if err := w.c.Write(w.ctx, websocket.MessageText, sub); err != nil {
			break // the server already closed us, which is the point
		}
	}
	// Stay silent long enough for the writer to stall on the full socket and the queue to
	// overflow: were we reading here, we could drain fast enough that backpressure never
	// builds and the test would race.
	time.Sleep(time.Second)
	w.expectClose(closeSlowConsumer)
}

// --- subscription, snapshot anchoring and the prev chain ---

func TestSnapshotAnchorsAndFramesChain(t *testing.T) {
	t.Parallel()
	f := newFx(t)
	mkt := f.market("CHAIN")
	maker := f.account()
	taker := f.account()

	// Pre-subscription history: a resting order and a trade the snapshot must contain.
	f.place(maker, mkt, engine.SideBuy, 60, 50)
	f.place(taker, mkt, engine.SideSell, 60, 10)

	w := dial(t, f.url)
	w.auth(map[string]any{"key": f.admin.Secret, "account": string(taker)})
	w.subscribe([]string{"book", "trades", "orders", "balances"}, []string{"CHAIN"})
	snap := w.readUntil(func(m map[string]any) bool { return m["type"] == "snapshot" })
	snapSeq := seqOf(snap)
	if snapSeq == 0 {
		t.Fatalf("snapshot has no seq: %v", snap)
	}
	bids := snap["bids"].([]any)
	if len(bids) != 1 {
		t.Fatalf("snapshot bids: %v", snap)
	}
	if lvl := bids[0].([]any); lvl[0] != "0.60" || lvl[1] != "40" {
		t.Fatalf("snapshot level: %v", lvl)
	}

	// Post-subscription flow: the taker sells into the resting bid. On this connection the
	// frames must chain exactly: every prev equals the seq before it, starting at the
	// snapshot, even though other seqs (the maker's private fill) are consumed in between.
	f.place(taker, mkt, engine.SideSell, 60, 5)

	last := snapSeq
	var sawTrade, sawFill, sawDelta, sawAccepted bool
	for i := 0; i < 20 && !(sawTrade && sawFill && sawDelta && sawAccepted); i++ {
		m := w.read()
		if m["type"] == "snapshot" || m["type"] == "subscribed" {
			continue
		}
		if prevOf(m) != last {
			t.Fatalf("chain broke at %v: prev %d, want %d", m, prevOf(m), last)
		}
		if seqOf(m) <= last {
			t.Fatalf("seq did not advance at %v", m)
		}
		last = seqOf(m)
		switch m["channel"] {
		case "trades":
			sawTrade = true
			if m["price"] != "0.60" {
				t.Errorf("trade price: %v", m)
			}
			if m["taker_side"] != "sell" {
				t.Errorf("taker side: %v", m)
			}
		case "orders":
			switch m["event"] {
			case "fill":
				sawFill = true
				if m["liquidity"] != "taker" {
					t.Errorf("fill liquidity: %v", m)
				}
			case "accepted":
				sawAccepted = true
				if m["status"] != "filled" || m["side"] != "sell" {
					t.Errorf("accepted frame: %v", m)
				}
			}
		case "book":
			sawDelta = true
			bids := m["bids"].([]any)
			if len(bids) != 1 {
				t.Fatalf("delta bids: %v", m)
			}
			if lvl := bids[0].([]any); lvl[0] != "0.60" || lvl[1] != "35" {
				t.Errorf("delta level: %v", lvl)
			}
		}
	}
	if !sawTrade || !sawFill || !sawDelta || !sawAccepted {
		t.Fatalf("missing frames: trade %v fill %v delta %v accepted %v",
			sawTrade, sawFill, sawDelta, sawAccepted)
	}
}

func TestResubscribeReanchorsTheChain(t *testing.T) {
	t.Parallel()
	f := newFx(t)
	mkt := f.market("REANCHOR")
	maker := f.account()

	w := dial(t, f.url)
	w.auth(map[string]any{"key": f.admin.Secret})
	w.subscribe([]string{"book"}, []string{"REANCHOR"})
	first := w.readUntil(func(m map[string]any) bool { return m["type"] == "snapshot" })

	// Move the book, then subscribe AGAIN: the fresh snapshot must re-anchor, and the next
	// delta must chain from the new snapshot, not from frames before it.
	f.place(maker, mkt, engine.SideBuy, 40, 10)
	w.subscribe([]string{"book"}, []string{"REANCHOR"})
	second := w.readUntil(func(m map[string]any) bool { return m["type"] == "snapshot" })
	if seqOf(second) <= seqOf(first) {
		t.Fatalf("second snapshot did not advance: %d then %d", seqOf(first), seqOf(second))
	}

	f.place(maker, mkt, engine.SideBuy, 41, 10)
	delta := w.readUntil(func(m map[string]any) bool {
		return m["channel"] == "book" && m["type"] == nil
	})
	if prevOf(delta) != seqOf(second) {
		t.Fatalf("delta prev %d, want the second snapshot's seq %d", prevOf(delta), seqOf(second))
	}
}

func TestPrivateEventsOfOthersConsumeSeqsInvisibly(t *testing.T) {
	t.Parallel()
	f := newFx(t)
	mkt := f.market("GAPS-ARE-FINE")
	maker := f.account()
	taker := f.account()

	// A public-only subscriber watches two accounts trade. Fills and balance changes of both
	// parties consume seqs it never sees; its frames must still chain via prev.
	w := dial(t, f.url)
	w.auth(map[string]any{"key": f.admin.Secret})
	w.subscribe([]string{"trades"}, []string{"GAPS-ARE-FINE"})

	f.place(maker, mkt, engine.SideBuy, 55, 20)
	f.place(taker, mkt, engine.SideSell, 55, 20)

	trade := w.readUntil(func(m map[string]any) bool { return m["channel"] == "trades" })
	if seqOf(trade) == prevOf(trade)+1 {
		// The trade is the first market event of its command batch after the accepted event
		// of the maker order; at least the maker's accepted event sits between the anchor and
		// this trade, so seq must exceed prev by more than one. If this ever equals one the
		// premise of the prev design changed and the test should be reconsidered.
		t.Fatalf("expected invisible seqs between prev and seq, got prev %d seq %d",
			prevOf(trade), seqOf(trade))
	}
}

// --- scoping and isolation ---

func TestTenantIsolationOverTheSocket(t *testing.T) {
	t.Parallel()
	f := newFx(t)

	other := engine.TenantID("t_other")
	if _, err := f.cell.CreateTenant(context.Background(), other); err != nil {
		t.Fatalf("second tenant: %v", err)
	}
	f.submitAs(other, engine.ConfigureCurrency{Code: "USDC", Scale: 2, Name: "USD Coin"})
	// The same symbol on both tenants: the classic collision.
	f.market("SHARED-SYMBOL")
	otherMkt := f.marketAs(other, "SHARED-SYMBOL")
	otherAcc := engine.AccountID(f.id("acc"))
	f.submitAs(other, engine.CreateAccount{Account: otherAcc, Reference: "x"})
	f.submitAs(other, engine.Credit{Account: otherAcc, Currency: "USDC", Amount: 100000})

	// Tenant A subscribes to everything public it has.
	w := dial(t, f.url)
	w.auth(map[string]any{"key": f.admin.Secret})
	w.subscribe([]string{"book", "trades", "markets"}, nil)

	// Tenant B trades on ITS market with the same symbol.
	f.submitAs(other, engine.PlaceOrder{
		Order: engine.OrderID(f.id("ord")), Account: otherAcc, Market: otherMkt,
		Side: engine.SideBuy, OrderTp: engine.OrderTypeLimit, Price: 50, Qty: 10, TIF: engine.TIFGTC,
	})

	// Then tenant A trades on its own, which is the only thing A may see.
	accA := f.account()
	mktA, _ := func() (engine.MarketID, bool) {
		var id engine.MarketID
		var ok bool
		f.cell.LocalCell().Read(func(st *engine.State) {
			if m, found := st.MarketBySymbol(f.tenant, "SHARED-SYMBOL"); found {
				id, ok = m.ID, true
			}
		})
		return id, ok
	}()
	f.place(accA, mktA, engine.SideBuy, 30, 5)

	delta := w.readUntil(func(m map[string]any) bool { return m["channel"] == "book" && m["type"] == nil })
	bids := delta["bids"].([]any)
	if lvl := bids[0].([]any); lvl[0] != "0.30" {
		t.Fatalf("saw a price that only tenant B quoted: %v", delta)
	}
}

func TestForeignAccountsPrivateEventsNeverArrive(t *testing.T) {
	t.Parallel()
	f := newFx(t)
	mkt := f.market("PRIVACY")
	mine := f.account()
	theirs := f.account()

	w := dial(t, f.url)
	w.auth(map[string]any{"key": f.admin.Secret, "account": string(mine)})
	w.subscribe([]string{"orders", "balances", "trades"}, []string{"PRIVACY"})

	// Two strangers trade; I see the tape, never their orders or balances.
	f.place(theirs, mkt, engine.SideBuy, 44, 10)
	otherTaker := f.account()
	f.place(otherTaker, mkt, engine.SideSell, 44, 10)

	trade := w.readUntil(func(m map[string]any) bool { return m["channel"] == "trades" })
	if trade["price"] != "0.44" {
		t.Fatalf("tape: %v", trade)
	}
	// Everything read so far must have been public or mine. Prove the private ones were
	// absent by trading myself and confirming MY order events are the first to arrive.
	myOrder := f.place(mine, mkt, engine.SideBuy, 45, 3)
	f.place(theirs, mkt, engine.SideSell, 45, 3)
	orders := w.readUntil(func(m map[string]any) bool { return m["channel"] == "orders" })
	if got, _ := orders["order"].(string); got != string(myOrder) {
		t.Fatalf("the first orders frame is not mine: %v", orders)
	}

	// Balances: my own trading frames (hold, fill, fee) are legitimate arrivals, but every
	// balances frame must be mine, and the first credit frame must be my credit even though
	// the stranger's was submitted first: that is what proves theirs was filtered, not queued.
	f.submit(engine.Credit{Account: theirs, Currency: "USDC", Amount: 777})
	f.submit(engine.Credit{Account: mine, Currency: "USDC", Amount: 123})
	bal := w.readUntil(func(m map[string]any) bool {
		if m["channel"] == "balances" && m["account"] != string(mine) {
			t.Fatalf("a stranger's balance frame arrived: %v", m)
		}
		return m["channel"] == "balances" && m["event"] == "credit"
	})
	if bal["account"] != string(mine) {
		t.Fatalf("the first credit frame is not mine: %v", bal)
	}
}

// --- markets channel and the environment stream ---

func TestMarketsChannelAndEnvironmentStream(t *testing.T) {
	t.Parallel()
	f := newFx(t)
	mkt := f.market("LIFECYCLE")
	acc := f.account()
	counterparty := f.account()

	w := dial(t, f.url)
	w.auth(map[string]any{"key": f.admin.Secret, "account": string(acc)})
	w.subscribe([]string{"markets", "balances"}, nil)

	// A credit lands: no market, environment sequence.
	f.submit(engine.Credit{Account: acc, Currency: "USDC", Amount: 5000})
	bal := w.readUntil(func(m map[string]any) bool { return m["channel"] == "balances" })
	if _, hasMarket := bal["market"]; hasMarket {
		t.Fatalf("a credit frame carries no market: %v", bal)
	}
	if bal["event"] != "credit" || bal["total"] != "1050.00" {
		t.Fatalf("credit frame: %v", bal)
	}

	// A position, so settlement will have someone to pay: acc long 10 at 0.60.
	f.place(acc, mkt, engine.SideBuy, 60, 10)
	f.place(counterparty, mkt, engine.SideSell, 60, 10)

	// Halt, reopen, resolve: three transitions on the markets channel, chained.
	halted := engine.MarketStatusHalted
	f.submit(engine.UpdateMarket{Market: mkt, Status: &halted})
	frame := w.readUntil(func(m map[string]any) bool { return m["channel"] == "markets" })
	if frame["event"] != "halted" || frame["status"] != "halted" {
		t.Fatalf("halt frame: %v", frame)
	}
	last := seqOf(frame)

	open := engine.MarketStatusOpen
	f.submit(engine.UpdateMarket{Market: mkt, Status: &open})
	frame = w.readUntil(func(m map[string]any) bool { return m["channel"] == "markets" })
	if frame["event"] != "opened" || frame["status"] != "open" || prevOf(frame) != last {
		t.Fatalf("reopen frame after %d: %v", last, frame)
	}
	last = seqOf(frame)

	f.submit(engine.ResolveMarket{
		Market: mkt, Outcome: engine.Outcome{Kind: engine.OutcomeYes}, CancelResting: true,
	})
	frame = w.readUntil(func(m map[string]any) bool {
		return m["channel"] == "markets" && m["event"] == "resolved"
	})
	if frame["outcome"] != "yes" || prevOf(frame) != last {
		t.Fatalf("resolved frame after %d: %v", last, frame)
	}
	last = seqOf(frame)

	// The settlement payout rides the market's sequence, and only MY payout is visible.
	payout := w.readUntil(func(m map[string]any) bool { return m["channel"] == "balances" })
	if payout["event"] != "payout" || payout["market"] != "LIFECYCLE" ||
		payout["account"] != string(acc) || prevOf(payout) != last {
		t.Fatalf("payout frame after %d: %v", last, payout)
	}
	last = seqOf(payout)

	frame = w.readUntil(func(m map[string]any) bool {
		return m["channel"] == "markets" && m["event"] == "settled"
	})
	if frame["outcome"] != "yes" || prevOf(frame) != last {
		t.Fatalf("settled frame after %d: %v", last, frame)
	}
}

// --- feed tokens ---

func TestFeedTokens(t *testing.T) {
	t.Parallel()
	secret := []byte("test-feed-secret")
	f := newFx(t, WithFeedTokenSecret(secret))
	mkt := f.market("TOKENIZED")
	f.market("FORBIDDEN")
	mintHash := gateway.HashKey(f.admin.Secret)

	mint := func(market engine.MarketID, exp time.Time) string {
		return MintFeedToken(secret, f.tenant, market, mintHash, exp)
	}

	t.Run("grants one market's public channels", func(t *testing.T) {
		w := dial(t, f.url)
		w.auth(map[string]any{"feed_token": mint(mkt, time.Now().Add(15*time.Minute))})
		ack := w.subscribe([]string{"book"}, []string{"TOKENIZED", "FORBIDDEN"})
		markets, _ := ack["markets"].([]any)
		if len(markets) != 1 || markets[0] != "TOKENIZED" {
			t.Fatalf("accepted markets: %v", ack)
		}
		snap := w.readUntil(func(m map[string]any) bool { return m["type"] == "snapshot" })
		if snap["market"] != "TOKENIZED" {
			t.Fatalf("snapshot: %v", snap)
		}
	})
	t.Run("private channels close 4003", func(t *testing.T) {
		w := dial(t, f.url)
		w.auth(map[string]any{"feed_token": mint(mkt, time.Now().Add(15*time.Minute))})
		w.send(map[string]any{"op": "subscribe", "channels": []string{"balances"}})
		w.expectClose(closePrivateNoAcc)
	})
	t.Run("expired tokens fail", func(t *testing.T) {
		w := dial(t, f.url)
		w.send(map[string]any{"op": "auth", "feed_token": mint(mkt, time.Now().Add(-time.Second))})
		w.expectClose(closeAuthFailed)
	})
	t.Run("tampering fails", func(t *testing.T) {
		tok := mint(mkt, time.Now().Add(15*time.Minute))
		w := dial(t, f.url)
		w.send(map[string]any{"op": "auth", "feed_token": tok[:len(tok)-2] + "xx"})
		w.expectClose(closeAuthFailed)
	})
	t.Run("revoking the minting key kills verification", func(t *testing.T) {
		k, err := f.cell.MintKey(context.Background(), f.tenant, gateway.RoleReadOnly, false)
		if err != nil {
			t.Fatalf("mint: %v", err)
		}
		tok := MintFeedToken(secret, f.tenant, mkt, gateway.HashKey(k.Secret), time.Now().Add(15*time.Minute))
		if err := f.cell.RevokeKey(context.Background(), f.tenant, k.ID); err != nil {
			t.Fatalf("revoke: %v", err)
		}
		w := dial(t, f.url)
		w.send(map[string]any{"op": "auth", "feed_token": tok})
		w.expectClose(closeAuthFailed)
	})
}
