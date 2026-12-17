package main

import (
	"flag"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"runtime/pprof"
	"sort"
	"strings"
	"syscall"
	"time"
	"unsafe"

	"github.com/clobberhq/clobber/engine"
	"github.com/clobberhq/clobber/errors"
	"github.com/clobberhq/clobber/journal"
)

// The Clobber half of the comparison against exchange-core.
//
// It does two jobs. `gen` writes the workload files, which both harnesses then read, so neither
// engine can be measured on a flow the other did not see. `bench` runs our engine over those files
// and prints the numbers; difftest/oracle/src/main/java/clobber/OracleBench.java does the same for
// exchange-core, in process, driven through its own API. The JSON adapter used by the correctness
// harness is deliberately not in the measured path: measuring exchange-core through a subprocess
// pipe would measure the pipe.
//
// Every measured section is repeated, and the report carries the dispersion across repetitions
// rather than a single best number.

const (
	tenant = engine.TenantID("env_perf")
	market = engine.MarketID("mkt_perf")
	quote  = engine.CurrencyCode("USDC")
	base   = engine.CurrencyCode("BTC")
)

func main() {
	if len(os.Args) < 2 {
		fmt.Fprintln(os.Stderr, "usage: oracleperf gen|bench [flags]")
		os.Exit(2)
	}
	switch os.Args[1] {
	case "gen":
		gen(os.Args[2:])
	case "bench":
		bench(os.Args[2:])
	default:
		fmt.Fprintf(os.Stderr, "unknown command %q\n", os.Args[1])
		os.Exit(2)
	}
}

func gen(args []string) {
	fs := flag.NewFlagSet("gen", flag.ExitOnError)
	dir := fs.String("dir", "", "directory to write the workload files into")
	n := fs.Int("n", 200_000, "commands in the main workload")
	seed := fs.Int64("seed", 20260802, "generator seed")
	accounts := fs.Int("accounts", 32, "accounts, split evenly between buyers and sellers")
	sample := fs.Int("sample", 20_000, "measured commands in each book depth case")
	bigMem := fs.Int("mem", 1_000_000, "resting orders in the large memory case")
	fs.Parse(args)
	if *dir == "" {
		fatal("gen: -dir is required")
	}
	if err := os.MkdirAll(*dir, 0o755); err != nil {
		fatal("gen: %v", err)
	}
	half := *accounts / 2

	w := GenMarket("market", *seed, *n, half, half)
	must(w.Write(filepath.Join(*dir, "market.flow")))
	fmt.Printf("market.flow      %d measured commands, %d accounts\n", len(w.Measured), *accounts)

	// The same generator, but with a real engine running alongside so that a cancel is only
	// emitted for an order that is really still on the book. The engine used to answer that
	// question does not appear in the output: the output is a plain list of commands, and both
	// harnesses replay the same list. Compare the two files to see the difference it makes.
	aw := genAware("market_aware", *seed, *n, half, half)
	must(aw.Write(filepath.Join(*dir, "market_aware.flow")))
	fmt.Printf("market_aware.flow %d measured commands, cancels checked against a live book\n",
		len(aw.Measured))

	l := GenLegacy("legacy", *n, 4)
	must(l.Write(filepath.Join(*dir, "legacy.flow")))
	fmt.Printf("legacy.flow      %d measured commands, 4 accounts, nothing crosses\n", len(l.Measured))

	for _, depth := range []int{10, 100, 1_000, 10_000, 100_000} {
		d := GenDepth(fmt.Sprintf("depth%d", depth), *seed+int64(depth), depth, *sample, half, half)
		name := fmt.Sprintf("depth_%d.flow", depth)
		must(d.Write(filepath.Join(*dir, name)))
		fmt.Printf("%-16s %d resting then %d measured\n", name, depth, *sample)
	}

	for _, n := range []int{100_000, *bigMem} {
		m := GenDepth(fmt.Sprintf("mem%d", n), *seed, n, 0, half, half)
		name := fmt.Sprintf("mem_%d.flow", n)
		must(m.Write(filepath.Join(*dir, name)))
		fmt.Printf("%-16s %d resting orders, nothing measured\n", name, n)
	}
}

func bench(args []string) {
	fs := flag.NewFlagSet("bench", flag.ExitOnError)
	dir := fs.String("dir", "", "directory holding the workload files")
	reps := fs.Int("reps", 10, "measured repetitions")
	warmup := fs.Int("warmup", 3, "unmeasured repetitions before each measurement")
	rate := fs.Int("rate", 100_000, "offered rate for the open loop latency run, commands/s")
	bookOut := fs.String("book-out", "", "write the final book of the main workload here")
	only := fs.String("only", "", "run only the named sections, comma separated")
	cpuprofile := fs.String("cpuprofile", "", "write a CPU profile here")
	fs.Parse(args)
	if *cpuprofile != "" {
		f, err := os.Create(*cpuprofile)
		if err != nil {
			fatal("profile: %v", err)
		}
		if err := pprof.StartCPUProfile(f); err != nil {
			fatal("profile: %v", err)
		}
		defer pprof.StopCPUProfile()
	}
	if *dir == "" {
		fatal("bench: -dir is required")
	}
	want := func(name string) bool {
		if *only == "" {
			return true
		}
		for _, s := range strings.Split(*only, ",") {
			if s == name {
				return true
			}
		}
		return false
	}

	fmt.Printf("engine=clobber go=%s os=%s arch=%s cpus=%d\n",
		runtime.Version(), runtime.GOOS, runtime.GOARCH, runtime.NumCPU())
	fmt.Printf("config=single threaded synchronous state machine, 1 thread, no journal unless stated\n")

	if want("market") {
		marketSection(*dir, "market.flow", *reps, *warmup, *rate, *bookOut)
	}
	if want("legacy") {
		marketSection(*dir, "legacy.flow", *reps, *warmup, *rate, "")
	}
	if want("aware") {
		marketSection(*dir, "market_aware.flow", *reps, *warmup, *rate, *bookOut)
	}
	if want("length") {
		lengthSection(*dir)
	}
	if want("cpu") {
		cpuSection(*dir, *reps, *warmup)
	}
	if want("tput") {
		tputSection(*dir, *reps, *warmup)
	}
	if want("depth") {
		depthSection(*dir, *reps, *warmup)
	}
	if want("mem") {
		memSection(*dir)
	}
	if want("replay") {
		replaySection(*dir)
	}
}

// genAware generates the flow with an engine following along, so that the cancels in it are
// cancels of orders that are actually resting. The engine is a device for asking a question during
// generation, nothing more: the file it produces is the same kind of file as every other one here.
func genAware(name string, seed int64, n, buyers, sellers int) *Workload {
	shape := &Workload{
		Buyers: buyers, Sellers: sellers, Funding: 1_000_000_000_000_000,
		MinPrice: 1, MaxPrice: 1_000_000, Mid: 100_000,
	}
	st := world(shape)
	var seq int64
	var s stats
	emit := func(c Cmd) { applyOne(st, &seq, body(c), &s) }
	resting := func(id int64) bool {
		o, ok := st.Order(tenant, orderID(id))
		return ok && !o.Status.Terminal()
	}
	w := GenMarketWith(name, seed, n, buyers, sellers, emit, resting)
	fmt.Printf("  (while generating: %s accepted, %s rejected, %s trades)\n",
		commas(int64(s.accepted)), commas(int64(s.rejected)), commas(int64(s.trades)))
	return w
}

// ---------------------------------------------------------------- the engine under measurement

// world builds the market and the funded accounts a workload needs. Limits are off entirely, not
// a plan's: admission caps would otherwise be measuring the plan rather than the engine, and
// exchange-core has no equivalent of them.
func world(w *Workload) *engine.State {
	st := engine.NewState()
	n := 0
	must := func(body engine.CommandBody) {
		n++
		if _, err := st.Apply(engine.Command{
			Tenant: tenant, ID: engine.CommandID(fmt.Sprintf("setup_%d", n)),
			IssuedAt: int64(n), Body: body,
		}); err != nil {
			fatal("setup %T: %v", body, err)
		}
	}
	// Limits{} is the OFF value, not a plan: this harness drives millions of orders through one
	// tenant and must never be refused by a cap. It used to say LimitsDedicated, which meant the
	// same thing until Pro grew a real ceiling (CLO-207).
	must(engine.SetLimits{Limits: engine.Limits{}})
	must(engine.CreateMarket{
		Market: market, Symbol: "PERF-PAIR", MarketKd: engine.MarketKindPair,
		Status: engine.MarketStatusOpen, SettlementCurrency: quote, BaseCurrency: base,
		TickSize: 1, LotSize: 1, QtyScale: 0,
		MinPrice: engine.Price(w.MinPrice), MaxPrice: engine.Price(w.MaxPrice),
		MakerFeeBps: 0, TakerFeeBps: 0,
	})
	for _, u := range w.UIDs() {
		a := acct(u)
		must(engine.CreateAccount{Account: a, Reference: string(a)})
		must(engine.Credit{Account: a, Currency: quote, Amount: engine.Amount(w.Funding)})
		must(engine.Credit{Account: a, Currency: base, Amount: engine.Amount(w.Funding)})
	}
	return st
}

func acct(uid int32) engine.AccountID { return engine.AccountID(fmt.Sprintf("acc_%d", uid)) }

func orderID(id int64) engine.OrderID { return engine.OrderID(fmt.Sprintf("ord_%d", id)) }

// body turns a workload command into an engine command body. Done once, ahead of every measured
// section, so string building is never inside the measured loop.
func body(c Cmd) engine.CommandBody {
	if c.Op == opCancel {
		return engine.CancelOrder{Order: orderID(c.ID), Account: acct(c.UID)}
	}
	side := engine.SideBuy
	if c.Side == 'S' {
		side = engine.SideSell
	}
	tif := engine.TIFGTC
	if c.TIF == 'I' {
		tif = engine.TIFIOC
	}
	return engine.PlaceOrder{
		Order: orderID(c.ID), Account: acct(c.UID), Market: market, Side: side,
		OrderTp: engine.OrderTypeLimit, TIF: tif,
		Price: engine.Price(c.Price), Qty: engine.Qty(c.Qty),
	}
}

func bodies(cs []Cmd) []engine.CommandBody {
	out := make([]engine.CommandBody, len(cs))
	for i, c := range cs {
		out[i] = body(c)
	}
	return out
}

// stats is what a measured section reports about a command stream.
type stats struct {
	accepted, rejected, trades int
	tradedQty                  int64
}

// apply runs one command and folds the result into the counters. The returned events are walked,
// which is the closest thing our engine has to exchange-core's results handler: both engines build
// event objects for every command and both harnesses consume them.
func applyOne(st *engine.State, seq *int64, b engine.CommandBody, s *stats) {
	*seq++
	evs, err := st.Apply(engine.Command{
		Tenant: tenant, ID: engine.CommandID("req"), IssuedAt: *seq, Body: b,
	})
	if err != nil {
		if errors.CodeOf(err) == "" {
			fatal("apply: %v", err)
		}
		s.rejected++
		return
	}
	s.accepted++
	for i := range evs {
		if t, ok := evs[i].Body.(engine.Trade); ok {
			s.trades++
			s.tradedQty += int64(t.Qty)
		}
	}
}

// ---------------------------------------------------------------- sections

func marketSection(dir, file string, reps, warmup, rate int, bookOut string) {
	w, err := ReadWorkload(filepath.Join(dir, file))
	if err != nil {
		fatal("reading %s: %v", file, err)
	}
	setup, measured := bodies(w.Setup), bodies(w.Measured)
	fmt.Printf("\n[%s] %d measured commands, %d accounts, seed %d\n",
		strings.TrimSuffix(file, ".flow"), len(measured), w.Buyers+w.Sellers, w.Seed)

	// Throughput, with no clock read inside the loop. Reading the clock twice per command costs
	// tens of nanoseconds against an operation that costs hundreds, so throughput and latency are
	// measured in separate runs.
	var rates []float64
	var last stats
	for i := 0; i < warmup+reps; i++ {
		st := world(w)
		var seq int64
		var s stats
		for _, b := range setup {
			applyOne(st, &seq, b, &s)
		}
		s = stats{}
		start := time.Now()
		for _, b := range measured {
			applyOne(st, &seq, b, &s)
		}
		elapsed := time.Since(start)
		if i >= warmup {
			rates = append(rates, float64(len(measured))/elapsed.Seconds())
		}
		fmt.Printf("  rep %2d %s %s commands/s\n", i,
			map[bool]string{true: "warmup   ", false: "measured "}[i < warmup],
			commas(int64(float64(len(measured))/elapsed.Seconds())))
		last = s
	}
	mean, sd, min, max := summary(rates)
	fmt.Printf("  throughput (closed loop, no per command clock read)\n")
	fmt.Printf("    mean %s commands/s  sd %s  min %s  max %s\n",
		commas(int64(mean)), commas(int64(sd)), commas(int64(min)), commas(int64(max)))
	fmt.Printf("  workload shape: %s accepted, %s rejected, %s trades, %s qty traded\n",
		commas(int64(last.accepted)), commas(int64(last.rejected)),
		commas(int64(last.trades)), commas(last.tradedQty))

	// Closed loop latency: the clock around every command, which is what a synchronous caller
	// sees when it never waits.
	lat := make([]time.Duration, len(measured))
	var p50s, p99s, p999s []float64
	for i := 0; i < warmup+reps; i++ {
		st := world(w)
		var seq int64
		var s stats
		for _, b := range setup {
			applyOne(st, &seq, b, &s)
		}
		for j, b := range measured {
			at := time.Now()
			applyOne(st, &seq, b, &s)
			lat[j] = time.Since(at)
		}
		if i >= warmup {
			p50, p99, p999, _ := percentiles(lat)
			p50s = append(p50s, float64(p50))
			p99s = append(p99s, float64(p99))
			p999s = append(p999s, float64(p999))
		}
	}
	fmt.Printf("  latency, closed loop, one command at a time\n")
	reportLatency("    ", p50s, p99s, p999s)

	// Open loop at a fixed offered rate. This is the number that can be compared against a
	// pipelined engine without arguing about coordinated omission: the clock starts when the
	// command was due, not when the engine got round to it.
	p50s, p99s, p999s = nil, nil, nil
	for i := 0; i < warmup+reps; i++ {
		st := world(w)
		var seq int64
		var s stats
		for _, b := range setup {
			applyOne(st, &seq, b, &s)
		}
		interval := time.Second / time.Duration(rate)
		start := time.Now()
		for j, b := range measured {
			due := start.Add(time.Duration(j) * interval)
			for time.Now().Before(due) {
			}
			applyOne(st, &seq, b, &s)
			lat[j] = time.Since(due)
		}
		if i >= warmup {
			p50, p99, p999, _ := percentiles(lat)
			p50s = append(p50s, float64(p50))
			p99s = append(p99s, float64(p99))
			p999s = append(p999s, float64(p999))
		}
	}
	fmt.Printf("  latency, open loop, offered %s commands/s\n", commas(int64(rate)))
	reportLatency("    ", p50s, p99s, p999s)

	// The cross check: the final book after the same flow. If the two engines disagree here, they
	// did not see the same workload and none of the numbers above mean anything.
	if bookOut != "" {
		st := world(w)
		var seq int64
		var s stats
		for _, b := range setup {
			applyOne(st, &seq, b, &s)
		}
		for _, b := range measured {
			applyOne(st, &seq, b, &s)
		}
		m, _ := st.Market(tenant, market)
		bids, asks := m.Book().Depth(0)
		var sb strings.Builder
		fmt.Fprintf(&sb, "trades %d qty %d\n", s.trades, s.tradedQty)
		for _, l := range bids {
			fmt.Fprintf(&sb, "B %d %d\n", int64(l.Price), int64(l.Size))
		}
		for _, l := range asks {
			fmt.Fprintf(&sb, "A %d %d\n", int64(l.Price), int64(l.Size))
		}
		if err := os.WriteFile(bookOut, []byte(sb.String()), 0o644); err != nil {
			fatal("writing the book: %v", err)
		}
		fmt.Printf("  final book written to %s (%d bid levels, %d ask levels, %s resting)\n",
			bookOut, len(bids), len(asks), commas(int64(m.Book().Len())))
	}
}

// tputSection is throughput on its own, with enough repetitions to see whether the number has
// settled. Every repetition is printed: a mean over a series that is still moving is not a
// measurement, and the only way for a reader to tell the difference is to see the series. The Go
// side has no JIT to warm, but a laptop has a thermal budget, and that shows up here.
func tputSection(dir string, reps, warmup int) {
	for _, file := range []string{"market.flow", "market_aware.flow", "legacy.flow"} {
		w, err := ReadWorkload(filepath.Join(dir, file))
		if err != nil {
			fatal("reading %s: %v", file, err)
		}
		setup, measured := bodies(w.Setup), bodies(w.Measured)
		fmt.Printf("\n[tput %s] %d commands, %d warmup then %d measured repetitions\n",
			strings.TrimSuffix(file, ".flow"), len(measured), warmup, reps)
		var rates []float64
		var series []string
		for i := 0; i < warmup+reps; i++ {
			st := world(w)
			var seq int64
			var s stats
			for _, b := range setup {
				applyOne(st, &seq, b, &s)
			}
			start := time.Now()
			for _, b := range measured {
				applyOne(st, &seq, b, &s)
			}
			elapsed := time.Since(start)
			r := float64(len(measured)) / elapsed.Seconds()
			series = append(series, commas(int64(r)))
			if i >= warmup {
				rates = append(rates, r)
			}
		}
		mean, sd, min, max := summary(rates)
		fmt.Printf("  series: %s\n", strings.Join(series, " "))
		fmt.Printf("  measured: mean %s commands/s  sd %s (%.1f%%)  min %s  max %s\n",
			commas(int64(mean)), commas(int64(sd)), 100*sd/mean, commas(int64(min)), commas(int64(max)))
	}
}

// cpuSection reports commands per second of CPU time rather than per second of wall clock. It is
// the only throughput number that means the same thing for a single threaded engine and for a
// pipeline that occupies five cores: wall clock throughput rewards using more machine, and this
// does not. Our engine runs on one thread but the Go runtime's collector runs on others, and that
// shows up here where a thread count would not.
func cpuSection(dir string, reps, warmup int) {
	fmt.Printf("\n[cpu] throughput per second of process CPU time\n")
	for _, file := range []string{"market.flow", "legacy.flow"} {
		w, err := ReadWorkload(filepath.Join(dir, file))
		if err != nil {
			fatal("reading %s: %v", file, err)
		}
		setup, measured := bodies(w.Setup), bodies(w.Measured)
		var wallRates, cpuRates, ratios []float64
		for i := 0; i < warmup+reps; i++ {
			st := world(w)
			var seq int64
			var s stats
			for _, b := range setup {
				applyOne(st, &seq, b, &s)
			}
			cpu0 := processCPU()
			start := time.Now()
			for _, b := range measured {
				applyOne(st, &seq, b, &s)
			}
			wall := time.Since(start)
			cpu := processCPU() - cpu0
			if i >= warmup {
				wallRates = append(wallRates, float64(len(measured))/wall.Seconds())
				cpuRates = append(cpuRates, float64(len(measured))/cpu.Seconds())
				ratios = append(ratios, cpu.Seconds()/wall.Seconds())
			}
		}
		wm, wsd, _, _ := summary(wallRates)
		cm, csd, _, _ := summary(cpuRates)
		rm, _, _, _ := summary(ratios)
		fmt.Printf("  %-12s wall %s/s (sd %s)  cpu %s/s (sd %s)  cores busy %.2f\n",
			strings.TrimSuffix(file, ".flow"), commas(int64(wm)), commas(int64(wsd)),
			commas(int64(cm)), commas(int64(csd)), rm)
	}
}

// processCPU is user plus system time for the whole process, which is what makes the collector's
// work visible.
func processCPU() time.Duration {
	var ru syscall.Rusage
	if err := syscall.Getrusage(syscall.RUSAGE_SELF, &ru); err != nil {
		return 0
	}
	tv := func(t syscall.Timeval) time.Duration {
		return time.Duration(t.Sec)*time.Second + time.Duration(t.Usec)*time.Microsecond
	}
	return tv(ru.Utime) + tv(ru.Stime)
}

// lengthSection runs prefixes of the same flow. A cost that is a property of the engine does not
// move with the length of the run; a cost that is a property of an internal window does, and the
// point at which it moves says where the window is.
func lengthSection(dir string) {
	w, err := ReadWorkload(filepath.Join(dir, "market.flow"))
	if err != nil {
		fatal("reading market.flow: %v", err)
	}
	all := bodies(w.Measured)
	fmt.Printf("\n[length] throughput over prefixes of the same flow\n")
	fmt.Printf("  %10s %14s %12s %12s\n", "commands", "commands/s", "retired", "resting")
	for _, n := range []int{5_000, 10_000, 20_000, 40_000, 80_000, 160_000, len(all)} {
		if n > len(all) {
			continue
		}
		st := world(w)
		var seq int64
		var s stats
		start := time.Now()
		for _, b := range all[:n] {
			applyOne(st, &seq, b, &s)
		}
		elapsed := time.Since(start)
		m, _ := st.Market(tenant, market)
		resting := m.Book().Len()
		fmt.Printf("  %10s %14s %12s %12s\n", commas(int64(n)),
			commas(int64(float64(n)/elapsed.Seconds())),
			commas(int64(st.OrderCount(tenant)-resting)), commas(int64(resting)))
	}
}

func depthSection(dir string, reps, warmup int) {
	fmt.Printf("\n[depth] cost of placing one order against a book of N resting orders\n")
	for _, depth := range []int{10, 100, 1_000, 10_000, 100_000} {
		w, err := ReadWorkload(filepath.Join(dir, fmt.Sprintf("depth_%d.flow", depth)))
		if err != nil {
			fatal("reading the depth workload: %v", err)
		}
		setup, measured := bodies(w.Setup), bodies(w.Measured)
		lat := make([]time.Duration, len(measured))
		var rates, p50s, p99s, p999s []float64
		for i := 0; i < warmup+reps; i++ {
			st := world(w)
			var seq int64
			var s stats
			for _, b := range setup {
				applyOne(st, &seq, b, &s)
			}
			start := time.Now()
			for j, b := range measured {
				at := time.Now()
				applyOne(st, &seq, b, &s)
				lat[j] = time.Since(at)
			}
			elapsed := time.Since(start)
			if i >= warmup {
				p50, p99, p999, _ := percentiles(lat)
				p50s = append(p50s, float64(p50))
				p99s = append(p99s, float64(p99))
				p999s = append(p999s, float64(p999))
				rates = append(rates, float64(len(measured))/elapsed.Seconds())
			}
		}
		mean, sd, _, _ := summary(rates)
		fmt.Printf("  %7s resting  throughput %s/s (sd %s)  ",
			commas(int64(depth)), commas(int64(mean)), commas(int64(sd)))
		reportLatency("", p50s, p99s, p999s)
	}
}

func memSection(dir string) {
	fmt.Printf("\n[memory] heap per resting order, measured as a slope between two book sizes\n")
	type point struct {
		orders int
		bytes  float64
	}
	var pts []point
	for _, name := range []string{"mem_100000.flow", "mem_1000000.flow"} {
		w, err := ReadWorkload(filepath.Join(dir, name))
		if err != nil {
			fatal("reading %s: %v", name, err)
		}
		// The bodies are built INSIDE the measured window, deliberately.
		//
		// The first version of this section called bodies(w.Setup) before taking the baseline
		// reading. That slice was live when the baseline was read and unreachable when the final
		// reading was taken, so the forced collection in between swept it and this harness
		// subtracted its own memory from the engine's growth: 112 bytes for a boxed PlaceOrder
		// plus 16 for the interface slot, exactly 128 bytes per order, and it reported 117 bytes
		// per resting order instead of 245. Building each body in the loop is also what a gateway
		// does, so the engine's retained copies of the identifier strings are counted rather than
		// shared with a slice that existed before the measurement began.
		st := world(w)
		runtime.GC()
		var before runtime.MemStats
		runtime.ReadMemStats(&before)
		var seq int64
		var s stats
		for _, c := range w.Setup {
			applyOne(st, &seq, body(c), &s)
		}
		runtime.GC()
		var after runtime.MemStats
		runtime.ReadMemStats(&after)
		m, _ := st.Market(tenant, market)
		resting := m.Book().Len()
		runtime.KeepAlive(st)
		grew := float64(int64(after.HeapAlloc) - int64(before.HeapAlloc))
		// The assertion that would have caught the original defect on the day it was written: a
		// resting order cannot cost less than the struct the engine allocates for it.
		if perOrder := grew / float64(resting); perOrder < float64(unsafe.Sizeof(engine.Order{})) {
			fatal("measured %.0f bytes per resting order, which is less than sizeof(engine.Order) "+
				"= %d, so this harness is subtracting its own memory from the engine's",
				perOrder, unsafe.Sizeof(engine.Order{}))
		}
		fmt.Printf("  %9s resting  heap +%.1f MiB  %.0f bytes per resting order\n",
			commas(int64(resting)), grew/(1<<20), grew/float64(resting))
		pts = append(pts, point{resting, grew})
	}
	if len(pts) == 2 && pts[1].orders > pts[0].orders {
		slope := (pts[1].bytes - pts[0].bytes) / float64(pts[1].orders-pts[0].orders)
		fmt.Printf("  slope between the two points: %.0f bytes per resting order\n", slope)
	}
}

func replaySection(dir string) {
	w, err := ReadWorkload(filepath.Join(dir, "market.flow"))
	if err != nil {
		fatal("reading market.flow: %v", err)
	}
	measured := bodies(w.Measured)
	tmp, err := os.MkdirTemp("", "oracleperf")
	if err != nil {
		fatal("temp dir: %v", err)
	}
	defer os.RemoveAll(tmp)

	j, err := journal.Open(tmp)
	if err != nil {
		fatal("journal: %v", err)
	}
	st := world(w)
	var seq int64
	var s stats
	for _, b := range measured {
		seq++
		cmd := engine.Command{Tenant: tenant, ID: engine.CommandID("req"), IssuedAt: seq, Body: b}
		if _, err := j.Append(cmd); err != nil {
			fatal("append: %v", err)
		}
		if _, err := st.Apply(cmd); err != nil && errors.CodeOf(err) == "" {
			fatal("apply: %v", err)
		}
	}
	j.Close()
	_ = s

	j2, err := journal.Open(tmp)
	if err != nil {
		fatal("reopen: %v", err)
	}
	defer j2.Close()
	fresh := world(w)
	replayed := 0
	start := time.Now()
	if err := j2.Replay(0, func(cmd engine.Command) error {
		replayed++
		if _, err := fresh.Apply(cmd); err != nil && errors.CodeOf(err) == "" {
			return err
		}
		return nil
	}); err != nil {
		fatal("replay: %v", err)
	}
	elapsed := time.Since(start)
	fmt.Printf("\n[replay] %s commands replayed from the on disk journal in %v (%s commands/s)\n",
		commas(int64(replayed)), elapsed, commas(int64(float64(replayed)/elapsed.Seconds())))
	if fresh.Ledger().Hash() != st.Ledger().Hash() {
		fatal("the replayed state does not match the original")
	}
	fmt.Printf("  replayed ledger hash matches the original\n")
}

// ---------------------------------------------------------------- small helpers

func percentiles(d []time.Duration) (p50, p99, p999, max time.Duration) {
	if len(d) == 0 {
		return
	}
	c := make([]time.Duration, len(d))
	copy(c, d)
	sort.Slice(c, func(i, j int) bool { return c[i] < c[j] })
	at := func(q float64) time.Duration {
		i := int(float64(len(c)) * q)
		if i >= len(c) {
			i = len(c) - 1
		}
		return c[i]
	}
	return at(0.50), at(0.99), at(0.999), c[len(c)-1]
}

func summary(xs []float64) (mean, sd, min, max float64) {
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

func reportLatency(indent string, p50s, p99s, p999s []float64) {
	f := func(xs []float64) string {
		mean, sd, _, _ := summary(xs)
		return fmt.Sprintf("%v (sd %v)", time.Duration(mean).Round(time.Nanosecond),
			time.Duration(sd).Round(time.Nanosecond))
	}
	fmt.Printf("%sp50 %s  p99 %s  p999 %s\n", indent, f(p50s), f(p99s), f(p999s))
}

func commas(n int64) string {
	s := fmt.Sprint(n)
	if len(s) <= 3 {
		return s
	}
	neg := ""
	if s[0] == '-' {
		neg, s = "-", s[1:]
	}
	var out []byte
	for i, c := range []byte(s) {
		if i > 0 && (len(s)-i)%3 == 0 {
			out = append(out, ',')
		}
		out = append(out, c)
	}
	return neg + string(out)
}

func must(err error) {
	if err != nil {
		fatal("%v", err)
	}
}

func fatal(format string, args ...any) {
	fmt.Fprintf(os.Stderr, format+"\n", args...)
	os.Exit(1)
}
