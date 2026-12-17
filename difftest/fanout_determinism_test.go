package difftest

import (
	"context"
	"crypto/sha256"
	"fmt"
	"testing"

	"github.com/clobberhq/clobber/engine"
	"github.com/clobberhq/clobber/gateway"
)

// The fanout must be invisible to determinism: a cell with 64 subscribers attached, some of them
// deliberately never reading, produces byte-identical state and the same event stream as a bare
// cell fed the same script. If observation could perturb the engine (an allocation that moves a
// map, a blocking send that reorders anything), this is the test that catches it.
func TestDeterminismUnchangedBySubscribers(t *testing.T) {
	script := commandScript(20260807, 400)

	runCell := func(withSubs bool) (ledger [32]byte, events [32]byte) {
		cell, err := gateway.Open(t.TempDir())
		if err != nil {
			t.Fatalf("new cell: %v", err)
		}
		defer cell.Close()

		var subs []*gateway.Sub
		if withSubs {
			for i := 0; i < 64; i++ {
				s := &gateway.Sub{
					Tenant:       propTenant,
					AllMarkets:   i%2 == 0,
					Markets:      []engine.MarketID{propMarket},
					TenantStream: i%3 == 0,
				}
				if i%4 == 0 {
					s.Account = propAccounts[i%len(propAccounts)]
				}
				if i%5 == 0 {
					// A sub that will block and be dropped: one batch of headroom, never read.
					s.C = make(chan []engine.Event, 1)
				}
				if err := cell.Subscribe(s); err != nil {
					t.Fatalf("subscribe %d: %v", i, err)
				}
				subs = append(subs, s)
			}
			// Half of the readable subs are drained concurrently, the shape a feed has.
			for i, s := range subs {
				if i%5 != 0 && i%2 == 0 {
					go func(s *gateway.Sub) {
						for range s.C {
						}
					}(s)
				}
			}
		}

		h := sha256.New()
		for i, body := range script {
			evs, err := cell.Submit(context.Background(), engine.Command{
				Tenant:   propTenant,
				ID:       engine.CommandID(fmt.Sprintf("req_%d", i)),
				IssuedAt: int64(i+1) * 1_000_000,
				Body:     body,
			})
			fmt.Fprintf(h, "cmd %d err=%v\n", i, err)
			for _, e := range evs {
				fmt.Fprintf(h, "  seq=%d market=%s cause=%s at=%d body=%#v\n",
					e.Seq, e.Market, e.Cause, e.At, e.Body)
			}
		}
		if err := cell.LocalCell().Read(func(st *engine.State) { ledger = st.Ledger().Hash() }); err != nil {
			t.Fatalf("read ledger hash: %v", err)
		}
		return ledger, [32]byte(h.Sum(nil))
	}

	bareLedger, bareEvents := runCell(false)
	subLedger, subEvents := runCell(true)
	if bareLedger != subLedger {
		t.Errorf("64 subscribers changed the ledger hash: %x vs %x", subLedger, bareLedger)
	}
	if bareEvents != subEvents {
		t.Errorf("64 subscribers changed the event stream: %x vs %x", subEvents, bareEvents)
	}
}
