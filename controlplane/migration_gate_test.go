package controlplane

// W8-G3 (docs/BACKLOG.md), the M5 gate MILESTONES.md names: "a tenant with active WS clients and
// resting orders migrates between two cells; clients reconnect per docs, books verified identical
// by hash, total halt under 60s." This drives the whole stack for real: two gateway.Cells with
// their own REST, feed and admin listeners, a real controlplane.Server on the memory store, and a
// real router.New with a live Client long-polling that control plane, exactly the assembly
// cmd/clobberd -all-in-one and cmd/clobber-router build.
//
// It reuses TestMigrationHappyPathAgainstTwoRealCells's realMigrationCell fixture for the REST and
// admin listeners (newRealMigrationCell) rather than copying it: this file only adds the feed
// listener a WS test needs, which that happy-path test never touched.
//
// Size: the default resting order count is the card's own gate size, 10,000; -short
// (migrationGateOrderCount) drops it to 500 so `go test -short ./controlplane/` still exercises
// the whole choreography in under a minute. nightly.yml's migration-gate job runs this test by
// name, at the default size, with -timeout 20m.

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/clobberhq/clobber/controlplane/routing"
	"github.com/clobberhq/clobber/engine"
	"github.com/clobberhq/clobber/feed"
	"github.com/clobberhq/clobber/feed/feedclient"
	"github.com/clobberhq/clobber/gateway"
	"github.com/clobberhq/clobber/router"
)

const (
	migrationGateTenant  = engine.TenantID("t_gate_migrate")
	migrationGateMarket  = "GATE-MKT"
	migrationGateClients = 8
)

// migrationGateOrderCount is the card's 10,000, shrunk to 500 under -short so the fast lane still
// runs this test end to end.
func migrationGateOrderCount() int {
	if testing.Short() {
		return 500
	}
	return 10_000
}

// gateFeedURL starts a feed.NewServer for fx (the REST and admin listeners newRealMigrationCell
// already built) and returns its ws:// URL, the one piece that fixture does not set up for the
// happy-path test.
func gateFeedURL(t *testing.T, fx *realMigrationCell) string {
	t.Helper()
	srv := feed.NewServer(fx.cell, fx.cell)
	ht := httptest.NewServer(srv)
	t.Cleanup(ht.Close)
	return "ws" + strings.TrimPrefix(ht.URL, "http")
}

// gateRouterFedURL starts a second REST listener for fx, built WithRouterFed: the one a router
// dials (routing.Cell.RouterURL), which never rate-limits at the edge because the router already
// did (gateway/ratelimit.go). fx.pubURL stays the plain public listener this file's own setup and
// probe calls use directly; only the router itself is pointed at this one, matching how a real
// cell exposes two listeners for the two paths.
func gateRouterFedURL(t *testing.T, fx *realMigrationCell) string {
	t.Helper()
	s := gateway.NewServer(fx.cell, gateway.WithRouterFed())
	gateway.RegisterV1(s, fx.cell)
	ht := httptest.NewServer(s)
	t.Cleanup(ht.Close)
	return ht.URL
}

// gateMarketSeq reads the engine's own per-market seq counter directly off cell, in process: the
// oracle "no gap" is checked against, rather than a guess at how many admin-driven events the
// halt/merge/resume choreography itself consumes.
func gateMarketSeq(t *testing.T, cell *gateway.Gateway, tenant engine.TenantID, symbol string) uint64 {
	t.Helper()
	var seq uint64
	if err := cell.LocalCell().Read(func(st *engine.State) {
		m, ok := st.MarketBySymbol(tenant, symbol)
		if !ok {
			t.Fatalf("market %s not found", symbol)
		}
		seq = m.Seq()
	}); err != nil {
		t.Fatalf("reading market seq: %v", err)
	}
	return seq
}

// gatePlaceOrder POSTs one resting buy through the router at routerURL, returning the ack's seq.
// It never calls t.Fatal: it runs from worker goroutines placing the bulk of resting orders
// concurrently, and testing.T is not safe to fail a test from any goroutine but the test's own.
func gatePlaceOrder(routerURL, key, account, body string) (uint64, error) {
	req, err := http.NewRequest(http.MethodPost, routerURL+"/v1/orders", strings.NewReader(body))
	if err != nil {
		return 0, err
	}
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Clobber-Account", account)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		return 0, err
	}
	if resp.StatusCode != http.StatusCreated {
		return 0, fmt.Errorf("status %d: %s", resp.StatusCode, b)
	}
	var ack struct {
		Seq uint64 `json:"seq"`
	}
	if err := json.Unmarshal(b, &ack); err != nil {
		return 0, err
	}
	return ack.Seq, nil
}

// gateBooksEqual is feedclient's own equality helper, restated here (difftest/feed_gate_test.go
// carries the original): exact match on every price level's size, on both sides.
func gateBooksEqual(a, b feedclient.Book) bool {
	if len(a.Bids) != len(b.Bids) || len(a.Asks) != len(b.Asks) {
		return false
	}
	for p, q := range b.Bids {
		if a.Bids[p] != q {
			return false
		}
	}
	for p, q := range b.Asks {
		if a.Asks[p] != q {
			return false
		}
	}
	return true
}

// gateDialSubscribed dials a feedclient through routerFeedURL, starts its reader loop, subscribes
// to the gate market's book and waits for the ack, failing the test on anything else. It returns
// the client and the channel its Run loop's terminal error lands on (a server close code included:
// websocket.CloseStatus(err) recovers it).
func gateDialSubscribed(t *testing.T, ctx context.Context, routerFeedURL, routerRESTURL, key string) (*feedclient.Client, chan error) {
	t.Helper()
	fc, err := feedclient.Dial(ctx, feedclient.Config{FeedURL: routerFeedURL, RESTBase: routerRESTURL, Key: key})
	if err != nil {
		t.Fatalf("dial feed through the router: %v", err)
	}
	errc := make(chan error, 1)
	go func() { errc <- fc.Run(ctx) }()
	ack, err := fc.Subscribe(ctx, []string{"book"}, []string{migrationGateMarket})
	if err != nil {
		t.Fatalf("subscribe: %v", err)
	}
	select {
	case <-ack:
	case err := <-errc:
		t.Fatalf("connection died before the subscribe ack: %v", err)
	case <-time.After(10 * time.Second):
		t.Fatalf("no subscribe ack through the router")
	}
	return fc, errc
}

func TestLiveMigrationUnderSixtySeconds(t *testing.T) {
	n := migrationGateOrderCount()
	ctx := context.Background()

	source := newRealMigrationCell(t)
	sourceFeedURL := gateFeedURL(t, source)
	sourceRouterURL := gateRouterFedURL(t, source)
	target := newRealMigrationCell(t)
	targetFeedURL := gateFeedURL(t, target)
	targetRouterURL := gateRouterFedURL(t, target)

	tenant := migrationGateTenant
	key, err := source.cell.Bootstrap(tenant)
	if err != nil {
		t.Fatalf("bootstrap %s: %v", tenant, err)
	}
	if _, err := source.cell.Submit(ctx, engine.Command{
		Tenant: tenant,
		Body:   engine.ConfigureCurrency{Code: "USDC", Scale: 2},
	}); err != nil {
		t.Fatalf("configure USDC: %v", err)
	}
	if code, body := httpJSON(t, "POST", source.pubURL+"/v1/markets", key, "", `{
		"symbol": "`+migrationGateMarket+`", "kind": "binary", "tick_size": "0.01", "settlement_currency": "USDC"
	}`); code != http.StatusCreated {
		t.Fatalf("market: %d %s", code, body)
	}
	_, acctBody := httpJSON(t, "POST", source.pubURL+"/v1/accounts", key, "", `{ "reference": "gate_mover" }`)
	var acct struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(acctBody, &acct); err != nil {
		t.Fatalf("decoding account: %v", err)
	}
	if code, body := httpJSON(t, "POST", source.pubURL+"/v1/accounts/"+acct.ID+"/credits", key, "",
		`{ "currency": "USDC", "amount": "50000.00" }`); code != http.StatusCreated {
		t.Fatalf("credit: %d %s", code, body)
	}

	// The control plane: a memory store with both cells and the tenant already pinned to the
	// source, then a real Server on top of it.
	tokens := map[string]string{"SRC_TOKEN": "op-token", "TGT_TOKEN": "op-token"}
	mem := NewMemStore()
	srcCell := routing.Cell{ID: "cell-src", Region: "us-east-1", Kind: routing.CellShared, APIURL: source.pubURL, RouterURL: sourceRouterURL, FeedURL: sourceFeedURL}
	tgtCell := routing.Cell{ID: "cell-tgt", Region: "us-east-1", Kind: routing.CellShared, APIURL: target.pubURL, RouterURL: targetRouterURL, FeedURL: targetFeedURL}
	if err := mem.PutCell(ctx, CellRecord{Cell: srcCell, AdminURL: source.adminURL, AdminTokenRef: "SRC_TOKEN"}); err != nil {
		t.Fatalf("PutCell source: %v", err)
	}
	if err := mem.PutCell(ctx, CellRecord{Cell: tgtCell, AdminURL: target.adminURL, AdminTokenRef: "TGT_TOKEN"}); err != nil {
		t.Fatalf("PutCell target: %v", err)
	}
	if err := mem.PutTenant(ctx, Tenant{ID: tenant, Cell: "cell-src", Kind: TenantSandbox, Tier: TierShared, Region: "us-east-1"}); err != nil {
		t.Fatalf("PutTenant: %v", err)
	}

	priv := testSigningKey(t)
	srv, err := NewServer(mem, "dash-token", "router-token", priv, withResolveToken(stubResolveToken(tokens)))
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}

	// Version 1: the whole table a router needs to serve REST and WS for this tenant, published
	// before any router client ever asks for it.
	keyHash := gateway.HashKey(key)
	if _, err := srv.Publish(ctx, func(prev routing.Table) routing.Table {
		return routing.Table{
			Cells:           []routing.Cell{srcCell, tgtCell},
			Tenants:         map[engine.TenantID]routing.CellID{tenant: "cell-src"},
			Keys:            map[[32]byte]engine.TenantID{keyHash: tenant},
			PublishableKeys: map[string]engine.TenantID{},
			Migrating:       map[engine.TenantID]routing.Migration{},
		}
	}); err != nil {
		t.Fatalf("publishing the initial routing table: %v", err)
	}

	cpHT := httptest.NewServer(srv)
	t.Cleanup(cpHT.Close)

	rctx, cancel := context.WithCancel(ctx)
	t.Cleanup(cancel)
	pub := priv.Public().(ed25519.PublicKey)
	asm, err := router.New(rctx, router.Config{CPURL: cpHT.URL, CPToken: "router-token", Pubkey: pub})
	if err != nil {
		t.Fatalf("router.New: %v", err)
	}
	select {
	case <-asm.Ready():
	case <-time.After(10 * time.Second):
		t.Fatal("router never became ready against the control plane")
	}
	routerHT := httptest.NewServer(asm.Handler)
	t.Cleanup(routerHT.Close)
	routerFeedURL := "ws" + strings.TrimPrefix(routerHT.URL, "http") + "/v1/feed"

	// 8 feed clients, through the router, subscribed before the flood of orders starts.
	clients := make([]*feedclient.Client, migrationGateClients)
	errChans := make([]chan error, migrationGateClients)
	for i := 0; i < migrationGateClients; i++ {
		clients[i], errChans[i] = gateDialSubscribed(t, ctx, routerFeedURL, routerHT.URL, key)
	}

	// 10,000 resting buy limit orders, through the router, concurrently: nothing crosses (buy
	// only), so they all rest at one price level.
	orderBody := fmt.Sprintf(`{"market":%q,"side":"buy","type":"limit","price":"0.10","qty":"10"}`, migrationGateMarket)
	var maxSeq atomic.Uint64
	var failures atomic.Int64
	var firstErrMu sync.Mutex
	var firstErr error
	var wg sync.WaitGroup
	sem := make(chan struct{}, 48)
	for i := 0; i < n; i++ {
		wg.Add(1)
		sem <- struct{}{}
		go func() {
			defer wg.Done()
			defer func() { <-sem }()
			seq, err := gatePlaceOrder(routerHT.URL, key, acct.ID, orderBody)
			if err != nil {
				failures.Add(1)
				firstErrMu.Lock()
				if firstErr == nil {
					firstErr = err
				}
				firstErrMu.Unlock()
				return
			}
			for {
				old := maxSeq.Load()
				if seq <= old || maxSeq.CompareAndSwap(old, seq) {
					return
				}
			}
		}()
	}
	wg.Wait()
	if f := failures.Load(); f != 0 {
		t.Fatalf("%d/%d resting orders failed through the router, e.g. %v", f, n, firstErr)
	}
	if maxSeq.Load() == 0 {
		t.Fatalf("no order ack carried a seq")
	}

	// Two more, sequential rather than concurrent, so their seqs are exactly one order apart:
	// the engine emits more than one market-scoped event per resting order (a hold announcement
	// alongside the accept, docs/PERFORMANCE.md's "the hold announcement"), so the ack's own seq
	// is not simply the previous ack's seq plus one. This measures the true per-order stride on
	// the source, which the post-flip check below holds the target to as well: the same order
	// shape must cost the same seqs on both sides of the migration, or the chain has a gap.
	calSeq1, err := gatePlaceOrder(routerHT.URL, key, acct.ID, orderBody)
	if err != nil {
		t.Fatalf("calibration order 1: %v", err)
	}
	calSeq2, err := gatePlaceOrder(routerHT.URL, key, acct.ID, orderBody)
	if err != nil {
		t.Fatalf("calibration order 2: %v", err)
	}
	if calSeq2 <= calSeq1 {
		t.Fatalf("calibration orders did not advance the seq: %d then %d", calSeq1, calSeq2)
	}
	perOrderSeqStride := calSeq2 - calSeq1
	t.Logf("per-order seq stride on the source: %d (calibration acks %d, %d)", perOrderSeqStride, calSeq1, calSeq2)

	// Snapshot size, measured independently (not something migrate.go's DTO exposes): the card
	// asks it printed next to the halt duration and the merge time.
	snapCode, snapBody := httpJSON(t, "GET", source.adminURL+"/admin/v1/tenants/"+string(tenant)+"/snapshot", "op-token", "", "")
	if snapCode != http.StatusOK {
		t.Fatalf("pre-migration snapshot probe: %d", snapCode)
	}
	t.Logf("tenant snapshot size (pre-halt, %d resting orders): %d bytes", n, len(snapBody))

	// The hash the source reports before the halt: nothing writes to this tenant between here and
	// the migration's own halt step, so this is the hash the migration's own snapshot step must
	// see too.
	hashCode, hashBody := httpJSON(t, "GET", source.adminURL+"/admin/v1/tenants/"+string(tenant)+"/hash", "op-token", "", "")
	if hashCode != http.StatusOK {
		t.Fatalf("pre-migration hash probe: %d", hashCode)
	}
	var wantHash struct {
		Hash string `json:"hash"`
	}
	if err := json.Unmarshal(hashBody, &wantHash); err != nil {
		t.Fatalf("decoding hash: %v", err)
	}

	// --- the migration itself ---

	migStart := time.Now()
	w := doJSON(t, srv, http.MethodPost, "/cp/v1/migrations", postMigrationRequest{
		Env: string(tenant), TargetCell: "cell-tgt", When: "now",
	})
	if w.Code != http.StatusCreated {
		t.Fatalf("POST /cp/v1/migrations: got %d, want 201: %s", w.Code, w.Body.String())
	}
	wallElapsed := time.Since(migStart)

	var dto migrationDTO
	if err := json.Unmarshal(w.Body.Bytes(), &dto); err != nil {
		t.Fatalf("decoding migration: %v", err)
	}
	if dto.State != "succeeded" {
		t.Fatalf("migration state: got %q, want succeeded (detail: %s, steps: %+v)", dto.State, dto.Detail, dto.Steps)
	}
	for _, st := range dto.Steps {
		if !st.OK {
			t.Fatalf("step %q did not succeed: %s", st.Step, st.Detail)
		}
	}
	if dto.HaltDurationMS <= 0 {
		t.Fatalf("halt_duration_ms: got %d, want > 0", dto.HaltDurationMS)
	}
	if dto.HaltDurationMS >= 60_000 {
		t.Fatalf("halt duration %dms did not stay under 60s", dto.HaltDurationMS)
	}
	t.Logf("halt duration: %dms (wall clock for the whole POST: %s)", dto.HaltDurationMS, wallElapsed)

	var mergeStarted, mergeFinished time.Time
	for _, st := range dto.Steps {
		if st.Step != "merge" {
			continue
		}
		mergeStarted, _ = time.Parse(time.RFC3339Nano, st.StartedAt)
		mergeFinished, _ = time.Parse(time.RFC3339Nano, st.FinishedAt)
	}
	if !mergeStarted.IsZero() && !mergeFinished.IsZero() {
		t.Logf("merge time: %s", mergeFinished.Sub(mergeStarted))
	}

	// The routing table settled on the target, with nobody left mid-migration.
	signed, ok, err := mem.Current(ctx)
	if err != nil || !ok {
		t.Fatalf("Current: ok=%v err=%v", ok, err)
	}
	table, err := routing.Decode(signed.Bytes)
	if err != nil {
		t.Fatalf("decoding table: %v", err)
	}
	if table.Tenants[tenant] != "cell-tgt" {
		t.Fatalf("tenant cell in table: got %q, want cell-tgt", table.Tenants[tenant])
	}
	if len(table.Migrating) != 0 {
		t.Fatalf("table.Migrating: got %v, want empty", table.Migrating)
	}

	// Cell A no longer holds the tenant.
	listCode, listBody := httpJSON(t, "GET", source.adminURL+"/admin/v1/tenants", "op-token", "", "")
	if listCode != http.StatusOK {
		t.Fatalf("listing tenants on the source: %d", listCode)
	}
	var listed struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := json.Unmarshal(listBody, &listed); err != nil {
		t.Fatalf("decoding tenant list: %v", err)
	}
	for _, row := range listed.Data {
		if row.ID == string(tenant) {
			t.Fatalf("the source cell still lists %s after the migration", tenant)
		}
	}

	// Cell B's tenant hash equals the hash the source reported at snapshot.
	tgtHashCode, tgtHashBody := httpJSON(t, "GET", target.adminURL+"/admin/v1/tenants/"+string(tenant)+"/hash", "op-token", "", "")
	if tgtHashCode != http.StatusOK {
		t.Fatalf("target hash probe: %d", tgtHashCode)
	}
	var gotHash struct {
		Hash string `json:"hash"`
	}
	if err := json.Unmarshal(tgtHashBody, &gotHash); err != nil {
		t.Fatalf("decoding target hash: %v", err)
	}
	if gotHash.Hash != wantHash.Hash {
		t.Fatalf("tenant hash: source reported %q, target reports %q", wantHash.Hash, gotHash.Hash)
	}

	// Every one of the 8 clients saw 4040.
	for i, errc := range errChans {
		select {
		case err := <-errc:
			if code := websocket.CloseStatus(err); code != 4040 {
				t.Fatalf("client %d: closed with %v (code %d), want 4040", i, err, code)
			}
		case <-time.After(10 * time.Second):
			t.Fatalf("client %d: never closed after the flip", i)
		}
	}

	// Every one of the 8 clients reconnects through the router and lands on the target.
	reconnected := make([]*feedclient.Client, migrationGateClients)
	reconnErrs := make([]chan error, migrationGateClients)
	for i := 0; i < migrationGateClients; i++ {
		reconnected[i], reconnErrs[i] = gateDialSubscribed(t, ctx, routerFeedURL, routerHT.URL, key)
	}

	// The oracle: cell B's REST book, through the router (so this too proves the flip landed).
	bookCode, bookBody := httpJSON(t, "GET", routerHT.URL+"/v1/markets/"+migrationGateMarket+"/book?depth=1000", key, "", "")
	if bookCode != http.StatusOK {
		t.Fatalf("GET book through the router after the flip: %d %s", bookCode, bookBody)
	}
	var restBook struct {
		Bids [][2]string `json:"bids"`
		Asks [][2]string `json:"asks"`
	}
	if err := json.Unmarshal(bookBody, &restBook); err != nil {
		t.Fatalf("decoding the REST book: %v", err)
	}
	wantBook := feedclient.Book{Bids: map[string]string{}, Asks: map[string]string{}}
	for _, l := range restBook.Bids {
		wantBook.Bids[l[0]] = l[1]
	}
	for _, l := range restBook.Asks {
		wantBook.Asks[l[0]] = l[1]
	}

	for i, fc := range reconnected {
		deadline := time.Now().Add(15 * time.Second)
		for {
			got, ok := fc.BookOf(migrationGateMarket)
			if ok && gateBooksEqual(got, wantBook) {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("client %d did not converge on cell B's book:\n  got  bids %v asks %v\n  want bids %v asks %v",
					i, feedclient.SortedLevels(got.Bids), feedclient.SortedLevels(got.Asks),
					feedclient.SortedLevels(wantBook.Bids), feedclient.SortedLevels(wantBook.Asks))
			}
			select {
			case err := <-reconnErrs[i]:
				t.Fatalf("client %d: connection died while converging: %v", i, err)
			case <-time.After(20 * time.Millisecond):
			}
		}
	}

	// A limit order placed through the router after the flip lands on cell B, and its ack seq
	// continues from exactly where the target's own engine state landed: the same order shape
	// must cost the same seq stride on the target that it did on the source (perOrderSeqStride,
	// measured above), or the halt/merge/resume choreography skipped or repeated one across the
	// move. The oracle for "where the target landed" is the engine's own live counter, not a
	// guess at how many seqs halt and resume each consumed.
	targetSeqAfterMigration := gateMarketSeq(t, target.cell, tenant, migrationGateMarket)
	postFlipSeq, err := gatePlaceOrder(routerHT.URL, key, acct.ID, orderBody)
	if err != nil {
		t.Fatalf("placing an order through the router after the flip: %v", err)
	}
	wantPostFlipSeq := targetSeqAfterMigration + perOrderSeqStride
	if postFlipSeq != wantPostFlipSeq {
		t.Fatalf("post-flip order seq: got %d, want %d (target's post-migration seq %d plus the %d-seq stride one order costs: no gap)",
			postFlipSeq, wantPostFlipSeq, targetSeqAfterMigration, perOrderSeqStride)
	}
	t.Logf("post-flip order seq %d continues the target's post-migration seq %d with no gap (stride %d)",
		postFlipSeq, targetSeqAfterMigration, perOrderSeqStride)

	_ = clients // kept alive by errChans' reads above; referenced so the linter sees the slice used
}
