package difftest

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/clobberhq/clobber/engine"
	"github.com/clobberhq/clobber/gateway"
)

// The M5 fairness gate, end to end through the real gateway and a real on-disk journal, per
// the W8-G2 gate (CLO-23 in Linear) and DECISIONS.md P7: G2's number has to come from the ingress the
// scheduler actually sits in front of (gateway.Cell.Submit), not from difftest/fairness_test.go's
// standalone harness that drives gateway.Scheduler on its own. That harness stays as the fast,
// opt-in unit measurement of the mechanism; this is the slow, opt-in measurement of the whole
// stack a customer's HTTP client actually rides: chi routing, auth, idempotency, the ingress
// scheduler, the journal's group commit fsync, and the engine, together, on one gateway.Cell.
//
// Two tenants share one Cell, both on the Basic plan (the scheduler's default, gateway.
// RateBasic orders/s sustained, see gateway/fairness.go), each with its own market and a
// funded account.
//
//   - Run A: the quiet tenant alone, placing and cancelling limit orders at its plan rate over
//     HTTP, for the measurement window. Its ack p99 is the baseline.
//   - Run B: the same quiet tenant at the same plan rate while the neighbour floods at 20x its
//     plan rate, paced across enough concurrent writers to actually offer that rate; the
//     neighbour is expected to be queued and refused with 429 rate_limited once its own ingress
//     queue fills (gateway.Scheduler.Submit, gateway/fairness.go), which is the containment this
//     gate exists to prove.
//
// The assertion is the contract's own: the quiet tenant's p99 in B must stay within 10% of its
// p99 in A. Latency is measured client side, spanning the whole HTTP round trip (request encode
// through response decode) the way a real caller experiences it, for both the placement and the
// matching cancel of every churn.
//
// Orders never cross: each tenant only ever sends one-sided buy limits at a fixed price, so there
// is nothing on the other side of the book to fill against. That keeps every hold released by its
// own cancel and the funded balance never drifts, which is what lets the run repeat for a full
// minute without running out of money.
func TestFairnessEndToEnd(t *testing.T) {
	if os.Getenv("CLOBBER_FAIRNESS_E2E") == "" {
		t.Skip("set CLOBBER_FAIRNESS_E2E=1 to measure, or run make fairness-e2e")
	}

	window := 60 * time.Second
	if testing.Short() {
		window = 10 * time.Second
	}

	fmt.Printf("\n=== M5 fairness gate: end to end through the gateway and journal (window %v) ===\n", window)

	base := runFairnessArm(t, window, false)
	fmt.Printf("  run A, quiet tenant alone            p50 %-11v p99 %-11v p999 %v\n", base.p50, base.p99, base.p999)

	flood := runFairnessArm(t, window, true)
	fmt.Printf("  run B, quiet tenant beside a flood    p50 %-11v p99 %-11v p999 %v\n", flood.p50, flood.p99, flood.p999)
	fmt.Printf("  neighbour: offered %dx plan rate, achieved %.0f cmd/s accepted, %d refused (429)\n",
		fairnessFloodMultiple, flood.neighbourRate, flood.neighbourRefused)

	degraded := fairnessDegradation(base.p99, flood.p99)
	fmt.Printf("  quiet tenant p99 degradation: %+.1f%% (allowance %.0f%%)\n\n", degraded, fairnessMaxDegradation)

	if degraded > fairnessMaxDegradation {
		t.Errorf("M5 gate: with a neighbour flooding at %dx its plan rate through the real "+
			"gateway and journal, the quiet tenant's p99 must stay within %.0f%% of its p99 "+
			"alone; got %+.1f%% (%v against %v). Not loosened: this is the number to report as "+
			"BLOCKED if it reproduces.",
			fairnessFloodMultiple, fairnessMaxDegradation, degraded, flood.p99, base.p99)
	}
}

// fairnessMaxDegradation is the gate from CLAUDE.md / MILESTONES.md M5, verbatim: "the other's
// p99 must not degrade more than 10%".
const fairnessMaxDegradation = 10.0

// fairnessFloodMultiple is the gate's own scenario: the neighbour offers 20x its plan rate.
const fairnessFloodMultiple = 20

// fairnessNeighbourWriters is how many concurrently paced writers the neighbour uses to offer its
// flood rate: one goroutine's round trip time alone cannot approach 20x a plan rate, so the
// offered rate is split across enough of them.
const fairnessNeighbourWriters = 200

type fairnessArmResult struct {
	p50, p99, p999   time.Duration
	neighbourRate    float64
	neighbourRefused int
}

// fairnessTenant is one side's fixture: its trading key, account, and market symbol.
type fairnessTenant struct {
	id      string
	trading string
	account string
	market  string
}

// runFairnessArm stands up one gateway.Cell on a fresh on-disk journal, wires it behind
// gateway.NewServer with WithRouterFed (which disables the per-key edge rate limiter; W7-C3 moved
// that to the router, and DECISIONS P7 wants this measurement isolated to the ingress scheduler,
// the mechanism the gate is actually about, not the edge bucket's unrelated 100 req/s default),
// funds both tenants, and runs the quiet tenant's churn for window, with the neighbour flooding
// alongside it when withNeighbour is true.
func runFairnessArm(t *testing.T, window time.Duration, withNeighbour bool) fairnessArmResult {
	t.Helper()
	dir := t.TempDir()
	cell, err := gateway.Open(dir)
	if err != nil {
		t.Fatalf("new cell: %v", err)
	}
	defer cell.Close()

	srv := gateway.NewServer(cell, gateway.WithRouterFed())
	gateway.RegisterV1(srv, cell)

	quiet := fairnessProvision(t, cell, srv, "ten_fair_quiet", "FAIR-QUIET")
	var neighbour fairnessTenant
	if withNeighbour {
		neighbour = fairnessProvision(t, cell, srv, "ten_fair_noisy", "FAIR-NOISY")
	}

	var result fairnessArmResult

	var wg sync.WaitGroup
	var refused int64
	var accepted int64
	stop := make(chan struct{})

	if withNeighbour {
		wg.Add(1)
		go func() {
			defer wg.Done()
			fairnessFlood(srv, neighbour, window, stop, &accepted, &refused)
		}()
	}

	lat := fairnessChurn(t, srv, quiet, window)

	close(stop)
	wg.Wait()

	p50, p99, p999, _ := percentiles(lat)
	result.p50, result.p99, result.p999 = p50, p99, p999
	if withNeighbour {
		result.neighbourRate = float64(atomic.LoadInt64(&accepted)) / window.Seconds()
		result.neighbourRefused = int(atomic.LoadInt64(&refused))
	}
	return result
}

// fairnessProvision creates a tenant, an admin key, a trading key, a binary market and a funded
// account, all through the same journaled command path the quickstart uses (gateway.Cell.
// CreateTenant / MintKey). Its ingress scheduler budget is the Basic plan, the scheduler's
// default for a tenant no router has described (gateway/fairness.go rateForPlan), which is the
// plan every tenant in this gate is on.
func fairnessProvision(t *testing.T, cell *gateway.Gateway, srv *gateway.Server, tenant, symbol string) fairnessTenant {
	t.Helper()
	ctx := context.Background()

	admin, err := cell.CreateTenant(ctx, engine.TenantID(tenant))
	if err != nil {
		t.Fatalf("%s: create tenant: %v", tenant, err)
	}
	trading, err := cell.MintKey(ctx, engine.TenantID(tenant), gateway.RoleTrading, false)
	if err != nil {
		t.Fatalf("%s: mint trading key: %v", tenant, err)
	}

	call := func(role, method, path, body string) map[string]any {
		t.Helper()
		var r *http.Request
		if body == "" {
			r = httptest.NewRequest(method, path, nil)
		} else {
			r = httptest.NewRequest(method, path, strings.NewReader(body))
			r.Header.Set("Content-Type", "application/json")
		}
		r.Header.Set("Authorization", "Bearer "+role)
		w := httptest.NewRecorder()
		srv.ServeHTTP(w, r)
		if w.Code < 200 || w.Code >= 300 {
			t.Fatalf("%s %s: status %d: %s", method, path, w.Code, w.Body.String())
		}
		var out map[string]any
		if w.Body.Len() > 0 {
			if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
				t.Fatalf("%s %s: decode: %v: %s", method, path, err, w.Body.String())
			}
		}
		return out
	}

	call(admin.Secret, "POST", "/v1/currencies", `{ "code": "USDC", "scale": 2 }`)
	call(admin.Secret, "POST", "/v1/markets", fmt.Sprintf(
		`{ "symbol": %q, "kind": "binary", "tick_size": "0.01", "settlement_currency": "USDC" }`, symbol))
	acct := call(admin.Secret, "POST", "/v1/accounts", `{ "reference": "fairness" }`)
	accountID, _ := acct["id"].(string)
	if accountID == "" {
		t.Fatalf("%s: account creation returned no id: %v", tenant, acct)
	}
	call(admin.Secret, "POST", "/v1/accounts/"+accountID+"/credits",
		`{ "currency": "USDC", "amount": "100000000.00" }`)

	return fairnessTenant{id: tenant, trading: trading.Secret, account: accountID, market: symbol}
}

// fairnessOrder sends one buy limit at a fixed price that nothing on the book can cross (the
// tenant only ever sends this same one-sided shape), then cancels it, and returns the round trip
// latency of each of the two calls. A 429 on placement is reported through ok=false rather than
// failing the test: that is exactly what an over-budget neighbour is supposed to see.
func fairnessOrder(srv *gateway.Server, tn fairnessTenant, clientOrderID string) (placeLat, cancelLat time.Duration, ok bool) {
	body := fmt.Sprintf(`{ "market": %q, "side": "buy", "type": "limit", "price": "0.10", `+
		`"qty": "1", "client_order_id": %q }`, tn.market, clientOrderID)
	r := httptest.NewRequest("POST", "/v1/orders", strings.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("Authorization", "Bearer "+tn.trading)
	r.Header.Set("Clobber-Account", tn.account)
	w := httptest.NewRecorder()
	start := time.Now()
	srv.ServeHTTP(w, r)
	placeLat = time.Since(start)
	if w.Code != http.StatusCreated {
		return placeLat, 0, false
	}
	var placed struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &placed); err != nil || placed.ID == "" {
		return placeLat, 0, false
	}

	cr := httptest.NewRequest("DELETE", "/v1/orders/"+placed.ID, nil)
	cr.Header.Set("Authorization", "Bearer "+tn.trading)
	cr.Header.Set("Clobber-Account", tn.account)
	cw := httptest.NewRecorder()
	cstart := time.Now()
	srv.ServeHTTP(cw, cr)
	cancelLat = time.Since(cstart)
	if cw.Code != http.StatusOK {
		return placeLat, cancelLat, false
	}
	return placeLat, cancelLat, true
}

// fairnessChurn paces the quiet tenant at exactly its plan rate for window, alternating placement
// and cancel, and returns every round trip it measured (both calls, since both are what the
// contract's ack latency means to a caller doing this dance).
func fairnessChurn(t *testing.T, srv *gateway.Server, tn fairnessTenant, window time.Duration) []time.Duration {
	t.Helper()
	tick := time.Second / time.Duration(gateway.RateBasic)
	deadline := time.Now().Add(window)
	next := time.Now()
	var lat []time.Duration
	for i := 0; time.Now().Before(deadline); i++ {
		next = next.Add(tick)
		if d := time.Until(next); d > 0 {
			time.Sleep(d)
		}
		placeLat, cancelLat, ok := fairnessOrder(srv, tn, fmt.Sprintf("quiet-%d", i))
		if !ok {
			t.Fatalf("the quiet tenant was refused at its own plan rate, which means its own "+
				"queue filled (iteration %d)", i)
		}
		lat = append(lat, placeLat, cancelLat)
	}
	return lat
}

// fairnessFlood offers fairnessFloodMultiple times the Basic plan rate, split across
// fairnessNeighbourWriters concurrently paced writers so the combined offered rate is real rather
// than bounded by one goroutine's round trip time, until stop closes. It counts what was accepted
// (200/201) and what came back refused (any non-2xx, expected to be 429 rate_limited once the
// tenant's ingress queue is full).
func fairnessFlood(srv *gateway.Server, tn fairnessTenant, window time.Duration, stop <-chan struct{}, accepted, refused *int64) {
	target := gateway.RateBasic * fairnessFloodMultiple
	perWriter := target / fairnessNeighbourWriters
	if perWriter < 1 {
		perWriter = 1
	}
	tick := time.Second / time.Duration(perWriter)

	var wg sync.WaitGroup
	for w := 0; w < fairnessNeighbourWriters; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			next := time.Now()
			for i := 0; ; i++ {
				select {
				case <-stop:
					return
				default:
				}
				next = next.Add(tick)
				if d := time.Until(next); d > 0 {
					time.Sleep(d)
				}
				_, _, ok := fairnessOrder(srv, tn, fmt.Sprintf("noisy-%d-%d", w, i))
				if ok {
					atomic.AddInt64(accepted, 1)
				} else {
					atomic.AddInt64(refused, 1)
				}
			}
		}(w)
	}
	wg.Wait()
}

// fairnessDegradation matches degradation in fairness_test.go: percent change of got over base.
func fairnessDegradation(base, got time.Duration) float64 {
	return float64(got-base) / float64(base) * 100
}
