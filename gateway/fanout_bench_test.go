package gateway

import (
	"fmt"
	"testing"

	"github.com/clobberhq/clobber/engine"
)

// The number the seam is gated on: with no subscribers, publish must cost the engine goroutine
// under 10 ns per command, against a command that costs ~750 ns to apply. The measured figures
// live in docs/measurements/ with a DECISIONS pointer.

// benchBatch is a realistic order batch: trade, two fills, four balance changes, accepted, delta.
func benchBatch() []engine.Event {
	mk := func(seq uint64, body engine.EventBody) engine.Event {
		return engine.Event{Seq: seq, Tenant: "ten_bench", Market: "mkt_bench", Body: body}
	}
	return []engine.Event{
		mk(1, engine.Trade{Trade: "trd_1", Price: 61, Qty: 10, TakerSide: engine.SideBuy}),
		mk(2, engine.Fill{Fill: "fil_1", Order: "ord_1", Account: "acc_a", Price: 61, Qty: 10}),
		mk(3, engine.Fill{Fill: "fil_2", Order: "ord_2", Account: "acc_b", Price: 61, Qty: 10}),
		mk(4, engine.BalanceChanged{Account: "acc_a", Reason: engine.ReasonTrade}),
		mk(5, engine.BalanceChanged{Account: "acc_b", Reason: engine.ReasonTrade}),
		mk(6, engine.BalanceChanged{Account: "acc_a", Reason: engine.ReasonFee}),
		mk(7, engine.OrderAccepted{Order: "ord_2", Account: "acc_b"}),
		mk(8, engine.BookDelta{Bids: []engine.Level{{Price: 61, Size: 0}}}),
	}
}

func BenchmarkFanoutPublishNoSubs(b *testing.B) {
	f := newFanout()
	events := benchBatch()
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		f.publish(events)
	}
}

// The cost with subscribers attached and keeping up, for the record rather than for the gate.
// Channels are drained inline between publishes so no sub ever drops; a drop would silently
// benchmark the skip path instead of delivery, so it fails the bench.
func benchmarkFanoutPublish(b *testing.B, subs int) {
	f := newFanout()
	all := make([]*Sub, 0, subs)
	for i := 0; i < subs; i++ {
		s := &Sub{
			Tenant: "ten_bench", Account: engine.AccountID(fmt.Sprintf("acc_%c", 'a'+i%2)),
			Markets: []engine.MarketID{"mkt_bench"},
			C:       make(chan []engine.Event, 4096),
		}
		f.add(s)
		all = append(all, s)
	}
	drain := func() {
		for _, s := range all {
			for {
				select {
				case <-s.C:
					continue
				default:
				}
				break
			}
		}
	}
	events := benchBatch()
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		f.publish(events)
		if i%1024 == 1023 {
			drain()
		}
	}
	b.StopTimer()
	for _, s := range all {
		if s.Dropped() {
			b.Fatal("a subscriber dropped mid-bench: the numbers measured the skip path")
		}
	}
}

func BenchmarkFanoutPublish1Sub(b *testing.B)   { benchmarkFanoutPublish(b, 1) }
func BenchmarkFanoutPublish8Subs(b *testing.B)  { benchmarkFanoutPublish(b, 8) }
func BenchmarkFanoutPublish64Subs(b *testing.B) { benchmarkFanoutPublish(b, 64) }
