package controlplane

// A tenant whose snapshot is bigger than a journal segment migrates between two real cells.
//
// The first real migration on sandbox-1 died under a 242 MB tenant: gateway/admin.go's merge
// read its body through a 64 MiB limit, the journal's record bound was the same 64 MiB, and the
// truncated snapshot journaled, failed to restore, and failed the migration at its hash step
// (docs/DECISIONS.md, 2026-09-01). The bound is now journal.MaxRecord, 1 GiB, and this test is
// the one that would have caught the wall: a tenant built to weigh more than the old bound goes
// through the whole choreography of TestMigrationHappyPathAgainstTwoRealCells, whose fixture it
// reuses, and comes out hash-equal on the far side.
//
// The tenant is built in process (engine.Apply at hundreds of thousands of commands a second)
// and loaded into the source through the merge primitive itself, which is both the cheapest way
// to put a big tenant on a cell and the first place the old limit bit. Its weight is resting
// orders, on purpose: the idempotency window is leaving the engine (DECISIONS, "the tenant
// weighs what its idempotency window weighs") and a test whose bulk was stored responses would
// stop testing anything the day it does.

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"testing"
	"time"

	"github.com/clobberhq/clobber/controlplane/routing"
	"github.com/clobberhq/clobber/engine"
	"github.com/clobberhq/clobber/gateway"
	"github.com/clobberhq/clobber/journal"
)

const (
	bigMigrationTenant   = engine.TenantID("t_big_migrate")
	bigMigrationMarkets  = 4
	bigMigrationAccounts = 4
	// bigMigrationFloor is the old record bound: a snapshot under it proves nothing.
	bigMigrationFloor = 64 << 20
	// bigMigrationGoal is what the builder aims past, so the snapshot clears the floor by a
	// margin that does not depend on the exact per-order encoding.
	bigMigrationGoal = 72 << 20
)

// buildBigMigrationTenant constructs, in process, a tenant whose one-tenant snapshot exceeds
// bigMigrationGoal: no caps (a big tenant is a dedicated one), USDC, one API key the test uses
// on both cells, a few open binary markets, a few funded accounts, and as many resting bids as
// the goal takes, spread over eight price levels per market so the debug build's per-command
// order recount stays a walk over levels rather than orders. It returns the snapshot bytes, the
// tenant hash the target must reproduce, the key's plaintext and the order count.
func buildBigMigrationTenant(t *testing.T) (snap []byte, hash [32]byte, key string, orders int) {
	t.Helper()
	st := engine.NewState()
	at := int64(1)
	apply := func(id string, body engine.CommandBody) {
		if _, err := st.Apply(engine.Command{
			Tenant: bigMigrationTenant, ID: engine.CommandID(id), IssuedAt: at, Body: body,
		}); err != nil {
			t.Fatalf("building the big tenant, %s: %v", id, err)
		}
		at++
	}
	apply("limits", engine.SetLimits{Limits: engine.Limits{}})
	apply("usdc", engine.ConfigureCurrency{Code: "USDC", Scale: 2})
	key = gateway.NewKeyString(false)
	apply("key", engine.CreateAPIKey{Key: "key_big", Hash: gateway.HashKey(key), Role: engine.KeyRoleAdmin})

	// Ids are the shape the gateway mints (a prefix plus twelve characters), and every order
	// carries a client_order_id of the contract's own example shape, because the snapshot
	// weighs what its strings weigh and a tenant made of short test ids would be lighter per
	// order than any real one.
	markets := make([]engine.MarketID, bigMigrationMarkets)
	for i := range markets {
		markets[i] = engine.MarketID(fmt.Sprintf("mkt_big%05d", i))
		apply(fmt.Sprintf("m%d", i), engine.CreateMarket{
			Market: markets[i], Symbol: bigMigrationSymbol(i), MarketKd: engine.MarketKindBinary,
			Status: engine.MarketStatusOpen, SettlementCurrency: "USDC",
			TickSize: 1, LotSize: 1, QtyScale: 0, MinPrice: 0, MaxPrice: 100,
		})
	}
	accounts := make([]engine.AccountID, bigMigrationAccounts)
	references := make([]string, bigMigrationAccounts)
	for i := range accounts {
		accounts[i] = engine.AccountID(fmt.Sprintf("acc_big%05d", i))
		references[i] = fmt.Sprintf("big_%d", i)
		apply(fmt.Sprintf("a%d", i), engine.CreateAccount{Account: accounts[i], Reference: references[i]})
		// 10,000,000.00 USDC: a bid at 0.08 x 1 holds 8 minor units, so this funds far more
		// bids than the goal needs.
		apply(fmt.Sprintf("c%d", i), engine.Credit{Account: accounts[i], Currency: "USDC", Amount: 1_000_000_000})
	}
	// Orders round-robin the markets, and within each market the eight price levels 0.01 to
	// 0.08, so every book's best bid is 0.08 (the assertion on the far side) and every book
	// holds eight levels.
	place := func(n int) {
		for k := 0; k < n; k++ {
			orders++
			i := orders
			acct := i % bigMigrationAccounts
			apply(fmt.Sprintf("o%d", i), engine.PlaceOrder{
				Order: engine.OrderID(fmt.Sprintf("ord_%012d", i)), Account: accounts[acct],
				Market: markets[i%bigMigrationMarkets], Side: engine.SideBuy, OrderTp: engine.OrderTypeLimit,
				Price: engine.Price(1 + (i/bigMigrationMarkets)%8), Qty: 1, TIF: engine.TIFGTC,
				ClientOrderID: fmt.Sprintf("%s-bid-%07d", references[acct], i),
			})
		}
	}
	snapshot := func() []byte {
		var buf bytes.Buffer
		if err := st.SnapshotTenant(&buf, bigMigrationTenant, 0); err != nil {
			t.Fatalf("snapshotting the big tenant: %v", err)
		}
		return buf.Bytes()
	}

	// Measure what an order costs in the snapshot on a sample, place what the goal needs, and
	// top up until the snapshot actually clears it: the number of orders is derived, never
	// assumed, so a change in the order encoding moves the count rather than the assertion.
	const sample = 20_000
	base := len(snapshot())
	place(sample)
	perOrder := (len(snapshot()) - base) / sample
	if perOrder <= 0 {
		t.Fatalf("a resting order adds %d bytes to the snapshot", perOrder)
	}
	place((bigMigrationGoal-base)/perOrder - sample)
	for snap = snapshot(); len(snap) < bigMigrationGoal; snap = snapshot() {
		place(sample)
	}
	return snap, st.Ledger().TenantHash(bigMigrationTenant), key, orders
}

func bigMigrationSymbol(i int) string { return fmt.Sprintf("BIG-%d", i) }

// postOctets sends one binary body the way the control plane's cellMerge does: octet-stream, a
// declared length, the operator bearer token.
func postOctets(t *testing.T, url, bearer string, body []byte) (int, []byte) {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		t.Fatalf("building request: %v", err)
	}
	req.Header.Set("Authorization", "Bearer "+bearer)
	req.Header.Set("Content-Type", "application/octet-stream")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST %s: %v", url, err)
	}
	defer resp.Body.Close()
	respBody, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("reading response: %v", err)
	}
	return resp.StatusCode, respBody
}

// bigMigrationBookTop reads one market's top of book through a cell's public listener with the
// tenant's own key: the status and the best bid, which is how the test tells "the tenant is
// served here" from "the tenant is not here".
func bigMigrationBookTop(t *testing.T, pubURL, key, symbol string) (int, string) {
	t.Helper()
	code, body := httpJSON(t, "GET", pubURL+"/v1/markets/"+symbol+"/book?depth=1", key, "", "")
	if code != http.StatusOK {
		return code, ""
	}
	var book struct {
		Bids [][]string `json:"bids"`
	}
	if err := json.Unmarshal(body, &book); err != nil {
		t.Fatalf("decoding book: %v", err)
	}
	if len(book.Bids) == 0 {
		return code, ""
	}
	return code, book.Bids[0][0]
}

func TestMigrationOfATenantBiggerThanASegment(t *testing.T) {
	if testing.Short() {
		t.Skip("builds and moves a tenant whose snapshot exceeds 64 MiB; skipped under -short")
	}
	ctx := context.Background()

	buildStart := time.Now()
	snap, wantHash, key, orders := buildBigMigrationTenant(t)
	t.Logf("big tenant: %d resting orders, snapshot %d bytes (%.1f MiB), built in %s",
		orders, len(snap), float64(len(snap))/(1<<20), time.Since(buildStart).Round(time.Millisecond))
	if len(snap) <= bigMigrationFloor {
		t.Fatalf("the snapshot is %d bytes, under the old %d byte bound: this test proves nothing at that size", len(snap), bigMigrationFloor)
	}
	if len(snap) > journal.MaxRecord {
		t.Fatalf("the snapshot is %d bytes, above journal.MaxRecord: the builder overshot", len(snap))
	}
	wantHashHex := hex.EncodeToString(wantHash[:])

	source := newRealMigrationCell(t)
	target := newRealMigrationCell(t)
	if _, err := target.cell.CreateTenant(ctx, "t_resident"); err != nil {
		t.Fatalf("resident: %v", err)
	}

	// Load the tenant onto the source through the merge primitive: one journal record bigger
	// than a segment, which is exactly the record the old bound refused.
	loadStart := time.Now()
	code, body := postOctets(t, source.adminURL+"/admin/v1/tenants/"+string(bigMigrationTenant)+"/merge", "op-token", snap)
	if code != http.StatusOK {
		t.Fatalf("loading the big tenant onto the source: %d %s", code, body)
	}
	var loaded struct {
		Hash string `json:"hash"`
	}
	if err := json.Unmarshal(body, &loaded); err != nil {
		t.Fatalf("decoding merge response: %v", err)
	}
	if loaded.Hash != wantHashHex {
		t.Fatalf("the source's hash after loading is %s, the tenant was built at %s", loaded.Hash, wantHashHex)
	}
	t.Logf("loaded onto the source through /merge in %s", time.Since(loadStart).Round(time.Millisecond))
	if code, best := bigMigrationBookTop(t, source.pubURL, key, bigMigrationSymbol(0)); code != http.StatusOK || best == "" {
		t.Fatalf("the source does not serve the loaded tenant's book to its key: %d, best bid %q", code, best)
	}

	// The control plane, exactly as the happy path wires it: both cells and the tenant pinned
	// to the source in a memory store, a real Server on top.
	tokens := map[string]string{"SRC_TOKEN": "op-token", "TGT_TOKEN": "op-token"}
	mem := NewMemStore()
	if err := mem.PutCell(ctx, CellRecord{
		Cell:          routing.Cell{ID: "cell-src", Region: "us-east-1", Kind: routing.CellShared, APIURL: source.pubURL, RouterURL: source.pubURL, FeedURL: source.pubURL},
		AdminURL:      source.adminURL,
		AdminTokenRef: "SRC_TOKEN",
	}); err != nil {
		t.Fatalf("PutCell source: %v", err)
	}
	if err := mem.PutCell(ctx, CellRecord{
		Cell:          routing.Cell{ID: "cell-tgt", Region: "us-east-1", Kind: routing.CellShared, APIURL: target.pubURL, RouterURL: target.pubURL, FeedURL: target.pubURL},
		AdminURL:      target.adminURL,
		AdminTokenRef: "TGT_TOKEN",
	}); err != nil {
		t.Fatalf("PutCell target: %v", err)
	}
	if err := mem.PutTenant(ctx, Tenant{ID: bigMigrationTenant, Cell: "cell-src", Kind: TenantSandbox, Tier: TierShared, Region: "us-east-1"}); err != nil {
		t.Fatalf("PutTenant: %v", err)
	}
	srv, err := NewServer(mem, "dash-token", "router-token", testSigningKey(t), withResolveToken(stubResolveToken(tokens)))
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}

	migStart := time.Now()
	w := doJSON(t, srv, http.MethodPost, "/cp/v1/migrations", postMigrationRequest{
		Env: string(bigMigrationTenant), TargetCell: "cell-tgt", When: "now",
	})
	wall := time.Since(migStart)
	if w.Code != http.StatusCreated {
		t.Fatalf("POST /cp/v1/migrations: got %d, want 201: %s", w.Code, w.Body.String())
	}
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
	var mergeTook time.Duration
	for _, st := range dto.Steps {
		if st.Step == "merge" {
			started, _ := time.Parse(time.RFC3339Nano, st.StartedAt)
			finished, _ := time.Parse(time.RFC3339Nano, st.FinishedAt)
			mergeTook = finished.Sub(started)
		}
	}
	t.Logf("migration of %.1f MiB: halt %dms, merge step %s, whole POST %s",
		float64(len(snap))/(1<<20), dto.HaltDurationMS, mergeTook.Round(time.Millisecond), wall.Round(time.Millisecond))

	// The row the control plane keeps says the same.
	row, err := mem.Migration(ctx, dto.ID)
	if err != nil {
		t.Fatalf("reading the migration row: %v", err)
	}
	if row.State != "succeeded" || row.HaltDurationMS != dto.HaltDurationMS || row.TargetCell != "cell-tgt" {
		t.Fatalf("migration row: %+v", row)
	}

	// Hash equal across the move: the target reproduces the hash the tenant was built at.
	hashCode, hashBody := httpJSON(t, "GET", target.adminURL+"/admin/v1/tenants/"+string(bigMigrationTenant)+"/hash", "op-token", "", "")
	if hashCode != http.StatusOK {
		t.Fatalf("target hash: %d %s", hashCode, hashBody)
	}
	var got struct {
		Hash string `json:"hash"`
	}
	if err := json.Unmarshal(hashBody, &got); err != nil {
		t.Fatalf("decoding target hash: %v", err)
	}
	if got.Hash != wantHashHex {
		t.Fatalf("tenant hash on the target %s, want %s", got.Hash, wantHashHex)
	}

	// Gone from the source: not listed, no snapshot to give, the key no longer authenticates.
	listCode, listBody := httpJSON(t, "GET", source.adminURL+"/admin/v1/tenants", "op-token", "", "")
	if listCode != http.StatusOK {
		t.Fatalf("listing tenants on the source: %d", listCode)
	}
	if bytes.Contains(listBody, []byte(bigMigrationTenant)) {
		t.Fatalf("the source still lists %s after the migration: %s", bigMigrationTenant, listBody)
	}
	if code, _ := httpJSON(t, "GET", source.adminURL+"/admin/v1/tenants/"+string(bigMigrationTenant)+"/snapshot", "op-token", "", ""); code != http.StatusNotFound {
		t.Fatalf("the source still snapshots the evicted tenant: %d", code)
	}
	if code, _ := bigMigrationBookTop(t, source.pubURL, key, bigMigrationSymbol(0)); code != http.StatusUnauthorized {
		t.Fatalf("the evicted tenant's key still authenticates on the source: %d", code)
	}

	// Present on the target: every market's book serves to the same key, with a best bid where
	// the builder left one.
	for i := 0; i < bigMigrationMarkets; i++ {
		code, best := bigMigrationBookTop(t, target.pubURL, key, bigMigrationSymbol(i))
		if code != http.StatusOK || best != "0.08" {
			t.Fatalf("the moved book %s on the target: %d, best bid %q, want 0.08", bigMigrationSymbol(i), code, best)
		}
	}
	// And the routing table settled on the target with nobody left mid-migration.
	signed, ok, err := mem.Current(ctx)
	if err != nil || !ok {
		t.Fatalf("Current: ok=%v err=%v", ok, err)
	}
	table, err := routing.Decode(signed.Bytes)
	if err != nil {
		t.Fatalf("decoding table: %v", err)
	}
	if table.Tenants[bigMigrationTenant] != "cell-tgt" || len(table.Migrating) != 0 {
		t.Fatalf("routing table after the move: tenant on %q, migrating %v", table.Tenants[bigMigrationTenant], table.Migrating)
	}
}
