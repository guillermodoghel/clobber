package gateway

import (
	"strings"
	"testing"
	"time"

	"github.com/clobberhq/clobber/engine"
)

// TestEngineTimePerMarketNeverReachesMetrics covers W6-E2's cardinality half: observeEngineTime
// accumulates per market alongside its existing per tenant, per kind series, but the per market
// total is never rendered. ROADMAP.md, "The three per tenant numbers, with their roles kept
// separate": engine nanoseconds are a placement signal and never a meter, and a market label on
// clobber_engine_seconds_total would multiply the series by traffic, not by a closed set.
func TestEngineTimePerMarketNeverReachesMetrics(t *testing.T) {
	m := newMetrics()
	ten := engine.TenantID("ten_a")
	m.observeEngineTime(ten, engine.CmdPlaceOrder, engine.MarketID("mkt_a"), 100*time.Millisecond)
	m.observeEngineTime(ten, engine.CmdCancelAll, engine.MarketID("mkt_b"), 50*time.Millisecond)
	// A command that names no market (CancelOrder has no Market field) must still land in the
	// per tenant, per kind series, with nothing added to the per market accumulator.
	m.observeEngineTime(ten, engine.CmdCancelOrder, "", 10*time.Millisecond)

	var buf strings.Builder
	m.Render(&buf)
	body := buf.String()

	if strings.Contains(body, "market=") {
		t.Fatalf("clobber_engine_seconds_total (or any series) carries a market label, got:\n%s", body)
	}
	// The per tenant, per kind series must be unaffected: the market dimension rides alongside
	// it, not instead of it.
	if !strings.Contains(body, `clobber_engine_seconds_total{tenant="ten_a",kind="place_order"} 0.1`) {
		t.Fatalf("clobber_engine_seconds_total{kind=\"place_order\"} missing or wrong, got:\n%s", body)
	}
	if !strings.Contains(body, `clobber_engine_seconds_total{tenant="ten_a",kind="cancel_order"} 0.01`) {
		t.Fatalf("clobber_engine_seconds_total{kind=\"cancel_order\"} missing or wrong, got:\n%s", body)
	}
}

// TestDrainEngineNanosByMarket covers the accumulator itself: it sums nanoseconds per tenant and
// market across samples, ignores samples with no market, and resets to empty on every drain so a
// second drain with nothing new observed comes back empty.
func TestDrainEngineNanosByMarket(t *testing.T) {
	m := newMetrics()
	a, b := engine.TenantID("ten_a"), engine.TenantID("ten_b")
	mktX, mktY := engine.MarketID("mkt_x"), engine.MarketID("mkt_y")

	m.observeEngineTime(a, engine.CmdPlaceOrder, mktX, 100*time.Millisecond)
	m.observeEngineTime(a, engine.CmdPlaceOrder, mktX, 50*time.Millisecond)
	m.observeEngineTime(a, engine.CmdCancelAll, mktY, 25*time.Millisecond)
	m.observeEngineTime(b, engine.CmdPlaceOrder, mktX, 10*time.Millisecond)
	m.observeEngineTime(a, engine.CmdCreateAccount, "", 999*time.Millisecond) // no market: ignored

	got := m.DrainEngineNanosByMarket()
	want := map[EngineMarketKey]int64{
		{Tenant: a, Market: mktX}: (150 * time.Millisecond).Nanoseconds(),
		{Tenant: a, Market: mktY}: (25 * time.Millisecond).Nanoseconds(),
		{Tenant: b, Market: mktX}: (10 * time.Millisecond).Nanoseconds(),
	}
	if len(got) != len(want) {
		t.Fatalf("drained %d keys, want %d: %+v", len(got), len(want), got)
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("key %+v: got %d, want %d", k, got[k], v)
		}
	}

	// The drain resets the accumulator: nothing observed since, nothing left to drain.
	if second := m.DrainEngineNanosByMarket(); len(second) != 0 {
		t.Fatalf("second drain with no new samples returned %+v, want empty", second)
	}
}

// TestCommandMarketNamesTheRightField covers commandMarket's mapping: the commands that carry a
// Market field return it, everything else returns "".
func TestCommandMarketNamesTheRightField(t *testing.T) {
	mkt := engine.MarketID("mkt_1")
	cases := []struct {
		name string
		body engine.CommandBody
		want engine.MarketID
	}{
		{"create_market", engine.CreateMarket{Market: mkt}, mkt},
		{"update_market", engine.UpdateMarket{Market: mkt}, mkt},
		{"place_order", engine.PlaceOrder{Market: mkt}, mkt},
		{"cancel_all_scoped", engine.CancelAll{Market: mkt}, mkt},
		{"cancel_all_unscoped", engine.CancelAll{}, ""},
		{"resolve_market", engine.ResolveMarket{Market: mkt}, mkt},
		{"cancel_order", engine.CancelOrder{}, ""},
		{"create_account", engine.CreateAccount{}, ""},
	}
	for _, c := range cases {
		if got := commandMarket(c.body); got != c.want {
			t.Errorf("%s: commandMarket = %q, want %q", c.name, got, c.want)
		}
	}
}
