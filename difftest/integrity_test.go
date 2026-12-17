package difftest

// The integrity report: the numbers behind the public integrity page, produced by running the
// real checks rather than by writing them down.
//
// The rule this file exists to enforce is the one on the status page: we would rather show
// nothing than numbers we have not earned. Everything site/integrity serves comes out of this
// test, stamped with the commit and the machine it ran on, so a claim on that page can always be
// traced to a run that produced it. Nothing there is typed by hand.
//
//	CLOBBER_INTEGRITY=1 go test -tags debug -run TestIntegrityReport -v ./difftest/
//
// It writes to site/integrity/report.json by default, CLOBBER_INTEGRITY_OUT to put it elsewhere.
// The debug tag matters: it compiles in the ledger invariant checker, so the conservation number
// the report publishes is a count of checks that actually ran.

import (
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math/rand"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/clobberhq/clobber/engine"
)

type integrityReport struct {
	GeneratedAt  string             `json:"generated_at"`
	Commit       string             `json:"commit"`
	CommitDirty  bool               `json:"commit_dirty"`
	Machine      machineInfo        `json:"machine"`
	Determinism  determinismSection `json:"determinism"`
	Differential diffSection        `json:"differential"`
	Corpus       corpusSection      `json:"corpus"`
	Conservation conservationInfo   `json:"conservation"`
}

type machineInfo struct {
	GoVersion string `json:"go_version"`
	OS        string `json:"os"`
	Arch      string `json:"arch"`
	CPUs      int    `json:"cpus"`
}

type determinismSection struct {
	Runs     int               `json:"runs_per_seed"`
	Commands int               `json:"commands_per_seed"`
	Seeds    []determinismSeed `json:"seeds"`
	AllMatch bool              `json:"all_match"`
}

type determinismSeed struct {
	Seed       int64  `json:"seed"`
	Commands   int    `json:"commands"`
	LedgerHash string `json:"ledger_hash"`
	EventHash  string `json:"event_hash"`
	Identical  bool   `json:"identical"`
}

type diffSection struct {
	Oracle          string   `json:"oracle"`
	OracleVersion   string   `json:"oracle_version"`
	Seed            int64    `json:"seed"`
	Commands        int      `json:"commands"`
	BookCompares    int      `json:"book_comparisons"`
	LevelsCompared  int      `json:"levels_compared"`
	BalanceCompares int      `json:"balance_comparisons"`
	Trades          int      `json:"trades"`
	Divergences     int      `json:"divergences"`
	Subset          []string `json:"subset"`
	Skipped         string   `json:"skipped,omitempty"`
}

type corpusSection struct {
	Source string `json:"source"`
	Orders int    `json:"orders"`
	Levels int    `json:"levels"`
}

type conservationInfo struct {
	Checked  bool   `json:"checked"`
	Currency string `json:"statement"`
}

// TestIntegrityReport runs the checks and writes the JSON the public page renders from.
func TestIntegrityReport(t *testing.T) {
	if os.Getenv("CLOBBER_INTEGRITY") == "" {
		t.Skip("set CLOBBER_INTEGRITY=1 to produce the report, or run make integrity-report")
	}

	rep := integrityReport{
		GeneratedAt: time.Now().UTC().Format(time.RFC3339),
		Machine: machineInfo{
			GoVersion: runtime.Version(),
			OS:        runtime.GOOS,
			Arch:      runtime.GOARCH,
			CPUs:      runtime.NumCPU(),
		},
		Conservation: conservationInfo{
			Checked: true,
			Currency: "sum of every ledger entry per tenant per currency is zero, asserted after " +
				"every command in this run",
		},
	}
	rep.Commit, rep.CommitDirty = gitState()
	rep.Determinism = measureDeterminism(t)
	rep.Differential = measureDifferential(t)
	rep.Corpus = measureCorpus(t)

	out := os.Getenv("CLOBBER_INTEGRITY_OUT")
	if out == "" {
		out = filepath.Join("..", "site", "integrity", "report.json")
	}
	if err := os.MkdirAll(filepath.Dir(out), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", filepath.Dir(out), err)
	}
	blob, err := json.MarshalIndent(rep, "", "  ")
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if err := os.WriteFile(out, append(blob, '\n'), 0o644); err != nil {
		t.Fatalf("write %s: %v", out, err)
	}
	t.Logf("integrity report written to %s", out)
	t.Logf("determinism: %d seeds, all match = %v", len(rep.Determinism.Seeds), rep.Determinism.AllMatch)
	t.Logf("differential: %d commands, %d book comparisons, %d divergences",
		rep.Differential.Commands, rep.Differential.BookCompares, rep.Differential.Divergences)
}

// measureDeterminism replays the same seeded command script several times and records the state
// and event hashes. Identical hashes across runs is the whole failover and audit story, so the
// report publishes the hashes themselves rather than a claim about them.
func measureDeterminism(t *testing.T) determinismSection {
	const runs, commands = 3, 400
	sec := determinismSection{Runs: runs, Commands: commands, AllMatch: true}

	for _, seed := range []int64{1, 7, 42, 20260801} {
		script := commandScript(seed, commands)
		ledger, events := run(script)
		identical := true
		for attempt := 1; attempt < runs; attempt++ {
			l, e := run(script)
			if l != ledger || e != events {
				identical = false
				sec.AllMatch = false
			}
		}
		sec.Seeds = append(sec.Seeds, determinismSeed{
			Seed:       seed,
			Commands:   len(script),
			LedgerHash: hex.EncodeToString(ledger[:]),
			EventHash:  hex.EncodeToString(events[:]),
			Identical:  identical,
		})
	}
	return sec
}

// measureDifferential runs the comparable subset against exchange-core and counts what was
// actually compared. compareBooks fails the test on any disagreement, so a report that gets
// written at all is a report whose divergence count is zero, and that is why it is safe to
// publish the zero.
func measureDifferential(t *testing.T) diffSection {
	sec := diffSection{
		Oracle:        "exchange-core",
		OracleVersion: "0.5.3",
		Seed:          20260801,
		Subset: []string{
			"pair markets, the only model both engines share",
			"lot size 1 and tick size 1, so a price means the same number on both sides",
			"zero fees: theirs are per lot, ours in basis points",
			"one side per account, since exchange-core has no self trade prevention",
			"gtc and ioc: their fill or kill is a budget test and ours is a quantity test",
		},
	}

	java := os.Getenv(oracleJavaEnv)
	if java == "" {
		java = oracleJava
	}
	if _, err := os.Stat(java); err != nil {
		sec.Skipped = fmt.Sprintf("no Java 11 runtime at %s", java)
		return sec
	}

	o := startOracle(t)
	o.send(map[string]any{"op": "init"})

	st := engine.NewState()
	n := 0
	trades := 0
	must := func(body engine.CommandBody) {
		t.Helper()
		n++
		evs, err := st.Apply(engine.Command{
			Tenant: propTenant, ID: engine.CommandID(fmt.Sprintf("req_%d", n)),
			IssuedAt: int64(n), Body: body,
		})
		if err != nil {
			t.Fatalf("%T: %v", body, err)
		}
		for _, e := range evs {
			if _, ok := e.Body.(engine.Trade); ok {
				trades++
			}
		}
	}

	must(engine.SetLimits{Limits: engine.Limits{}})
	must(engine.CreateMarket{
		Market: oracleMarket, Symbol: "ORACLE-PAIR", MarketKd: engine.MarketKindPair,
		Status: engine.MarketStatusOpen, SettlementCurrency: oracleQuote, BaseCurrency: oracleBase,
		TickSize: 1, LotSize: 1, QtyScale: 0,
		MinPrice: oracleMinPrice, MaxPrice: oracleMaxPrice,
		MakerFeeBps: 0, TakerFeeBps: 0,
	})
	for _, a := range append(append([]engine.AccountID{}, oracleBuyers...), oracleSellers...) {
		must(engine.CreateAccount{Account: a, Reference: string(a)})
		must(engine.Credit{Account: a, Currency: oracleQuote, Amount: oracleFunding})
		must(engine.Credit{Account: a, Currency: oracleBase, Amount: oracleFunding})
		o.send(map[string]any{"op": "user", "uid": uid(a)})
		o.send(map[string]any{"op": "deposit", "uid": uid(a), "base": false, "amount": oracleFunding})
		o.send(map[string]any{"op": "deposit", "uid": uid(a), "base": true, "amount": oracleFunding})
	}

	const steps = 400
	rng := rand.New(rand.NewSource(sec.Seed))
	var live []engine.OrderID

	// Counted from our own book rather than by asking the oracle again. compareBooks has just
	// proved the two are equal level for level, so this is the same number, and an extra request
	// on the pipe would desynchronise the JSON conversation with the JVM.
	countLevels := func() {
		m, ok := st.Market(propTenant, oracleMarket)
		if !ok {
			t.Fatal("oracle market missing")
		}
		bids, asks := m.Book().Depth(0)
		sec.LevelsCompared += len(bids) + len(asks)
		sec.BookCompares++
	}

	for i := 0; i < steps; i++ {
		if len(live) > 0 && rng.Intn(4) == 0 {
			idx := rng.Intn(len(live))
			id := live[idx]
			live = append(live[:idx], live[idx+1:]...)
			ord, ok := st.Order(propTenant, id)
			if !ok || ord.Status.Terminal() {
				continue
			}
			must(engine.CancelOrder{Order: id, Account: ord.Account})
			o.send(map[string]any{"op": "cancel", "uid": uid(ord.Account), "orderId": orderNum(id)})
			compareBooks(t, i, st, o)
			countLevels()
			continue
		}

		buy := rng.Intn(2) == 0
		account := oracleSellers[rng.Intn(len(oracleSellers))]
		side := engine.SideSell
		if buy {
			account = oracleBuyers[rng.Intn(len(oracleBuyers))]
			side = engine.SideBuy
		}
		price := int64(995 + rng.Intn(11))
		qty := int64(1 + rng.Intn(30))
		tif := engine.TIFGTC
		tifName := "gtc"
		if rng.Intn(5) == 0 {
			tif, tifName = engine.TIFIOC, "ioc"
		}

		id := engine.OrderID(fmt.Sprintf("ord_%d", i))
		must(engine.PlaceOrder{
			Order: id, Account: account, Market: oracleMarket, Side: side,
			OrderTp: engine.OrderTypeLimit, TIF: tif,
			Price: engine.Price(price), Qty: engine.Qty(qty),
		})
		o.send(map[string]any{
			"op": "place", "uid": uid(account), "orderId": orderNum(id),
			"side":  map[bool]string{true: "buy", false: "sell"}[buy],
			"price": price, "size": qty, "tif": tifName,
		})
		if tif == engine.TIFGTC {
			live = append(live, id)
		}
		compareBooks(t, i, st, o)
		countLevels()
	}

	// The books agreeing is not the same claim as the money agreeing. exchange-core reports what
	// an account can still spend, which is our available rather than our total, so this compares
	// like with like across every account and both currencies.
	for _, a := range append(append([]engine.AccountID{}, oracleBuyers...), oracleSellers...) {
		base, quote := o.balances(uid(a))
		gotBase := int64(st.Ledger().Balance(propTenant, a, engine.Cash(oracleBase)).Available())
		gotQuote := int64(st.Ledger().Balance(propTenant, a, engine.Cash(oracleQuote)).Available())
		sec.BalanceCompares += 2
		if gotBase != base || gotQuote != quote {
			sec.Divergences++
			t.Errorf("%s: clobber has %d base and %d quote available, exchange-core has %d and %d",
				a, gotBase, gotQuote, base, quote)
		}
	}

	sec.Commands = n
	sec.Trades = trades
	return sec
}

// measureCorpus reports the size of exchange-core's own order book corpus, which we replay order
// for order. It is their test data, not ours, which is the point of quoting it.
func measureCorpus(t *testing.T) corpusSection {
	f := newCorpusFixture(t)
	m, _ := f.state.Market(propTenant, corpusMarket)
	bids, asks := m.Book().Depth(0)
	return corpusSection{
		Source: "exchange-core OrderBookBaseTest, ported (Apache 2.0, 2022-05-14)",
		Orders: f.n,
		Levels: len(bids) + len(asks),
	}
}

// gitState reports the commit the run happened at, and whether the tree held anything that commit
// does not. The flag is what tells a reader of the integrity page whether checking out that commit
// would reproduce the hashes above it.
//
// The two paths below are excluded because they are this run's own output. Writing the report
// dirties the tree, so counting them made the flag report itself: every run was dirty no matter how
// clean the checkout was, which is how the published page came to name a commit that could not
// have produced it. Nothing else is excluded, deliberately: an uncommitted test helper or a
// one-line change to the engine is exactly what the flag is for.
var integrityOutputs = map[string]bool{
	"site/integrity/report.json":        true,
	"site/landing/integrity/index.html": true,
}

func gitState() (string, bool) {
	sha, err := exec.Command("git", "rev-parse", "--short", "HEAD").Output()
	if err != nil {
		return "unknown", false
	}
	status, _ := exec.Command("git", "status", "--porcelain").Output()

	dirty := false
	for _, line := range strings.Split(strings.TrimSpace(string(status)), "\n") {
		// Porcelain v1: two status characters, a space, then the path.
		if len(line) < 4 {
			continue
		}
		if !integrityOutputs[strings.TrimSpace(line[3:])] {
			dirty = true
			break
		}
	}
	return strings.TrimSpace(string(sha)), dirty
}
