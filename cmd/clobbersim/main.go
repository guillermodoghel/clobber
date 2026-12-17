// Command clobbersim populates a sandbox environment with believable trading: a market maker
// quoting a ladder around a random-walk fair value with inventory skew, and a taker crossing the
// spread on Poisson arrivals with a slowly drifting side bias.
//
// It speaks ONLY the public API, over HTTP, with a key an operator hands it: no engine, no
// journal, no gateway internals, enforced by an import test (sim_test.go). That rule is what
// makes it honest dogfooding (it exercises rate limit headers, idempotency keys and the
// documented error catalog the way a customer's bot would) and what keeps it deletable.
//
// Clock reads and randomness are all over this package, ON PURPOSE, and legal: clobbersim is a
// CLIENT. The engine's purity rule (no time, no random) is about the deterministic state
// machine; the whole reason this tool exists as a separate binary on the public API is so that
// the time and randomness a lively market needs stay outside the engine by construction.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"time"
)

type config struct {
	baseURL   string
	key       string
	rate      float64 // request budget per second, the local token bucket
	seed      int64
	bankroll  string        // whole units per currency per bot account, a level the faucet holds
	levels    int           // maker ladder depth per side
	budgetPct int           // share of an account's available balance one market's ladder may hold
	position  time.Duration // how often the shared wallet re-reads positions and balances
	requote   time.Duration
	takerRate float64 // taker arrivals per second per market
	vol       float64 // multiplier on the makers' fair value walk
	discover  time.Duration
	allowProd bool
	logLevel  string        // -log-level, then CLOBBER_LOG_LEVEL, then DEBUG=1
	stats     time.Duration // the activity window's cadence
	out       io.Writer

	// Flow mode (flow.go, CLO-286). -mode applies to the static key; a fleet environment's mode
	// comes from its targets entry. The other two are the defaults a targets entry falls back on.
	mode        string
	flowTraders int
	flowMaxLots int
	flowRate    float64 // actions per second across a flow environment

	// The fleet mode: a control-plane endpoint listing the environments whose
	// simulate_activity toggle is on, with the key to animate each.
	targetsURL   string
	targetsToken string

	// The Solada demo corridor (docs/solada-demo-plan.md, work package A5): a setup mode and a
	// cross quoting bot, both inert unless asked for by flag.
	bootstrapSolada bool
	solada          soladaConfig
	cross           crossConfig
}

func main() {
	cfg := config{out: os.Stderr}
	flag.StringVar(&cfg.baseURL, "url", "", "base URL of the environment's REST API (required)")
	flag.StringVar(&cfg.key, "key", os.Getenv("CLOBBERSIM_KEY"), "admin API key (or CLOBBERSIM_KEY); sandbox only")
	flag.Float64Var(&cfg.rate, "rate", 30, "request budget per second (the sandbox default is 100/s per key; take less)")
	flag.Int64Var(&cfg.seed, "seed", 1, "base seed; each bot derives its own rand from it")
	flag.StringVar(&cfg.bankroll, "bankroll", "100000",
		"whole units per currency per bot account: the faucet refills an account to this level once it falls under a quarter of it")
	// Five, not three, since 2026-09-08 (CLO-194): five is what the landing's book draws, and
	// the reason it stayed at three until now (a maker that believed itself long quoted ONE ask
	// whatever its levels, so depth only made the book more lopsided) is what that card fixed.
	// The default moves here and not in the unit's ExecStart because stage-unit.sh ships the
	// binary and nothing else: a flag added to clobbersim.service does not reach a running box.
	flag.IntVar(&cfg.levels, "levels", 5, "maker price levels per side")
	flag.IntVar(&cfg.budgetPct, "quote-budget", defaultBudgetPct,
		"per cent of a bot account's available settlement balance one market's ladder may hold before it is shrunk to fit")
	flag.DurationVar(&cfg.position, "position-refresh", walletEvery,
		"how often the shared wallet re-reads GET /v1/accounts/{id}/positions and the balances behind it")
	flag.DurationVar(&cfg.requote, "requote", 2*time.Second, "maker requote cadence")
	flag.Float64Var(&cfg.takerRate, "taker-rate", 0.5, "taker arrivals per second per market")
	flag.Float64Var(&cfg.vol, "vol", 1, "how far the makers' fair value walks per requote, as a multiplier (0.5 calmer, 2 livelier)")
	flag.DurationVar(&cfg.discover, "discover", 60*time.Second, "market discovery cadence")
	flag.BoolVar(&cfg.allowProd, "allow-production", false, "override the production guard; you almost certainly do not want this")
	flag.StringVar(&cfg.logLevel, "log-level", "",
		"log verbosity: debug, info (default), warn or error; falls back to CLOBBER_LOG_LEVEL, then to DEBUG=1")
	flag.DurationVar(&cfg.stats, "stats", statsEvery,
		"how often to log one line of what the bots did, per market; the sim's heartbeat")
	flag.StringVar(&cfg.mode, "mode", modeMakerTaker,
		"how the static -key's environment is animated: maker_taker (a maker and a taker per market) or flow (a crowd of traders against the book it already has, no minted pair inventory)")
	flag.IntVar(&cfg.flowTraders, "flow-traders", defaultFlowTraders,
		"flow mode: trader accounts in the crowd, when the targets entry does not say")
	flag.IntVar(&cfg.flowMaxLots, "flow-max-lots", defaultFlowMaxLots,
		"flow mode: the largest order a trader places, in lots, when the targets entry does not say (max_lots)")
	flag.Float64Var(&cfg.flowRate, "flow-rate", 0.5,
		"flow mode: actions per second across the whole environment, when the targets entry does not say")
	flag.StringVar(&cfg.targetsURL, "targets-url", os.Getenv("CLOBBERSIM_TARGETS_URL"),
		"control plane endpoint listing simulate_activity environments (or CLOBBERSIM_TARGETS_URL)")

	// The Solada corridor bootstrap. Defaults are the corridor spec in docs/solada-demo-plan.md,
	// verbatim; they are flags because the daily reset unit should not need a new binary to move
	// a fee or a stock level.
	flag.BoolVar(&cfg.bootstrapSolada, "bootstrap-solada", false,
		"create the Solada demo corridor (currencies, market, market maker accounts, faucet stock) and exit; idempotent, safe to run daily")
	flag.StringVar(&cfg.solada.market, "solada-market", "SOL-ADA", "corridor market symbol")
	flag.StringVar(&cfg.solada.base, "solada-base", "SOL", "corridor base currency")
	flag.IntVar(&cfg.solada.baseScale, "solada-base-scale", 3, "corridor base currency scale")
	flag.StringVar(&cfg.solada.quote, "solada-quote", "ADA", "corridor settlement currency")
	flag.IntVar(&cfg.solada.quoteScale, "solada-quote-scale", 6, "corridor settlement currency scale")
	flag.StringVar(&cfg.solada.tick, "solada-tick", "0.01", "corridor tick_size")
	flag.StringVar(&cfg.solada.lot, "solada-lot", "0.001", "corridor lot_size")
	flag.StringVar(&cfg.solada.minPrice, "solada-min-price", "0.01", "corridor min_price")
	flag.StringVar(&cfg.solada.maxPrice, "solada-max-price", "10000", "corridor max_price")
	flag.IntVar(&cfg.solada.takerFee, "solada-taker-fee-bps", 20, "corridor taker fee in bps")
	flag.IntVar(&cfg.solada.makerFee, "solada-maker-fee-bps", -5, "corridor maker fee in bps (negative is a rebate)")
	flag.StringVar(&cfg.solada.accounts, "solada-accounts", "solada-mm",
		"comma separated account references to create and stock")
	flag.StringVar(&cfg.solada.stockBase, "solada-stock-base", "100",
		"faucet stock per account, whole units of the base currency (a level to hold, not an amount to add)")
	flag.StringVar(&cfg.solada.stockQuote, "solada-stock-quote", "25000",
		"faucet stock per account, whole units of the settlement currency")

	// The cross quoting bot. Off by default: with -cross-mm unset, clobbersim does exactly what
	// it did before this flag existed.
	flag.BoolVar(&cfg.cross.on, "cross-mm", false,
		"run the cross quoting market maker on the corridor market (off by default)")
	flag.StringVar(&cfg.cross.market, "cross-market", "SOL-ADA", "market the cross maker quotes")
	flag.StringVar(&cfg.cross.account, "cross-account", "solada-mm", "account reference the cross maker trades as")
	flag.StringVar(&cfg.cross.numer, "cross-numerator", "SOLUSDT", "reference symbol on top of the cross")
	flag.StringVar(&cfg.cross.denom, "cross-denominator", "ADAUSDT", "reference symbol under the cross")
	flag.StringVar(&cfg.cross.refURL, "cross-ref-url", "https://api.binance.com",
		"base URL of the public book ticker endpoint (no API key is used)")
	flag.IntVar(&cfg.cross.halfSpreadBps, "cross-half-spread-bps", 40, "half spread quoted either side of the cross, in bps")
	flag.StringVar(&cfg.cross.size, "cross-size", "0.5", "quote size, whole units of the base currency")
	flag.DurationVar(&cfg.cross.refresh, "cross-refresh", 10*time.Second,
		"cross maker requote cadence; clamped up to 5s, the floor the demo box can afford")
	flag.StringVar(&cfg.cross.baseMin, "cross-base-min", "10", "inventory band floor, whole units of the base currency")
	flag.StringVar(&cfg.cross.baseMax, "cross-base-max", "400", "inventory band ceiling, whole units of the base currency (0 for none)")
	flag.StringVar(&cfg.cross.quoteMin, "cross-quote-min", "2500", "inventory band floor, whole units of the settlement currency")
	flag.StringVar(&cfg.cross.quoteMax, "cross-quote-max", "100000", "inventory band ceiling, whole units of the settlement currency (0 for none)")
	flag.Parse()
	cfg.targetsToken = os.Getenv("CLOBBERSIM_TARGETS_TOKEN")

	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer cancel()
	if err := run(ctx, cfg); err != nil && !errors.Is(err, context.Canceled) {
		fmt.Fprintf(os.Stderr, "clobbersim: %v\n", err)
		os.Exit(1)
	}
}

// flowDefaults is what a flow targets entry falls back on.
func (cfg config) flowDefaults() flowDefaults {
	return flowDefaults{traders: cfg.flowTraders, maxLots: cfg.flowMaxLots}
}

// checkGuards is the pair of refusals the build spec demands, both, not one: a live key and a
// production host each refuse to start. -allow-production overrides the host guard for the day
// someone has a legitimate staging domain; a ck_live_ key is never overridable, because there is
// no legitimate day.
func checkGuards(cfg config) error {
	if cfg.key != "" && strings.HasPrefix(cfg.key, "ck_live_") {
		return fmt.Errorf("refusing to run with a live key: clobbersim floods its environment with synthetic orders")
	}
	u, err := url.Parse(cfg.baseURL)
	if err != nil || u.Host == "" {
		return fmt.Errorf("-url must be a full base URL, got %q", cfg.baseURL)
	}
	host := u.Hostname()
	if strings.HasSuffix(host, "clobberhq.com") && !strings.Contains(host, "sandbox") && !cfg.allowProd {
		return fmt.Errorf("refusing to run against %s: it does not look like a sandbox (override with -allow-production)", host)
	}
	return nil
}

func run(ctx context.Context, cfg config) error {
	if cfg.baseURL == "" || (cfg.key == "" && cfg.targetsURL == "") {
		return fmt.Errorf("-url plus either -key (or CLOBBERSIM_KEY) or -targets-url is required")
	}
	if err := checkGuards(cfg); err != nil {
		return err
	}
	// The level, before anything that could have something to say, and a typo in it is a startup
	// error rather than a process that quietly logs nothing: same rule as clobberd.
	envSpec, debugEnv := envLogSpec()
	lvl, err := resolveLevel(cfg.logLevel, envSpec, debugEnv)
	if err != nil {
		return err
	}
	setLevel(lvl)
	if cfg.stats <= 0 {
		cfg.stats = statsEvery
	}
	logf := func(format string, args ...any) {
		fmt.Fprintf(cfg.out, "clobbersim: "+format+"\n", args...)
	}
	logf("🤖 %s", startupLine(cfg, lvl))

	// The bootstrap is a one shot: it sets the corridor up and returns, so the demo reset unit
	// can run it and move on. It never starts a bot.
	if cfg.bootstrapSolada {
		if cfg.key == "" {
			return fmt.Errorf("-bootstrap-solada needs an admin -key (or CLOBBERSIM_KEY) for the environment it sets up")
		}
		return bootstrapSolada(ctx, cfg, logf)
	}

	staticSpec, err := specFor(cfg.mode, 0, 0, nil, cfg.flowDefaults())
	if err != nil {
		return fmt.Errorf("-mode: %w", err)
	}

	var wg sync.WaitGroup
	defer wg.Wait()

	// The static key animates its own environment, exactly as before the fleet
	// existed; the demo tenant runs this way, toggle or no toggle. In a loop,
	// because animate's setup can fail transiently (at boot the cell is still
	// replaying its journal when systemd starts this service, and the first
	// calls meet a port nobody listens on yet); a one-shot animate left the
	// demo silent with the service green, which is the worst kind of down.
	if cfg.key != "" {
		wg.Add(1)
		go func() {
			defer wg.Done()
			// A cell that is not up yet fails setup every thirty seconds for as long as it
			// takes, and the first minute of a demo box is exactly that. One line, then one a
			// quiet window, then the one that says it came up.
			var setupFails streak
			for ctx.Err() == nil {
				if err := animate(ctx, cfg, staticSpec, cfg.key, nil, logf); err != nil && ctx.Err() == nil {
					if rep := setupFails.fail(err.Error()); rep.say {
						atf(logf, rep.level, "❌ static environment: %v (retrying in 30s, failure %d, failing for %s)",
							err, rep.n, rep.since.Round(time.Second))
					}
				} else if n, since, ok := setupFails.recovered(); ok {
					logf("✅ static environment: animating again after %d failed attempts in %s",
						n, since.Round(time.Second))
				}
				select {
				case <-ctx.Done():
					return
				case <-time.After(30 * time.Second):
				}
			}
		}()
	}
	if cfg.targetsURL != "" {
		wg.Add(1)
		go func() {
			defer wg.Done()
			runFleet(ctx, cfg, logf)
		}()
	}
	// The cross maker quotes one market off an outside reference price, so it runs against the
	// static key's environment only: the demo tenant, where the corridor lives.
	if cfg.cross.on && cfg.key != "" {
		wg.Add(1)
		go func() {
			defer wg.Done()
			runCrossMaker(ctx, cfg, logf)
		}()
	} else if cfg.cross.on {
		errorf(logf, "-cross-mm needs a static -key (or CLOBBERSIM_KEY): the corridor lives in one environment, not in the fleet")
	}
	<-ctx.Done()
	return ctx.Err()
}

// runFleet is the simulate_activity toggle's consumer: it polls the control
// plane's targets endpoint and keeps one animate() per environment whose
// toggle is on, winding bots down when a toggle goes off. The keys arrive
// from the endpoint; a live key in the list is refused per bot, same guard as
// the flag.
func runFleet(ctx context.Context, cfg config, logf func(string, ...any)) {
	type envRun struct {
		cancel context.CancelFunc
		done   chan struct{} // closed when the env's animate returned; the next poll respawns it
		pace   *pace         // shared with the env's bots, set on every poll
		spec   simSpec       // how it was started; a different one on a poll restarts it
	}
	fleet := map[string]*envRun{}
	// The control plane being unreachable fails every poll, forever: the same collapse the bots
	// use, for the same reason.
	var pollFails streak
	var wg sync.WaitGroup
	defer wg.Wait()
	defer func() {
		for _, r := range fleet {
			r.cancel()
		}
	}()

	for {
		targets, err := fetchTargets(ctx, cfg.targetsURL, cfg.targetsToken)
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			if rep := pollFails.fail(err.Error()); rep.say {
				atf(logf, rep.level, "❌ targets: %v (failure %d, failing for %s)",
					err, rep.n, rep.since.Round(time.Second))
			}
		} else if n, since, ok := pollFails.recovered(); ok {
			logf("✅ targets: the endpoint is answering again after %d failed polls in %s",
				n, since.Round(time.Second))
		}
		alive := map[string]bool{}
		for _, t := range targets {
			alive[t.Env] = true
			spec, err := specFor(t.Mode, t.Traders, t.MaxLots, t.MintBase, cfg.flowDefaults())
			if err != nil {
				// A mode this binary does not know is refused rather than guessed at: the
				// guess would be maker_taker, which mints inventory in an environment that may
				// have asked for exactly the opposite. Whatever ran before keeps running.
				errorf(logf, "environment %s: %v; not changing its bots", t.Env, err)
				continue
			}
			rate := t.Rate
			if rate <= 0 {
				rate = cfg.takerRate
				if spec.mode == modeFlow {
					rate = cfg.flowRate
				}
			}
			if r, ok := fleet[t.Env]; ok && r.spec != spec {
				// The mode, the crowd or the minting changed: those shape the accounts and the
				// bots themselves, so the environment restarts on the new settings. Its old
				// bots cancel their resting orders on the way out.
				r.cancel()
				delete(fleet, t.Env)
				logf("🔁 simulate_activity settings changed for %s: restarting its bots as %s", t.Env, spec)
			}
			if r, ok := fleet[t.Env]; ok {
				if r.pace.set(rate) {
					if spec.mode == modeFlow {
						logf("🎚️ pace for %s: %.4g actions a second across the environment", t.Env, r.pace.rate())
					} else {
						logf("🎚️ pace for %s: %.4g taker arrivals a second per market", t.Env, r.pace.rate())
					}
				}
				select {
				case <-r.done:
					// Its animate died (a transient setup failure, most likely a cell that
					// was not listening yet); forget it so this same pass respawns it.
					delete(fleet, t.Env)
				default:
					continue
				}
			}
			if strings.HasPrefix(t.Key, "ck_live_") {
				errorf(logf, "environment %s handed a live key; refusing to animate it", t.Env)
				continue
			}
			envCtx, cancel := context.WithCancel(ctx)
			run := &envRun{cancel: cancel, done: make(chan struct{}), pace: newPace(rate), spec: spec}
			fleet[t.Env] = run
			key, env := t.Key, t.Env
			wg.Add(1)
			go func() {
				defer wg.Done()
				defer close(run.done)
				prefixed := func(format string, args ...any) {
					logf("["+env+"] "+format, args...)
				}
				if err := animate(envCtx, cfg, spec, key, run.pace, prefixed); err != nil && envCtx.Err() == nil {
					prefixed("%v (respawning on the next poll)", err)
				}
			}()
			if spec.mode == modeFlow {
				logf("🤖 simulate_activity on for %s: bots starting (%s)", env, spec)
			} else {
				logf("🤖 simulate_activity on for %s: bots starting", env)
			}
		}
		for env, r := range fleet {
			if !alive[env] {
				r.cancel()
				delete(fleet, env)
				logf("🛑 simulate_activity off for %s: bots stopped", env)
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(cfg.discover):
		}
	}
}

// animate runs the maker and taker pair against one environment, identified by
// its key, until the context ends. p is the environment's pace from the fleet,
// nil for the static key, which runs at the flags' cadence. A flow spec hands
// the environment to the crowd instead (flow.go).
func animate(ctx context.Context, cfg config, spec simSpec, key string, p *pace, logf func(string, ...any)) error {
	if spec.mode == modeFlow {
		return animateFlow(ctx, cfg, spec, key, p, logf)
	}
	c := newClient(cfg.baseURL, key, cfg.rate)
	c.logf = logf
	c.stats = newStats(cfg.stats)

	up := animateRoutine(logf).start("start")
	up.announceAt(levelInfo, "animating %s: %d steps before the first quote", cfg.baseURL, animateSteps)
	scales, err := c.currencyScales(ctx)
	if err != nil {
		return up.at(1, "currencies").failure("reading currencies: %w", err)
	}
	up.at(1, "currencies")
	up.say("currencies read: %d configured", len(scales))
	// Account references are unique per environment forever and the API has no
	// lookup by reference yet (a known M3 gap), so each run mints fresh
	// accounts under a run-scoped reference. Old ones stay behind as history,
	// which costs a sandbox nothing.
	makerAcc, err := c.createAccount(ctx, "clobbersim-maker-"+c.idemRun)
	if err != nil {
		return up.at(2, "accounts").failure("creating the maker account: %w", err)
	}
	takerAcc, err := c.createAccount(ctx, "clobbersim-taker-"+c.idemRun)
	if err != nil {
		return up.at(2, "accounts").failure("creating the taker account: %w", err)
	}
	up.at(2, "accounts")
	up.say("accounts ready: maker %s, taker %s", makerAcc, takerAcc)

	// One discovery pass funds and spawns; later passes pick up new markets and let bots of
	// closed markets wind down. Bots stop themselves when the market stops accepting orders;
	// discovery is what confirms and reaps.
	type running struct{ cancel context.CancelFunc }
	bots := map[string]running{}
	var wg sync.WaitGroup
	defer wg.Wait()

	// The faucet holds the bankroll level for as long as the bots run. Funding once and never
	// again is what emptied the sandbox overnight; see faucet.go.
	fund := newFaucet(c, []string{makerAcc, takerAcc}, cfg.bankroll, scales, logf)
	wg.Add(1)
	go func() { defer wg.Done(); fund.run(ctx) }()
	up.at(3, "faucet")
	up.say("faucet on, holding both accounts at %s", cfg.bankroll)

	// The wallet is ONE per environment, not one per market, because the positions endpoint is
	// per account and every maker here trades as the same account. It is what lets each maker
	// know its real position without a request in its own cycle; see wallet.go.
	purse := newWallet(c, makerAcc, cfg.position, logf)
	wg.Add(1)
	go func() { defer wg.Done(); purse.run(ctx) }()
	up.say("wallet on, re-reading the maker's positions and balances every %s", purse.every)

	// The activity window: one line per cadence saying what the bots did, which is also the
	// heartbeat that makes a silent sim visible (stats.go).
	wg.Add(1)
	go func() { defer wg.Done(); c.stats.run(ctx, logf) }()
	up.at(4, "stats")
	up.say("the activity window is on, one line every %s", cfg.stats)

	first := true
	var discoveryFails streak
	for {
		trigger := "interval"
		if first {
			trigger = "start"
		}
		find := discoveryRoutine(logf).start(trigger)
		find.announce("every %s, over every open market of this environment", cfg.discover)
		find.at(1, "markets")
		markets, err := c.openMarkets(ctx)
		if err != nil {
			// A cell that is away fails discovery on every pass, forever: one line per pass
			// was the wall, so this keeps the first, one per quiet window, and a recovery.
			if rep := discoveryFails.fail(err.Error()); rep.say {
				find.failAt(rep.level, "discovery: %v (failure %d, failing for %s)",
					err, rep.n, rep.since.Round(time.Second))
			}
		} else if n, since, ok := discoveryFails.recovered(); ok {
			find.say("✅ discovery: the cell is answering again after %d failed passes in %s",
				n, since.Round(time.Second))
		}
		alive := map[string]bool{}
		for _, m := range markets {
			alive[m.Symbol] = true
			if cfg.cross.on && m.Symbol == cfg.cross.market {
				// The cross maker owns this market: a random walk quoting against a reference
				// price would just be two makers arguing, and the tape would lie about the
				// corridor's real rate. Only reachable with -cross-mm on.
				continue
			}
			if _, ok := bots[m.Symbol]; ok {
				continue
			}
			mk, err := newMarketMath(m, scales)
			if err != nil {
				find.failAt(levelWarn, "skipping %s: %v", m.Symbol, err)
				continue
			}
			if fund.watch(fundedCurrencies(mk, spec.mintBase)) {
				// A currency nobody traded until now: fund before spawning, so the bots
				// never open with a minute of refusals.
				fund.refill(ctx)
			}
			botCtx, cancel := context.WithCancel(ctx)
			bots[m.Symbol] = running{cancel}
			maker := newMaker(c, mk, makerAcc, cfg.levels, cfg.requote, botSeed(cfg.seed, m.Symbol, "maker"), logf)
			maker.setVolScale(cfg.vol)
			maker.setBudgetPct(cfg.budgetPct)
			maker.wallet = purse
			maker.ask = fund.ask
			maker.reread = purse.ask
			taker := newTaker(c, mk, takerAcc, cfg.takerRate, botSeed(cfg.seed, m.Symbol, "taker"), logf)
			taker.ask = fund.ask
			if p != nil {
				taker.pace = p
				maker.cadence = func() time.Duration { return requoteFor(cfg.requote, cfg.takerRate, p.rate()) }
			}
			wg.Add(2)
			go func() { defer wg.Done(); maker.run(botCtx) }()
			go func() { defer wg.Done(); taker.run(botCtx) }()
			find.at(2, "spawn")
			find.say("bots on %s (%s)", m.Symbol, m.Kind)
		}
		find.at(3, "reap")
		for sym, r := range bots {
			if !alive[sym] {
				r.cancel()
				delete(bots, sym)
				find.say("bots off %s", sym)
			}
		}
		if first {
			// One line per account, once the first pass has funded and spawned: before that both
			// halves of the sentence (what it holds, where its bots are) are still empty.
			first = false
			var on []wireMarket
			for _, m := range markets {
				if _, ok := bots[m.Symbol]; ok {
					on = append(on, m)
				}
			}
			// Through the run's own say, so the two account lines wear the step they belong
			// to instead of arriving as loose prose between two numbered ones.
			up.at(5, "discovery")
			summarise(ctx, c, up.say, on, [][2]string{{"maker", makerAcc}, {"taker", takerAcc}})
			up.done("animating %d markets: the bots are trading", len(bots))
		}
		find.doneAt(levelDebug, "discovery: %d markets open, %d bots running",
			len(markets), len(bots))
		select {
		case <-ctx.Done():
			for _, r := range bots {
				r.cancel()
			}
			return ctx.Err()
		case <-time.After(cfg.discover):
		}
	}
}

// summarise writes the startup account lines. A balances read that fails still gets a line, with
// the half that is known: the markets. The sim used to say nothing at all about itself, so the
// first evidence it was configured correctly was an order going through, and the first evidence it
// was not was silence.
func summarise(ctx context.Context, c *client, logf func(string, ...any), markets []wireMarket, accounts [][2]string) {
	for _, a := range accounts {
		role, account := a[0], a[1]
		balances, err := c.balances(ctx, account)
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			debugf(logf, "reading balances of %s for the startup line: %v", account, err)
		}
		logf("%s", accountSummary(role, account, balances, markets))
	}
}

// botSeed derives a stable per-bot seed from the base seed and the bot's identity, so two runs
// with the same -seed walk the same fair values without every bot sharing one stream.
func botSeed(base int64, symbol, role string) int64 {
	h := int64(1469598103934665603)
	for _, b := range []byte(symbol + "/" + role) {
		h ^= int64(b)
		h *= 1099511628211
	}
	return base ^ h
}
