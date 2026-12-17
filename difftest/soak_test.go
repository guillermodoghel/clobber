package difftest

import (
	"fmt"
	"os"
	"runtime"
	"strconv"
	"testing"
	"time"

	"github.com/clobberhq/clobber/engine"
)

// Running the engine for a long time under realistic flow, with every invariant checked.
//
// The other tests ask whether a hundred commands are handled correctly. This one asks a different
// question: whether anything drifts. Slow leaks, counters that never reset, state that accumulates
// where nobody looks. Those do not show up in a short test by construction, and they are exactly
// what kills a process that is supposed to run for months.
//
// It also puts a number on something already known and written down: the engine never discards
// terminal orders, so its memory grows with the number of orders it has ever seen rather than with
// the number currently resting. That was recorded as a note; here it becomes a measurement, which
// is the difference between a worry and a plan.

const soakMarket = engine.MarketID("mkt_soak")

// retentionWindow mirrors the engine's own limit on finished orders. It is stated here rather than
// exported, so that a change to the engine's constant shows up as a failing test rather than as a
// silently weaker check.
const retentionWindow = 10_000

func TestSoak(t *testing.T) {
	commands := 200_000
	if v := os.Getenv("CLOBBER_SOAK"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil {
			t.Fatalf("CLOBBER_SOAK must be a number of commands: %v", err)
		}
		commands = n
	} else if testing.Short() {
		t.Skip("the soak test is long; set CLOBBER_SOAK=N or run make soak")
	} else {
		commands = 20_000 // a short version, so make check still exercises the path
	}

	st := engine.NewState()
	n := 0
	apply := func(body engine.CommandBody) error {
		n++
		_, err := st.Apply(engine.Command{
			Tenant: propTenant, ID: engine.CommandID(fmt.Sprintf("req_%d", n)),
			IssuedAt: int64(n) * 1_000_000, Body: body,
		})
		return err
	}
	must := func(body engine.CommandBody) {
		t.Helper()
		if err := apply(body); err != nil {
			t.Fatalf("%T: %v", body, err)
		}
	}

	accounts := []engine.AccountID{"acc_s1", "acc_s2", "acc_s3", "acc_s4", "acc_s5"}
	must(engine.CreateMarket{
		Market: soakMarket, Symbol: "SOAK-MARKET", MarketKd: engine.MarketKindBinary,
		Status: engine.MarketStatusOpen, SettlementCurrency: propCurrency,
		TickSize: 1, LotSize: 1, QtyScale: 0, MinPrice: 0, MaxPrice: propContractValue,
		MakerFeeBps: -5, TakerFeeBps: 20,
	})
	for _, a := range accounts {
		must(engine.CreateAccount{Account: a, Reference: string(a)})
		must(engine.Credit{Account: a, Currency: propCurrency, Amount: 1_000_000_000})
	}

	flow := NewFlow(20260801, FlowConfig{
		Market: soakMarket, Accounts: accounts,
		Mid: 50, MinPrice: 1, MaxPrice: int64(propContractValue) - 1,
		Resting: func(id engine.OrderID) bool {
			o, ok := st.Order(propTenant, id)
			return ok && !o.Status.Terminal()
		},
		Now: func() int64 { return int64(n) * 1_000_000 },
	})

	runtime.GC()
	var start runtime.MemStats
	runtime.ReadMemStats(&start)
	startedAt := time.Now()

	// Sample memory as it goes, so a leak shows as a slope rather than as one number at the end.
	type sample struct {
		commands int
		heapMiB  float64
		resting  int
		// full records whether the retention window had already filled when this was taken.
		// Growth measured across the moment it fills is legitimate retention, not a leak, and
		// mixing the two is how a correct engine looks broken.
		full bool
	}
	var samples []sample
	checkEvery := commands / 20
	if checkEvery < 1000 {
		checkEvery = 1000
	}

	rejected := 0
	for i := 0; i < commands; i++ {
		if err := apply(flow.Next()); err != nil {
			if fatalError(err) {
				t.Fatalf("command %d failed with an uncategorised error: %v", i, err)
			}
			rejected++
		}

		if (i+1)%checkEvery == 0 {
			// The invariants are checked continuously by the debug build, but the escrow rule
			// needs the collateral source, so state it here too.
			if err := engine.CheckInvariants(st.Ledger(), st); err != nil {
				t.Fatalf("invariants broken after %d commands: %v", i+1, err)
			}
			m, _ := st.Market(propTenant, soakMarket)
			if m.Book().Crossed() {
				t.Fatalf("the book is crossed at rest after %d commands", i+1)
			}

			runtime.GC()
			var now runtime.MemStats
			runtime.ReadMemStats(&now)
			samples = append(samples, sample{
				commands: i + 1,
				heapMiB:  float64(now.HeapAlloc) / (1 << 20),
				resting:  m.Book().Len(),
				full:     st.OrderCount(propTenant) >= retentionWindow,
			})
		}
	}
	elapsed := time.Since(startedAt)

	// Everything cancelled, then settled: the end state has to be clean whatever happened on the
	// way. This is where a leaked hold finally has nowhere to hide.
	m, _ := st.Market(propTenant, soakMarket)
	for _, o := range m.Book().Orders() {
		if err := apply(engine.CancelOrder{Order: o.ID, Account: o.Account}); err != nil {
			t.Fatalf("cancelling %s at the end: %v", o.ID, err)
		}
	}
	for _, a := range accounts {
		if held := st.Ledger().Balance(propTenant, a, engine.Cash(propCurrency)).Held; held != 0 {
			t.Errorf("account %s still holds %d after every order was cancelled", a, held)
		}
	}
	if err := apply(engine.ResolveMarket{
		Market: soakMarket, Outcome: engine.Outcome{Kind: engine.OutcomeYes}, CancelResting: true,
	}); err != nil {
		t.Fatalf("settling at the end: %v", err)
	}
	if got := st.Ledger().Balance(propTenant, engine.EscrowAccount(soakMarket), engine.Cash(propCurrency)).Total; got != 0 {
		t.Errorf("escrow = %d after settlement, want exactly 0", got)
	}

	fmt.Printf("\nsoak: %s commands in %v (%s/s), %s rejected\n",
		commas(int64(commands)), elapsed.Round(time.Millisecond),
		commas(int64(float64(commands)/elapsed.Seconds())), commas(int64(rejected)))
	fmt.Printf("  %-12s %-12s %s\n", "commands", "heap MiB", "resting orders")
	for _, s := range samples {
		fmt.Printf("  %-12s %-12.1f %s\n", commas(int64(s.commands)), s.heapMiB, commas(int64(s.resting)))
	}

	// Memory has to be flat, not merely slow growing, because finished orders are evicted past a
	// bounded window. The measurement has to start after that window has filled: until then the
	// heap is growing for a correct reason, and comparing across the fill would read legitimate
	// retention as a leak. That mistake is why this check now uses the second half of the run.
	// Steady state is measured only across samples taken after the retention window filled.
	// Until then the heap grows for a correct reason, and measuring across the moment it fills
	// reads legitimate retention as a leak.
	var settled []sample
	for _, sm := range samples {
		if sm.full {
			settled = append(settled, sm)
		}
	}
	if len(settled) < 3 {
		fmt.Printf("  too short to measure steady state: the retention window filled at or near "+
			"the end (%s orders held)\n\n", commas(int64(st.OrderCount(propTenant))))
		return
	}

	first, last := settled[0], settled[len(settled)-1]
	span := last.commands - first.commands
	grown := last.heapMiB - first.heapMiB
	perCommand := grown * (1 << 20) / float64(span)
	fmt.Printf("  steady state, after the window filled: %+.1f MiB over %s commands, "+
		"%+.0f bytes per command\n\n", grown, commas(int64(span)), perCommand)

	// A few bytes either way is noise. Anything approaching the cost of an order means retention
	// has stopped working and the engine is back to growing with its traffic.
	if perCommand > 20 {
		t.Errorf("heap grew by %.0f bytes per command in steady state. It should be flat: "+
			"finished orders are evicted past a window, so something is being retained that "+
			"should not be", perCommand)
	}
}
