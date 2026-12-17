package difftest

import (
	"bytes"
	"fmt"
	"math"
	"os"
	"runtime"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/clobberhq/clobber/engine"
	"github.com/clobberhq/clobber/journal"
)

// What the engine costs, measured rather than assumed.
//
// Run it with: make perf
//
// Two things to keep in mind about every number here. It is a laptop, and the targets in CLAUDE.md
// are written for two vCPU on AWS, so nothing in this file is a pass or fail: it is a measurement
// with the hardware written next to it. And the numbers that matter are the tail ones. The contract
// promises a p99, and an average hides exactly the behaviour a p99 is there to expose.
//
// The one number that decides the shape of everything else: matching costs nanoseconds and an
// fsync costs milliseconds. Any conversation about throughput is a conversation about how many
// commands share one fsync.
//
// # Why there are two flows
//
// Every performance number this project published up to 2026-08-02 came out of a workload in which
// nothing ever matched. The generator put every sell at or above 100,000 and every buy at or below
// 99,999, so the book could not cross: 200,000 commands produced 200,000 accepted orders, zero
// trades, zero cancels and zero orders in a terminal state. That is a real and useful measurement,
// it is the cost of inserting an order into a book, but it was published under the name "matching
// is not the problem" and it never touched the matching loop or the retirement path at all.
//
// So there are now two flows, both kept, both named for what they are:
//
//	no cross   the old workload. Passive insertion into a book that cannot match. Honest ceiling
//	           for "how fast can this thing take an order it does not have to think about".
//	matching   the difftest Flow generator: quotes at the touch, cancels outnumbering trades,
//	           takers crossing the spread, occasional sweeps. Orders fill, orders retire, cancels
//	           land on live orders, the book stays at a depth instead of growing forever. It is
//	           measured twice: at the generator's own steady state, which is a book of about ten
//	           orders, and against a seeded book of twenty thousand, because those are different
//	           costs and quoting either one alone would be quoting the flattering half.
//
// And every result prints the shape of the workload that produced it: accepted, rejected, trades,
// orders that reached a terminal state, mean resting depth. A harness that does not report the
// shape of its own workload is exactly how the previous defect survived for two milestones, so the
// counters are not decoration. perfRequireMatching turns the important part into an assertion: a
// flow that claims to match and produces no trades fails instead of reporting a fast number.

// perfMarket is a pair market with room to move: no escrow to complicate the accounting, and a
// price range wide enough that the generator never runs out of levels.
const (
	perfMarket = engine.MarketID("mkt_perf")
	perfQuote  = engine.CurrencyCode("USDC")
	perfBase   = engine.CurrencyCode("BTC")
)

var perfAccounts = []engine.AccountID{"acc_p1", "acc_p2", "acc_p3", "acc_p4"}

// perfManyAccounts is who trades in the matching flows. Four accounts is not enough once orders
// actually cross: with four, a quarter of every would be match is an account meeting itself, self
// trade prevention cancels the maker instead, and the flow quietly turns into a cancellation
// benchmark. Thirty two puts that at about three percent. The no cross flow keeps the original four
// because nothing there ever meets anything.
var perfManyAccounts = func() []engine.AccountID {
	a := make([]engine.AccountID, 32)
	for i := range a {
		a[i] = engine.AccountID(fmt.Sprintf("acc_m%d", i))
	}
	return a
}()

// perfReps is how many times a measured section runs. One number off a laptop is an anecdote; the
// report carries mean, standard deviation and range across repetitions so a reader can see whether
// two numbers differ or the machine merely breathed.
const perfReps = 5

// perfFunding is deliberately large. The matching flow actually spends money, and an account that
// runs out starts producing rejections, which would quietly turn a matching measurement back into
// a measurement of the rejection path. The rejected counter would catch it; the funding makes it
// not happen.
const perfFunding = 1_000_000_000_000_000

// perfSetup is the commands that build the world every measurement runs in: the market and the
// funded accounts.
//
// It exists as a list rather than as a sequence of direct Apply calls because the recovery
// measurement has to journal them. Replaying a log that contains only orders into a fresh engine
// reconstructs nothing: there is no market, so every command is refused, and the replay rate that
// comes out is the rate of producing market_not_found. That is exactly what the published
// 2,223,000 commands/s was.
func perfSetup() []engine.Command {
	var cmds []engine.Command
	add := func(body engine.CommandBody) {
		n := len(cmds) + 1
		cmds = append(cmds, engine.Command{
			Tenant: propTenant, ID: engine.CommandID(fmt.Sprintf("setup_%d", n)),
			IssuedAt: int64(n), Body: body,
		})
	}
	// The off value, not a plan: these measurements are of the engine, so a plan's admission caps
	// would only be measuring the plan. The deep book cases below deliberately go past what any
	// plan allows a tenant to hold. (This used to say "the Dedicated case", which meant the same
	// thing until Pro grew a real ceiling, CLO-207.)
	add(engine.SetLimits{Limits: engine.Limits{}})
	add(engine.CreateMarket{
		Market: perfMarket, Symbol: "PERF-MARKET", MarketKd: engine.MarketKindPair,
		Status: engine.MarketStatusOpen, SettlementCurrency: perfQuote, BaseCurrency: perfBase,
		TickSize: 1, LotSize: 1, QtyScale: 0, MinPrice: 1, MaxPrice: 10_000_000,
	})
	for _, a := range append(append([]engine.AccountID{}, perfAccounts...), perfManyAccounts...) {
		add(engine.CreateAccount{Account: a, Reference: string(a)})
		add(engine.Credit{Account: a, Currency: perfQuote, Amount: perfFunding})
		add(engine.Credit{Account: a, Currency: perfBase, Amount: perfFunding})
	}
	return cmds
}

func perfState(t testing.TB) *engine.State {
	t.Helper()
	st := engine.NewState()
	for _, cmd := range perfSetup() {
		if _, err := st.Apply(cmd); err != nil {
			t.Fatalf("%T: %v", cmd.Body, err)
		}
	}
	return st
}

// ------------------------------------------------------------------ flow one: nothing crosses

// perfNoCrossOrder builds order number i of the original workload, kept verbatim because the
// number it produces is real: it is the cost of accepting an order that rests without matching.
//
// It cannot match, and the arithmetic is worth spelling out so nobody has to rediscover it. With
// spread 50, an even i gives an even residue, so sells land at 100,000 and above; an odd i gives an
// odd residue, so buys land at 99,999 and below. Best bid 99,999, best ask 100,000, forever. The
// matching loop is entered and exits immediately on the first price comparison, no order ever
// fills, nothing ever retires.
func perfNoCrossOrder(i int, spread int64) engine.PlaceOrder {
	side := engine.SideBuy
	price := int64(100_000) - int64(i%int(spread))
	if i%2 == 0 {
		side = engine.SideSell
		price = int64(100_000) + int64(i%int(spread))
	}
	return engine.PlaceOrder{
		Order:   engine.OrderID(fmt.Sprintf("ord_%d", i)),
		Account: perfAccounts[i%len(perfAccounts)],
		Market:  perfMarket,
		Side:    side,
		OrderTp: engine.OrderTypeLimit,
		TIF:     engine.TIFGTC,
		Price:   engine.Price(price),
		Qty:     engine.Qty(1 + i%20),
	}
}

// perfNoCrossCommands materialises the no cross flow up front, so that the measured loop contains
// an Apply and nothing else. The old harness built each command inside the timed region, so the
// published throughput included a fmt.Sprintf per command; see the report for what that was worth.
func perfNoCrossCommands(n int, spread int64) []engine.Command {
	cmds := make([]engine.Command, n)
	for i := 0; i < n; i++ {
		cmds[i] = engine.Command{
			Tenant: propTenant, ID: engine.CommandID(fmt.Sprintf("req_%d", i)),
			IssuedAt: int64(i), Body: perfNoCrossOrder(i, spread),
		}
	}
	return cmds
}

// ------------------------------------------------------------------- flow two: orders actually
// cross

// perfFlow is a workload: a set of commands to measure, and optionally a set to apply first
// without timing them.
//
// The seed exists because of something the counters turned up. Left to itself this generator
// settles at about seven resting orders: it cancels and sweeps as fast as it quotes, which is
// realistic in shape and shallow in depth. Measuring matching against a seven order book is better
// than measuring it against a book that cannot match, and still not the same as measuring it
// against a venue. So the deep case seeds a book first, untimed, and the measured commands run on
// top of it.
type perfFlow struct {
	name     string
	matching bool
	seed     []engine.Command
	cmds     []engine.Command
}

// perfFreshState builds the market and applies the seed, untimed.
func perfFreshState(t testing.TB, f perfFlow) *engine.State {
	t.Helper()
	st := perfState(t)
	for i := range f.seed {
		if _, err := st.Apply(f.seed[i]); err != nil && fatalError(err) {
			t.Fatalf("seeding %s: %v", f.name, err)
		}
	}
	return st
}

// perfMatchingCommands materialises a flow that matches, using the same generator the soak and
// differential suites use, so this harness measures the workload the rest of the test suite has
// already agreed is realistic.
//
// It is generated against a live engine because the generator needs to ask whether an order is
// still resting before cancelling it (a generator that cancels random ids mostly cancels nothing,
// which is how a cancel path stops being measured). The engine used during generation is thrown
// away; what comes back is a plain list of commands, and every measured pass replays that same
// list against a fresh state. Same list, same state, so the shape counters below describe exactly
// the workload that was timed.
func perfMatchingCommands(t testing.TB, n int, seed int64, seedBook []engine.Command) []engine.Command {
	t.Helper()
	st := perfFreshState(t, perfFlow{name: "generation", seed: seedBook})
	flow := NewFlow(seed, FlowConfig{
		Market: perfMarket, Accounts: perfManyAccounts,
		Mid: 100_000, MinPrice: 1, MaxPrice: 200_000,
		Resting: func(id engine.OrderID) bool {
			o, ok := st.Order(propTenant, id)
			return ok && !o.Status.Terminal()
		},
	})
	cmds := make([]engine.Command, 0, n)
	for i := 0; i < n; i++ {
		cmd := engine.Command{
			Tenant: propTenant, ID: engine.CommandID(fmt.Sprintf("req_%d", i)),
			IssuedAt: int64(i), Body: flow.Next(),
		}
		cmds = append(cmds, cmd)
		if _, err := st.Apply(cmd); err != nil && fatalError(err) {
			t.Fatalf("generating: %v", err)
		}
	}
	return cmds
}

// perfSeedTwoSidedBook builds a resting book on both sides, away from the touch, so that the
// matching flow runs against depth instead of against its own last quote.
//
// Sizes are deliberately large (a sweep takes 50 to 200 units and these orders hold 200 each), so
// the seeded depth is drawn down slowly over a run rather than cleared in the first thousand
// commands. It starts 25 ticks out, so the ordinary aggressive limit orders, which reach three
// ticks, trade against the flow's own quotes at the touch, and the sweeps, which are market orders,
// are what reaches the seeded depth.
func perfSeedTwoSidedBook(perSide, levels int) []engine.Command {
	cmds := make([]engine.Command, 0, 2*perSide)
	n := 0
	add := func(side engine.Side, price int64) {
		n++
		cmds = append(cmds, engine.Command{
			Tenant: propTenant, ID: engine.CommandID(fmt.Sprintf("seed_%d", n)), IssuedAt: int64(n),
			Body: engine.PlaceOrder{
				Order:   engine.OrderID(fmt.Sprintf("seed_%d", n)),
				Account: perfManyAccounts[n%len(perfManyAccounts)], Market: perfMarket,
				Side: side, OrderTp: engine.OrderTypeLimit, TIF: engine.TIFGTC,
				Price: engine.Price(price), Qty: engine.Qty(200),
			},
		})
	}
	for i := 0; i < perSide; i++ {
		off := int64(25 + i%levels)
		add(engine.SideBuy, 100_000-off)
		add(engine.SideSell, 100_000+off)
	}
	return cmds
}

// ------------------------------------------------------------------------ the shape of the work

// perfShape is what the engine actually did, as opposed to what the harness hoped it would do.
// Every measured section prints one of these next to its timings.
type perfShape struct {
	commands int
	accepted int
	rejected int
	// trades counts public trade events, so one per execution rather than one per side.
	trades int
	// terminal counts distinct orders that reached a terminal state: filled, cancelled, expired.
	terminal int
	cancels  int
	// Cancels split by reason, because they are three different code paths and a flow that is
	// mostly self trade prevention is not the flow anybody meant to measure.
	cancelUser int
	cancelSTP  int
	cancelTIF  int
	seeded     int
	// restingSum and restingSamples give the mean depth of the book over the run, which is what
	// says whether the book reached a steady state or grew without bound.
	restingSum     int64
	restingSamples int
	restingMax     int
	restingEnd     int
	levelsEnd      int
}

func (s perfShape) meanResting() float64 {
	if s.restingSamples == 0 {
		return 0
	}
	return float64(s.restingSum) / float64(s.restingSamples)
}

func (s perfShape) print(indent string) {
	fmt.Printf("%sworkload    %s measured commands (%s seeded first, untimed): %s accepted, %s rejected\n",
		indent, commas(int64(s.commands)), commas(int64(s.seeded)),
		commas(int64(s.accepted)), commas(int64(s.rejected)))
	fmt.Printf("%s            %s trades, %s orders reached a terminal state\n",
		indent, commas(int64(s.trades)), commas(int64(s.terminal)))
	fmt.Printf("%s            %s cancels: %s by user, %s by self trade prevention, %s by time in force\n",
		indent, commas(int64(s.cancels)), commas(int64(s.cancelUser)),
		commas(int64(s.cancelSTP)), commas(int64(s.cancelTIF)))
	fmt.Printf("%sbook        mean %s resting, max %s, %s at the end over %s levels\n",
		indent, commas(int64(s.meanResting())), commas(int64(s.restingMax)),
		commas(int64(s.restingEnd)), commas(int64(s.levelsEnd)))
}

// perfMeasureShape replays a command list against a fresh state, counting what happened. It is a
// separate untimed pass on purpose: counting events costs more than applying them, and folding the
// counters into the measured loop would make the harness measure the harness.
func perfMeasureShape(t testing.TB, f perfFlow) perfShape {
	t.Helper()
	st := perfFreshState(t, f)
	cmds := f.cmds
	sh := perfShape{commands: len(cmds), seeded: len(f.seed)}
	terminal := make(map[engine.OrderID]struct{}, len(cmds)/2)

	sampleEvery := len(cmds) / 200
	if sampleEvery < 1 {
		sampleEvery = 1
	}
	m, _ := st.Market(propTenant, perfMarket)

	for i, cmd := range cmds {
		events, err := st.Apply(cmd)
		if err != nil {
			if fatalError(err) {
				t.Fatalf("apply: %v", err)
			}
			sh.rejected++
		} else {
			sh.accepted++
		}
		for _, ev := range events {
			switch body := ev.Body.(type) {
			case engine.Trade:
				sh.trades++
			case engine.Fill:
				if body.RemainingQty == 0 {
					terminal[body.Order] = struct{}{}
				}
			case engine.OrderCancelled:
				sh.cancels++
				switch body.Reason {
				case engine.CancelByUser:
					sh.cancelUser++
				case engine.CancelBySelfTrade:
					sh.cancelSTP++
				case engine.CancelByTimeInForce:
					sh.cancelTIF++
				}
				terminal[body.Order] = struct{}{}
			case engine.OrderExpired:
				terminal[body.Order] = struct{}{}
			case engine.OrderAccepted:
				if body.Status.Terminal() {
					terminal[body.Order] = struct{}{}
				}
			}
		}
		if i%sampleEvery == 0 {
			n := m.Book().Len()
			sh.restingSum += int64(n)
			sh.restingSamples++
			if n > sh.restingMax {
				sh.restingMax = n
			}
		}
	}
	sh.terminal = len(terminal)
	sh.restingEnd = m.Book().Len()
	sh.levelsEnd = perfLevels(m.Book())
	return sh
}

// perfLevels counts distinct price levels, which is a different question from counting orders and
// turns out to be the one the sorted slice cares about. See the level curve in
// engine/book_bench_test.go.
func perfLevels(b *engine.Book) int {
	seen := map[engine.Price]struct{}{}
	for _, o := range b.Orders() {
		seen[o.Price] = struct{}{}
	}
	return len(seen)
}

// perfRequireMatching is the assertion that would have caught the original defect on the day it was
// written. A flow that is sold as a matching flow and produces no trades is a broken harness, and a
// broken harness that reports a fast number is worse than no harness.
func perfRequireMatching(t *testing.T, name string, sh perfShape) {
	t.Helper()
	if sh.trades == 0 {
		t.Fatalf("%s: zero trades in %s commands. This flow is supposed to match; it is measuring "+
			"insertion into a book that cannot cross", name, commas(int64(sh.commands)))
	}
	if sh.terminal == 0 {
		t.Fatalf("%s: no order reached a terminal state, so the retirement path was never measured", name)
	}
	if sh.rejected > sh.commands/2 {
		t.Fatalf("%s: %s of %s commands were rejected, so this mostly measures the rejection path",
			name, commas(int64(sh.rejected)), commas(int64(sh.commands)))
	}
}

// ------------------------------------------------------------------------------ small statistics

// percentiles sorts durations and picks the ones worth reporting.
func percentiles(d []time.Duration) (p50, p99, p999, max time.Duration) {
	if len(d) == 0 {
		return
	}
	sort.Slice(d, func(i, j int) bool { return d[i] < d[j] })
	at := func(q float64) time.Duration {
		i := int(float64(len(d)) * q)
		if i >= len(d) {
			i = len(d) - 1
		}
		return d[i]
	}
	return at(0.50), at(0.99), at(0.999), d[len(d)-1]
}

// perfSpread reduces a set of repetitions to mean, standard deviation and range. Reporting one
// number off a laptop invites a reader to believe a difference that is inside the noise.
func perfSpread(xs []float64) (mean, sd, min, max float64) {
	if len(xs) == 0 {
		return
	}
	min, max = xs[0], xs[0]
	for _, x := range xs {
		mean += x
		if x < min {
			min = x
		}
		if x > max {
			max = x
		}
	}
	mean /= float64(len(xs))
	for _, x := range xs {
		sd += (x - mean) * (x - mean)
	}
	sd = math.Sqrt(sd / float64(len(xs)))
	return
}

func perfSpreadLine(label string, xs []float64) string {
	mean, sd, min, max := perfSpread(xs)
	pct := 0.0
	if mean != 0 {
		pct = 100 * sd / mean
	}
	return fmt.Sprintf("%s %s +/- %s (%.1f%%), range %s to %s, %d reps",
		label, commas(int64(mean)), commas(int64(sd)), pct,
		commas(int64(min)), commas(int64(max)), len(xs))
}

// ---------------------------------------------------------------------------------- the report

// TestPerfReport prints the table. It is not run by make check: it takes a while and it asserts
// almost nothing, because on this hardware a threshold would be theatre. The one thing it does
// assert is that a flow which claims to match really matches.
func TestPerfReport(t *testing.T) {
	if testing.Short() || os.Getenv("CLOBBER_PERF") == "" {
		t.Skip("set CLOBBER_PERF=1 to measure, or run make perf")
	}

	fmt.Printf("\n=== Clobber performance, %s/%s, %d cores, %s ===\n\n",
		runtime.GOOS, runtime.GOARCH, runtime.NumCPU(), runtime.Version())
	fmt.Printf("Two flows throughout. \"no cross\" is passive insertion into a book that cannot\n")
	fmt.Printf("match; \"matching\" is order flow that crosses, retires orders and cancels live\n")
	fmt.Printf("ones. The workload line under each result says which is which, in counters.\n\n")

	// The whole report takes about twenty minutes, most of it waiting on fsync, so a single
	// section can be re-run on its own: CLOBBER_PERF_ONLY=engine,recovery.
	only := map[string]bool{}
	for _, s := range strings.Split(os.Getenv("CLOBBER_PERF_ONLY"), ",") {
		if s = strings.TrimSpace(s); s != "" {
			only[s] = true
		}
	}
	want := func(name string) bool { return len(only) == 0 || only[name] }

	if want("engine") {
		perfEngineOnly(t)
	}
	if want("harness") {
		perfGeneratorOverhead(t)
	}
	if want("journal") {
		perfWithJournal(t)
	}
	if want("depth") {
		perfBookDepth(t)
	}
	if want("memory") {
		perfMemoryPerRestingOrder(t)
		perfOneBigRestingBook(t)
	}
	if want("recovery") {
		perfSnapshotAndReplay(t)
	}
}

// perfApply replays a command list against a fresh state and returns the wall clock. Nothing else
// is inside the loop: no command construction, no clock read per command, no counters.
func perfApply(t testing.TB, f perfFlow) time.Duration {
	st := perfFreshState(t, f)
	cmds := f.cmds
	start := time.Now()
	for i := range cmds {
		if _, err := st.Apply(cmds[i]); err != nil && fatalError(err) {
			t.Fatalf("apply: %v", err)
		}
	}
	elapsed := time.Since(start)
	runtime.KeepAlive(st)
	return elapsed
}

// perfApplyTimed is the same replay with a clock read around every command, which is the only way
// to get a tail but costs about a hundred nanoseconds a command on this machine. The throughput
// figure comes from perfApply, the percentiles come from here, and the difference between the two
// is stated rather than hidden.
func perfApplyTimed(t testing.TB, f perfFlow) []time.Duration {
	st := perfFreshState(t, f)
	cmds := f.cmds
	lat := make([]time.Duration, 0, len(cmds))
	for i := range cmds {
		at := time.Now()
		_, err := st.Apply(cmds[i])
		lat = append(lat, time.Since(at))
		if err != nil && fatalError(err) {
			t.Fatalf("apply: %v", err)
		}
	}
	runtime.KeepAlive(st)
	return lat
}

// perfEngineOnly is the ceiling: the state machine with nothing else in the way, on both flows.
func perfEngineOnly(t *testing.T) {
	const orders = 200_000
	deepSeed := perfSeedTwoSidedBook(10_000, 1_000)

	for _, flow := range []perfFlow{
		{
			name: "no cross (insertion only, nothing can match)",
			cmds: perfNoCrossCommands(orders, 50),
		},
		{
			name: "matching, the generator's own steady state (a shallow book)", matching: true,
			cmds: perfMatchingCommands(t, orders, 20260802, nil),
		},
		{
			name: "matching against a seeded deep book", matching: true,
			seed: deepSeed,
			cmds: perfMatchingCommands(t, orders, 20260802, deepSeed),
		},
	} {
		sh := perfMeasureShape(t, flow)
		if flow.matching {
			perfRequireMatching(t, flow.name, sh)
		}

		var tput []float64
		for r := 0; r < perfReps; r++ {
			elapsed := perfApply(t, flow)
			tput = append(tput, float64(len(flow.cmds))/elapsed.Seconds())
		}
		lat := perfApplyTimed(t, flow)
		p50, p99, p999, max := percentiles(lat)

		fmt.Printf("engine only, no journal: %s\n", flow.name)
		fmt.Printf("  %s\n", perfSpreadLine("throughput ", tput))
		fmt.Printf("  latency     p50 %v, p99 %v, p999 %v, max %v (clock read per command included)\n",
			p50, p99, p999, max)
		sh.print("  ")
		fmt.Println()
	}
}

// perfGeneratorOverhead exists because the published 856,000 orders/s was measured with the command
// construction inside the timed loop, and command construction was a fmt.Sprintf. This prints the
// same measurement both ways so the size of that mistake is on the record rather than in an
// argument.
func perfGeneratorOverhead(t *testing.T) {
	const orders = 200_000
	flow := perfFlow{name: "no cross", cmds: perfNoCrossCommands(orders, 50)}

	var pre, inline []float64
	for r := 0; r < perfReps; r++ {
		pre = append(pre, float64(orders)/perfApply(t, flow).Seconds())

		st := perfState(t)
		start := time.Now()
		for i := 0; i < orders; i++ {
			cmd := engine.Command{
				Tenant: propTenant, ID: engine.CommandID("req"), IssuedAt: int64(i),
				Body: perfNoCrossOrder(i, 50),
			}
			if _, err := st.Apply(cmd); err != nil && fatalError(err) {
				t.Fatalf("apply: %v", err)
			}
		}
		inline = append(inline, float64(orders)/time.Since(start).Seconds())
		runtime.KeepAlive(st)
	}

	fmt.Printf("what the harness itself costs, no cross flow\n")
	fmt.Printf("  %s\n", perfSpreadLine("engine alone, commands built in advance ", pre))
	fmt.Printf("  %s\n", perfSpreadLine("with command construction in the loop   ", inline))
	meanPre, _, _, _ := perfSpread(pre)
	meanIn, _, _, _ := perfSpread(inline)
	fmt.Printf("  the old harness measured the second one and published it as engine throughput:\n")
	fmt.Printf("  %.0f%% of the reported cost per command was the generator, not the engine\n\n",
		100*(1/meanIn-1/meanPre)/(1/meanIn))
}

// perfWithJournal is the number a cell actually delivers, because nothing is acknowledged before
// it is durable.
func perfWithJournal(t *testing.T) {
	const orders = 20_000

	for _, flow := range []struct {
		name string
		cmds []engine.Command
	}{
		{"no cross", perfNoCrossCommands(orders, 50)},
		{"matching", perfMatchingCommands(t, orders, 20260803, nil)},
	} {
		st := perfState(t)
		j, err := journal.Open(t.TempDir())
		if err != nil {
			t.Fatalf("journal: %v", err)
		}

		latency := make([]time.Duration, 0, orders)
		start := time.Now()
		for i := range flow.cmds {
			at := time.Now()
			if _, err := j.Append(flow.cmds[i]); err != nil {
				t.Fatalf("append: %v", err)
			}
			if _, err := st.Apply(flow.cmds[i]); err != nil && fatalError(err) {
				t.Fatalf("apply: %v", err)
			}
			latency = append(latency, time.Since(at))
		}
		elapsed := time.Since(start)
		j.Close()

		p50, p99, p999, max := percentiles(latency)
		fmt.Printf("with the journal, one writer, every command fsynced: %s flow\n", flow.name)
		fmt.Printf("  throughput  %s commands/s\n", commas(int64(float64(orders)/elapsed.Seconds())))
		fmt.Printf("  latency     p50 %v, p99 %v, p999 %v, max %v\n", p50, p99, p999, max)
		fmt.Println()
	}

	// And with many writers in flight, which is what group commit is for and what a gateway
	// under load actually looks like. The journal does not know what a command means, so the flow
	// makes no difference here; this runs on the no cross generator and says so.
	for _, writers := range []int{8, 64} {
		perfConcurrentJournal(t, writers)
	}
}

func perfConcurrentJournal(t *testing.T, writers int) {
	const perWriter = 500
	j, err := journal.Open(t.TempDir())
	if err != nil {
		t.Fatalf("journal: %v", err)
	}
	defer j.Close()

	results := make(chan []time.Duration, writers)
	start := time.Now()
	for w := 0; w < writers; w++ {
		go func(w int) {
			latency := make([]time.Duration, 0, perWriter)
			for i := 0; i < perWriter; i++ {
				cmd := engine.Command{
					Tenant: propTenant, ID: engine.CommandID("req"), IssuedAt: int64(i),
					Body: perfNoCrossOrder(w*perWriter+i, 50),
				}
				at := time.Now()
				if _, err := j.Append(cmd); err != nil {
					t.Errorf("append: %v", err)
					break
				}
				latency = append(latency, time.Since(at))
			}
			results <- latency
		}(w)
	}
	var all []time.Duration
	for w := 0; w < writers; w++ {
		all = append(all, <-results...)
	}
	elapsed := time.Since(start)

	p50, p99, p999, _ := percentiles(all)
	fmt.Printf("journal alone, %d writers in flight (the journal cannot tell the flows apart)\n", writers)
	fmt.Printf("  throughput  %s commands/s\n", commas(int64(float64(len(all))/elapsed.Seconds())))
	fmt.Printf("  latency     p50 %v, p99 %v, p999 %v\n\n", p50, p99, p999)
}

// perfBookDepth answers whether a deep book costs anything, which decides whether per plan limits
// on open orders are about memory or about speed. Both flows, because they answer different
// questions: the passive one is what it costs to add to a big book, the aggressive one is what it
// costs to match into one.
func perfBookDepth(t *testing.T) {
	depths := []int{10, 100, 1_000, 10_000, 100_000}

	fmt.Printf("placing a PASSIVE order against a book of N resting orders (no cross: it rests)\n")
	fmt.Printf("  (each placed order is cancelled again, untimed, so the book really does stay at N.\n")
	fmt.Printf("   The old version of this measurement placed 20,000 orders and never removed any,\n")
	fmt.Printf("   so its \"10 resting\" case finished with 20,010 resting and every row of the curve\n")
	fmt.Printf("   was dominated by the same 20,000 additions. That is part of why it looked flat.)\n")
	for _, depth := range depths {
		st, levels := perfSeedBids(t, depth)
		m, _ := st.Market(propTenant, perfMarket)
		const sample = 20_000
		latency := make([]time.Duration, 0, sample)
		for i := 0; i < sample; i++ {
			body := perfNoCrossOrder(depth+i, 5_000)
			body.Order = engine.OrderID(fmt.Sprintf("probe_%d_%d", depth, i))
			body.Account = perfManyAccounts[0]
			body.Side = engine.SideBuy
			body.Price = engine.Price(50_000 - int64(i%5_000))
			cmd := engine.Command{Tenant: propTenant, ID: "req", IssuedAt: int64(i), Body: body}
			at := time.Now()
			if _, err := st.Apply(cmd); err != nil && fatalError(err) {
				t.Fatalf("apply: %v", err)
			}
			latency = append(latency, time.Since(at))

			// Untimed, so the next placement sees the same book.
			if _, err := st.Apply(engine.Command{
				Tenant: propTenant, ID: "undo", IssuedAt: int64(i),
				Body: engine.CancelOrder{Order: body.Order, Account: body.Account},
			}); err != nil && fatalError(err) {
				t.Fatalf("undo: %v", err)
			}
		}
		if got := m.Book().Len(); got != depth {
			t.Fatalf("book depth drifted from %d to %d during the measurement", depth, got)
		}
		p50, p99, _, _ := percentiles(latency)
		fmt.Printf("  %7s resting over %5s levels   p50 %-10v p99 %v\n",
			commas(int64(depth)), commas(int64(levels)), p50, p99)
	}
	fmt.Println()

	fmt.Printf("placing an AGGRESSIVE order that MATCHES against a book of N resting orders\n")
	fmt.Printf("  (each measured command fills exactly one resting order; the book is replenished\n")
	fmt.Printf("   between measurements, untimed, so depth stays constant)\n")
	for _, depth := range depths {
		st, levels := perfSeedBids(t, depth)
		m, _ := st.Market(propTenant, perfMarket)

		const sample = 20_000
		latency := make([]time.Duration, 0, sample)
		trades, id := 0, 0
		for i := 0; i < sample; i++ {
			best, ok := m.Book().BestPrice(engine.SideBuy)
			if !ok {
				t.Fatalf("the seeded book emptied at depth %d after %d samples", depth, i)
			}
			id++
			// The taker is an account that never rests anything here, so self trade prevention
			// can never fire and turn a measured match into a measured cancellation.
			take := engine.PlaceOrder{
				Order:   engine.OrderID(fmt.Sprintf("take_%d_%d", depth, id)),
				Account: perfManyAccounts[0], Market: perfMarket,
				Side: engine.SideSell, OrderTp: engine.OrderTypeLimit, TIF: engine.TIFIOC,
				Price: best, Qty: engine.Qty(perfSeedQty),
			}
			cmd := engine.Command{Tenant: propTenant, ID: "req", IssuedAt: int64(i), Body: take}
			at := time.Now()
			events, err := st.Apply(cmd)
			latency = append(latency, time.Since(at))
			if err != nil && fatalError(err) {
				t.Fatalf("apply: %v", err)
			}
			for _, ev := range events {
				if _, isTrade := ev.Body.(engine.Trade); isTrade {
					trades++
				}
			}

			// Replenish, untimed, so the next measurement sees the same depth.
			id++
			refill := engine.PlaceOrder{
				Order:   engine.OrderID(fmt.Sprintf("fill_%d_%d", depth, id)),
				Account: perfAccounts[id%len(perfAccounts)], Market: perfMarket,
				Side: engine.SideBuy, OrderTp: engine.OrderTypeLimit, TIF: engine.TIFGTC,
				Price: best, Qty: engine.Qty(perfSeedQty),
			}
			if _, err := st.Apply(engine.Command{
				Tenant: propTenant, ID: "seed", IssuedAt: int64(i), Body: refill,
			}); err != nil && fatalError(err) {
				t.Fatalf("replenish: %v", err)
			}
		}
		if trades == 0 {
			t.Fatalf("book depth %d: the aggressive case produced no trades", depth)
		}
		p50, p99, _, _ := percentiles(latency)
		fmt.Printf("  %7s resting over %5s levels   p50 %-10v p99 %-10v %s trades, %s resting at the end\n",
			commas(int64(depth)), commas(int64(levels)), p50, p99,
			commas(int64(trades)), commas(int64(m.Book().Len())))
	}
	fmt.Println()
}

// perfSeedQty is the size of every seeded resting order, and of the takers that eat them, so that
// one taker retires exactly one maker and the book depth does not drift during a measurement.
const perfSeedQty = 10

// perfSeedBids fills the bid side with n resting orders spread over as many levels as n allows, up
// to 5,000, and reports how many distinct levels that was. Level count is reported because it is a
// different quantity from order count and the sorted slice charges for it; see the level curve in
// engine/book_bench_test.go.
func perfSeedBids(t *testing.T, n int) (*engine.State, int) {
	t.Helper()
	st := perfState(t)
	for i := 0; i < n; i++ {
		body := engine.PlaceOrder{
			Order:   engine.OrderID(fmt.Sprintf("seed_%d", i)),
			Account: perfAccounts[i%len(perfAccounts)], Market: perfMarket,
			Side: engine.SideBuy, OrderTp: engine.OrderTypeLimit, TIF: engine.TIFGTC,
			Price: engine.Price(50_000 - int64(i%5_000)), Qty: engine.Qty(perfSeedQty),
		}
		if _, err := st.Apply(engine.Command{
			Tenant: propTenant, ID: "seed", IssuedAt: int64(i), Body: body,
		}); err != nil && fatalError(err) {
			t.Fatalf("seeding: %v", err)
		}
	}
	m, _ := st.Market(propTenant, perfMarket)
	return st, perfLevels(m.Book())
}

// perfMemoryPerRestingOrder is the number the per plan caps rest on: open orders are book memory,
// so a shared cell's economics are a function of this.
//
// This one DELIBERATELY does not match, and the reason is not laziness. The quantity being measured
// is the resident cost of an order that is resting, so every order has to still be resting when the
// heap is read. A matching flow retires most of what it places, and the heap would then be
// measuring the retention window instead. The matching flow's memory behaviour is a different
// measurement and it already exists: TestSoak reports the steady state heap under exactly that
// flow, which is the honest place for it.
func perfMemoryPerRestingOrder(t *testing.T) {
	const orders = 100_000
	st := perfState(t)

	runtime.GC()
	var before runtime.MemStats
	runtime.ReadMemStats(&before)

	rejected := 0
	for i := 0; i < orders; i++ {
		body := perfNoCrossOrder(i, 5_000)
		body.Side = engine.SideBuy
		body.Price = engine.Price(50_000 - int64(i%5_000))
		_, err := st.Apply(engine.Command{
			Tenant: propTenant, ID: "req", IssuedAt: int64(i), Body: body,
		})
		if err != nil {
			if fatalError(err) {
				t.Fatalf("apply: %v", err)
			}
			rejected++
		}
	}

	runtime.GC()
	var after runtime.MemStats
	runtime.ReadMemStats(&after)
	// Keep the state alive across the measurement, or the collector is free to take the very
	// thing being measured before it is read.
	m, _ := st.Market(propTenant, perfMarket)
	resting := m.Book().Len()
	levels := perfLevels(m.Book())
	runtime.KeepAlive(st)

	fmt.Printf("memory per RESTING order (no cross by construction: see the comment)\n")
	if rejected > 0 {
		fmt.Printf("  %s of %s orders were rejected, so this measures fewer than it placed\n",
			commas(int64(rejected)), commas(orders))
	}
	// Heap can end up lower than it started once the collector has swept what the setup left
	// behind, and an unsigned subtraction turns that into a meaningless enormous number. Say so
	// instead of printing it.
	grew := int64(after.HeapAlloc) - int64(before.HeapAlloc)
	if grew <= 0 || resting == 0 {
		fmt.Printf("  heap moved by %d bytes for %s resting orders: too noisy to divide\n\n",
			grew, commas(int64(resting)))
		return
	}
	perOrder := grew / int64(resting)
	fmt.Printf("  resting orders      %s over %s levels\n", commas(int64(resting)), commas(int64(levels)))
	fmt.Printf("  per resting order   %d bytes\n", perOrder)
	fmt.Printf("  1M open orders      %s MiB\n", commas(perOrder*1_000_000/(1<<20)))
	fmt.Println()
}

// perfOneBigRestingBook answers the sizing question directly: how much machine does a single market
// with a very deep book need? It matters because the alternative answer, sharding one tenant's
// markets across cells, is a large piece of engineering that these numbers may make unnecessary.
//
// Same deliberate choice as perfMemoryPerRestingOrder, for the same reason: the question is what a
// resting order costs while it rests, so nothing here is allowed to match. It is named for what it
// is, a resting book, not for a workload.
func perfOneBigRestingBook(t *testing.T) {
	const orders = 2_000_000
	st := perfState(t)

	runtime.GC()
	var before runtime.MemStats
	runtime.ReadMemStats(&before)

	for i := 0; i < orders; i++ {
		body := perfNoCrossOrder(i, 5_000)
		body.Side = engine.SideBuy
		// Priced well away from the touch so every one of them rests.
		body.Price = engine.Price(10_000 - int64(i%5_000))
		if _, err := st.Apply(engine.Command{
			Tenant: propTenant, ID: "req", IssuedAt: int64(i), Body: body,
		}); err != nil && fatalError(err) {
			t.Fatalf("apply: %v", err)
		}
	}

	runtime.GC()
	var after runtime.MemStats
	runtime.ReadMemStats(&after)
	m, _ := st.Market(propTenant, perfMarket)
	resting := m.Book().Len()
	levels := perfLevels(m.Book())
	runtime.KeepAlive(st)
	if resting == 0 {
		t.Fatal("nothing rested, so this measured nothing")
	}

	heapMiB := float64(after.HeapAlloc-before.HeapAlloc) / (1 << 20)
	perOrder := heapMiB * (1 << 20) / float64(resting)
	fmt.Printf("one market with a deep RESTING book (no cross by construction)\n")
	fmt.Printf("  resting orders      %s over %s levels\n", commas(int64(resting)), commas(int64(levels)))
	fmt.Printf("  heap                %.0f MiB (%.0f bytes per resting order)\n", heapMiB, perOrder)
	// Live heap is not what the machine pays. At a million resting orders the process is resident
	// at about 410 bytes per order at default GOGC against 245 of live heap, measured by the
	// oracleperf campaign, so this ladder is optimistic by roughly 1.6x. It is printed from live
	// heap anyway, because that is what this harness can measure without an RSS reading, and the
	// factor is stated rather than left for a reader to discover after buying a machine.
	for _, gib := range []int{2, 8, 16, 64, 190} {
		fmt.Printf("  %3d GiB holds       %s resting orders (live heap; expect about %s once\n",
			gib, commas(int64(float64(gib)*(1<<30)/perOrder)),
			commas(int64(float64(gib)*(1<<30)/perOrder/1.6)))
		fmt.Printf("                      resident memory at default GOGC is what is paid for)\n")
	}
	fmt.Println()
}

// perfSnapshotAndReplay measures recovery, which is the contractual RTO of two minutes for the
// Pro plan expressed as engineering rather than as a promise.
//
// It runs on both flows because they produce genuinely different states from the same number of
// commands: the no cross log leaves 100,000 orders resting, the matching log leaves a book at its
// steady depth plus whatever the retention window is holding. A snapshot number quoted without
// saying which of those it is, is not a number.
//
// The setup commands go into the log too, and the replayed state is checked against the original by
// ledger hash. Both of those are corrections. The old version journaled only the orders and built
// the market by calling Apply directly, so replay ran a log of orders into an engine with no market
// in it: every command was refused with market_not_found and the published 2,223,000 commands/s was
// the rate at which this engine can decode a command and reject it. The hash check is what makes
// that impossible to publish again, because a replay that reconstructs nothing cannot match.
func perfSnapshotAndReplay(t *testing.T) {
	const orders = 100_000

	for _, flow := range []struct {
		name string
		cmds []engine.Command
	}{
		{"no cross", perfNoCrossRestingCommands(orders)},
		{"matching", perfMatchingCommands(t, orders, 20260804, nil)},
	} {
		dir := t.TempDir()
		st := perfState(t)
		j, err := journal.Open(dir)
		if err != nil {
			t.Fatalf("journal: %v", err)
		}
		setup := perfSetup()
		for i := range setup {
			if _, err := j.Append(setup[i]); err != nil {
				t.Fatalf("append setup: %v", err)
			}
		}
		for i := range flow.cmds {
			if _, err := j.Append(flow.cmds[i]); err != nil {
				t.Fatalf("append: %v", err)
			}
			if _, err := st.Apply(flow.cmds[i]); err != nil && fatalError(err) {
				t.Fatalf("apply: %v", err)
			}
		}
		lastSeq := j.LastSeq()
		j.Close()
		m, _ := st.Market(propTenant, perfMarket)
		resting := m.Book().Len()
		retained := st.OrderCount(propTenant)

		var writes, reads, replays []float64
		var size int
		for r := 0; r < 3; r++ {
			var buf bytes.Buffer
			start := time.Now()
			if err := st.Snapshot(&buf, lastSeq); err != nil {
				t.Fatalf("snapshot: %v", err)
			}
			writes = append(writes, float64(time.Since(start).Microseconds()))
			size = buf.Len()

			start = time.Now()
			restored, _, err := engine.RestoreState(bytes.NewReader(buf.Bytes()))
			if err != nil {
				t.Fatalf("restore: %v", err)
			}
			reads = append(reads, float64(time.Since(start).Microseconds()))
			if restored.Ledger().Hash() != st.Ledger().Hash() {
				t.Fatal("the restored state does not match")
			}
		}

		var replayed, refused int
		for r := 0; r < 3; r++ {
			j2, err := journal.Open(dir)
			if err != nil {
				t.Fatalf("reopen: %v", err)
			}
			fresh := engine.NewState()
			replayed, refused = 0, 0
			start := time.Now()
			if err := j2.Replay(0, func(cmd engine.Command) error {
				replayed++
				if _, err := fresh.Apply(cmd); err != nil {
					if fatalError(err) {
						return err
					}
					refused++
				}
				return nil
			}); err != nil {
				t.Fatalf("replay: %v", err)
			}
			replays = append(replays, float64(replayed)/time.Since(start).Seconds())
			j2.Close()
			// The check that makes the number mean something: the replayed engine has to be the
			// engine that was recorded. Without it a replay that refuses every command looks like
			// a very fast replay.
			if fresh.Ledger().Hash() != st.Ledger().Hash() {
				t.Fatalf("%s: replaying the log did not reproduce the state (%d of %d commands "+
					"were refused)", flow.name, refused, replayed)
			}
			runtime.KeepAlive(fresh)
		}

		wMean, _, _, _ := perfSpread(writes)
		rMean, _, _, _ := perfSpread(reads)
		fmt.Printf("recovery after %s commands of the %s flow\n", commas(orders), flow.name)
		fmt.Printf("  state               %s resting, %s orders retained in total\n",
			commas(int64(resting)), commas(int64(retained)))
		fmt.Printf("  snapshot size       %s KiB\n", commas(int64(size/1024)))
		fmt.Printf("  snapshot write      %v\n", time.Duration(wMean)*time.Microsecond)
		fmt.Printf("  snapshot restore    %v\n", time.Duration(rMean)*time.Microsecond)
		fmt.Printf("  %s\n", perfSpreadLine("replay              ", replays))
		fmt.Printf("                      (%s commands per replay, %s refused, state verified by "+
			"ledger hash)\n\n", commas(int64(replayed)), commas(int64(refused)))
	}
}

// perfNoCrossRestingCommands is the deep one sided fill used by the memory and recovery cases: all
// buys, priced away from the touch, so every single one rests. Kept separate from
// perfNoCrossCommands, which at least puts orders on both sides.
func perfNoCrossRestingCommands(n int) []engine.Command {
	cmds := make([]engine.Command, n)
	for i := 0; i < n; i++ {
		body := perfNoCrossOrder(i, 5_000)
		body.Side = engine.SideBuy
		body.Price = engine.Price(50_000 - int64(i%5_000))
		cmds[i] = engine.Command{
			Tenant: propTenant, ID: engine.CommandID(fmt.Sprintf("req_%d", i)),
			IssuedAt: int64(i), Body: body,
		}
	}
	return cmds
}

// commas makes a long number readable, since these are meant to be read by a person.
func commas(n int64) string {
	s := fmt.Sprint(n)
	if len(s) <= 3 {
		return s
	}
	var out []byte
	for i, c := range []byte(s) {
		if i > 0 && (len(s)-i)%3 == 0 {
			out = append(out, ',')
		}
		out = append(out, c)
	}
	return string(out)
}

// BenchmarkApplyOrderNoCross is the allocation figure for the insertion path. Allocations per
// command are what turn into garbage collection pauses, and pauses are what a p99 is made of.
//
// It builds its command inside the loop, exactly as the old harness did, so it is measuring the
// engine plus one fmt.Sprintf. BenchmarkApplyOrderNoCrossPrebuilt is the same thing without the
// generator, and the difference between them is the correction that had to be applied to the
// published per command cost.
func BenchmarkApplyOrderNoCross(b *testing.B) {
	st := perfState(b)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_, _ = st.Apply(engine.Command{
			Tenant: propTenant, ID: "req", IssuedAt: int64(i), Body: perfNoCrossOrder(i, 50),
		})
	}
}

// BenchmarkApplyOrderNoCrossPrebuilt measures the engine alone on the insertion path.
func BenchmarkApplyOrderNoCrossPrebuilt(b *testing.B) {
	st := perfState(b)
	cmds := perfNoCrossCommands(b.N, 50)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_, _ = st.Apply(cmds[i])
	}
}

// BenchmarkApplyOrderMatching is the same measurement on flow that actually crosses, which is the
// one the published per command cost should have been all along. It is more expensive than the
// insertion path and the gap is the point.
func BenchmarkApplyOrderMatching(b *testing.B) {
	cmds := perfMatchingCommands(b, b.N, 20260805, nil)
	st := perfState(b)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_, _ = st.Apply(cmds[i])
	}
}
