package controlplane

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/clobberhq/clobber/controlplane/routing"
)

// usageFixtureCell serves /healthz (bare "ok", no capacity object: irrelevant to this card) and
// /metrics from a body the test swaps between scrapes, so two successive ScrapeOnce calls can
// exercise the delta and reset logic against two fixture bodies, exactly what the card asks for.
type usageFixtureCell struct {
	mu    sync.Mutex
	body  string
	calls int
}

func (c *usageFixtureCell) setBody(body string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.body = body
}

func (c *usageFixtureCell) handler() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		c.mu.Lock()
		body := c.body
		c.calls++
		c.mu.Unlock()
		switch r.URL.Path {
		case "/healthz":
			w.WriteHeader(http.StatusOK)
			json.NewEncoder(w).Encode(map[string]any{"status": "ok"})
		case "/metrics":
			w.Header().Set("Content-Type", "text/plain; version=0.0.4")
			w.WriteHeader(http.StatusOK)
			w.Write([]byte(body))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}
}

const usageBodyMinute1 = `# TYPE clobber_commands_total counter
clobber_commands_total{tenant="acme",kind="place_order"} 100
clobber_commands_total{tenant="acme",kind="cancel_order"} 10
# TYPE clobber_trades_total counter
clobber_trades_total{tenant="acme"} 30
# TYPE clobber_refusals_total counter
clobber_refusals_total{tenant="acme",code="insufficient_balance"} 2
# TYPE clobber_engine_seconds_total counter
clobber_engine_seconds_total{tenant="acme",kind="place_order"} 0.001
# TYPE clobber_price_levels gauge
clobber_price_levels{tenant="acme"} 5
# TYPE clobber_resting_orders gauge
clobber_resting_orders{tenant="acme"} 8
`

// usageBodyMinute2 is one minute further on: every counter has grown.
const usageBodyMinute2 = `# TYPE clobber_commands_total counter
clobber_commands_total{tenant="acme",kind="place_order"} 140
clobber_commands_total{tenant="acme",kind="cancel_order"} 12
# TYPE clobber_trades_total counter
clobber_trades_total{tenant="acme"} 47
# TYPE clobber_refusals_total counter
clobber_refusals_total{tenant="acme",code="insufficient_balance"} 3
# TYPE clobber_engine_seconds_total counter
clobber_engine_seconds_total{tenant="acme",kind="place_order"} 0.0015
# TYPE clobber_price_levels gauge
clobber_price_levels{tenant="acme"} 6
# TYPE clobber_resting_orders gauge
clobber_resting_orders{tenant="acme"} 9
`

// usageBodyMinute3Reset has lower totals than minute2: the cell restarted and its in-memory
// counters started over.
const usageBodyMinute3Reset = `# TYPE clobber_commands_total counter
clobber_commands_total{tenant="acme",kind="place_order"} 4
# TYPE clobber_trades_total counter
clobber_trades_total{tenant="acme"} 2
# TYPE clobber_refusals_total counter
clobber_refusals_total{tenant="acme",code="insufficient_balance"} 0
# TYPE clobber_engine_seconds_total counter
clobber_engine_seconds_total{tenant="acme",kind="place_order"} 0.00003
# TYPE clobber_price_levels gauge
clobber_price_levels{tenant="acme"} 1
# TYPE clobber_resting_orders gauge
clobber_resting_orders{tenant="acme"} 1
`

func TestUsageScrapeDeltaAcrossTwoMinutes(t *testing.T) {
	ctx := context.Background()
	fixture := &usageFixtureCell{}
	fixture.setBody(usageBodyMinute1)
	srv := httptest.NewServer(fixture.handler())
	defer srv.Close()

	m := NewMemStore()
	if err := m.PutCell(ctx, CellRecord{
		Cell:          routing.Cell{ID: "cell0", Region: "us-east-1", Kind: routing.CellShared},
		AdminURL:      srv.URL,
		AdminTokenRef: "CELL0_TOKEN",
	}); err != nil {
		t.Fatalf("PutCell: %v", err)
	}

	now := time.Date(2026, 8, 28, 12, 0, 0, 0, time.UTC)
	sc := NewScraper(m, stubResolveToken(map[string]string{"CELL0_TOKEN": "secret0"}),
		withScrapeClock(func() time.Time { return now }))

	sc.ScrapeOnce(ctx) // minute 12:00, first scrape: delta from zero is the raw total.

	rows, err := m.UsageMinutes(ctx, "acme", now.Add(-time.Hour), now.Add(time.Hour))
	if err != nil {
		t.Fatalf("UsageMinutes: %v", err)
	}
	if len(rows) != 1 {
		t.Fatalf("UsageMinutes after first scrape: got %d rows, want 1: %+v", len(rows), rows)
	}
	first := rows[0]
	if first.Commands != 110 {
		t.Fatalf("first.Commands: got %d, want 110 (100 place_order + 10 cancel_order)", first.Commands)
	}
	if first.CommandsByKind["place_order"] != 100 || first.CommandsByKind["cancel_order"] != 10 {
		t.Fatalf("first.CommandsByKind: %+v", first.CommandsByKind)
	}
	if first.Trades != 30 {
		t.Fatalf("first.Trades: got %d, want 30 (the raw total, nothing to subtract from)", first.Trades)
	}
	if first.Refusals != 2 {
		t.Fatalf("first.Refusals: got %d, want 2", first.Refusals)
	}
	if first.EngineNanos != 1_000_000 {
		t.Fatalf("first.EngineNanos: got %d, want 1000000 (0.001s)", first.EngineNanos)
	}
	if first.PriceLevels != 5 || first.RestingOrders != 8 {
		t.Fatalf("first gauges: price_levels=%d resting_orders=%d, want 5, 8", first.PriceLevels, first.RestingOrders)
	}
	if first.Reset {
		t.Fatalf("first.Reset: got true, want false (nothing to reset from)")
	}
	if first.CellID != "cell0" {
		t.Fatalf("first.CellID: got %q, want cell0", first.CellID)
	}

	// Advance one wall-clock minute and swap the fixture body: the second scrape must record only
	// what grew since the first, not the new totals.
	now = now.Add(time.Minute)
	fixture.setBody(usageBodyMinute2)
	sc.ScrapeOnce(ctx)

	rows, err = m.UsageMinutes(ctx, "acme", now.Add(-time.Hour), now.Add(time.Hour))
	if err != nil {
		t.Fatalf("UsageMinutes: %v", err)
	}
	if len(rows) != 2 {
		t.Fatalf("UsageMinutes after second scrape: got %d rows, want 2", len(rows))
	}
	second := rows[1]
	if second.Commands != 42 { // (140-100) + (12-10)
		t.Fatalf("second.Commands: got %d, want 42", second.Commands)
	}
	if second.CommandsByKind["place_order"] != 40 || second.CommandsByKind["cancel_order"] != 2 {
		t.Fatalf("second.CommandsByKind: %+v", second.CommandsByKind)
	}
	if second.Trades != 17 { // 47-30, the minute's matches, not the running total
		t.Fatalf("second.Trades: got %d, want 17", second.Trades)
	}
	if second.Refusals != 1 {
		t.Fatalf("second.Refusals: got %d, want 1", second.Refusals)
	}
	if second.EngineNanos != 500_000 { // (0.0015-0.001)*1e9
		t.Fatalf("second.EngineNanos: got %d, want 500000", second.EngineNanos)
	}
	if second.PriceLevels != 6 || second.RestingOrders != 9 {
		t.Fatalf("second gauges: price_levels=%d resting_orders=%d, want 6, 9", second.PriceLevels, second.RestingOrders)
	}
	if second.Reset {
		t.Fatalf("second.Reset: got true, want false")
	}
}

func TestUsageScrapeDetectsCellRestart(t *testing.T) {
	ctx := context.Background()
	fixture := &usageFixtureCell{}
	fixture.setBody(usageBodyMinute2)
	srv := httptest.NewServer(fixture.handler())
	defer srv.Close()

	m := NewMemStore()
	if err := m.PutCell(ctx, CellRecord{
		Cell:          routing.Cell{ID: "cell0", Region: "us-east-1", Kind: routing.CellShared},
		AdminURL:      srv.URL,
		AdminTokenRef: "CELL0_TOKEN",
	}); err != nil {
		t.Fatalf("PutCell: %v", err)
	}

	now := time.Date(2026, 8, 28, 12, 0, 0, 0, time.UTC)
	sc := NewScraper(m, stubResolveToken(map[string]string{"CELL0_TOKEN": "secret0"}),
		withScrapeClock(func() time.Time { return now }))
	sc.ScrapeOnce(ctx)

	now = now.Add(time.Minute)
	fixture.setBody(usageBodyMinute3Reset)
	sc.ScrapeOnce(ctx)

	rows, err := m.UsageMinutes(ctx, "acme", now.Add(-time.Hour), now.Add(time.Hour))
	if err != nil {
		t.Fatalf("UsageMinutes: %v", err)
	}
	if len(rows) != 2 {
		t.Fatalf("UsageMinutes: got %d rows, want 2", len(rows))
	}
	restarted := rows[1]
	if !restarted.Reset {
		t.Fatalf("restarted.Reset: got false, want true (counters went backwards)")
	}
	// A reset row's delta is the raw new total, not new-old (which would be negative).
	if restarted.Commands != 4 {
		t.Fatalf("restarted.Commands: got %d, want 4 (the raw total after restart)", restarted.Commands)
	}
	// The meter has the same obligation as the rest: a restart's row carries the raw total, so
	// the minute a deploy lands is not billed as a negative or dropped to zero.
	if restarted.Trades != 2 {
		t.Fatalf("restarted.Trades: got %d, want 2 (the raw total after restart)", restarted.Trades)
	}
	if restarted.Refusals != 0 {
		t.Fatalf("restarted.Refusals: got %d, want 0", restarted.Refusals)
	}
}

func TestRollUsageDaily(t *testing.T) {
	ctx := context.Background()
	m := NewMemStore()
	if err := m.PutTenant(ctx, Tenant{ID: "acme", Cell: "cell0", Kind: TenantSandbox, Region: "us-east-1"}); err != nil {
		t.Fatalf("PutTenant: %v", err)
	}

	day := time.Date(2026, 8, 27, 0, 0, 0, 0, time.UTC)
	rows := []UsageMinute{
		{Tenant: "acme", Minute: day.Add(1 * time.Minute), CellID: "cell0", Commands: 10, Trades: 4, Refusals: 1, EngineNanos: 1000, PriceLevels: 3, RestingOrders: 5},
		{Tenant: "acme", Minute: day.Add(2 * time.Minute), CellID: "cell0", Commands: 20, Trades: 6, Refusals: 0, EngineNanos: 2000, PriceLevels: 7, RestingOrders: 2},
		// This one lands the next day and must not be counted in day's roll.
		{Tenant: "acme", Minute: day.Add(25 * time.Hour), CellID: "cell0", Commands: 99, Trades: 77, Refusals: 9, EngineNanos: 9000, PriceLevels: 99, RestingOrders: 99},
	}
	for _, r := range rows {
		if err := m.PutUsageMinute(ctx, r); err != nil {
			t.Fatalf("PutUsageMinute: %v", err)
		}
	}

	RollUsageDaily(ctx, m, day)

	daily, err := m.UsageDailies(ctx, "acme", day, day.Add(48*time.Hour))
	if err != nil {
		t.Fatalf("UsageDailies: %v", err)
	}
	if len(daily) != 1 {
		t.Fatalf("UsageDailies: got %d rows, want 1 (only the rolled day, the next day was never rolled)", len(daily))
	}
	got := daily[0]
	if got.Commands != 30 {
		t.Fatalf("got.Commands: got %d, want 30", got.Commands)
	}
	if got.Trades != 10 {
		t.Fatalf("got.Trades: got %d, want 10 (4+6, and never the next day's 77)", got.Trades)
	}
	if got.Refusals != 1 {
		t.Fatalf("got.Refusals: got %d, want 1", got.Refusals)
	}
	if got.EngineNanos != 3000 {
		t.Fatalf("got.EngineNanos: got %d, want 3000", got.EngineNanos)
	}
	if got.MaxRestingOrders != 5 {
		t.Fatalf("got.MaxRestingOrders: got %d, want 5 (the peak, not a sum)", got.MaxRestingOrders)
	}
	if got.MaxPriceLevels != 7 {
		t.Fatalf("got.MaxPriceLevels: got %d, want 7", got.MaxPriceLevels)
	}

	// Rolling the same day again must not duplicate the row: idempotent, per the card.
	RollUsageDaily(ctx, m, day)
	daily, err = m.UsageDailies(ctx, "acme", day, day.Add(48*time.Hour))
	if err != nil {
		t.Fatalf("UsageDailies: %v", err)
	}
	if len(daily) != 1 || daily[0].Commands != 30 {
		t.Fatalf("UsageDailies after a second roll: got %+v, want the same single row", daily)
	}
}

func TestScraperRollsUsageDailyOncePerHour(t *testing.T) {
	ctx := context.Background()
	m := NewMemStore()
	if err := m.PutTenant(ctx, Tenant{ID: "acme", Cell: "cell0", Kind: TenantSandbox, Region: "us-east-1"}); err != nil {
		t.Fatalf("PutTenant: %v", err)
	}
	yesterday := time.Date(2026, 8, 27, 0, 0, 0, 0, time.UTC)
	if err := m.PutUsageMinute(ctx, UsageMinute{Tenant: "acme", Minute: yesterday.Add(time.Minute), CellID: "cell0", Commands: 5}); err != nil {
		t.Fatalf("PutUsageMinute: %v", err)
	}

	// No cells registered: ScrapeOnce's cell loop is a no-op, isolating the roll from the
	// per-cell scrape path already covered above.
	now := time.Date(2026, 8, 28, 9, 0, 0, 0, time.UTC)
	sc := NewScraper(m, stubResolveToken(nil), withScrapeClock(func() time.Time { return now }))

	sc.ScrapeOnce(ctx)
	daily, err := m.UsageDailies(ctx, "acme", yesterday, yesterday.Add(24*time.Hour))
	if err != nil {
		t.Fatalf("UsageDailies: %v", err)
	}
	if len(daily) != 1 || daily[0].Commands != 5 {
		t.Fatalf("UsageDailies after the scraper's first pass: %+v", daily)
	}
}

func TestGetUsageEndpointShapesAndCaps(t *testing.T) {
	s, m := testServer(t)
	ctx := context.Background()
	if err := m.PutTenant(ctx, Tenant{ID: "acme", Cell: "cell0", Kind: TenantSandbox, Region: "us-east-1"}); err != nil {
		t.Fatalf("PutTenant: %v", err)
	}

	base := time.Date(2026, 8, 28, 10, 0, 0, 0, time.UTC)
	for i := 0; i < 3; i++ {
		if err := m.PutUsageMinute(ctx, UsageMinute{
			Tenant: "acme", Minute: base.Add(time.Duration(i) * time.Minute), CellID: "cell0",
			Commands: int64(10 * (i + 1)), CommandsByKind: map[string]int64{"place_order": int64(10 * (i + 1))},
			Trades:   int64(2 * (i + 1)),
			Refusals: int64(i), EngineNanos: int64(i * 1000), PriceLevels: i + 1, RestingOrders: i + 2,
		}); err != nil {
			t.Fatalf("PutUsageMinute: %v", err)
		}
	}
	day := time.Date(2026, 8, 27, 0, 0, 0, 0, time.UTC)
	if err := m.PutUsageDaily(ctx, UsageDaily{Tenant: "acme", Day: day, Commands: 500, Trades: 120, Refusals: 3, EngineNanos: 12345, MaxRestingOrders: 9, MaxPriceLevels: 4}); err != nil {
		t.Fatalf("PutUsageDaily: %v", err)
	}

	get := func(query string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		r := httptest.NewRequest(http.MethodGet, "/cp/v1/environments/acme/usage"+query, nil)
		r.Header.Set("Authorization", "Bearer dash-token")
		s.ServeHTTP(w, r)
		return w
	}

	// Default granularity is minute, and rows come back in order.
	w := get("?from=" + base.Format(time.RFC3339) + "&to=" + base.Add(time.Hour).Format(time.RFC3339))
	if w.Code != http.StatusOK {
		t.Fatalf("GET usage (minute, default granularity): got %d, body=%s", w.Code, w.Body.String())
	}
	var resp usageResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decoding response: %v", err)
	}
	if resp.Granularity != "minute" {
		t.Fatalf("resp.Granularity: got %q, want minute", resp.Granularity)
	}
	if len(resp.Minutes) != 3 {
		t.Fatalf("resp.Minutes: got %d rows, want 3", len(resp.Minutes))
	}
	if resp.Minutes[0].Commands != 10 || resp.Minutes[2].Commands != 30 {
		t.Fatalf("resp.Minutes order/values: %+v", resp.Minutes)
	}
	if resp.Minutes[0].CommandsByKind["place_order"] != 10 {
		t.Fatalf("resp.Minutes[0].CommandsByKind: %+v", resp.Minutes[0].CommandsByKind)
	}
	// The meter has to reach the wire: a number the dashboard cannot read is a number nobody
	// bills from.
	if resp.Minutes[0].Trades != 2 || resp.Minutes[2].Trades != 6 {
		t.Fatalf("resp.Minutes trades: %+v", resp.Minutes)
	}

	// granularity=day reads usage_daily, not usage_minutes.
	w = get("?granularity=day&from=" + day.Format(time.RFC3339) + "&to=" + day.Add(48*time.Hour).Format(time.RFC3339))
	if w.Code != http.StatusOK {
		t.Fatalf("GET usage (day): got %d, body=%s", w.Code, w.Body.String())
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decoding response: %v", err)
	}
	if resp.Days != nil && len(resp.Days) == 1 && resp.Days[0].Trades != 120 {
		t.Fatalf("resp.Days[0].Trades: got %d, want 120", resp.Days[0].Trades)
	}
	if resp.Granularity != "day" || len(resp.Days) != 1 || resp.Days[0].Commands != 500 {
		t.Fatalf("resp (day): %+v", resp)
	}

	// The minute range is capped at 24h.
	w = get("?from=" + base.Format(time.RFC3339) + "&to=" + base.Add(25*time.Hour).Format(time.RFC3339))
	if w.Code != http.StatusBadRequest {
		t.Fatalf("GET usage (minute, 25h range): got %d, want 400", w.Code)
	}

	// The day range is capped at 400 days.
	w = get("?granularity=day&from=" + day.Format(time.RFC3339) + "&to=" + day.Add(401*24*time.Hour).Format(time.RFC3339))
	if w.Code != http.StatusBadRequest {
		t.Fatalf("GET usage (day, 401 day range): got %d, want 400", w.Code)
	}

	// An unknown environment is a 404, same shape as GET /cp/v1/environments/{env}.
	w = get2(s, "/cp/v1/environments/does-not-exist/usage?from="+base.Format(time.RFC3339)+"&to="+base.Add(time.Hour).Format(time.RFC3339))
	if w.Code != http.StatusNotFound {
		t.Fatalf("GET usage of an unknown environment: got %d, want 404", w.Code)
	}

	// A router-audience token must not reach this dashboard-only endpoint.
	w = httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodGet, "/cp/v1/environments/acme/usage?from="+base.Format(time.RFC3339)+"&to="+base.Add(time.Hour).Format(time.RFC3339), nil)
	r.Header.Set("Authorization", "Bearer router-token")
	s.ServeHTTP(w, r)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("GET usage with the router token: got %d, want 401", w.Code)
	}
}

func get2(s *Server, target string) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodGet, target, nil)
	r.Header.Set("Authorization", "Bearer dash-token")
	s.ServeHTTP(w, r)
	return w
}
