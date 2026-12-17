package controlplane

// CLO-71: a migration costs a tenant latency, not errors. This fires REST through a real
// router.New across a real migration between two real cells (the assembly TestLiveMigrationUnder
// SixtySeconds builds, minus the feed clients) with a flood of orders and book reads running the
// whole time, and asserts that not one request for the tenant came back non-2xx. Before the hold
// existed the window between the halt and the resume answered market_halted (422) to every
// order that landed in it, and this test is the one that would have shown it.

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/clobberhq/clobber/controlplane/routing"
	"github.com/clobberhq/clobber/engine"
	"github.com/clobberhq/clobber/gateway"
	"github.com/clobberhq/clobber/router"
)

// holdProbe is one request of the flood as the client saw it.
type holdProbe struct {
	method  string
	status  int
	body    string
	err     error
	started time.Time
	took    time.Duration
}

func holdRequest(routerURL, key, account, method, path, body string) holdProbe {
	p := holdProbe{method: method, started: time.Now()}
	var rd io.Reader
	if body != "" {
		rd = strings.NewReader(body)
	}
	req, err := http.NewRequest(method, routerURL+path, rd)
	if err != nil {
		p.err = err
		return p
	}
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Clobber-Account", account)
	resp, err := http.DefaultClient.Do(req)
	p.took = time.Since(p.started)
	if err != nil {
		p.err = err
		return p
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	p.status = resp.StatusCode
	p.body = string(b)
	return p
}

func TestMigrationCostsLatencyNotErrors(t *testing.T) {
	ctx := context.Background()
	source := newRealMigrationCell(t)
	sourceRouterURL := gateRouterFedURL(t, source)
	target := newRealMigrationCell(t)
	targetRouterURL := gateRouterFedURL(t, target)

	tenant := engine.TenantID("t_hold_migrate")
	market := "HOLD-MKT"
	key, err := source.cell.Bootstrap(tenant)
	if err != nil {
		t.Fatalf("bootstrap: %v", err)
	}
	if _, err := source.cell.Submit(ctx, engine.Command{Tenant: tenant, Body: engine.ConfigureCurrency{Code: "USDC", Scale: 2}}); err != nil {
		t.Fatalf("configure USDC: %v", err)
	}
	if code, body := httpJSON(t, "POST", source.pubURL+"/v1/markets", key, "", `{
		"symbol": "`+market+`", "kind": "binary", "tick_size": "0.01", "settlement_currency": "USDC"
	}`); code != http.StatusCreated {
		t.Fatalf("market: %d %s", code, body)
	}
	_, acctBody := httpJSON(t, "POST", source.pubURL+"/v1/accounts", key, "", `{ "reference": "hold_mover" }`)
	var acct struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(acctBody, &acct); err != nil {
		t.Fatalf("decoding account: %v", err)
	}
	if code, body := httpJSON(t, "POST", source.pubURL+"/v1/accounts/"+acct.ID+"/credits", key, "",
		`{ "currency": "USDC", "amount": "1000000.00" }`); code != http.StatusCreated {
		t.Fatalf("credit: %d %s", code, body)
	}

	tokens := map[string]string{"SRC_TOKEN": "op-token", "TGT_TOKEN": "op-token"}
	mem := NewMemStore()
	srcCell := routing.Cell{ID: "cell-src", Region: "us-east-1", Kind: routing.CellShared, APIURL: source.pubURL, RouterURL: sourceRouterURL}
	tgtCell := routing.Cell{ID: "cell-tgt", Region: "us-east-1", Kind: routing.CellShared, APIURL: target.pubURL, RouterURL: targetRouterURL}
	for _, rec := range []CellRecord{
		{Cell: srcCell, AdminURL: source.adminURL, AdminTokenRef: "SRC_TOKEN"},
		{Cell: tgtCell, AdminURL: target.adminURL, AdminTokenRef: "TGT_TOKEN"},
	} {
		if err := mem.PutCell(ctx, rec); err != nil {
			t.Fatalf("PutCell %s: %v", rec.Cell.ID, err)
		}
	}
	if err := mem.PutTenant(ctx, Tenant{ID: tenant, Cell: "cell-src", Kind: TenantSandbox, Tier: TierShared, Region: "us-east-1"}); err != nil {
		t.Fatalf("PutTenant: %v", err)
	}
	priv := testSigningKey(t)
	srv, err := NewServer(mem, "dash-token", "router-token", priv, withResolveToken(stubResolveToken(tokens)))
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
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
		t.Fatalf("publishing the initial table: %v", err)
	}
	cpHT := httptest.NewServer(srv)
	t.Cleanup(cpHT.Close)

	rctx, cancel := context.WithCancel(ctx)
	t.Cleanup(cancel)
	asm, err := router.New(rctx, router.Config{CPURL: cpHT.URL, CPToken: "router-token", Pubkey: priv.Public().(ed25519.PublicKey)})
	if err != nil {
		t.Fatalf("router.New: %v", err)
	}
	select {
	case <-asm.Ready():
	case <-time.After(10 * time.Second):
		t.Fatal("router never became ready")
	}
	routerHT := httptest.NewServer(asm.Handler)
	t.Cleanup(routerHT.Close)

	// The flood: workers alternating a resting buy (nothing crosses, buy only) and a book read,
	// through the router, from before the migration starts until after it has settled.
	orderBody := fmt.Sprintf(`{"market":%q,"side":"buy","type":"limit","price":"0.10","qty":"1"}`, market)
	const workers = 12
	var mu sync.Mutex
	var probes []holdProbe
	stop := make(chan struct{})
	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for i := 0; ; i++ {
				select {
				case <-stop:
					return
				default:
				}
				var p holdProbe
				if (w+i)%2 == 0 {
					p = holdRequest(routerHT.URL, key, acct.ID, http.MethodPost, "/v1/orders", orderBody)
				} else {
					p = holdRequest(routerHT.URL, key, acct.ID, http.MethodGet, "/v1/markets/"+market+"/book?depth=5", "")
				}
				mu.Lock()
				probes = append(probes, p)
				mu.Unlock()
			}
		}(w)
	}
	// Let the flood reach steady state on the source before the move.
	time.Sleep(100 * time.Millisecond)

	migStart := time.Now()
	w := doJSON(t, srv, http.MethodPost, "/cp/v1/migrations", postMigrationRequest{
		Env: string(tenant), TargetCell: "cell-tgt", When: "now",
	})
	migEnd := time.Now()
	if w.Code != http.StatusCreated {
		close(stop)
		wg.Wait()
		t.Fatalf("POST /cp/v1/migrations: got %d, want 201: %s", w.Code, w.Body.String())
	}
	var dto migrationDTO
	if err := json.Unmarshal(w.Body.Bytes(), &dto); err != nil {
		t.Fatalf("decoding migration: %v", err)
	}
	// Keep the flood going past the settle, so requests released onto the target and requests
	// arriving after it are both in the sample.
	time.Sleep(100 * time.Millisecond)
	close(stop)
	wg.Wait()

	if dto.State != "succeeded" {
		t.Fatalf("migration state: got %q, want succeeded (detail: %s, steps: %+v)", dto.State, dto.Detail, dto.Steps)
	}

	// Zero non-2xx for the tenant, before, during and after the move.
	var during []time.Duration
	var all []time.Duration
	failures := 0
	for _, p := range probes {
		want := http.StatusCreated
		if p.method == http.MethodGet {
			want = http.StatusOK
		}
		if p.err != nil || p.status != want {
			failures++
			if failures <= 5 {
				t.Errorf("%s at +%s: got %d err=%v body=%s", p.method, p.started.Sub(migStart), p.status, p.err, p.body)
			}
		}
		all = append(all, p.took)
		if !p.started.Before(migStart) && !p.started.After(migEnd) {
			during = append(during, p.took)
		}
	}
	if failures != 0 {
		t.Fatalf("%d of %d requests through the router were not 2xx across the migration", failures, len(probes))
	}
	if len(during) == 0 {
		t.Fatalf("no request started inside the migration's %s window; the flood did not overlap it", migEnd.Sub(migStart))
	}
	st := asm.Hold.Stats()
	if st.Held == 0 {
		t.Fatalf("the hold never engaged: %+v", st)
	}
	if st.Expired != 0 {
		t.Fatalf("%d held requests hit the deadline instead of being released: %+v", st.Expired, st)
	}
	p99 := func(d []time.Duration) time.Duration {
		sort.Slice(d, func(i, j int) bool { return d[i] < d[j] })
		return d[(len(d)*99)/100]
	}
	t.Logf("%d requests, %d started inside the %s migration window, 0 non-2xx", len(probes), len(during), migEnd.Sub(migStart))
	t.Logf("hold: %d held, %d released, %d expired, %d overflowed", st.Held, st.Released, st.Expired, st.Overflowed)
	t.Logf("halt %dms; latency p99 during the window %s, p99 overall %s, max during %s",
		dto.HaltDurationMS, p99(during), p99(all), during[len(during)-1])
}

// CLO-106: TestMigrationCostsLatencyNotErrors flaked once with a 503 cell_unavailable at +1.75ms
// into the migration window. Reading router/proxy.go's Handler.ServeHTTP against router/flip.go
// and router/table.go found the shape: ServeHTTP calls MigrationHold.Wait, then, separately,
// Authenticate calls Holder.CellForTenant. Those are two independent reads of the same Holder,
// and the control plane's first migration publish (Migrating{To: ""}) can land in the instant
// between them: Wait reads "not migrating" and returns at once, CellForTenant reads the announce
// a moment later and refuses. This drives that exact interleaving directly against router's
// public API, no HTTP layer involved, first against the naive Wait-then-CellForTenant sequence
// (proxy.go's shape) to confirm the race is real and not a property of the HTTP test's own
// setup, then against MigrationHold.HoldAndResolve (the fix, router/flip.go) to prove the
// property that closes it: a caller that always resolves through HoldAndResolve never sees
// CellForTenant refuse a request the hold was supposed to be covering.
//
// The hold wins the tie: HoldAndResolve treats a CellForTenant refusal as authoritative only
// when the tenant is not migrating; otherwise it loops back into Wait, which by then sees the
// entry and holds properly.
//
// This is not itself a regression test for the naive sequence (that half is expected to fail
// occasionally, by construction, which is not how a test in this suite should behave); it only
// runs the naive sequence briefly to log the rate for the record, and then asserts the property
// on HoldAndResolve, which is the shape router/proxy.go's Handler should call through (CLO-106
// left that wiring to a follow-up: proxy.go and auth.go are outside this card's file list).
func TestHoldAndResolveClosesTheAnnounceRace(t *testing.T) {
	tenant := engine.TenantID("t_race")
	cellA := routing.Cell{ID: "cell-a", RouterURL: "http://a"}
	cellB := routing.Cell{ID: "cell-b", RouterURL: "http://b"}

	newTable := func(version uint64, migrating bool, flipped bool) routing.Table {
		tbl := routing.Table{
			Version:         version,
			Cells:           []routing.Cell{cellA, cellB},
			Tenants:         map[engine.TenantID]routing.CellID{tenant: "cell-a"},
			Keys:            map[[32]byte]engine.TenantID{},
			PublishableKeys: map[string]engine.TenantID{},
			Migrating:       map[engine.TenantID]routing.Migration{},
		}
		if flipped {
			tbl.Tenants[tenant] = "cell-b"
		}
		if migrating {
			tbl.Migrating[tenant] = routing.Migration{From: "cell-a", To: ""}
		}
		return tbl
	}

	// drive runs workers racing fn (the naive sequence, or HoldAndResolve) against a publisher
	// flipping the tenant between "not migrating" and "announced, no target" as fast as it can,
	// for budget. It returns how many of the attempts fn made came back refused.
	drive := func(t *testing.T, budget time.Duration, fn func(ctx context.Context, h *router.Holder, hold *router.MigrationHold) bool) (attempts, refused int64) {
		h := router.NewHolder()
		hold := router.NewMigrationHold()
		h.OnSet(hold.Handle)
		if err := h.Set(newTable(1, false, false)); err != nil {
			t.Fatalf("initial set: %v", err)
		}

		stop := make(chan struct{})
		var wg sync.WaitGroup
		const workers = 8
		for w := 0; w < workers; w++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				ctx := context.Background()
				for {
					select {
					case <-stop:
						return
					default:
					}
					atomic.AddInt64(&attempts, 1)
					if !fn(ctx, h, hold) {
						atomic.AddInt64(&refused, 1)
					}
				}
			}()
		}

		version := uint64(2)
		deadline := time.Now().Add(budget)
		for time.Now().Before(deadline) {
			if err := h.Set(newTable(version, true, false)); err != nil {
				t.Fatalf("announce set: %v", err)
			}
			version++
			if err := h.Set(newTable(version, false, true)); err != nil {
				t.Fatalf("flip set: %v", err)
			}
			version++
		}
		close(stop)
		wg.Wait()
		return attempts, refused
	}

	t.Run("naive Wait-then-CellForTenant (proxy.go's current shape) races", func(t *testing.T) {
		attempts, refused := drive(t, 500*time.Millisecond, func(ctx context.Context, h *router.Holder, hold *router.MigrationHold) bool {
			hold.Wait(ctx, h, tenant)
			_, ok := h.CellForTenant(tenant)
			return ok
		})
		t.Logf("naive sequence: %d attempts, %d refused (%.4f%%): logged for the record, not asserted",
			attempts, refused, 100*float64(refused)/float64(attempts))
	})

	t.Run("HoldAndResolve never sees the announce race", func(t *testing.T) {
		attempts, refused := drive(t, 2*time.Second, func(ctx context.Context, h *router.Holder, hold *router.MigrationHold) bool {
			_, ok := hold.HoldAndResolve(ctx, h, tenant)
			return ok
		})
		if attempts == 0 {
			t.Fatal("the workers made no attempts; the drive is broken")
		}
		t.Logf("HoldAndResolve: %d attempts, %d refused", attempts, refused)
		if refused != 0 {
			t.Fatalf("HoldAndResolve refused %d of %d attempts: the announce race is not closed", refused, attempts)
		}
	})
}
