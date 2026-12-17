package feed

// The derived channels: ticker (top of book, last price, projection volume) and
// candles.{interval} (the projection's forming bucket plus the fresh tail this connection
// observed). History is an interface, so these tests drive it with an in-memory fake: what the
// projection contributes is its own suite's problem (store/), what the feed folds and renders is
// this one's.

import (
	"context"
	"testing"
	"time"

	"github.com/clobberhq/clobber/engine"
	"github.com/clobberhq/clobber/gateway"
)

// fakeHistory serves canned projection answers.
type fakeHistory struct {
	stats   gateway.MarketStats
	candles []gateway.HistCandle
}

func (h *fakeHistory) Trades(context.Context, engine.TenantID, engine.MarketID, uint64, int) ([]gateway.HistTrade, error) {
	return nil, nil
}
func (h *fakeHistory) Fills(context.Context, engine.TenantID, gateway.FillsQuery) ([]gateway.HistFill, error) {
	return nil, nil
}
func (h *fakeHistory) OrderFills(context.Context, engine.TenantID, engine.OrderID) ([]gateway.HistFill, error) {
	return nil, nil
}
func (h *fakeHistory) Order(context.Context, engine.TenantID, engine.OrderID) (gateway.HistOrder, bool, error) {
	return gateway.HistOrder{}, false, nil
}
func (h *fakeHistory) Ledger(context.Context, engine.TenantID, gateway.LedgerQuery) ([]gateway.HistLedgerEntry, error) {
	return nil, nil
}
func (h *fakeHistory) Orders(context.Context, engine.TenantID, gateway.OrdersQuery) ([]gateway.HistOrder, error) {
	return nil, nil
}
func (h *fakeHistory) MarketStats(context.Context, engine.TenantID, engine.MarketID, int64) (gateway.MarketStats, error) {
	return h.stats, nil
}
func (h *fakeHistory) Candles(context.Context, engine.TenantID, engine.MarketID, int64, int64, int64) ([]gateway.HistCandle, error) {
	return h.candles, nil
}
func (h *fakeHistory) WebhookDeliveries(context.Context, engine.TenantID, gateway.WebhookDeliveriesQuery) ([]gateway.HistWebhookDelivery, error) {
	return nil, nil
}
func (h *fakeHistory) WebhookDelivery(context.Context, engine.TenantID, engine.WebhookID, string) (gateway.HistWebhookDelivery, bool, error) {
	return gateway.HistWebhookDelivery{}, false, nil
}
func (h *fakeHistory) RetryWebhookDelivery(context.Context, engine.TenantID, engine.WebhookID, string, int64) (gateway.WebhookRetry, error) {
	return gateway.WebhookRetry{}, nil
}
func (h *fakeHistory) WebhookEndpoints(context.Context, engine.TenantID) ([]gateway.WebhookEndpointState, error) {
	return nil, nil
}
func (h *fakeHistory) ResumeWebhookEndpoint(context.Context, engine.TenantID, engine.WebhookID, int64) (gateway.WebhookEndpointState, error) {
	return gateway.WebhookEndpointState{}, nil
}

// avoidMinuteBoundary parks the test clear of a bucket rollover, which would legitimately split
// the asserted trades across two candle frames.
func avoidMinuteBoundary(t *testing.T) {
	t.Helper()
	if into := time.Now().Unix() % 60; into >= 57 {
		time.Sleep(time.Duration(61-into) * time.Second)
	}
}

func TestTickerChannel(t *testing.T) {
	t.Parallel()
	hist := &fakeHistory{stats: gateway.MarketStats{Volume24h: 18250}}
	f := newFx(t, WithHistory(hist), WithDerivedCadence(20*time.Millisecond))
	mkt := f.market("TICK-MKT")
	alice, bob := f.account(), f.account()
	f.place(alice, mkt, engine.SideBuy, 61, 10)
	f.place(bob, mkt, engine.SideSell, 63, 15)

	pk, err := f.cell.MintPublishableKey(context.Background(), f.tenant, false)
	if err != nil {
		t.Fatalf("mint pk: %v", err)
	}
	w := dial(t, f.url)
	w.auth(map[string]any{"key": pk.Secret})
	ack := w.subscribe([]string{"ticker"}, []string{"TICK-MKT"})
	if got := ack["channels"].([]any); len(got) != 1 || got[0] != "ticker" {
		t.Fatalf("ticker not accepted: %v", ack)
	}

	// The subscribe primes the first sweep: the resting book arrives without any new event.
	tick := w.readUntil(func(m map[string]any) bool { return m["channel"] == "ticker" })
	if tick["best_bid"] != "0.61" || tick["bid_qty"] != "10" ||
		tick["best_ask"] != "0.63" || tick["ask_qty"] != "15" {
		t.Fatalf("primed ticker: %v", tick)
	}
	if tick["volume_24h"] != "18250" {
		t.Fatalf("volume_24h from the projection: %v", tick)
	}
	if _, hasLast := tick["last_price"]; hasLast {
		t.Fatalf("last_price invented before any trade: %v", tick)
	}
	if _, hasPrev := tick["prev"]; hasPrev {
		t.Fatalf("a derived frame carries prev: %v", tick)
	}
	if seqOf(tick) == 0 {
		t.Fatalf("ticker without a seq anchor: %v", tick)
	}

	// A cross moves last_price and eats the ask.
	f.place(alice, mkt, engine.SideBuy, 63, 5)
	tick = w.readUntil(func(m map[string]any) bool {
		return m["channel"] == "ticker" && m["last_price"] == "0.63"
	})
	if tick["ask_qty"] != "10" || tick["best_bid"] != "0.61" {
		t.Fatalf("ticker after the cross: %v", tick)
	}
}

func TestCandlesChannelFoldsBaseAndTail(t *testing.T) {
	t.Parallel()
	avoidMinuteBoundary(t)
	// The projection already holds four trades of this forming bucket; seqs far below anything
	// this cell will emit, so the observed tail never prunes against them.
	hist := &fakeHistory{candles: []gateway.HistCandle{{
		Open: 60, High: 60, Low: 58, Close: 59, Volume: 100, Trades: 4, FirstSeq: 1, LastSeq: 2,
	}}}
	f := newFx(t, WithHistory(hist), WithDerivedCadence(20*time.Millisecond))
	mkt := f.market("CNDL-MKT")
	alice, bob := f.account(), f.account()

	w := dial(t, f.url)
	w.auth(map[string]any{"key": f.admin.Secret})
	ack := w.subscribe([]string{"candles.1m"}, []string{"CNDL-MKT"})
	if got := ack["channels"].([]any); len(got) != 1 || got[0] != "candles.1m" {
		t.Fatalf("candles.1m not accepted: %v", ack)
	}

	// Two crosses: 0.61 x 10 then 0.59 x 5, folded on top of the projection's base.
	f.place(alice, mkt, engine.SideBuy, 61, 10)
	f.place(bob, mkt, engine.SideSell, 61, 10)
	f.place(bob, mkt, engine.SideSell, 59, 5)
	f.place(alice, mkt, engine.SideBuy, 59, 5)

	frame := w.readUntil(func(m map[string]any) bool {
		return m["channel"] == "candles.1m" && m["trades"] == float64(6)
	})
	if frame["open"] != "0.60" || frame["high"] != "0.61" || frame["low"] != "0.58" ||
		frame["close"] != "0.59" || frame["volume"] != "115" {
		t.Fatalf("folded candle: %v", frame)
	}
	if frame["closed"] != false {
		t.Fatalf("the forming candle claims closed: %v", frame)
	}
	if _, hasPrev := frame["prev"]; hasPrev {
		t.Fatalf("a derived frame carries prev: %v", frame)
	}
	if seqOf(frame) == 0 {
		t.Fatalf("candle without the last trade's seq: %v", frame)
	}
	wantTime := time.Now().UTC().Truncate(time.Minute).Format(time.RFC3339)
	if frame["time"] != wantTime {
		t.Fatalf("bucket time: got %v want %s", frame["time"], wantTime)
	}
}

func TestCandlesRefusedWithoutProjection(t *testing.T) {
	t.Parallel()
	f := newFx(t) // no WithHistory
	f.market("NOHIST-MKT")
	w := dial(t, f.url)
	w.auth(map[string]any{"key": f.admin.Secret})
	ack := w.subscribe([]string{"candles.1m", "trades", "ticker"}, []string{"NOHIST-MKT"})
	got := ack["channels"].([]any)
	if len(got) != 2 || got[0] != "trades" || got[1] != "ticker" {
		t.Fatalf("a history-less cell accepted a candle channel: %v", ack)
	}
}

// The ticker on a cell without a projection serves what the engine alone can answer, and invents
// nothing: top of book and observed last price, no volume_24h.
func TestTickerWithoutProjectionOmitsVolume(t *testing.T) {
	t.Parallel()
	f := newFx(t, WithDerivedCadence(20*time.Millisecond))
	mkt := f.market("NOHIST-TICK")
	alice, bob := f.account(), f.account()
	f.place(alice, mkt, engine.SideBuy, 40, 7)
	f.place(bob, mkt, engine.SideSell, 45, 7)

	w := dial(t, f.url)
	w.auth(map[string]any{"key": f.admin.Secret})
	w.subscribe([]string{"ticker"}, []string{"NOHIST-TICK"})
	tick := w.readUntil(func(m map[string]any) bool { return m["channel"] == "ticker" })
	if tick["best_bid"] != "0.40" || tick["best_ask"] != "0.45" {
		t.Fatalf("ticker top of book: %v", tick)
	}
	if _, has := tick["volume_24h"]; has {
		t.Fatalf("volume_24h invented without a projection: %v", tick)
	}
}
