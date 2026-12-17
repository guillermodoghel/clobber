package difftest

import (
	"context"
	"fmt"
	"sync"
	"testing"

	"github.com/clobberhq/clobber/engine"
	"github.com/clobberhq/clobber/errors"
	"github.com/clobberhq/clobber/gateway"
	"github.com/clobberhq/clobber/journal"
)

// The cell's one invariant, held to account: the engine applies commands in exactly journal
// order. N goroutines race their submissions; matching is order sensitive, so if two concurrent
// submitters could journal in one order and reach the engine in another, the replayed ledger
// would hash differently from the live one.
func TestCellOrdering(t *testing.T) {
	dir := t.TempDir()
	cell, err := gateway.Open(dir)
	if err != nil {
		t.Fatalf("new cell: %v", err)
	}

	const tenant = engine.TenantID("ten_order")
	submit := func(body engine.CommandBody) error {
		_, err := cell.Submit(context.Background(), engine.Command{Tenant: tenant, Body: body})
		return err
	}

	// Deterministic setup, serial: one market, one funded account per worker.
	if err := submit(engine.CreateMarket{
		Market: "mkt_race", Symbol: "RACE-MARKET", MarketKd: engine.MarketKindBinary,
		Status: engine.MarketStatusOpen, SettlementCurrency: "USDC",
		TickSize: 1, LotSize: 1, QtyScale: 0, MinPrice: 0, MaxPrice: 100,
		MakerFeeBps: -5, TakerFeeBps: 20,
	}); err != nil {
		t.Fatalf("create market: %v", err)
	}
	const workers, perWorker = 8, 100
	for w := 0; w < workers; w++ {
		acc := engine.AccountID(fmt.Sprintf("acc_%d", w))
		if err := submit(engine.CreateAccount{Account: acc, Reference: string(acc)}); err != nil {
			t.Fatalf("create account: %v", err)
		}
		if err := submit(engine.Credit{Account: acc, Currency: "USDC", Amount: 10_000_000}); err != nil {
			t.Fatalf("credit: %v", err)
		}
	}

	// The race: every worker fires orders that cross each other. Engine rejections (an order the
	// account cannot fund) are fine; they are journaled refusals and replay reproduces them. A
	// transport error is not.
	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			acc := engine.AccountID(fmt.Sprintf("acc_%d", w))
			for i := 0; i < perWorker; i++ {
				side := engine.SideBuy
				if (w+i)%2 == 0 {
					side = engine.SideSell
				}
				_, err := cell.Submit(context.Background(), engine.Command{
					Tenant: tenant,
					Body: engine.PlaceOrder{
						Order:   engine.OrderID(fmt.Sprintf("ord_%d_%d", w, i)),
						Account: acc, Market: "mkt_race", Side: side,
						OrderTp: engine.OrderTypeLimit,
						Price:   engine.Price(40 + (w*7+i*13)%21),
						Qty:     engine.Qty(1 + (w+i)%50),
						TIF:     engine.TIFGTC,
					},
				})
				if code := errors.CodeOf(err); err != nil && (code == "" || code == errors.CodeInternal) {
					// A rejection with a catalog code is the engine's answer, journaled like any
					// other; only a transport or cell fault fails the test.
					t.Errorf("submit: %v", err)
					return
				}
			}
		}(w)
	}
	wg.Wait()

	var liveHash [32]byte
	if err := cell.LocalCell().Read(func(st *engine.State) { liveHash = st.Ledger().Hash() }); err != nil {
		t.Fatalf("read: %v", err)
	}
	if err := cell.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	// Replay the journal into a fresh engine: identical ledger hash, or the cell reordered.
	j, err := journal.Open(dir)
	if err != nil {
		t.Fatalf("open journal: %v", err)
	}
	defer j.Close()
	replayed := engine.NewState()
	commands := 0
	if err := j.Replay(0, func(cmd engine.Command) error {
		commands++
		replayed.Apply(cmd) // replayed rejections are rejections; Replay itself refuses gaps
		return nil
	}); err != nil {
		t.Fatalf("replay: %v", err)
	}
	if want := 1 + workers*2 + workers*perWorker; commands != want {
		t.Fatalf("journal holds %d commands, want %d", commands, want)
	}
	if replayed.Ledger().Hash() != liveHash {
		t.Fatal("replayed ledger hash differs from the live one: the engine applied commands out of journal order")
	}
}
