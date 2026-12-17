package difftest

import (
	stderrors "errors"
	"fmt"
	"os"
	"sort"
	"sync"
	"testing"
	"time"

	"github.com/clobberhq/clobber/engine"
	"github.com/clobberhq/clobber/errors"
	"github.com/clobberhq/clobber/gateway"
)

// The noisy neighbour measurement, which is the M5.3 gate.
//
// The gate says: two tenants on one cell, one flooding at many times its plan rate, and the other's
// p99 must not degrade by more than 10%.
//
// It has to model arrival rather than execution. Measuring how long Apply takes says nothing: the
// engine is fast and every command is fast. What a customer feels is the wait behind everyone
// else's commands before reaching the one goroutine that drains them. So the measurement is taken
// where a customer takes it, at the caller, spanning submission through answer.
//
// Two arrangements run side by side, which is what makes this a test rather than a number:
//
//   - arrival order, a single shared queue, which is what the cell did before M5.3 and what any
//     obvious implementation does. A flood puts its commands ahead of everyone else's.
//   - fair queueing, gateway.Scheduler, one queue per tenant in weighted rotation.
//
// The first is expected to fail the gate badly, and it is kept precisely so the second has
// something to be compared against. A fairness test that only measures the fair path cannot tell
// you whether the fairness is doing anything.
func TestNoisyNeighbourQueued(t *testing.T) {
	// Opt in. It floods a queue for several seconds per configuration, and under the race
	// detector that becomes minutes: exactly the kind of check people learn to route around if it
	// sits in the fast suite. It belongs with the other measurements, behind make fairness.
	if os.Getenv("CLOBBER_FAIRNESS") == "" {
		t.Skip("set CLOBBER_FAIRNESS=1 to measure, or run make fairness")
	}

	fmt.Printf("\n=== M5.3 fairness gate: what a neighbour costs ===\n")

	for _, mode := range []queueMode{modeArrivalOrder, modeFairQueueing} {
		fmt.Printf("\n  %s\n", mode.title())

		base := best(t, mode, 0, 0)
		fmt.Printf("    quiet cell                p50 %-11v p99 %-11v p999 %v\n", base.p50, base.p99, base.p999)

		// The gate's own scenario, verbatim: "one flooding at 20x its plan rate".
		gate := best(t, mode, 4, floodRate)
		fmt.Printf("    %5d cmd/s, 20x plan      p50 %-11v p99 %-11v p999 %-11v (p99 %+.0f%%, %d refused)\n",
			floodRate, gate.p50, gate.p99, gate.p999, degradation(base.p99, gate.p99), gate.refused)

		// Beyond the gate: a neighbour with no pacing at all, submitting as fast as a local
		// goroutine can call a function. No real client can do this, and no real cell would let it
		// through: a request costs a network round trip, and the journal's group commit fsync sits
		// between the gateway and the engine. It is reported rather than asserted because it is the
		// number that says whether the mechanism contains an abuser rather than merely a heavy user.
		flood := best(t, mode, 4, 0)
		fmt.Printf("    unpaced flood             p50 %-11v p99 %-11v p999 %-11v (p99 %+.0f%%, %d refused)\n",
			flood.p50, flood.p99, flood.p999, degradation(base.p99, flood.p99), flood.refused)

		gated, unpaced := degradation(base.p99, gate.p99), degradation(base.p99, flood.p99)
		switch mode {
		case modeFairQueueing:
			if gated > maxDegradation {
				t.Errorf("M5.3 gate: with a neighbour at 20x its plan rate, a quiet tenant's p99 "+
					"must stay within %.0f%% of an empty cell, got %+.0f%% (%v against %v)",
					maxDegradation, gated, gate.p99, base.p99)
			}
			// The unpaced case gets a ratio rather than a threshold. A threshold there would be a
			// number picked to be passed; the ratio states the claim that is actually being made,
			// which is that per tenant queues change the order of magnitude of the damage.
			if arrivalUnpaced > 0 && unpaced > arrivalUnpaced/minFloodImprovement {
				t.Errorf("under an unpaced flood, fair queueing must be at least %.0fx better than "+
					"arrival order: arrival %+.0f%%, fair %+.0f%%",
					minFloodImprovement, arrivalUnpaced, unpaced)
			}
		case modeArrivalOrder:
			arrivalUnpaced = unpaced
			// The control has to keep failing, or it has stopped being a control and this test can
			// no longer tell whether fair queueing does anything at all. This project has already
			// shipped one differential harness that could not fail; once was enough.
			if unpaced <= maxDegradation {
				t.Errorf("arrival order survived an unpaced flood at %+.0f%%, which means the flood "+
					"is too gentle for this test to measure anything", unpaced)
			}
		}
	}
	fmt.Println()
}

// arrivalUnpaced carries the control's unpaced result into the fair queueing case, so the claim is
// stated as a comparison rather than as a threshold nobody can justify.
var arrivalUnpaced float64

func degradation(base, got time.Duration) float64 {
	return float64(got-base) / float64(base) * 100
}

// best runs the same measurement several times and keeps the median, because the quantities here
// are microseconds and a single run of anything is dominated by whatever else the machine felt like
// doing. The gate compares two medians measured the same way.
func best(t *testing.T, mode queueMode, writers, perSecond int) measurement {
	t.Helper()
	const runs = 5
	var got []measurement
	for i := 0; i < runs; i++ {
		got = append(got, runNeighbours(t, mode, writers, perSecond))
	}
	sort.Slice(got, func(i, j int) bool { return got[i].p99 < got[j].p99 })
	return got[len(got)/2]
}

type measurement struct {
	p50, p99, p999 time.Duration
	refused        int
}

// floodRate is the gate's scenario: 20x the Basic plan rate from the contract's rate limit
// table, spread across the flooding writers.
const floodRate = gateway.RateBasic * 20

// minFloodImprovement is how much better than arrival order fair queueing has to be under a flood
// that no plan permits and no network could deliver.
const minFloodImprovement = 10.0

// quietSamples is how many round trips the quiet tenant measures. A p99 is the worst one percent,
// so this is 200 samples in the tail rather than 30.
const quietSamples = 20_000

// maxDegradation is the gate from CLAUDE.md M5.3, verbatim: "the other's p99 must not degrade more
// than 10%".
const maxDegradation = 10.0

type queueMode int

const (
	// modeArrivalOrder is one shared queue drained first come first served: the behaviour before
	// M5.3, kept as the control.
	modeArrivalOrder queueMode = iota
	// modeFairQueueing is gateway.Scheduler.
	modeFairQueueing
)

func (m queueMode) title() string {
	if m == modeArrivalOrder {
		return "arrival order (one shared queue, the pre M5.3 behaviour)"
	}
	return "fair queueing (gateway.Scheduler, per tenant queues)"
}

// runNeighbours measures what a quiet tenant experiences beside a noisy one. perSecond paces the
// noisy tenant's total submission rate across its writers; zero means unpaced.
func runNeighbours(t *testing.T, mode queueMode, noisyWriters, perSecond int) measurement {
	t.Helper()
	st := engine.NewState()
	q := newHarnessQueue(mode)

	// The engine: exactly one goroutine, taking whatever the queue hands it. Neither arrangement
	// changes this, because total ordering is what the whole system rests on. They differ only in
	// what reaches it next.
	var engineDone sync.WaitGroup
	engineDone.Add(1)
	go func() {
		defer engineDone.Done()
		q.serve(func(cmd engine.Command) { st.Apply(cmd) })
	}()

	var seq int64
	var seqMu sync.Mutex
	nextSeq := func() int64 {
		seqMu.Lock()
		defer seqMu.Unlock()
		seq++
		return seq
	}

	// submit sends one command and waits for the engine to finish with it, timing the whole round
	// trip the way a caller would.
	submit := func(tn engine.TenantID, body engine.CommandBody) (time.Duration, error) {
		cmd := engine.Command{Tenant: tn, ID: "r", IssuedAt: nextSeq(), Body: body}
		start := time.Now()
		err := q.submitAndWait(cmd)
		return time.Since(start), err
	}
	mustSubmit := func(tn engine.TenantID, body engine.CommandBody) {
		if _, err := submit(tn, body); err != nil {
			t.Fatalf("setup command for %s was refused: %v", tn, err)
		}
	}

	for _, tn := range []engine.TenantID{"env_quiet", "env_noisy"} {
		mustSubmit(tn, engine.CreateMarket{Market: "mkt", Symbol: "SHARED-CELL-MARKET",
			MarketKd: engine.MarketKindPair, Status: engine.MarketStatusOpen,
			SettlementCurrency: perfQuote, BaseCurrency: perfBase,
			TickSize: 1, LotSize: 1, MinPrice: 1, MaxPrice: 1_000_000})
		for _, a := range perfAccounts {
			mustSubmit(tn, engine.CreateAccount{Account: a, Reference: string(a)})
			mustSubmit(tn, engine.Credit{Account: a, Currency: perfQuote, Amount: 1 << 55})
			mustSubmit(tn, engine.Credit{Account: a, Currency: perfBase, Amount: 1 << 55})
		}
	}

	order := func(tn engine.TenantID, i int) engine.CommandBody {
		return engine.PlaceOrder{Order: engine.OrderID(fmt.Sprintf("%s_%d", tn, i)),
			Account: perfAccounts[i%len(perfAccounts)], Market: "mkt",
			Side: engine.SideBuy, OrderTp: engine.OrderTypeLimit, TIF: engine.TIFGTC,
			Price: engine.Price(1000 - i%50), Qty: 1}
	}

	// The noisy tenant pushes everything it can.
	stop := make(chan struct{})
	var writers sync.WaitGroup
	var refusedMu sync.Mutex
	refusedTotal := 0
	for w := 0; w < noisyWriters; w++ {
		writers.Add(1)
		go func(w int) {
			defer writers.Done()
			local := 0
			defer func() {
				refusedMu.Lock()
				refusedTotal += local
				refusedMu.Unlock()
			}()
			// Pacing, when asked for, is per writer: the requested rate is the tenant's total.
			var tick time.Duration
			if perSecond > 0 {
				tick = time.Second / time.Duration(perSecond/noisyWriters)
			}
			next := time.Now()
			for i := 0; ; i++ {
				select {
				case <-stop:
					return
				default:
				}
				if tick > 0 {
					next = next.Add(tick)
					if d := time.Until(next); d > 0 {
						time.Sleep(d)
					}
				}
				cmd := engine.Command{Tenant: "env_noisy", ID: "r", IssuedAt: nextSeq(),
					Body: order("env_noisy", w*10_000_000+i)}
				if err := q.submitAsync(cmd); err != nil {
					local++
					// A refused client pays a round trip before it can try again. Modelling that
					// matters: without it an unpaced flood degenerates into a tight loop on a
					// mutex, and the test would be measuring lock contention rather than queueing.
					// This is still far faster than any real client could retry.
					time.Sleep(100 * time.Microsecond)
				}
			}
		}(w)
	}
	time.Sleep(50 * time.Millisecond) // let the queue fill

	// The quiet tenant sends one order at a time and measures how long it takes to come back.
	var lat []time.Duration
	for i := 0; i < quietSamples; i++ {
		d, err := submit("env_quiet", order("env_quiet", i))
		if err != nil {
			t.Fatalf("the quiet tenant was refused, which means its own queue filled: %v", err)
		}
		lat = append(lat, d)
	}
	close(stop)
	writers.Wait()
	q.close()
	engineDone.Wait()

	p50, p99, p999, _ := percentiles(lat)
	return measurement{p50: p50, p99: p99, p999: p999, refused: refusedTotal}
}

// harnessQueue is the small amount of plumbing that lets both arrangements be driven identically.
type harnessQueue struct {
	mode queueMode

	// arrival order
	shared chan *sharedSubmission

	// fair queueing
	sched *gateway.Scheduler
}

type sharedSubmission struct {
	cmd  engine.Command
	done chan struct{}
}

func newHarnessQueue(mode queueMode) *harnessQueue {
	q := &harnessQueue{mode: mode}
	if mode == modeArrivalOrder {
		// Deep enough that the flood is absorbed rather than throttled by the channel, which is
		// the point: this arrangement has no per tenant backpressure, only one shared buffer.
		q.shared = make(chan *sharedSubmission, 4096)
	} else {
		q.sched = gateway.NewScheduler(0)
	}
	return q
}

func (q *harnessQueue) submitAndWait(cmd engine.Command) error {
	if q.mode == modeArrivalOrder {
		s := &sharedSubmission{cmd: cmd, done: make(chan struct{})}
		q.shared <- s
		<-s.done
		return nil
	}
	result := make(chan gateway.Result, 1)
	if err := q.sched.Submit(&gateway.Request{Command: cmd, Result: result}); err != nil {
		return err
	}
	<-result
	return nil
}

// submitAsync sends without waiting for the answer, which is what a flooding client actually does:
// it keeps as many commands in flight as it is allowed to. Waiting for each answer would cap the
// flood at one command per writer and measure something far gentler than the case that matters.
//
// The two arrangements differ here in exactly the way the design predicts. Arrival order has no per
// tenant limit, so the flood is bounded only by the one shared buffer, and once that is full every
// caller blocks, including the quiet one. Fair queueing bounds the flood at the noisy tenant's own
// queue depth and refuses the excess, which is the 429 the contract documents.
func (q *harnessQueue) submitAsync(cmd engine.Command) error {
	if q.mode == modeArrivalOrder {
		q.shared <- &sharedSubmission{cmd: cmd, done: make(chan struct{})}
		return nil
	}
	return q.sched.Submit(&gateway.Request{Command: cmd, Result: make(chan gateway.Result, 1)})
}

func (q *harnessQueue) serve(apply func(engine.Command)) {
	if q.mode == modeArrivalOrder {
		for s := range q.shared {
			apply(s.cmd)
			close(s.done)
		}
		return
	}
	for {
		r, ok := q.sched.Next()
		if !ok {
			return
		}
		apply(r.Command)
		r.Result <- gateway.Result{}
	}
}

func (q *harnessQueue) close() {
	if q.mode == modeArrivalOrder {
		close(q.shared)
		return
	}
	q.sched.Close()
}

// The memory half of M5.3, measured the same way the latency half was.
//
// Admission caps exist because open orders are book memory and a shared cell has one heap. Before
// them, one tenant created 5,000 markets and 5,000 accounts in a loop with nothing refusing it.
// This is the check that the caps bind, that a tenant at its ceiling is refused with a code its
// client can act on, and that none of it reaches the tenant next door.
func TestAdmissionCapsAreTenantScoped(t *testing.T) {
	st := engine.NewState()
	n := 0
	apply := func(tenant engine.TenantID, body engine.CommandBody) error {
		n++
		_, err := st.Apply(engine.Command{Tenant: tenant, ID: engine.CommandID(fmt.Sprintf("r%d", n)),
			IssuedAt: int64(n), Body: body})
		return err
	}
	must := func(tenant engine.TenantID, body engine.CommandBody) {
		t.Helper()
		if err := apply(tenant, body); err != nil {
			t.Fatalf("%s %T: %v", tenant, body, err)
		}
	}
	market := func(tenant engine.TenantID, id engine.MarketID, symbol string) {
		must(tenant, engine.CreateMarket{Market: id, Symbol: symbol,
			MarketKd: engine.MarketKindPair, Status: engine.MarketStatusOpen,
			SettlementCurrency: perfQuote, BaseCurrency: perfBase,
			TickSize: 1, LotSize: 1, MinPrice: 1, MaxPrice: 1_000_000})
	}

	// The greedy tenant is on Sandbox limits, the neighbour on Basic.
	must("env_greedy", engine.SetLimits{Limits: engine.LimitsSandbox})
	must("env_neighbour", engine.SetLimits{Limits: engine.LimitsBasic})
	market("env_greedy", "mkt", "GREEDY-MARKET")
	market("env_neighbour", "mkt", "NEIGHBOUR-MARKET")
	for _, tn := range []engine.TenantID{"env_greedy", "env_neighbour"} {
		must(tn, engine.CreateAccount{Account: "acc", Reference: "acc"})
		must(tn, engine.Credit{Account: "acc", Currency: perfQuote, Amount: 1 << 55})
		must(tn, engine.Credit{Account: "acc", Currency: perfBase, Amount: 1 << 55})
	}

	// Markets, until it is refused. The loop is the shape of the original abuse.
	created, capped := 1, false
	for i := 0; i < 5_000; i++ {
		err := apply("env_greedy", engine.CreateMarket{
			Market: engine.MarketID(fmt.Sprintf("m%d", i)), Symbol: fmt.Sprintf("GREEDY-%d", i),
			MarketKd: engine.MarketKindPair, Status: engine.MarketStatusOpen,
			SettlementCurrency: perfQuote, BaseCurrency: perfBase,
			TickSize: 1, LotSize: 1, MinPrice: 1, MaxPrice: 1_000_000})
		if err != nil {
			if !stderrors.Is(err, errors.Sentinel(errors.CodeLimitExceeded)) {
				t.Fatalf("market %d refused with the wrong code: %v", i, err)
			}
			capped = true
			break
		}
		created++
	}
	if !capped {
		t.Fatal("a tenant created 5,000 markets with nothing refusing it")
	}
	if created != engine.LimitsSandbox.MaxMarkets {
		t.Fatalf("stopped at %d markets, the Sandbox cap is %d", created, engine.LimitsSandbox.MaxMarkets)
	}

	// Orders, until it is refused. They all go into one market, so the per market cap is what
	// binds, before the environment wide one. That ordering is the point of having both: a tenant
	// inside its total can still have put everything into a single book, and that book is the one
	// an operator has to halt and the one that makes matching slow for the whole cell.
	resting := 0
	for i := 0; i < engine.LimitsSandbox.MaxOpenOrders*2; i++ {
		err := apply("env_greedy", engine.PlaceOrder{
			Order: engine.OrderID(fmt.Sprintf("o%d", i)), Account: "acc", Market: "mkt",
			Side: engine.SideBuy, OrderTp: engine.OrderTypeLimit, TIF: engine.TIFGTC,
			Price: engine.Price(1000 - i%50), Qty: 1})
		if err != nil {
			if !stderrors.Is(err, errors.Sentinel(errors.CodeLimitExceeded)) {
				t.Fatalf("order %d refused with the wrong code: %v", i, err)
			}
			break
		}
		resting++
	}
	if resting != engine.LimitsSandbox.MaxOpenOrdersPerMarket {
		t.Fatalf("stopped at %d resting orders in one market, the Sandbox cap is %d",
			resting, engine.LimitsSandbox.MaxOpenOrdersPerMarket)
	}

	// And now the point of the whole thing: the neighbour is untouched. Same commands, its own
	// ceiling, which is higher because it is on a different plan.
	for i := 0; i < engine.LimitsSandbox.MaxOpenOrdersPerMarket+100; i++ {
		if err := apply("env_neighbour", engine.PlaceOrder{
			Order: engine.OrderID(fmt.Sprintf("n%d", i)), Account: "acc", Market: "mkt",
			Side: engine.SideBuy, OrderTp: engine.OrderTypeLimit, TIF: engine.TIFGTC,
			Price: engine.Price(1000 - i%50), Qty: 1}); err != nil {
			t.Fatalf("the neighbour was refused at order %d because another tenant is full: %v", i, err)
		}
	}
	if got := st.OpenOrderCount("env_neighbour"); got != engine.LimitsSandbox.MaxOpenOrdersPerMarket+100 {
		t.Fatalf("neighbour open orders: got %d", got)
	}
}
