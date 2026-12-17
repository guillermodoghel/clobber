package store_test

// The engine_nanos half of the market_minutes rollup (W6-E2, ROADMAP.md "The three per tenant
// numbers, with their roles kept separate": engine nanoseconds are a placement signal and never
// a meter). Unlike every other column in this table, these numbers do not come from an event: a
// hook drains the cell's sampled per market accumulator once per flush, and the totals land in
// whichever minute is current by wall clock, added to whatever is already stored.

import (
	"context"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/clobberhq/clobber/engine"
	"github.com/clobberhq/clobber/gateway"
)

// queryEngineNanos reads market_minutes.engine_nanos for one tenant, market and minute.
func queryEngineNanos(t *testing.T, dsn, tenant, market string, minute time.Time) int64 {
	t.Helper()
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	defer conn.Close(ctx)
	var n int64
	err = conn.QueryRow(ctx, `SELECT engine_nanos FROM market_minutes
		WHERE tenant_id = $1 AND market_id = $2 AND minute = $3`,
		tenant, market, minute).Scan(&n)
	if err != nil {
		t.Fatalf("querying engine_nanos for %s/%s: %v", tenant, market, err)
	}
	return n
}

// TestEngineNanosPerMarketRollup: a hook returning fixed nanos for two markets lands in both
// rows after one flush, at the minute current by wall clock; a second flush with more nanos adds
// to what is already there rather than replacing it, exactly like orders, cancels and trades do
// elsewhere in this table.
func TestEngineNanosPerMarketRollup(t *testing.T) {
	f := newFixture(t)
	tenant := engine.TenantID("ten_eng_nanos")
	key := f.bootstrap(t, string(tenant))
	f.mustPost(t, "/v1/markets", key, "", rainMarket)
	marketA := marketIDOf(t, f, tenant)
	const secondMarket = `{"symbol":"WILL-IT-SNOW-BA","kind":"binary","tick_size":"0.01","settlement_currency":"USDC"}`
	f.mustPost(t, "/v1/markets", key, "", secondMarket)
	marketB := marketIDOfSymbol(t, f, tenant, "WILL-IT-SNOW-BA")

	// A frozen wall clock, already minute-aligned, so the row this flush writes lands at a
	// predictable key regardless of when the test runs.
	frozen := time.Date(2026, 1, 15, 10, 30, 0, 0, time.UTC)
	f.proj.Clock = func() time.Time { return frozen }

	// EngineNanosSource drains: it must behave like gateway.Metrics.DrainEngineNanosByMarket,
	// returning its totals once and nothing on a call after.
	first := map[gateway.EngineMarketKey]int64{
		{Tenant: tenant, Market: marketA}: 1000,
		{Tenant: tenant, Market: marketB}: 2000,
	}
	f.proj.EngineNanosSource = func() map[gateway.EngineMarketKey]int64 {
		out := first
		first = nil
		return out
	}
	f.catchUp(t)

	if got := queryEngineNanos(t, f.dsn, string(tenant), string(marketA), frozen); got != 1000 {
		t.Fatalf("market A engine_nanos after first flush = %d, want 1000", got)
	}
	if got := queryEngineNanos(t, f.dsn, string(tenant), string(marketB), frozen); got != 2000 {
		t.Fatalf("market B engine_nanos after first flush = %d, want 2000", got)
	}

	// A second flush, more nanos for market A only: it adds, and market B (untouched this
	// round) keeps exactly what it had.
	second := map[gateway.EngineMarketKey]int64{
		{Tenant: tenant, Market: marketA}: 500,
	}
	f.proj.EngineNanosSource = func() map[gateway.EngineMarketKey]int64 {
		out := second
		second = nil
		return out
	}
	f.catchUp(t)

	if got := queryEngineNanos(t, f.dsn, string(tenant), string(marketA), frozen); got != 1500 {
		t.Fatalf("market A engine_nanos after second flush = %d, want 1500 (additive)", got)
	}
	if got := queryEngineNanos(t, f.dsn, string(tenant), string(marketB), frozen); got != 2000 {
		t.Fatalf("market B engine_nanos after second flush = %d, want 2000 (untouched)", got)
	}
}
