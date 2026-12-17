package store_test

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/clobberhq/clobber/engine"
	"github.com/clobberhq/clobber/gateway"
	"github.com/clobberhq/clobber/internal/clog"
	"github.com/clobberhq/clobber/internal/useragent"
	"github.com/clobberhq/clobber/store"
)

// The whole webhook loop the contract publishes: register, trade, receive the signed delivery,
// verify with the recipe the docs print, watch a failing endpoint back off and retry, and watch
// a delete stop deliveries immediately.

// verifySignature is the published Node.js snippet, in Go: split the header, HMAC over
// "{t}.{raw_body}" with the secret string, constant time compare.
func verifySignature(header, secret string, body []byte) bool {
	var ts, v1 string
	for _, part := range strings.Split(header, ",") {
		k, v, _ := strings.Cut(part, "=")
		switch k {
		case "t":
			ts = v
		case "v1":
			v1 = v
		}
	}
	if _, err := strconv.ParseInt(ts, 10, 64); err != nil {
		return false
	}
	mac := hmac.New(sha256.New, []byte(secret))
	fmt.Fprintf(mac, "%s.", ts)
	mac.Write(body)
	return hmac.Equal([]byte(hex.EncodeToString(mac.Sum(nil))), []byte(v1))
}

type received struct {
	body      []byte
	signature string
	agent     string
}

func TestWebhookDeliveryEndToEnd(t *testing.T) {
	f := newFixture(t)
	key := f.bootstrap(t, "t_hooks")

	var (
		mu       sync.Mutex
		got      []received
		failNext bool
	)
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body := make([]byte, r.ContentLength)
		r.Body.Read(body)
		mu.Lock()
		defer mu.Unlock()
		if failNext {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		got = append(got, received{
			body:      body,
			signature: r.Header.Get("Clobber-Signature"),
			agent:     r.Header.Get("User-Agent"),
		})
	}))
	t.Cleanup(target.Close)

	// The contract wants https; the engine enforces it, so the test target registers behind a
	// rewritten scheme and the dispatcher's client is pointed at the plain listener.
	url := "https://" + strings.TrimPrefix(target.URL, "http://")

	var reg struct {
		ID     string `json:"id"`
		Secret string `json:"secret"`
		Status string `json:"status"`
	}
	w := f.mustPost(t, "/v1/webhooks", key, "", fmt.Sprintf(
		`{"url":%q,"events":["market.settled","order.filled"],"description":"test"}`, url))
	decodeInto(t, w, &reg)
	if reg.ID == "" || !strings.HasPrefix(reg.Secret, "whsec_") || reg.Status != "enabled" {
		t.Fatalf("registration: %+v", reg)
	}

	// Trade and settle: order.filled and market.settled deliveries.
	f.mustPost(t, "/v1/markets", key, "", rainMarket)
	alice := f.account(t, key, "alice")
	bob := f.account(t, key, "bob")
	f.order(t, key, alice, "buy", "0.61", "10")
	f.order(t, key, bob, "sell", "0.61", "10")
	if w := f.call("POST", "/v1/markets/WILL-IT-RAIN-BA/resolve", key, "", `{"outcome":"yes"}`); w.Code != http.StatusOK {
		t.Fatalf("resolve: %d %s", w.Code, w.Body.String())
	}
	f.catchUp(t)

	disp := store.NewDispatcher(f.st, "cell_test")
	disp.Client = target.Client()
	// The test target serves http; deliveries carry the https url the contract demands, so the
	// transport rewrites the scheme back. Production never does this, the test has to.
	disp.Client.Transport = &schemeRewriter{base: http.DefaultTransport}
	disp.Sign = func(tn engine.TenantID, wh engine.WebhookID, ts int64, body []byte) string {
		return gateway.SignWebhookPayload(
			gateway.DeriveWebhookSecret([]byte(testWebhookRoot), tn, wh), ts, body)
	}
	alive := true
	disp.StillRegistered = func(engine.TenantID, engine.WebhookID) bool { return alive }

	now := time.Now()
	if _, err := disp.Tick(t.Context(), now); err != nil {
		t.Fatalf("tick: %v", err)
	}
	mu.Lock()
	if len(got) < 3 { // two fills and a settled, at least
		mu.Unlock()
		t.Fatalf("deliveries: %d", len(got))
	}
	sample := got[0]
	sawSettled := false
	for _, g := range got {
		if !verifySignature(g.signature, reg.Secret, g.body) {
			mu.Unlock()
			t.Fatalf("signature failed verification: %s over %s", g.signature, g.body)
		}
		// Who we say we are in the customer's log. Go's default names a
		// language and not a product, which is the whole point of CLO-264.
		if g.agent != useragent.UserAgent {
			mu.Unlock()
			t.Fatalf("User-Agent: got %q, want %q", g.agent, useragent.UserAgent)
		}
		if strings.Contains(string(g.body), `"type":"market.settled"`) {
			sawSettled = true
		}
	}
	firstCount := len(got)
	mu.Unlock()
	if !sawSettled {
		t.Fatalf("no settled delivery in %s", sample.body)
	}

	// Nothing pending: a second tick delivers nothing new.
	if n, err := disp.Tick(t.Context(), now.Add(time.Second)); err != nil || n != 0 {
		t.Fatalf("second tick: %d %v", n, err)
	}

	// A failing endpoint backs off: the delivery stays pending, is not retried before the
	// ladder's first rung, and lands when the endpoint recovers.
	mu.Lock()
	failNext = true
	mu.Unlock()
	f.mustPost(t, "/v1/markets", key, "", `{"symbol":"SECOND-RAIN","kind":"binary","tick_size":"0.01","settlement_currency":"USDC"}`)
	decodeInto(t, f.mustPost(t, "/v1/orders", key, alice,
		`{"market":"SECOND-RAIN","side":"buy","type":"limit","price":"0.30","qty":"5"}`), &struct{}{})
	decodeInto(t, f.mustPost(t, "/v1/orders", key, bob,
		`{"market":"SECOND-RAIN","side":"sell","type":"limit","price":"0.30","qty":"5"}`), &struct{}{})
	f.catchUp(t)

	base := now.Add(time.Minute)
	if n, err := disp.Tick(t.Context(), base); err != nil || n != 0 {
		t.Fatalf("failing endpoint delivered: %d %v", n, err)
	}
	mu.Lock()
	failNext = false
	mu.Unlock()
	// Inside the backoff window nothing retries; past it, the retry lands.
	if n, err := disp.Tick(t.Context(), base.Add(time.Second)); err != nil || n != 0 {
		t.Fatalf("retried inside the backoff window: %d %v", n, err)
	}
	n, err := disp.Tick(t.Context(), base.Add(31*time.Second))
	if err != nil || n == 0 {
		t.Fatalf("the recovered endpoint got nothing: %d %v", n, err)
	}
	mu.Lock()
	if len(got) <= firstCount {
		mu.Unlock()
		t.Fatal("no new deliveries after recovery")
	}
	mu.Unlock()

	// DELETE stops it immediately: pending rows cancel on the next tick, and no new rows
	// enqueue once the projector replays the delete.
	if w := f.call("DELETE", "/v1/webhooks/"+reg.ID, key, "", ""); w.Code != http.StatusOK {
		t.Fatalf("delete: %d %s", w.Code, w.Body.String())
	}
	alive = false
	decodeInto(t, f.mustPost(t, "/v1/orders", key, alice,
		`{"market":"SECOND-RAIN","side":"buy","type":"limit","price":"0.31","qty":"5"}`), &struct{}{})
	decodeInto(t, f.mustPost(t, "/v1/orders", key, bob,
		`{"market":"SECOND-RAIN","side":"sell","type":"limit","price":"0.31","qty":"5"}`), &struct{}{})
	f.catchUp(t)
	mu.Lock()
	countBefore := len(got)
	mu.Unlock()
	if n, err := disp.Tick(t.Context(), base.Add(time.Minute)); err != nil || n != 0 {
		t.Fatalf("deliveries after delete: %d %v", n, err)
	}
	mu.Lock()
	if len(got) != countBefore {
		mu.Unlock()
		t.Fatal("a deleted webhook still received")
	}
	mu.Unlock()

	// And the listing shows nothing left.
	var list struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	wl := f.call("GET", "/v1/webhooks", key, "", "")
	decodeInto(t, wl, &list)
	if len(list.Data) != 0 {
		t.Fatalf("listing after delete: %s", wl.Body.String())
	}
}

// schemeRewriter downgrades https to http, so a test target without TLS can receive the
// deliveries the engine's https-only rule produced.
type schemeRewriter struct{ base http.RoundTripper }

func (s *schemeRewriter) RoundTrip(r *http.Request) (*http.Response, error) {
	r.URL.Scheme = "http"
	return s.base.RoundTrip(r)
}

// labeledGaugeValue pulls one tenant-labelled sample out of an exposition body, in the exact
// shape Render writes it: `name{tenant="..."} value`.
func labeledGaugeValue(body, name, tenant string) (float64, bool) {
	prefix := fmt.Sprintf("%s{tenant=%q} ", name, tenant)
	for _, line := range strings.Split(body, "\n") {
		if strings.HasPrefix(line, "#") {
			continue
		}
		rest, ok := strings.CutPrefix(line, prefix)
		if !ok {
			continue
		}
		v, err := strconv.ParseFloat(strings.TrimSpace(rest), 64)
		if err != nil {
			return 0, false
		}
		return v, true
	}
	return 0, false
}

// T13: the dispatcher's two readings, queue depth and give-ups, both tenant labelled, both
// moving under a failing endpoint. The queue depth climbs while the endpoint is down, the
// give-up counter stays at zero until the 24 hour window elapses, and the give-up carries a
// structured log line naming the endpoint, the attempt count and the last status observed.
func TestWebhookMetricsMoveUnderAFailingEndpoint(t *testing.T) {
	f := newFixture(t)
	key := f.bootstrap(t, "t_hooks_metrics")

	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	t.Cleanup(target.Close)
	url := "https://" + strings.TrimPrefix(target.URL, "http://")

	f.mustPost(t, "/v1/webhooks", key, "", fmt.Sprintf(
		`{"url":%q,"events":["order.filled"],"description":"metrics test"}`, url))

	f.mustPost(t, "/v1/markets", key, "", rainMarket)
	alice := f.account(t, key, "alice")
	bob := f.account(t, key, "bob")
	f.order(t, key, alice, "buy", "0.61", "10")
	f.order(t, key, bob, "sell", "0.61", "10")
	f.catchUp(t)

	var logBuf bytes.Buffer
	disp := store.NewDispatcher(f.st, "cell_test")
	disp.Client = target.Client()
	// The registration carries the https url the contract demands; the test target is plain
	// http, so the transport rewrites the scheme back, exactly as the delivery test does.
	disp.Client.Transport = &schemeRewriter{base: http.DefaultTransport}
	disp.Sign = func(tn engine.TenantID, wh engine.WebhookID, ts int64, body []byte) string {
		return gateway.SignWebhookPayload(
			gateway.DeriveWebhookSecret([]byte(testWebhookRoot), tn, wh), ts, body)
	}
	disp.StillRegistered = func(engine.TenantID, engine.WebhookID) bool { return true }
	disp.Log = clog.New(&logBuf, clog.DefaultOptions())
	disp.RegisterMetrics(f.cell.Metrics())

	now := time.Now()
	if _, err := disp.Tick(t.Context(), now); err != nil {
		t.Fatalf("first tick: %v", err)
	}

	body := scrape(t, f)
	depth, ok := labeledGaugeValue(body, "clobber_webhook_queue_depth", "t_hooks_metrics")
	if !ok || depth <= 0 {
		t.Fatalf("queue depth did not show a pending delivery under a failing endpoint:\n%s", body)
	}
	if giveUps, ok := labeledGaugeValue(body, "clobber_webhook_giveups", "t_hooks_metrics"); ok && giveUps != 0 {
		t.Fatalf("give-ups counted before the 24 hour retry window elapsed: %v", giveUps)
	}

	// Past the give-up window, the delivery is abandoned: the queue drains and the give-up
	// counter moves.
	giveUpAt := now.Add(25 * time.Hour)
	if _, err := disp.Tick(t.Context(), giveUpAt); err != nil {
		t.Fatalf("give-up tick: %v", err)
	}

	body = scrape(t, f)
	giveUps, ok := labeledGaugeValue(body, "clobber_webhook_giveups", "t_hooks_metrics")
	if !ok || giveUps <= 0 {
		t.Fatalf("give-up count did not move after the retry window elapsed:\n%s", body)
	}
	if d, ok := labeledGaugeValue(body, "clobber_webhook_queue_depth", "t_hooks_metrics"); ok && d != 0 {
		t.Fatalf("queue depth still shows a pending delivery after giving up: %v", d)
	}

	logs := logBuf.String()
	for _, want := range []string{`"endpoint_id"`, `"attempts"`, `"last_status"`, "gave up"} {
		if !strings.Contains(logs, want) {
			t.Fatalf("give-up log line missing %q:\n%s", want, logs)
		}
	}
}

// TestPendingDeliveriesChangeHandsOnMigration is the queue half of CLO-38. The rows that matter
// are the ones in backoff against a failing endpoint: the source's dispatcher would cancel them
// the moment a migration's evict step drops the tenant (StillRegistered reads engine state the
// evict has just removed), so before the evict they have to belong to the cell that is about to
// own the tenant. This drives the store call the migration's webhooks step makes, and then plays
// out both sides: the source, now answering "not registered", must leave the rows alone, and the
// target's dispatcher must deliver them.
func TestPendingDeliveriesChangeHandsOnMigration(t *testing.T) {
	f := newFixture(t)
	key := f.bootstrap(t, "t_hooks_moving")

	var (
		mu      sync.Mutex
		got     []received
		failing = true
	)
	endpoint := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body := make([]byte, r.ContentLength)
		r.Body.Read(body)
		mu.Lock()
		defer mu.Unlock()
		if failing {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		got = append(got, received{body: body, signature: r.Header.Get("Clobber-Signature")})
	}))
	t.Cleanup(endpoint.Close)
	url := "https://" + strings.TrimPrefix(endpoint.URL, "http://")

	var reg struct {
		ID     string `json:"id"`
		Secret string `json:"secret"`
	}
	decodeInto(t, f.mustPost(t, "/v1/webhooks", key, "", fmt.Sprintf(
		`{"url":%q,"events":["order.filled"],"description":"handover test"}`, url)), &reg)

	f.mustPost(t, "/v1/markets", key, "", rainMarket)
	alice := f.account(t, key, "alice")
	bob := f.account(t, key, "bob")
	f.order(t, key, alice, "buy", "0.61", "10")
	f.order(t, key, bob, "sell", "0.61", "10")
	f.catchUp(t)

	newDispatcher := func(cell string, registered bool) *store.Dispatcher {
		d := store.NewDispatcher(f.st, cell)
		d.Client = endpoint.Client()
		d.Client.Transport = &schemeRewriter{base: http.DefaultTransport}
		d.Sign = func(tn engine.TenantID, wh engine.WebhookID, ts int64, body []byte) string {
			return gateway.SignWebhookPayload(
				gateway.DeriveWebhookSecret([]byte(testWebhookRoot), tn, wh), ts, body)
		}
		d.StillRegistered = func(engine.TenantID, engine.WebhookID) bool { return registered }
		return d
	}

	// The source tries once, the endpoint refuses, and the rows sit in backoff: this is the
	// state the exposure window is made of.
	source := newDispatcher("cell_test", true)
	now := time.Now()
	if n, err := source.Tick(t.Context(), now); err != nil || n != 0 {
		t.Fatalf("first tick against a failing endpoint: delivered=%d err=%v", n, err)
	}

	moved, err := f.st.HandOverDeliveries(t.Context(), "t_hooks_moving", "cell_test", "cell_target")
	if err != nil {
		t.Fatalf("handing over: %v", err)
	}
	if moved == 0 {
		t.Fatal("no rows changed hands, so the fills never reached the queue")
	}

	// The source is now what it is after the evict: it no longer holds the tenant, so its
	// StillRegistered says no. That answer is what used to cancel these rows. It must not see
	// them at all any more.
	evicted := newDispatcher("cell_test", false)
	if n, err := evicted.Tick(t.Context(), now.Add(2*time.Hour)); err != nil || n != 0 {
		t.Fatalf("evicted source tick: delivered=%d err=%v", n, err)
	}

	// The target owns them, and delivers them once the endpoint comes back.
	mu.Lock()
	failing = false
	mu.Unlock()
	target := newDispatcher("cell_target", true)
	n, err := target.Tick(t.Context(), now.Add(2*time.Hour))
	if err != nil {
		t.Fatalf("target tick: %v", err)
	}
	if int64(n) != moved {
		t.Fatalf("the target delivered %d of the %d rows it was handed", n, moved)
	}

	mu.Lock()
	defer mu.Unlock()
	if int64(len(got)) != moved {
		t.Fatalf("deliveries that reached the endpoint after the move: got %d, want %d", len(got), moved)
	}
	for _, g := range got {
		if !verifySignature(g.signature, reg.Secret, g.body) {
			t.Fatalf("a handed-over delivery is not signed with the tenant's secret: %s", g.signature)
		}
		if !strings.Contains(string(g.body), `"order.filled"`) {
			t.Fatalf("a handed-over delivery lost its payload: %s", g.body)
		}
	}
}

// blockingDeliverer stands in for the wire so a test can hold one tenant's attempts open and
// watch what happens to another's. The blocked tenant's attempts hang until release; every other
// tenant's wait for gate, so the test can be sure a delivery it sees happened WHILE the blocked
// tenant was in flight rather than before it.
type blockingDeliverer struct {
	blocked  engine.TenantID
	release  <-chan struct{}
	gate     <-chan struct{}
	inFlight chan engine.TenantID
	hit      chan engine.TenantID

	mu     sync.Mutex
	open   int
	peak   int
	closed bool
}

func (b *blockingDeliverer) Deliver(ctx context.Context, at store.Attempt) store.Result {
	if at.Tenant == b.blocked {
		b.mu.Lock()
		b.open++
		if b.open > b.peak {
			b.peak = b.open
		}
		b.mu.Unlock()
		select {
		case b.inFlight <- at.Tenant:
		default:
		}
		select {
		case <-b.release:
		case <-ctx.Done():
		}
		b.mu.Lock()
		b.open--
		b.mu.Unlock()
		return store.Result{Err: "blocked"}
	}
	select {
	case <-b.gate:
	case <-ctx.Done():
		return store.Result{Err: "cancelled"}
	}
	select {
	case b.hit <- at.Tenant:
	default:
	}
	return store.Result{OK: true, Status: 200}
}

func (b *blockingDeliverer) peakBlocked() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.peak
}

// CLO-34: one dead endpoint used to hold the whole cell. The batch is 64 rows behind a ten second
// timeout, so a tenant whose endpoint hangs could keep every other tenant on the box undelivered
// for minutes, and the tenant who noticed was never the tenant who caused it.
//
// The test is about simultaneity, not order: it waits until the blocked tenant is provably in
// flight, and only then lets the quiet tenant's delivery proceed. If the dispatcher had one slot,
// or delivered serially, that delivery could not happen at all while the other endpoint hangs,
// and this times out. It also asserts the other half of the shape: the blocked tenant never holds
// more than its own share of the cell's attempts.
func TestDispatcherDoesNotHeadOfLineBlock(t *testing.T) {
	f := newFixture(t)
	slowKey := f.bootstrap(t, "t_hooks_slow")
	quickKey := f.bootstrap(t, "t_hooks_quick")

	for _, reg := range []struct{ key, url string }{
		{slowKey, "https://slow.test/hook"},
		{quickKey, "https://quick.test/hook"},
	} {
		f.mustPost(t, "/v1/webhooks", reg.key, "", fmt.Sprintf(
			`{"url":%q,"events":["order.filled"],"description":"head of line"}`, reg.url))
	}

	// The blocked tenant trades first, and more: rows come out in next_at order, which is the
	// order the events happened in, so its deliveries are the ones at the head of the batch.
	fills := func(key string, crosses int) {
		t.Helper()
		f.mustPost(t, "/v1/markets", key, "", rainMarket)
		alice := f.account(t, key, "alice")
		bob := f.account(t, key, "bob")
		for i := 0; i < crosses; i++ {
			price := fmt.Sprintf("0.%02d", 30+i)
			f.order(t, key, alice, "buy", price, "5")
			f.order(t, key, bob, "sell", price, "5")
		}
	}
	fills(slowKey, 3)
	f.catchUp(t)
	fills(quickKey, 1)
	f.catchUp(t)

	release := make(chan struct{})
	gate := make(chan struct{})
	deliverer := &blockingDeliverer{
		blocked:  "t_hooks_slow",
		release:  release,
		gate:     gate,
		inFlight: make(chan engine.TenantID, 8),
		hit:      make(chan engine.TenantID, 8),
	}

	disp := store.NewDispatcher(f.st, "cell_test")
	disp.Deliverer = deliverer
	disp.StillRegistered = func(engine.TenantID, engine.WebhookID) bool { return true }

	done := make(chan error, 1)
	go func() {
		_, err := disp.Tick(context.Background(), time.Now())
		done <- err
	}()
	unblock := func() {
		select {
		case <-release:
		default:
			close(release)
		}
		select {
		case <-gate:
		default:
			close(gate)
		}
	}

	select {
	case <-deliverer.inFlight:
	case <-time.After(10 * time.Second):
		unblock()
		<-done
		t.Fatal("the blocked tenant's endpoint was never even attempted")
	}

	// It is in flight and it is going nowhere. The quiet tenant's delivery has to be able to
	// happen right now, on another worker, and this is the assertion the serial dispatcher fails.
	close(gate)
	select {
	case got := <-deliverer.hit:
		if got != "t_hooks_quick" {
			unblock()
			<-done
			t.Fatalf("the delivery that went through belonged to %s", got)
		}
	case <-time.After(10 * time.Second):
		unblock()
		<-done
		t.Fatal("the quiet tenant waited behind a hung endpoint that was not its own")
	}

	unblock()
	if err := <-done; err != nil {
		t.Fatalf("tick: %v", err)
	}
	if peak := deliverer.peakBlocked(); peak > perTenantInFlightForTest {
		t.Fatalf("the blocked tenant had %d attempts in flight at once, its share is %d",
			peak, perTenantInFlightForTest)
	}
}

// perTenantInFlightForTest mirrors the package's own cap. It is written out here rather than
// exported, because the number is an implementation choice, not a promise to anybody.
const perTenantInFlightForTest = 2

// CLO-217: until this endpoint, a customer whose endpoint returned 500 three times had no way to
// see it. The queue knew, and the queue was ours. This is the listing that answers "was it ever
// sent", with the isolation rule every account scoped listing follows: another tenant's
// registration is a 404, never a 403, because acknowledging it exists is itself a leak.
func TestWebhookDeliveriesListing(t *testing.T) {
	f := newFixture(t)
	key := f.bootstrap(t, "t_hooks_list")
	other := f.bootstrap(t, "t_hooks_other")

	// Atomic because the dispatcher now delivers a tenant's rows concurrently (CLO-34): two
	// attempts land on this handler at once, which is the point of that change.
	var delivered atomic.Int64
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		delivered.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(target.Close)
	url := "https://" + strings.TrimPrefix(target.URL, "http://")

	var reg struct {
		ID string `json:"id"`
	}
	decodeInto(t, f.mustPost(t, "/v1/webhooks", key, "", fmt.Sprintf(
		`{"url":%q,"events":["order.filled"],"description":"listing"}`, url)), &reg)

	f.mustPost(t, "/v1/markets", key, "", rainMarket)
	alice := f.account(t, key, "alice")
	bob := f.account(t, key, "bob")
	f.order(t, key, alice, "buy", "0.61", "10")
	f.order(t, key, bob, "sell", "0.61", "10")
	f.catchUp(t)

	type deliveryRow struct {
		Event       string `json:"event"`
		Type        string `json:"type"`
		Status      string `json:"status"`
		Attempts    int    `json:"attempts"`
		CreatedAt   string `json:"created_at"`
		NextAttempt string `json:"next_attempt"`
		DeliveredAt string `json:"delivered_at"`
	}
	var page struct {
		Data       []deliveryRow `json:"data"`
		NextCursor string        `json:"next_cursor"`
	}

	// Queued and not yet attempted: the state a customer is in while they are asking.
	w := f.call("GET", "/v1/webhooks/"+reg.ID+"/deliveries", key, "", "")
	if w.Code != http.StatusOK {
		t.Fatalf("listing deliveries: %d %s", w.Code, w.Body.String())
	}
	decodeInto(t, w, &page)
	if len(page.Data) != 2 { // two fills, one per side
		t.Fatalf("deliveries: %+v", page.Data)
	}
	for _, d := range page.Data {
		if d.Status != "pending" || d.Type != "order.filled" || d.Attempts != 0 {
			t.Fatalf("a freshly queued delivery reads %+v", d)
		}
		if d.NextAttempt == "" || d.DeliveredAt != "" {
			t.Fatalf("a pending delivery must carry its next attempt and no delivered_at: %+v", d)
		}
	}

	// After the dispatcher runs, the same rows say so.
	disp := store.NewDispatcher(f.st, "cell_test")
	disp.Client = target.Client()
	disp.Client.Transport = &schemeRewriter{base: http.DefaultTransport}
	disp.Sign = func(tn engine.TenantID, wh engine.WebhookID, ts int64, body []byte) string {
		return gateway.SignWebhookPayload(
			gateway.DeriveWebhookSecret([]byte(testWebhookRoot), tn, wh), ts, body)
	}
	disp.StillRegistered = func(engine.TenantID, engine.WebhookID) bool { return true }
	if _, err := disp.Tick(context.Background(), time.Now()); err != nil {
		t.Fatalf("tick: %v", err)
	}

	page.Data = nil
	decodeInto(t, f.call("GET", "/v1/webhooks/"+reg.ID+"/deliveries", key, "", ""), &page)
	if len(page.Data) != 2 {
		t.Fatalf("deliveries after the tick: %+v", page.Data)
	}
	for _, d := range page.Data {
		if d.Status != "delivered" || d.DeliveredAt == "" {
			t.Fatalf("a delivered row reads %+v", d)
		}
	}

	// The filter is a closed set: a typo answers 400 rather than an empty page that reads as
	// "nothing was ever sent".
	if w := f.call("GET", "/v1/webhooks/"+reg.ID+"/deliveries?status=delivred", key, "", ""); w.Code != http.StatusBadRequest {
		t.Fatalf("a misspelled status filter: %d %s", w.Code, w.Body.String())
	}
	page.Data = nil
	decodeInto(t, f.call("GET", "/v1/webhooks/"+reg.ID+"/deliveries?status=pending", key, "", ""), &page)
	if len(page.Data) != 0 {
		t.Fatalf("status=pending after everything was delivered: %+v", page.Data)
	}

	// Another tenant cannot name this registration, and learns nothing from trying.
	if w := f.call("GET", "/v1/webhooks/"+reg.ID+"/deliveries", other, "", ""); w.Code != http.StatusNotFound {
		t.Fatalf("another tenant reading these deliveries: %d %s", w.Code, w.Body.String())
	}
	if got := delivered.Load(); got != 2 {
		t.Fatalf("the endpoint received %d deliveries, want 2", got)
	}
}

// The readings a healthy cell with nothing to deliver publishes. This is the case the two per
// tenant series structurally cannot cover: both are rendered from maps keyed by tenant, and on a
// cell where nothing is queued and nothing was ever abandoned both maps are empty, so the scrape
// carries no webhook sample at all. The public status page had a row reading exactly those two
// and it was pinned to "no reading" for its whole life (CLO-203, CLO-204). What must exist while
// the dispatcher is alive is the cell's own summary, whatever the tenants are doing.
func TestAQuietDispatcherStillPublishesTheCellsReadings(t *testing.T) {
	f := newFixture(t)
	// No registration, no market, no trade: a cell whose customers have not asked for a webhook
	// yet, which is every cell on its first day. The projector still runs, because the queue the
	// dispatcher reads is one of its tables.
	f.catchUp(t)
	disp := store.NewDispatcher(f.st, "cell_test")
	disp.StillRegistered = func(engine.TenantID, engine.WebhookID) bool { return true }
	disp.RegisterMetrics(f.cell.Metrics())

	// Before the first pass the backlog is unknown, and unknown is published as nothing rather
	// than as a zero: an empty map here means nobody has read the queue.
	body := scrape(t, f)
	if _, ok := gaugeValue(body, "clobber_webhook_pending"); ok {
		t.Fatalf("the backlog was published before any pass had read it:\n%s", body)
	}
	if _, ok := gaugeValue(body, "clobber_webhook_dispatch_age_seconds"); !ok {
		t.Fatalf("the deadman is missing before the first pass, which is when it matters most:\n%s", body)
	}

	at := time.Now()
	disp.Clock = func() time.Time { return at.Add(90 * time.Second) }
	if _, err := disp.Tick(t.Context(), at); err != nil {
		t.Fatalf("tick on an empty queue: %v", err)
	}

	body = scrape(t, f)
	for _, name := range []string{
		"clobber_webhook_pending",
		"clobber_webhook_delivered",
		"clobber_webhook_gave_up",
	} {
		v, ok := gaugeValue(body, name)
		if !ok {
			t.Fatalf("%s is absent on a cell that is delivering everything on time:\n%s", name, body)
		}
		if v != 0 {
			t.Fatalf("%s reads %v on a cell with no registrations, want 0", name, v)
		}
	}
	age, ok := gaugeValue(body, "clobber_webhook_dispatch_age_seconds")
	if !ok || age != 90 {
		t.Fatalf("the deadman reads %v (present %v) ninety seconds after a clean pass, want 90", age, ok)
	}

	// And the per tenant pair stays exactly as it was: absent, because no tenant has anything
	// queued or abandoned. That is the reading this test exists to keep honest.
	for _, line := range strings.Split(body, "\n") {
		if strings.HasPrefix(line, "clobber_webhook_queue_depth{") ||
			strings.HasPrefix(line, "clobber_webhook_giveups{") {
			t.Fatalf("a per tenant webhook sample appeared with no tenant doing anything: %s", line)
		}
	}
}

// The deadman floors at the dispatcher's own start, so a dispatcher that has never completed a
// pass reports the age of the process rather than the age of the zero time. Same rule as
// ProjectionHealth.HealthyAge and RetentionHealth.SweepAge.
func TestDispatchAgeIsFlooredAtTheDispatchersOwnStart(t *testing.T) {
	start := time.Now()
	never := store.WebhookHealth{Started: start}
	if got := never.DispatchAge(start.Add(90 * time.Second)); got != 90 {
		t.Fatalf("a dispatcher that never ticked reports %v, want 90", got)
	}
	ran := store.WebhookHealth{Started: start, LastOK: start.Add(60 * time.Second)}
	if got := ran.DispatchAge(start.Add(90 * time.Second)); got != 30 {
		t.Fatalf("after a clean pass the deadman reports %v, want 30", got)
	}
	var unbuilt store.WebhookHealth
	if got := unbuilt.DispatchAge(start); got != 0 {
		t.Fatalf("a zero health reports %v, want 0", got)
	}
}

// A hand retry is a real second chance (CLO-267). The endpoint that was down longer than the
// ladder leaves rows reading failed, and until this endpoint the only way back was to ask us.
// What the test pins is the three calls the row makes: the queue takes it again, the 24 hour
// window runs from the retry and not from the event (a row requeued a day later must not be
// abandoned on its first failure, which is what the old age test against created_at would do),
// and attempts keeps counting, because an endpoint that failed twice must not read as fresh.
func TestRetryPutsAFinishedDeliveryBackInTheQueue(t *testing.T) {
	f := newFixture(t)
	key := f.bootstrap(t, "t_hooks_retry")
	other := f.bootstrap(t, "t_hooks_retry_other")

	var healthy atomic.Bool // the customer's endpoint, down and then back
	var hits atomic.Int64
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if !healthy.Load() {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(target.Close)
	url := "https://" + strings.TrimPrefix(target.URL, "http://")

	var reg struct {
		ID string `json:"id"`
	}
	decodeInto(t, f.mustPost(t, "/v1/webhooks", key, "", fmt.Sprintf(
		`{"url":%q,"events":["market.opened"],"description":"retry"}`, url)), &reg)
	f.mustPost(t, "/v1/markets", key, "", rainMarket)
	f.catchUp(t)

	disp := store.NewDispatcher(f.st, "cell_test")
	disp.Client = target.Client()
	disp.Client.Transport = &schemeRewriter{base: http.DefaultTransport}
	disp.Sign = func(tn engine.TenantID, wh engine.WebhookID, ts int64, body []byte) string {
		return gateway.SignWebhookPayload(
			gateway.DeriveWebhookSecret([]byte(testWebhookRoot), tn, wh), ts, body)
	}
	disp.StillRegistered = func(engine.TenantID, engine.WebhookID) bool { return true }

	type deliveryRow struct {
		Event       string `json:"event"`
		Status      string `json:"status"`
		Attempts    int    `json:"attempts"`
		NextAttempt string `json:"next_attempt"`
		DeliveredAt string `json:"delivered_at"`
	}
	list := func(t *testing.T) []deliveryRow {
		t.Helper()
		var page struct {
			Data []deliveryRow `json:"data"`
		}
		decodeInto(t, f.call("GET", "/v1/webhooks/"+reg.ID+"/deliveries", key, "", ""), &page)
		return page.Data
	}

	// One attempt that fails and goes back in the ladder, then the same row 25 hours later,
	// which is the give-up: status failed, and one attempt already on the record.
	start := time.Now()
	if _, err := disp.Tick(context.Background(), start); err != nil {
		t.Fatalf("first tick: %v", err)
	}
	if _, err := disp.Tick(context.Background(), start.Add(25*time.Hour)); err != nil {
		t.Fatalf("give-up tick: %v", err)
	}
	rows := list(t)
	// Two knocks, two attempts: the ladder's failure and the one that closed the window. Both
	// reached the endpoint, and since CLO-266 every path that reaches it counts.
	if len(rows) != 1 || rows[0].Status != "failed" || rows[0].Attempts != 2 {
		t.Fatalf("after the window closed the row reads %+v", rows)
	}
	event := rows[0].Event

	// Another tenant cannot retry it, and learns nothing from trying: not_found, never 403.
	if w := f.call("POST", "/v1/webhooks/"+reg.ID+"/deliveries/"+event+"/retry", other, "", ""); w.Code != http.StatusNotFound {
		t.Fatalf("another tenant retrying this delivery: %d %s", w.Code, w.Body.String())
	}
	// A delivery this registration does not have is the same 404, which is also the answer once
	// the 3 day sweep has deleted the row.
	if w := f.call("POST", "/v1/webhooks/"+reg.ID+"/deliveries/evt_nope_1/retry", key, "", ""); w.Code != http.StatusNotFound {
		t.Fatalf("retrying a delivery that does not exist: %d %s", w.Code, w.Body.String())
	}

	w := f.call("POST", "/v1/webhooks/"+reg.ID+"/deliveries/"+event+"/retry", key, "", "")
	if w.Code != http.StatusOK {
		t.Fatalf("retry: %d %s", w.Code, w.Body.String())
	}
	var back deliveryRow
	decodeInto(t, w, &back)
	if back.Status != "pending" || back.Attempts != 2 || back.NextAttempt == "" || back.DeliveredAt != "" {
		t.Fatalf("the retried delivery reads %+v", back)
	}

	// Retrying the row again, while it is pending, is not a refusal any more: it is the same
	// answer, and what it moves is the backoff (see TestRetryPullsAPendingDeliveryForward).
	if w := f.call("POST", "/v1/webhooks/"+reg.ID+"/deliveries/"+event+"/retry", key, "", ""); w.Code != http.StatusOK {
		t.Fatalf("retrying a pending delivery: %d %s", w.Code, w.Body.String())
	}

	// The endpoint comes back, and the next tick delivers the row the queue had given up on,
	// which is the whole point of the button.
	healthy.Store(true)
	if _, err := disp.Tick(context.Background(), time.Now().Add(time.Second)); err != nil {
		t.Fatalf("delivering tick: %v", err)
	}
	rows = list(t)
	if len(rows) != 1 || rows[0].Status != "delivered" || rows[0].DeliveredAt == "" {
		t.Fatalf("the recovered delivery reads %+v", rows)
	}
	// Three knocks now: two failures and the one that landed. attempts is not reset by the
	// button, so an endpoint that failed forty times never reads as healthy after one.
	if rows[0].Attempts != 3 {
		t.Fatalf("attempts reads %d, want the 3 knocks it really took", rows[0].Attempts)
	}
	if got := hits.Load(); got != 3 {
		t.Fatalf("the endpoint saw %d attempts, want 3", got)
	}

	// A delivered row is retryable too: the customer receives the event twice, which is what
	// the contract already tells them to handle ("make your handler idempotent on event.id").
	if w := f.call("POST", "/v1/webhooks/"+reg.ID+"/deliveries/"+event+"/retry", key, "", ""); w.Code != http.StatusOK {
		t.Fatalf("retrying a delivered delivery: %d %s", w.Code, w.Body.String())
	}

	// It journals no command, so it refuses an Idempotency-Key rather than accept one it
	// cannot honour, the same stance the batch endpoint takes.
	req := httptest.NewRequest("POST", "/v1/webhooks/"+reg.ID+"/deliveries/"+event+"/retry", nil)
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("Idempotency-Key", "k1")
	rec := httptest.NewRecorder()
	f.srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("an Idempotency-Key on the retry: %d %s", rec.Code, rec.Body.String())
	}
}

// The window half of the same card, at the level where the clock is the caller's: a delivery
// retried a day after it was queued gets a fresh 24 hours, so its first failure climbs the
// ladder instead of being abandoned for the age of the event. Measured against created_at (what
// the dispatcher did before CLO-267) this row would go straight back to failed, which would make
// the retry endpoint a button that changes a status for one tick and nothing else.
func TestARetriedDeliveryGetsAFreshRetryWindow(t *testing.T) {
	f := newFixture(t)
	key := f.bootstrap(t, "t_hooks_window")

	var hits atomic.Int64
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	t.Cleanup(target.Close)
	url := "https://" + strings.TrimPrefix(target.URL, "http://")

	var reg struct {
		ID string `json:"id"`
	}
	decodeInto(t, f.mustPost(t, "/v1/webhooks", key, "", fmt.Sprintf(
		`{"url":%q,"events":["market.opened"],"description":"window"}`, url)), &reg)
	f.mustPost(t, "/v1/markets", key, "", rainMarket)
	f.catchUp(t)

	disp := store.NewDispatcher(f.st, "cell_test")
	disp.Client = target.Client()
	disp.Client.Transport = &schemeRewriter{base: http.DefaultTransport}
	disp.Sign = func(tn engine.TenantID, wh engine.WebhookID, ts int64, body []byte) string {
		return gateway.SignWebhookPayload(
			gateway.DeriveWebhookSecret([]byte(testWebhookRoot), tn, wh), ts, body)
	}
	disp.StillRegistered = func(engine.TenantID, engine.WebhookID) bool { return true }

	start := time.Now()
	if _, err := disp.Tick(context.Background(), start.Add(25*time.Hour)); err != nil {
		t.Fatalf("give-up tick: %v", err)
	}

	type deliveryRow struct {
		Event    string `json:"event"`
		Status   string `json:"status"`
		Attempts int    `json:"attempts"`
	}
	var page struct {
		Data []deliveryRow `json:"data"`
	}
	decodeInto(t, f.call("GET", "/v1/webhooks/"+reg.ID+"/deliveries", key, "", ""), &page)
	if len(page.Data) != 1 || page.Data[0].Status != "failed" {
		t.Fatalf("after the window closed the row reads %+v", page.Data)
	}
	// The give-up does not count the knock it gave up on, so this is whatever the ladder had
	// recorded before; what the retry must not do is reset it.
	before := page.Data[0].Attempts

	// The retry happens a day after the event, which is the realistic case: somebody noticed in
	// the morning. now is the caller's, which is why this assertion lives here and not behind
	// the HTTP handler.
	retried := start.Add(26 * time.Hour)
	res, err := f.st.RetryWebhookDelivery(context.Background(), "t_hooks_window",
		engine.WebhookID(reg.ID), page.Data[0].Event, retried.UnixNano())
	if err != nil {
		t.Fatalf("retry: %v", err)
	}
	if !res.Found || res.Delivery.Status != "pending" {
		t.Fatalf("the retry answered %+v", res)
	}

	if _, err := disp.Tick(context.Background(), retried.Add(time.Second)); err != nil {
		t.Fatalf("tick inside the new window: %v", err)
	}
	page.Data = nil
	decodeInto(t, f.call("GET", "/v1/webhooks/"+reg.ID+"/deliveries", key, "", ""), &page)
	if len(page.Data) != 1 || page.Data[0].Status != "pending" {
		t.Fatalf("a failure inside the new window must climb the ladder, not end it: %+v", page.Data)
	}
	if page.Data[0].Attempts != before+1 {
		t.Fatalf("attempts reads %d, want the %d it had plus this failure", page.Data[0].Attempts, before)
	}
	if got := hits.Load(); got != 2 {
		t.Fatalf("the endpoint saw %d attempts, want 2", got)
	}
}

// The breaker (store/webhook_endpoints.go). A tenant producing events against a URL nobody is
// serving used to queue for 24 hours: 49,212 rows in 100 minutes on sandbox-1, and 32 UPDATEs a
// second to keep saying the same thing. What this pins is the whole cycle: the endpoint is
// suspended, its queue is cancelled rather than retried, its events stop being queued and are
// counted, the registration says so through the public API, and one 2xx puts everything back.

// breakerFixture is a registration on order.filled against an endpoint the test can kill and
// revive, plus a dispatcher whose clock the test owns.
type breakerFixture struct {
	f       *fixture
	key     string
	hookID  string
	disp    *store.Dispatcher
	healthy *atomic.Bool
	hits    *atomic.Int64
}

func newBreakerFixture(t *testing.T, tenant string) *breakerFixture {
	t.Helper()
	f := newFixture(t)
	key := f.bootstrap(t, tenant)

	var healthy atomic.Bool
	var hits atomic.Int64
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if !healthy.Load() {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(target.Close)

	var reg struct {
		ID string `json:"id"`
	}
	decodeInto(t, f.mustPost(t, "/v1/webhooks", key, "", fmt.Sprintf(
		`{"url":%q,"events":["order.filled"],"description":"breaker"}`,
		"https://"+strings.TrimPrefix(target.URL, "http://"))), &reg)
	f.mustPost(t, "/v1/markets", key, "", rainMarket)

	disp := store.NewDispatcher(f.st, "cell_test")
	disp.Client = target.Client()
	disp.Client.Transport = &schemeRewriter{base: http.DefaultTransport}
	disp.Sign = func(tn engine.TenantID, wh engine.WebhookID, ts int64, body []byte) string {
		return gateway.SignWebhookPayload(
			gateway.DeriveWebhookSecret([]byte(testWebhookRoot), tn, wh), ts, body)
	}
	disp.StillRegistered = func(engine.TenantID, engine.WebhookID) bool { return true }

	return &breakerFixture{f: f, key: key, hookID: reg.ID, disp: disp, healthy: &healthy, hits: &hits}
}

// trade crosses one pair, which is two fills and therefore two deliveries.
func (b *breakerFixture) trade(t *testing.T, price string) {
	t.Helper()
	alice := b.f.account(t, b.key, "alice"+price)
	bob := b.f.account(t, b.key, "bob"+price)
	b.f.order(t, b.key, alice, "buy", price, "10")
	b.f.order(t, b.key, bob, "sell", price, "10")
	b.f.catchUp(t)
}

type registrationBody struct {
	ID              string `json:"id"`
	Status          string `json:"status"`
	SuspendedAt     string `json:"suspended_at"`
	SuspendedReason string `json:"suspended_reason"`
	DroppedEvents   int64  `json:"dropped_events"`
}

func (b *breakerFixture) registration(t *testing.T) registrationBody {
	t.Helper()
	var page struct {
		Data []registrationBody `json:"data"`
	}
	decodeInto(t, b.f.call("GET", "/v1/webhooks", b.key, "", ""), &page)
	for _, h := range page.Data {
		if h.ID == b.hookID {
			return h
		}
	}
	t.Fatalf("registration %s is not in the listing: %+v", b.hookID, page.Data)
	return registrationBody{}
}

func (b *breakerFixture) deliveries(t *testing.T, status string) int {
	t.Helper()
	var page struct {
		Data []struct {
			Status string `json:"status"`
		} `json:"data"`
	}
	path := "/v1/webhooks/" + b.hookID + "/deliveries?limit=200"
	if status != "" {
		path += "&status=" + status
	}
	decodeInto(t, b.f.call("GET", path, b.key, "", ""), &page)
	return len(page.Data)
}

func TestABrokenEndpointIsSuspendedAndStopsBeingQueuedFor(t *testing.T) {
	b := newBreakerFixture(t, "t_breaker")
	br := b.f.st.Breaker()
	br.MinFailures = 3
	br.SuspendAfter = time.Hour

	// Both gates hold on their own. Two failures is under the count, and four failures inside a
	// second is under the window: this is the deploy on the customer's side that the ladder
	// exists for, and it must not trip anything.
	b.trade(t, "0.61")
	if _, err := b.disp.Tick(context.Background(), time.Now()); err != nil {
		t.Fatalf("first tick: %v", err)
	}
	if got := b.registration(t).Status; got != "enabled" {
		t.Fatalf("two failures read %q, want enabled", got)
	}
	b.trade(t, "0.62")
	if _, err := b.disp.Tick(context.Background(), time.Now()); err != nil {
		t.Fatalf("second tick: %v", err)
	}
	if got := b.registration(t).Status; got != "enabled" {
		t.Fatalf("four failures inside the window read %q, want enabled", got)
	}
	if n := b.deliveries(t, "pending"); n != 4 {
		t.Fatalf("pending while the ladder is running: %d, want 4", n)
	}

	// The window closing is what trips it. The knob stands in for the quarter of an hour: the
	// dispatcher's clock is the test's, but the projector's is the journal's, so a fake future
	// tick would put the suspension after the events that follow it.
	br.SuspendAfter = 0
	b.trade(t, "0.63")
	if _, err := b.disp.Tick(context.Background(), time.Now()); err != nil {
		t.Fatalf("tripping tick: %v", err)
	}
	reg := b.registration(t)
	if reg.Status != "suspended" || reg.SuspendedAt == "" || reg.SuspendedReason == "" {
		t.Fatalf("the suspended registration reads %+v", reg)
	}
	// The queue is cancelled in one statement rather than retried for a day, and that includes
	// the rows that were still in backoff from before the trip.
	if n := b.deliveries(t, "pending"); n != 0 {
		t.Fatalf("%d deliveries still pending against a suspended endpoint", n)
	}
	if n := b.deliveries(t, "cancelled"); n != 6 {
		t.Fatalf("cancelled deliveries: %d, want the 6 that were queued", n)
	}

	// And the point of the whole mechanism: new events are not queued at all, and what was
	// dropped is counted on the registration rather than hidden.
	b.trade(t, "0.64")
	b.trade(t, "0.65")
	if n := b.deliveries(t, "pending"); n != 0 {
		t.Fatalf("%d new deliveries queued for a suspended endpoint", n)
	}
	if got := b.registration(t).DroppedEvents; got != 4 {
		t.Fatalf("dropped_events reads %d, want the 4 fills nobody was told about", got)
	}
	hits := b.hits.Load()

	// The probe, brought forward by the knob because the test cannot age the journal by an
	// hour: one delivery is queued, it finds the endpoint back up, and that 2xx resumes
	// everything.
	br.ProbeEvery = 0
	b.healthy.Store(true)
	b.trade(t, "0.66")
	if n := b.deliveries(t, "pending"); n == 0 {
		t.Fatalf("the probe was not queued")
	}
	if _, err := b.disp.Tick(context.Background(), time.Now()); err != nil {
		t.Fatalf("probe tick: %v", err)
	}
	if got := b.registration(t).Status; got != "enabled" {
		t.Fatalf("after a 2xx the registration reads %q, want enabled", got)
	}
	if b.hits.Load() <= hits {
		t.Fatalf("the probe never reached the endpoint")
	}

	// The cell's own count of what it declined to queue survives the registration going away:
	// it is the process's number, not the row's, and a delete that walked it backwards would
	// make a gauge documented as monotone lie (found live on sandbox-1, 2026-09-14).
	cellDropped := b.f.st.Breaker().Dropped()
	if cellDropped < 4 {
		t.Fatalf("the cell counted %d dropped events, want at least the 4 it dropped", cellDropped)
	}

	// Resumed means queued for again, which is the assertion that separates a state change
	// from a working breaker. The dropped count is history and must not move.
	br.ProbeEvery = time.Hour
	b.trade(t, "0.67")
	if n := b.deliveries(t, "pending"); n != 2 {
		t.Fatalf("after the resume, new events are not being queued: %d pending", n)
	}
	if got := b.registration(t).DroppedEvents; got != 4 {
		t.Fatalf("dropped_events moved to %d after the resume; it is history, it must not grow", got)
	}

	// Deleting the registration forgets its state, and the cell's count keeps standing.
	if w := b.f.call("DELETE", "/v1/webhooks/"+b.hookID, b.key, "", ""); w.Code != http.StatusOK {
		t.Fatalf("deleting the registration: %d %s", w.Code, w.Body.String())
	}
	b.trade(t, "0.68")
	if got := b.f.st.Breaker().Dropped(); got < cellDropped {
		t.Fatalf("the cell's dropped count fell from %d to %d when a registration went away",
			cellDropped, got)
	}
}

// The blip: an endpoint that fails a few times and then answers must never be suspended,
// whatever the failure count would say on its own, because the ladder exists for exactly that.
func TestAnEndpointThatAnswersAgainIsNeverSuspended(t *testing.T) {
	b := newBreakerFixture(t, "t_breaker_blip")
	br := b.f.st.Breaker()
	br.MinFailures = 3
	br.SuspendAfter = time.Minute

	b.trade(t, "0.61")
	start := time.Now()
	if _, err := b.disp.Tick(context.Background(), start); err != nil {
		t.Fatalf("failing tick: %v", err)
	}
	b.healthy.Store(true)
	if _, err := b.disp.Tick(context.Background(), start.Add(time.Minute)); err != nil {
		t.Fatalf("recovering tick: %v", err)
	}

	// Two more failures an hour later: the counter restarted at the 2xx, so neither threshold
	// is met and the endpoint stays live.
	b.healthy.Store(false)
	b.trade(t, "0.62")
	if _, err := b.disp.Tick(context.Background(), start.Add(2*time.Hour)); err != nil {
		t.Fatalf("second failing tick: %v", err)
	}
	if got := b.registration(t).Status; got != "enabled" {
		t.Fatalf("a blip suspended the endpoint: %q", got)
	}
	if n := b.deliveries(t, "pending"); n != 2 {
		t.Fatalf("the two new deliveries should still be climbing the ladder: %d pending", n)
	}
}

// The way back by hand, for somebody who has just fixed their server: admin, idempotent, and
// scoped to the tenant like every other registration call.
func TestResumeBringsASuspendedEndpointBackByHand(t *testing.T) {
	b := newBreakerFixture(t, "t_breaker_resume")
	other := b.f.bootstrap(t, "t_breaker_resume_other")
	br := b.f.st.Breaker()
	br.MinFailures = 1
	br.SuspendAfter = 0

	b.trade(t, "0.61")
	if _, err := b.disp.Tick(context.Background(), time.Now()); err != nil {
		t.Fatalf("tick: %v", err)
	}
	if got := b.registration(t).Status; got != "suspended" {
		t.Fatalf("the endpoint reads %q, want suspended", got)
	}

	// Another tenant cannot resume it and learns nothing from trying.
	if w := b.f.call("POST", "/v1/webhooks/"+b.hookID+"/resume", other, "", ""); w.Code != http.StatusNotFound {
		t.Fatalf("another tenant resuming this endpoint: %d %s", w.Code, w.Body.String())
	}

	w := b.f.call("POST", "/v1/webhooks/"+b.hookID+"/resume", b.key, "", "")
	if w.Code != http.StatusOK {
		t.Fatalf("resume: %d %s", w.Code, w.Body.String())
	}
	var body registrationBody
	decodeInto(t, w, &body)
	if body.Status != "enabled" || body.SuspendedAt != "" {
		t.Fatalf("the resumed registration reads %+v", body)
	}
	// Idempotent: resuming a live endpoint is the same postcondition, not an error.
	if w := b.f.call("POST", "/v1/webhooks/"+b.hookID+"/resume", b.key, "", ""); w.Code != http.StatusOK {
		t.Fatalf("resuming a live endpoint: %d %s", w.Code, w.Body.String())
	}
	b.trade(t, "0.62")
	if n := b.deliveries(t, "pending"); n != 2 {
		t.Fatalf("a resumed endpoint must be queued for again: %d pending", n)
	}
}

// The other half of the same afternoon (2026-09-14). The breaker stops a DEAD endpoint from
// queueing forever; these two pin what happens to a HEALTHY one that is simply busier than the
// drain, which is what actually let the sandbox queue outrun delivery: 14.6 events a second
// arriving, 10.8 leaving, with sixty two of the cell's sixty four workers idle.

// A registration with a mountain of due rows must not own the batch. Before the batch was picked
// per registration, one tenant's 47,000 overdue deliveries were every batch until they drained,
// and the tenant with 14 rows waited sixteen minutes for work that takes 30 ms.
func TestOneBusyEndpointDoesNotOwnTheBatch(t *testing.T) {
	f := newFixture(t)
	busyKey := f.bootstrap(t, "t_drain_busy")
	quietKey := f.bootstrap(t, "t_drain_quiet")

	var mu sync.Mutex
	seen := map[string]int{}
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seen[r.URL.Path]++
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(target.Close)
	base := "https://" + strings.TrimPrefix(target.URL, "http://")

	for _, reg := range []struct{ key, path string }{
		{busyKey, "/busy"},
		{quietKey, "/quiet"},
	} {
		f.mustPost(t, "/v1/webhooks", reg.key, "", fmt.Sprintf(
			`{"url":%q,"events":["order.filled"],"description":"drain"}`, base+reg.path))
	}

	// The busy tenant trades first and more, so under the old selection (oldest due rows on the
	// cell, one batch) its deliveries are the whole batch and the quiet one is not in it.
	fills := func(key string, crosses int) {
		t.Helper()
		f.mustPost(t, "/v1/markets", key, "", rainMarket)
		alice := f.account(t, key, "alice")
		bob := f.account(t, key, "bob")
		for i := 0; i < crosses; i++ {
			price := fmt.Sprintf("0.%02d", 30+i)
			f.order(t, key, alice, "buy", price, "5")
			f.order(t, key, bob, "sell", price, "5")
		}
	}
	fills(busyKey, 5) // ten deliveries
	f.catchUp(t)
	fills(quietKey, 1) // two, and they are the youngest rows on the cell
	f.catchUp(t)

	disp := store.NewDispatcher(f.st, "cell_test")
	disp.Client = target.Client()
	disp.Client.Transport = &schemeRewriter{base: http.DefaultTransport}
	disp.StillRegistered = func(engine.TenantID, engine.WebhookID) bool { return true }
	// A batch smaller than the busy tenant's backlog is the whole point: with four rows per
	// registration, the old selection would spend the batch on the busy one and never reach the
	// quiet one.
	disp.BatchPerEndpoint = 4

	if _, err := disp.Tick(context.Background(), time.Now()); err != nil {
		t.Fatalf("tick: %v", err)
	}

	mu.Lock()
	busy, quiet := seen["/busy"], seen["/quiet"]
	mu.Unlock()
	if quiet != 2 {
		t.Fatalf("the quiet registration got %d of its 2 deliveries in the first tick, "+
			"while the busy one got %d: the batch is not fair", quiet, busy)
	}
	if busy > 4 {
		t.Fatalf("the busy registration took %d rows in one batch, its share is 4", busy)
	}
}

// An endpoint that is accepting deliveries earns more than two attempts at once. Two was never
// about fairness, it was that a dead endpoint and a fast one looked the same; the breaker can
// tell them apart, so the fast one gets the cell's idle workers.
func TestAHealthyEndpointEarnsMoreThanTwoInFlight(t *testing.T) {
	f := newFixture(t)
	key := f.bootstrap(t, "t_drain_fast")

	var mu sync.Mutex
	var open, peak int
	release := make(chan struct{})
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		open++
		if open > peak {
			peak = open
		}
		mu.Unlock()
		<-release // every attempt of the second tick is held open at once
		mu.Lock()
		open--
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(target.Close)

	f.mustPost(t, "/v1/webhooks", key, "", fmt.Sprintf(
		`{"url":%q,"events":["order.filled"],"description":"fast"}`,
		"https://"+strings.TrimPrefix(target.URL, "http://")))

	f.mustPost(t, "/v1/markets", key, "", rainMarket)
	alice := f.account(t, key, "alice")
	bob := f.account(t, key, "bob")
	cross := func(price string) {
		t.Helper()
		f.order(t, key, alice, "buy", price, "5")
		f.order(t, key, bob, "sell", price, "5")
	}

	// One delivery first, let through immediately: this is the endpoint proving it accepts
	// anything at all, which is what the slots are earned with.
	close(release)
	cross("0.30")
	f.catchUp(t)
	disp := store.NewDispatcher(f.st, "cell_test")
	disp.Client = target.Client()
	disp.Client.Transport = &schemeRewriter{base: http.DefaultTransport}
	disp.StillRegistered = func(engine.TenantID, engine.WebhookID) bool { return true }
	if _, err := disp.Tick(context.Background(), time.Now()); err != nil {
		t.Fatalf("first tick: %v", err)
	}
	mu.Lock()
	peak = 0
	mu.Unlock()

	// Now a batch of eight, all held open together. A cap of two would peak at two.
	held := make(chan struct{})
	release = held
	for i := 0; i < 4; i++ {
		cross(fmt.Sprintf("0.%02d", 40+i))
	}
	f.catchUp(t)
	done := make(chan error, 1)
	go func() {
		_, err := disp.Tick(context.Background(), time.Now())
		done <- err
	}()

	deadline := time.After(10 * time.Second)
	for {
		mu.Lock()
		got := peak
		mu.Unlock()
		if got > perTenantInFlightForTest {
			break
		}
		select {
		case <-deadline:
			close(held)
			<-done
			t.Fatalf("a healthy endpoint peaked at %d attempts in flight, still the old cap of %d",
				got, perTenantInFlightForTest)
		case <-time.After(20 * time.Millisecond):
		}
	}
	close(held)
	if err := <-done; err != nil {
		t.Fatalf("second tick: %v", err)
	}
}

// What the endpoint answered is on the row (CLO-266). Until this, a customer whose handler was
// returning 500 could see that we kept trying and nothing about why: the status lived in a span
// and in one log line on the give-up, neither of which they can read. The four facts here are
// the four a person asks in order: did it answer, what did it say, how long did it take, and
// what was in the body.
//
// It also pins the attempt count, which is the bug this screen showed: a delivery that landed on
// the first knock read "0 attempts", because attempts moved only on the retry path.
func TestTheQueueKeepsWhatTheEndpointAnswered(t *testing.T) {
	f := newFixture(t)
	key := f.bootstrap(t, "t_hooks_answer")

	var healthy atomic.Bool
	// A body far longer than the cap, so what lands on the row is the prefix and the prefix is
	// where the useful part of a real error page is.
	longBody := `{"error":"boom"}` + "\n" + strings.Repeat("x", 2000)
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !healthy.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(longBody))
			return
		}
		time.Sleep(20 * time.Millisecond)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	}))
	t.Cleanup(target.Close)
	live := "https://" + strings.TrimPrefix(target.URL, "http://")

	register := func(url, description string) string {
		t.Helper()
		var reg struct {
			ID string `json:"id"`
		}
		decodeInto(t, f.mustPost(t, "/v1/webhooks", key, "", fmt.Sprintf(
			`{"url":%q,"events":["market.opened"],"description":%q}`, url, description)), &reg)
		return reg.ID
	}
	answering := register(live, "answers")
	// Port 1 on loopback: the request leaves and nothing answers, which is the other half of the
	// distinction the row has to keep.
	gone := register("https://127.0.0.1:1", "is not there")

	f.mustPost(t, "/v1/markets", key, "", rainMarket)
	f.catchUp(t)

	type deliveryRow struct {
		Event      string `json:"event"`
		Status     string `json:"status"`
		Attempts   int    `json:"attempts"`
		LastStatus *int   `json:"last_status"`
		LastMS     *int   `json:"last_duration_ms"`
		LastError  string `json:"last_error"`
		LastBody   string `json:"last_body"`
	}
	list := func(t *testing.T, hook string) []deliveryRow {
		t.Helper()
		var page struct {
			Data []deliveryRow `json:"data"`
		}
		decodeInto(t, f.call("GET", "/v1/webhooks/"+hook+"/deliveries", key, "", ""), &page)
		return page.Data
	}

	// Queued and never attempted: last_status is null, which is not the same JSON as 0 and must
	// not become it. A zero here would read as "we called and nothing answered".
	rows := list(t, answering)
	if len(rows) != 1 || rows[0].Attempts != 0 || rows[0].LastStatus != nil {
		t.Fatalf("before the first attempt the row reads %+v", rows)
	}

	disp := store.NewDispatcher(f.st, "cell_test")
	disp.Client = target.Client()
	disp.Client.Transport = &schemeRewriter{base: http.DefaultTransport}
	disp.Sign = func(tn engine.TenantID, wh engine.WebhookID, ts int64, body []byte) string {
		return gateway.SignWebhookPayload(
			gateway.DeriveWebhookSecret([]byte(testWebhookRoot), tn, wh), ts, body)
	}
	disp.StillRegistered = func(engine.TenantID, engine.WebhookID) bool { return true }

	start := time.Now()
	if _, err := disp.Tick(context.Background(), start); err != nil {
		t.Fatalf("first tick: %v", err)
	}

	// The endpoint that refused us: its code, its body, and no transport error, because there
	// was nothing wrong with the call.
	rows = list(t, answering)
	if len(rows) != 1 || rows[0].Status != "pending" || rows[0].Attempts != 1 {
		t.Fatalf("after one refusal the row reads %+v", rows)
	}
	if rows[0].LastStatus == nil || *rows[0].LastStatus != http.StatusServiceUnavailable {
		t.Fatalf("last_status reads %v, want 503", rows[0].LastStatus)
	}
	if rows[0].LastError != "" {
		t.Fatalf("a refusal is not a transport failure, but last_error reads %q", rows[0].LastError)
	}
	if !strings.HasPrefix(rows[0].LastBody, `{"error":"boom"}`) {
		t.Fatalf("last_body lost the part a person reads: %q", rows[0].LastBody)
	}
	if len(rows[0].LastBody) != 512 {
		t.Fatalf("last_body is %d bytes, want the documented 512 byte cut", len(rows[0].LastBody))
	}

	// The endpoint that is not there: status 0, and the failure written out, which is what tells
	// "your server rejected us" apart from "your server was not listening".
	rows = list(t, gone)
	if len(rows) != 1 || rows[0].Attempts != 1 {
		t.Fatalf("the unreachable endpoint's row reads %+v", rows)
	}
	if rows[0].LastStatus == nil || *rows[0].LastStatus != 0 {
		t.Fatalf("last_status reads %v, want 0 for a request that got no response", rows[0].LastStatus)
	}
	if rows[0].LastError == "" {
		t.Fatalf("nothing answered and last_error says nothing: %+v", rows[0])
	}
	if rows[0].LastBody != "" {
		t.Fatalf("there was no response, but last_body reads %q", rows[0].LastBody)
	}

	// The endpoint comes back. The successful attempt counts like every other one, which is the
	// whole of the "0 attempts" bug, and it carries its own answer and its own duration.
	healthy.Store(true)
	if _, err := disp.Tick(context.Background(), start.Add(time.Minute)); err != nil {
		t.Fatalf("delivering tick: %v", err)
	}
	rows = list(t, answering)
	if len(rows) != 1 || rows[0].Status != "delivered" {
		t.Fatalf("after the endpoint recovered the row reads %+v", rows)
	}
	if rows[0].Attempts != 2 {
		t.Fatalf("attempts reads %d, want 2: the refusal and the one that landed", rows[0].Attempts)
	}
	if rows[0].LastStatus == nil || *rows[0].LastStatus != http.StatusOK {
		t.Fatalf("last_status reads %v, want 200", rows[0].LastStatus)
	}
	if rows[0].LastBody != "ok" {
		t.Fatalf("last_body reads %q, want the endpoint's own answer", rows[0].LastBody)
	}
	if rows[0].LastMS == nil || *rows[0].LastMS < 15 {
		t.Fatalf("last_duration_ms reads %v, want at least the 20 ms the endpoint slept", rows[0].LastMS)
	}
}

// One delivery, read by its event id. The listing walks newest first, so following the row you
// just retried means paging through everything queued since; this is the read that makes "did it
// land this time" one request, for the panel and for a customer's own alert.
func TestOneDeliveryReadsByItsEventID(t *testing.T) {
	f := newFixture(t)
	key := f.bootstrap(t, "t_hooks_one")
	other := f.bootstrap(t, "t_hooks_one_other")

	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusTeapot)
		_, _ = w.Write([]byte("no coffee here"))
	}))
	t.Cleanup(target.Close)

	var reg struct {
		ID string `json:"id"`
	}
	decodeInto(t, f.mustPost(t, "/v1/webhooks", key, "", fmt.Sprintf(
		`{"url":%q,"events":["market.opened"],"description":"one"}`,
		"https://"+strings.TrimPrefix(target.URL, "http://"))), &reg)
	f.mustPost(t, "/v1/markets", key, "", rainMarket)
	f.catchUp(t)

	type deliveryRow struct {
		Event      string `json:"event"`
		Type       string `json:"type"`
		Status     string `json:"status"`
		Attempts   int    `json:"attempts"`
		LastStatus *int   `json:"last_status"`
		LastBody   string `json:"last_body"`
	}
	var page struct {
		Data []deliveryRow `json:"data"`
	}
	decodeInto(t, f.call("GET", "/v1/webhooks/"+reg.ID+"/deliveries", key, "", ""), &page)
	if len(page.Data) != 1 {
		t.Fatalf("the listing has %d rows, want the one queued delivery", len(page.Data))
	}
	event := page.Data[0].Event

	one := func(t *testing.T, k string) *httptest.ResponseRecorder {
		t.Helper()
		return f.call("GET", "/v1/webhooks/"+reg.ID+"/deliveries/"+event, k, "", "")
	}

	// The same object the listing publishes, which is the point: one shape, two ways in.
	var before deliveryRow
	w := one(t, key)
	if w.Code != http.StatusOK {
		t.Fatalf("reading one delivery: %d %s", w.Code, w.Body.String())
	}
	decodeInto(t, w, &before)
	if before != page.Data[0] {
		t.Fatalf("the single read says %+v, the listing says %+v", before, page.Data[0])
	}

	// After an attempt it carries what the endpoint answered, which is what makes it worth
	// polling at all.
	disp := store.NewDispatcher(f.st, "cell_test")
	disp.Client = target.Client()
	disp.Client.Transport = &schemeRewriter{base: http.DefaultTransport}
	disp.Sign = func(tn engine.TenantID, wh engine.WebhookID, ts int64, body []byte) string {
		return gateway.SignWebhookPayload(
			gateway.DeriveWebhookSecret([]byte(testWebhookRoot), tn, wh), ts, body)
	}
	disp.StillRegistered = func(engine.TenantID, engine.WebhookID) bool { return true }
	if _, err := disp.Tick(context.Background(), time.Now()); err != nil {
		t.Fatalf("tick: %v", err)
	}
	var after deliveryRow
	decodeInto(t, one(t, key), &after)
	if after.Attempts != 1 || after.LastStatus == nil || *after.LastStatus != http.StatusTeapot {
		t.Fatalf("after one attempt the single read says %+v", after)
	}
	if after.LastBody != "no coffee here" {
		t.Fatalf("last_body reads %q", after.LastBody)
	}

	// Another tenant learns nothing: not_found, never 403, the same rule the listing and the
	// retry follow. Same answer for an event id that does not exist, which is also what a
	// customer gets once the 3 day sweep has taken the row.
	if w := one(t, other); w.Code != http.StatusNotFound {
		t.Fatalf("another tenant reading this delivery: %d %s", w.Code, w.Body.String())
	}
	if w := f.call("GET", "/v1/webhooks/"+reg.ID+"/deliveries/evt_nope_1", key, "", ""); w.Code != http.StatusNotFound {
		t.Fatalf("reading a delivery that does not exist: %d %s", w.Code, w.Body.String())
	}
}

// A pending delivery is retryable, and what the retry moves is the backoff (2026-09-14). The
// ladder caps at an hour, so a row that has failed a dozen times is an hour away from its next
// attempt; the person pressing the button has just restarted the server that ladder is waiting
// on. Refusing them, which is what this endpoint did until now, made the wait the product.
func TestRetryPullsAPendingDeliveryForward(t *testing.T) {
	f := newFixture(t)
	key := f.bootstrap(t, "t_hooks_forward")

	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	t.Cleanup(target.Close)

	var reg struct {
		ID string `json:"id"`
	}
	decodeInto(t, f.mustPost(t, "/v1/webhooks", key, "", fmt.Sprintf(
		`{"url":%q,"events":["market.opened"],"description":"forward"}`,
		"https://"+strings.TrimPrefix(target.URL, "http://"))), &reg)
	f.mustPost(t, "/v1/markets", key, "", rainMarket)
	f.catchUp(t)

	disp := store.NewDispatcher(f.st, "cell_test")
	disp.Client = target.Client()
	disp.Client.Transport = &schemeRewriter{base: http.DefaultTransport}
	disp.Sign = func(tn engine.TenantID, wh engine.WebhookID, ts int64, body []byte) string {
		return gateway.SignWebhookPayload(
			gateway.DeriveWebhookSecret([]byte(testWebhookRoot), tn, wh), ts, body)
	}
	disp.StillRegistered = func(engine.TenantID, engine.WebhookID) bool { return true }

	type deliveryRow struct {
		Event       string `json:"event"`
		Status      string `json:"status"`
		Attempts    int    `json:"attempts"`
		NextAttempt string `json:"next_attempt"`
	}
	var page struct {
		Data []deliveryRow `json:"data"`
	}

	// One failure puts the row on the ladder, with its next attempt half a minute out.
	if _, err := disp.Tick(context.Background(), time.Now()); err != nil {
		t.Fatalf("first tick: %v", err)
	}
	decodeInto(t, f.call("GET", "/v1/webhooks/"+reg.ID+"/deliveries", key, "", ""), &page)
	if len(page.Data) != 1 || page.Data[0].Status != "pending" {
		t.Fatalf("after one refusal the row reads %+v", page.Data)
	}
	waiting := page.Data[0]
	onTheLadder, err := time.Parse(time.RFC3339Nano, waiting.NextAttempt)
	if err != nil {
		t.Fatalf("next_attempt does not parse: %v", err)
	}
	if !onTheLadder.After(time.Now()) {
		t.Fatalf("the ladder should have pushed the next attempt out, it reads %s", waiting.NextAttempt)
	}

	w := f.call("POST", "/v1/webhooks/"+reg.ID+"/deliveries/"+waiting.Event+"/retry", key, "", "")
	if w.Code != http.StatusOK {
		t.Fatalf("retrying a pending delivery: %d %s", w.Code, w.Body.String())
	}
	var back deliveryRow
	decodeInto(t, w, &back)
	if back.Status != "pending" {
		t.Fatalf("a retried pending delivery reads %+v", back)
	}
	// The knock count is history and the retry does not rewrite it, exactly as on a finished row.
	if back.Attempts != waiting.Attempts {
		t.Fatalf("attempts moved from %d to %d", waiting.Attempts, back.Attempts)
	}
	dueNow, err := time.Parse(time.RFC3339Nano, back.NextAttempt)
	if err != nil {
		t.Fatalf("next_attempt does not parse: %v", err)
	}
	if !dueNow.Before(onTheLadder) {
		t.Fatalf("the retry left the next attempt at %s, it was %s", back.NextAttempt, waiting.NextAttempt)
	}

	// And the queue agrees: the very next pass takes it, instead of waiting out the ladder.
	if _, err := disp.Tick(context.Background(), time.Now()); err != nil {
		t.Fatalf("tick after the retry: %v", err)
	}
	page.Data = nil
	decodeInto(t, f.call("GET", "/v1/webhooks/"+reg.ID+"/deliveries", key, "", ""), &page)
	if len(page.Data) != 1 || page.Data[0].Attempts != waiting.Attempts+1 {
		t.Fatalf("the pass after the retry left the row at %+v", page.Data)
	}
}
