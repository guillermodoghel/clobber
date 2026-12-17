package store_test

// The candles surface, end to end: trades journaled at controlled timestamps materialize into 1m
// buckets with the documented OHLCV semantics, rollups aggregate those buckets exactly, the
// endpoint enforces the contract's parameter rules, the forming candle is marked, tenants stay
// isolated, and reprojection changes nothing.

import (
	"context"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/clobberhq/clobber/engine"
	"github.com/clobberhq/clobber/store"
)

type candleJSON struct {
	Time   string `json:"time"`
	Open   string `json:"open"`
	High   string `json:"high"`
	Low    string `json:"low"`
	Close  string `json:"close"`
	Volume string `json:"volume"`
	Trades int64  `json:"trades"`
	Closed bool   `json:"closed"`
}

type candlesJSON struct {
	Market   string       `json:"market"`
	Interval string       `json:"interval"`
	Candles  []candleJSON `json:"candles"`
}

// cross journals a maker/taker pair at a controlled timestamp, so the trade lands in a chosen
// bucket. Prices and quantities are scaled integers (USDC scale 2, qty scale 0).
func (f *fixture) cross(t *testing.T, tenant engine.TenantID, market engine.MarketID,
	seller, buyer string, price engine.Price, qty engine.Qty, at time.Time, n int) {
	t.Helper()
	for i, o := range []engine.PlaceOrder{
		{Order: engine.OrderID(fmt.Sprintf("ord_cndl_%d_m", n)), Account: engine.AccountID(seller),
			Market: market, Side: engine.SideSell, OrderTp: engine.OrderTypeLimit,
			Price: price, Qty: qty, TIF: engine.TIFGTC},
		{Order: engine.OrderID(fmt.Sprintf("ord_cndl_%d_t", n)), Account: engine.AccountID(buyer),
			Market: market, Side: engine.SideBuy, OrderTp: engine.OrderTypeLimit,
			Price: price, Qty: qty, TIF: engine.TIFGTC},
	} {
		if _, err := f.cell.Submit(context.Background(), engine.Command{
			Tenant:   tenant,
			IssuedAt: at.Add(time.Duration(i-1) * time.Second).UnixNano(),
			Body:     o,
		}); err != nil {
			t.Fatalf("cross %d leg %d: %v", n, i, err)
		}
	}
}

func TestCandlesMaterializeAndRollUp(t *testing.T) {
	f := newFixture(t)
	key := f.bootstrap(t, "ten_cndl")
	f.mustPost(t, "/v1/markets", key, "", rainMarket)
	alice := f.account(t, key, "alice")
	bob := f.account(t, key, "bob")
	market := marketIDOf(t, f, "ten_cndl")

	// A fixed hour, two days back, so every bucket is deterministically closed by request time.
	base := time.Now().UTC().Add(-48 * time.Hour).Truncate(time.Hour)

	// Bucket base+0m: three trades. Open 0.61, high 0.62, low 0.59, close 0.62, volume 20.
	f.cross(t, "ten_cndl", market, bob, alice, 61, 10, base.Add(5*time.Second), 1)
	f.cross(t, "ten_cndl", market, bob, alice, 59, 5, base.Add(30*time.Second), 2)
	f.cross(t, "ten_cndl", market, bob, alice, 62, 5, base.Add(50*time.Second), 3)
	// Bucket base+1m: one trade.
	f.cross(t, "ten_cndl", market, bob, alice, 60, 7, base.Add(70*time.Second), 4)
	// Bucket base+4m: one trade, still inside the first 5m rollup bucket.
	f.cross(t, "ten_cndl", market, bob, alice, 63, 3, base.Add(299*time.Second), 5)
	// Bucket base+1h: one trade, its own 1h rollup bucket.
	f.cross(t, "ten_cndl", market, bob, alice, 55, 4, base.Add(time.Hour), 6)
	f.catchUp(t)

	get := func(interval string) candlesJSON {
		t.Helper()
		path := fmt.Sprintf("/v1/markets/WILL-IT-RAIN-BA/candles?interval=%s&from=%s&to=%s",
			interval,
			base.Format(time.RFC3339),
			base.Add(2*time.Hour).Format(time.RFC3339))
		w := f.call("GET", path, key, "", "")
		if w.Code != http.StatusOK {
			t.Fatalf("candles %s: %d %s", interval, w.Code, w.Body.String())
		}
		var resp candlesJSON
		decodeInto(t, w, &resp)
		if resp.Market != "WILL-IT-RAIN-BA" || resp.Interval != interval {
			t.Fatalf("envelope: %+v", resp)
		}
		return resp
	}

	// 1m: four candles, empty buckets omitted, OHLC ordered by seq inside the bucket.
	m1 := get("1m")
	want1m := []candleJSON{
		{base.Format(time.RFC3339), "0.61", "0.62", "0.59", "0.62", "20", 3, true},
		{base.Add(time.Minute).Format(time.RFC3339), "0.60", "0.60", "0.60", "0.60", "7", 1, true},
		{base.Add(4 * time.Minute).Format(time.RFC3339), "0.63", "0.63", "0.63", "0.63", "3", 1, true},
		{base.Add(time.Hour).Format(time.RFC3339), "0.55", "0.55", "0.55", "0.55", "4", 1, true},
	}
	if len(m1.Candles) != len(want1m) {
		t.Fatalf("1m candles: %+v", m1.Candles)
	}
	for i, want := range want1m {
		if m1.Candles[i] != want {
			t.Fatalf("1m candle %d:\n got %+v\nwant %+v", i, m1.Candles[i], want)
		}
	}

	// 5m: the first three 1m buckets collapse; open is the earliest trade's price, close the
	// latest's, whatever order the rows were stored in.
	m5 := get("5m")
	want5m := []candleJSON{
		{base.Format(time.RFC3339), "0.61", "0.63", "0.59", "0.63", "30", 5, true},
		{base.Add(time.Hour).Format(time.RFC3339), "0.55", "0.55", "0.55", "0.55", "4", 1, true},
	}
	if len(m5.Candles) != len(want5m) {
		t.Fatalf("5m candles: %+v", m5.Candles)
	}
	for i, want := range want5m {
		if m5.Candles[i] != want {
			t.Fatalf("5m candle %d:\n got %+v\nwant %+v", i, m5.Candles[i], want)
		}
	}

	// 1h: two candles, one per hour.
	h1 := get("1h")
	if len(h1.Candles) != 2 || h1.Candles[0].Volume != "30" || h1.Candles[1].Volume != "4" ||
		h1.Candles[0].Open != "0.61" || h1.Candles[0].Close != "0.63" {
		t.Fatalf("1h candles: %+v", h1.Candles)
	}

	// Reprojection from scratch changes nothing: the recompute is idempotent.
	before := get("1m")
	rebuilt := store.NewProjector(f.st, f.dir, "cell_test")
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := rebuilt.CatchUp(ctx); err != nil {
		t.Fatalf("rebuild catch-up: %v", err)
	}
	after := get("1m")
	if fmt.Sprint(before) != fmt.Sprint(after) {
		t.Fatalf("reprojection changed the candles:\n before %+v\n after %+v", before, after)
	}
}

func TestCandlesFormingBucketAndDefaults(t *testing.T) {
	f := newFixture(t)
	key := f.bootstrap(t, "ten_cndl_now")
	f.mustPost(t, "/v1/markets", key, "", rainMarket)
	alice := f.account(t, key, "alice")
	bob := f.account(t, key, "bob")

	// The forming candle is the bucket that has not closed at QUERY time (the endpoint marks
	// closed as bucket+step <= now), so a run that trades at 12:00:59 and queries at 12:01:00
	// asks about a bucket that closed between the two and fails on a truth rather than on a
	// bug. That is what went red on 2026-08-26 in a run whose commit touches nothing here.
	// The projection catch-up sits between the trade and the query and is the slow part, more
	// so on CI, so this waits for a fresh minute when the current one is nearly over rather
	// than hoping: at most a few seconds, once, and only when the boundary is close.
	if left := time.Until(time.Now().Truncate(time.Minute).Add(time.Minute)); left < 10*time.Second {
		time.Sleep(left)
	}

	// A trade right now, timestamps left to the gateway: the default range must include it and
	// mark its bucket as the forming one.
	f.order(t, key, alice, "buy", "0.61", "10")
	f.order(t, key, bob, "sell", "0.61", "10")
	f.catchUp(t)

	w := f.call("GET", "/v1/markets/WILL-IT-RAIN-BA/candles?interval=1m", key, "", "")
	if w.Code != http.StatusOK {
		t.Fatalf("default range: %d %s", w.Code, w.Body.String())
	}
	var resp candlesJSON
	decodeInto(t, w, &resp)
	if len(resp.Candles) == 0 {
		t.Fatalf("the default range missed the trade that just happened: %s", w.Body.String())
	}
	last := resp.Candles[len(resp.Candles)-1]
	if last.Closed {
		t.Fatalf("the forming candle claims to be closed: %+v", last)
	}
	if last.Volume != "10" || last.Trades != 1 || last.Open != "0.61" || last.Close != "0.61" {
		t.Fatalf("forming candle content: %+v", last)
	}
	for _, c := range resp.Candles[:len(resp.Candles)-1] {
		if !c.Closed {
			t.Fatalf("only the last candle may be open: %+v", resp.Candles)
		}
	}
}

func TestCandlesParameterRules(t *testing.T) {
	f := newFixture(t)
	key := f.bootstrap(t, "ten_cndl_val")
	f.mustPost(t, "/v1/markets", key, "", rainMarket)
	f.catchUp(t) // migrates the schema, as running the projector does on a real cell

	expectError := func(path, param string) {
		t.Helper()
		w := f.call("GET", path, key, "", "")
		if w.Code != http.StatusBadRequest {
			t.Fatalf("%s: expected 400, got %d %s", path, w.Code, w.Body.String())
		}
		var e struct {
			Error struct {
				Code  string `json:"code"`
				Param string `json:"param"`
			} `json:"error"`
		}
		decodeInto(t, w, &e)
		if e.Error.Code != "invalid_request" || e.Error.Param != param {
			t.Fatalf("%s: %s", path, w.Body.String())
		}
	}

	// interval: mandatory, exact vocabulary.
	expectError("/v1/markets/WILL-IT-RAIN-BA/candles", "interval")
	expectError("/v1/markets/WILL-IT-RAIN-BA/candles?interval=2m", "interval")
	expectError("/v1/markets/WILL-IT-RAIN-BA/candles?interval=60", "interval")
	// The 1000-candle cap names from, per the contract.
	expectError("/v1/markets/WILL-IT-RAIN-BA/candles?interval=1m&from=2026-01-01T00:00:00Z&to=2026-01-02T00:00:00Z", "from")
	// An empty or inverted range also names from.
	expectError("/v1/markets/WILL-IT-RAIN-BA/candles?interval=1m&from=2026-01-02T00:00:00Z&to=2026-01-01T00:00:00Z", "from")
	// Unparseable timestamps name their own field.
	expectError("/v1/markets/WILL-IT-RAIN-BA/candles?interval=1m&from=yesterday", "from")
	expectError("/v1/markets/WILL-IT-RAIN-BA/candles?interval=1m&to=tomorrow", "to")

	// A market that never traded answers 200 with an empty array, not 404.
	w := f.call("GET", "/v1/markets/WILL-IT-RAIN-BA/candles?interval=1d", key, "", "")
	if w.Code != http.StatusOK {
		t.Fatalf("empty market: %d %s", w.Code, w.Body.String())
	}
	var resp candlesJSON
	decodeInto(t, w, &resp)
	if resp.Candles == nil || len(resp.Candles) != 0 {
		t.Fatalf("empty market body: %s", w.Body.String())
	}

	// An unknown market is the 404.
	if w := f.call("GET", "/v1/markets/NOPE/candles?interval=1m", key, "", ""); w.Code != http.StatusNotFound {
		t.Fatalf("unknown market: %d %s", w.Code, w.Body.String())
	}
}

func TestCandlesTenantIsolation(t *testing.T) {
	f := newFixture(t)
	keyA := f.bootstrap(t, "ten_cndl_a")
	keyB := f.bootstrap(t, "ten_cndl_b")
	f.mustPost(t, "/v1/markets", keyA, "", rainMarket)
	f.mustPost(t, "/v1/markets", keyB, "", rainMarket)
	aliceA := f.account(t, keyA, "alice_a")
	bobA := f.account(t, keyA, "bob_a")
	aliceB := f.account(t, keyB, "alice_b")
	bobB := f.account(t, keyB, "bob_b")

	f.order(t, keyA, aliceA, "buy", "0.61", "30")
	f.order(t, keyA, bobA, "sell", "0.61", "30")
	f.order(t, keyB, aliceB, "buy", "0.61", "70")
	f.order(t, keyB, bobB, "sell", "0.61", "70")
	f.catchUp(t)

	volumes := func(key string) string {
		w := f.call("GET", "/v1/markets/WILL-IT-RAIN-BA/candles?interval=1d", key, "", "")
		var resp candlesJSON
		decodeInto(t, w, &resp)
		if len(resp.Candles) != 1 {
			t.Fatalf("candles under one key: %+v", resp.Candles)
		}
		return resp.Candles[0].Volume
	}
	if v := volumes(keyA); v != "30" {
		t.Fatalf("A's candle absorbed B's volume: %s", v)
	}
	if v := volumes(keyB); v != "70" {
		t.Fatalf("B's candle absorbed A's volume: %s", v)
	}
}
