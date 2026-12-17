package difftest

import (
	"crypto/sha256"
	"fmt"
	"math/rand"
	"testing"

	"github.com/clobberhq/clobber/engine"
)

// Determinism is the product, per CLAUDE.md: the same commands in the same order have to produce
// byte identical state and the same event stream. That property is the failover story (a standby
// is a replay), the audit story, and the oracle every other test leans on.
//
// This is half of the M0 determinism gate: two engines fed the same commands. The other half,
// replaying those commands from a journal on disk, arrives with the journal.

// commandScript builds a random but fixed sequence of commands from a seed. It never touches the
// engine, so the same seed always yields the same script and both runs get identical input.
func commandScript(seed int64, n int) []engine.CommandBody {
	rng := rand.New(rand.NewSource(seed))
	script := []engine.CommandBody{
		engine.CreateMarket{
			Market: propMarket, Symbol: "PROP-MARKET", MarketKd: engine.MarketKindBinary,
			Status: engine.MarketStatusOpen, SettlementCurrency: propCurrency,
			TickSize: 1, LotSize: 1, QtyScale: 0, MinPrice: 0, MaxPrice: propContractValue,
			MakerFeeBps: -5, TakerFeeBps: 20,
		},
	}
	for _, a := range propAccounts {
		script = append(script,
			engine.CreateAccount{Account: a, Reference: string(a)},
			engine.Credit{Account: a, Currency: propCurrency, Amount: 10_000_000},
		)
	}

	var placed []engine.OrderID
	preamble := len(script)
	for i := 0; i < n; i++ {
		account := propAccounts[rng.Intn(len(propAccounts))]
		// The consumer stamps IssuedAt as the script index in milliseconds; the generator
		// mirrors that arithmetic so expiries land inside the run.
		issuedAt := int64(preamble+i) * 1_000_000
		switch {
		case len(placed) > 0 && rng.Intn(4) == 0:
			script = append(script, engine.CancelOrder{
				Order: placed[rng.Intn(len(placed))], Account: account,
			})
		case rng.Intn(12) == 0:
			script = append(script, engine.Tick{})
		case rng.Intn(25) == 0:
			script = append(script, engine.CancelAll{Account: account})
		case rng.Intn(9) == 0:
			status := engine.MarketStatusOpen
			if rng.Intn(2) == 0 {
				status = engine.MarketStatusHalted
			}
			script = append(script, engine.UpdateMarket{Market: propMarket, Status: &status})
		default:
			id := engine.OrderID(fmt.Sprintf("ord_%d", i))
			placed = append(placed, id)
			side := engine.SideBuy
			if rng.Intn(2) == 0 {
				side = engine.SideSell
			}
			stp := []engine.SelfTradePrevention{
				engine.STPCancelMaker, engine.STPCancelTaker, engine.STPDecrement,
			}[rng.Intn(3)]
			order := engine.PlaceOrder{
				Order: id, Account: account, Market: propMarket, Side: side,
				OrderTp: engine.OrderTypeLimit,
				TIF: []engine.TimeInForce{
					engine.TIFGTC, engine.TIFIOC, engine.TIFFOK,
				}[rng.Intn(3)],
				Price: engine.Price(40 + rng.Int63n(31)),
				Qty:   engine.Qty(1 + rng.Int63n(500)),
				STP:   stp,
			}
			if rng.Intn(4) == 0 {
				order.OrderTp, order.Price = engine.OrderTypeMarket, 0
				if rng.Intn(2) == 0 {
					order.MaxSlippageBps = int32(1 + rng.Int63n(400))
				}
			}
			if order.OrderTp == engine.OrderTypeLimit && order.TIF == engine.TIFGTC {
				switch rng.Intn(8) {
				case 0:
					order.PostOnly = true
				case 1:
					order.ExpiresAt = issuedAt + (1+rng.Int63n(300))*1_000_000
				case 2:
					order.ReduceOnly = true
				}
			}
			script = append(script, order)
		}
	}

	// End every script by settling, so the determinism gate covers the payout path too: the
	// order accounts are paid in, the burn, and the fee reversal a void does.
	outcome := []engine.OutcomeKind{
		engine.OutcomeYes, engine.OutcomeNo, engine.OutcomeVoid,
	}[rng.Intn(3)]
	status := engine.MarketStatusOpen
	return append(script,
		engine.UpdateMarket{Market: propMarket, Status: &status},
		engine.ResolveMarket{
			Market: propMarket, Outcome: engine.Outcome{Kind: outcome}, CancelResting: true,
		},
	)
}

// run applies a script to a fresh engine and returns the ledger hash and a hash of everything it
// emitted, errors included: a run that rejects a different command is not the same run.
func run(script []engine.CommandBody) (ledger [32]byte, events [32]byte) {
	s := engine.NewState()
	h := sha256.New()
	for i, body := range script {
		evs, err := s.Apply(engine.Command{
			Tenant:   propTenant,
			ID:       engine.CommandID(fmt.Sprintf("req_%d", i)),
			IssuedAt: int64(i) * 1_000_000,
			Body:     body,
		})
		fmt.Fprintf(h, "cmd %d err=%v\n", i, err)
		for _, e := range evs {
			fmt.Fprintf(h, "  seq=%d market=%s cause=%s at=%d body=%#v\n",
				e.Seq, e.Market, e.Cause, e.At, e.Body)
		}
	}
	return s.Ledger().Hash(), [32]byte(h.Sum(nil))
}

func TestDeterminismSameCommandsSameState(t *testing.T) {
	for _, seed := range []int64{1, 7, 42, 20260801} {
		script := commandScript(seed, 400)
		firstLedger, firstEvents := run(script)
		for attempt := 0; attempt < 3; attempt++ {
			ledger, events := run(script)
			if ledger != firstLedger {
				t.Fatalf("seed %d attempt %d: ledger hash differs: %x vs %x",
					seed, attempt, ledger, firstLedger)
			}
			if events != firstEvents {
				t.Fatalf("seed %d attempt %d: event stream differs: %x vs %x",
					seed, attempt, events, firstEvents)
			}
		}
	}
}

// A different script must produce a different state, or the hashes above prove nothing.
func TestDeterminismHashesAreNotConstant(t *testing.T) {
	a, ea := run(commandScript(1, 200))
	b, eb := run(commandScript(2, 200))
	if a == b {
		t.Error("two different scripts produced the same ledger hash")
	}
	if ea == eb {
		t.Error("two different scripts produced the same event stream")
	}
}

// The ledger hash has to depend on the balances themselves, not on the order they were reached
// in: a snapshot restored elsewhere, or a tenant migrated between cells, has to hash the same.
func TestLedgerHashIgnoresPathTaken(t *testing.T) {
	forward := engine.NewLedger()
	backward := engine.NewLedger()
	accounts := []engine.AccountID{"acc_1", "acc_2", "acc_3", "acc_4"}

	for i, a := range accounts {
		if err := forward.Credit(propTenant, a, propCurrency, engine.Amount(100*(i+1))); err != nil {
			t.Fatalf("credit: %v", err)
		}
	}
	for i := len(accounts) - 1; i >= 0; i-- {
		if err := backward.Credit(propTenant, accounts[i], propCurrency, engine.Amount(100*(i+1))); err != nil {
			t.Fatalf("credit: %v", err)
		}
	}
	if forward.Hash() != backward.Hash() {
		t.Error("the same balances reached in a different order hashed differently")
	}

	// And a single minor unit anywhere changes it.
	if err := backward.Credit(propTenant, "acc_1", propCurrency, 1); err != nil {
		t.Fatalf("credit: %v", err)
	}
	if forward.Hash() == backward.Hash() {
		t.Error("one minor unit of difference did not change the hash")
	}
}
