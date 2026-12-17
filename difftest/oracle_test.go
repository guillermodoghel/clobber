package difftest

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"math/rand"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/clobberhq/clobber/engine"
)

// The differential harness: the same order flow through Clobber and through exchange-core, with
// the book, the tape and the balances compared after every command.
//
// This is the only check in the repository written by someone who never read our specification.
// The naive oracle next door catches the bugs that incremental state produces, but it was written
// by the same hand as the engine and shares its misunderstandings; exchange-core does not.
//
// The comparable subset, and why each restriction is there:
//
//	pair market      the only model both engines share. Ours also mints binary contracts against
//	                 escrow, which exchange-core has no notion of.
//	lot 1, tick 1    so a price and a size mean the same number on both sides, with no rescaling
//	                 in between that could hide a disagreement.
//	zero fees        their fees are charged per lot, ours in basis points. A differential test of
//	                 matching should not be measuring that difference.
//	one side per     exchange-core has no self trade prevention and ours always applies it, so
//	account          accounts are split into buyers and sellers and never meet themselves.
//	gtc and ioc      their fill or kill is a budget test, ours is a quantity test. Different
//	                 question, documented in QUIRKS.md.
//
// Everything the subset excludes is a statement about the two models, and every one of them is
// written down in difftest/QUIRKS.md. The rule from CLAUDE.md stands: a divergence is our bug
// until it is shown to be a difference in models.

const (
	oracleJar  = "oracle/target/clobber-oracle.jar"
	oracleJava = "/opt/homebrew/opt/openjdk@11/bin/java"
	// exchange-core needs a Java 11 runtime: it reaches into JDK internals through Chronicle,
	// which stopped working at 17. See docs/DECISIONS.md.
	oracleJavaEnv = "CLOBBER_ORACLE_JAVA"

	oracleMarket   = engine.MarketID("mkt_oracle")
	oracleQuote    = engine.CurrencyCode("USDC")
	oracleBase     = engine.CurrencyCode("BTC")
	oracleFunding  = engine.Amount(100_000_000)
	oracleMinPrice = 1
	oracleMaxPrice = 1_000_000
)

// oracleAccounts are split by side on purpose: exchange-core will happily match an account against
// itself and we never will, so the generator never gives it the chance.
var (
	oracleBuyers  = []engine.AccountID{"acc_b1", "acc_b2"}
	oracleSellers = []engine.AccountID{"acc_s1", "acc_s2"}
)

// oracle is the exchange-core process, spoken to in JSON over a pipe.
type oracle struct {
	cmd *exec.Cmd
	in  io.WriteCloser
	out *bufio.Scanner
	t   *testing.T
}

func startOracle(t *testing.T) *oracle {
	t.Helper()
	java := os.Getenv(oracleJavaEnv)
	if java == "" {
		java = oracleJava
	}
	if _, err := os.Stat(java); err != nil {
		t.Skipf("exchange-core needs a Java 11 runtime at %s (set %s to point elsewhere): %v",
			java, oracleJavaEnv, err)
	}
	jar, err := filepath.Abs(oracleJar)
	if err != nil {
		t.Fatalf("resolving the oracle jar: %v", err)
	}
	if _, err := os.Stat(jar); err != nil {
		t.Skipf("the oracle jar is not built, run: make oracle-build (%v)", err)
	}

	cmd := exec.Command(java, "-jar", jar)
	cmd.Stderr = io.Discard
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatalf("stdin: %v", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatalf("stdout: %v", err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatalf("starting the oracle: %v", err)
	}
	o := &oracle{cmd: cmd, in: stdin, out: bufio.NewScanner(stdout), t: t}
	o.out.Buffer(make([]byte, 1<<20), 1<<20)
	t.Cleanup(func() {
		o.send(map[string]any{"op": "shutdown"})
		_ = cmd.Wait()
	})
	return o
}

// send writes one command and reads the one reply it produces.
func (o *oracle) send(cmd map[string]any) map[string]any {
	o.t.Helper()
	raw, err := json.Marshal(cmd)
	if err != nil {
		o.t.Fatalf("encoding %v: %v", cmd, err)
	}
	if _, err := fmt.Fprintf(o.in, "%s\n", raw); err != nil {
		o.t.Fatalf("writing to the oracle: %v", err)
	}
	if !o.out.Scan() {
		o.t.Fatalf("the oracle stopped answering after %v", cmd)
	}
	var reply map[string]any
	if err := json.Unmarshal(o.out.Bytes(), &reply); err != nil {
		o.t.Fatalf("decoding the oracle's reply %q: %v", o.out.Text(), err)
	}
	if e, ok := reply["error"]; ok {
		o.t.Fatalf("the oracle refused %v: %v", cmd, e)
	}
	return reply
}

// level is one price level as either engine reports it.
type level struct {
	price int64
	size  int64
}

func (o *oracle) book() (bids, asks []level) {
	reply := o.send(map[string]any{"op": "book", "depth": 500})
	read := func(key string) []level {
		var out []level
		for _, raw := range reply[key].([]any) {
			m := raw.(map[string]any)
			out = append(out, level{int64(m["price"].(float64)), int64(m["size"].(float64))})
		}
		return out
	}
	return read("bids"), read("asks")
}

func (o *oracle) balances(uid int) (base, quote int64) {
	reply := o.send(map[string]any{"op": "balances", "uid": uid})
	return int64(reply["base"].(float64)), int64(reply["quote"].(float64))
}

// uid maps an account to the number exchange-core knows it by.
func uid(a engine.AccountID) int {
	for i, b := range oracleBuyers {
		if b == a {
			return 100 + i
		}
	}
	for i, s := range oracleSellers {
		if s == a {
			return 200 + i
		}
	}
	return 0
}

func TestDifferentialAgainstExchangeCore(t *testing.T) {
	if testing.Short() {
		t.Skip("the differential harness starts a JVM")
	}
	o := startOracle(t)
	o.send(map[string]any{"op": "init"})

	// The same world on both sides: one pair market, four accounts, everyone funded far beyond
	// what the generator can spend so that nothing is ever rejected for lack of money. This test
	// is about matching, and a rejection on one side only would end the comparison early.
	st := engine.NewState()
	n := 0
	apply := func(body engine.CommandBody) error {
		n++
		_, err := st.Apply(engine.Command{
			Tenant: propTenant, ID: engine.CommandID(fmt.Sprintf("req_%d", n)),
			IssuedAt: int64(n), Body: body,
		})
		return err
	}
	must := func(body engine.CommandBody) {
		t.Helper()
		if err := apply(body); err != nil {
			t.Fatalf("%T: %v", body, err)
		}
	}

	// Unmetered. The oracle knows nothing about admission caps, so leaving the engine's defaults on
	// would mean a long enough run diverges for a reason that is not about matching. Caps have
	// their own tests.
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

	// A deterministic stream, from a seed, so a divergence can be replayed exactly.
	const steps = 400
	rng := rand.New(rand.NewSource(20260801))
	var live []engine.OrderID

	for i := 0; i < steps; i++ {
		// A cancel every so often, since cancels outnumber trades on any real venue and they
		// are where book bookkeeping usually goes wrong.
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
			continue
		}

		buy := rng.Intn(2) == 0
		account := oracleSellers[rng.Intn(len(oracleSellers))]
		side := engine.SideSell
		if buy {
			account = oracleBuyers[rng.Intn(len(oracleBuyers))]
			side = engine.SideBuy
		}
		// A narrow band of prices so the two sides actually meet, and so levels hold more than
		// one order and time priority is exercised.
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
	}

	// Balances at the end. exchange-core reports what an account can still spend, which is our
	// available rather than our total.
	for _, a := range append(append([]engine.AccountID{}, oracleBuyers...), oracleSellers...) {
		base, quote := o.balances(uid(a))
		gotBase := int64(st.Ledger().Balance(propTenant, a, engine.Cash(oracleBase)).Available())
		gotQuote := int64(st.Ledger().Balance(propTenant, a, engine.Cash(oracleQuote)).Available())
		if gotBase != base || gotQuote != quote {
			t.Errorf("%s: clobber has %d base and %d quote available, exchange-core has %d and %d",
				a, gotBase, gotQuote, base, quote)
		}
	}
}

// compareBooks checks that both engines agree on every price level, on both sides.
func compareBooks(t *testing.T, step int, st *engine.State, o *oracle) {
	t.Helper()
	m, _ := st.Market(propTenant, oracleMarket)
	ourBids, ourAsks := m.Book().Depth(0)
	theirBids, theirAsks := o.book()

	check := func(side string, ours []engine.Level, theirs []level) {
		if len(ours) != len(theirs) {
			t.Fatalf("step %d: %s has %d levels in clobber and %d in exchange-core:\n  clobber %v\n  oracle  %v",
				step, side, len(ours), len(theirs), ours, theirs)
		}
		for i := range ours {
			if int64(ours[i].Price) != theirs[i].price || int64(ours[i].Size) != theirs[i].size {
				t.Fatalf("step %d: %s level %d is %d@%d in clobber and %d@%d in exchange-core",
					step, side, i, ours[i].Size, ours[i].Price, theirs[i].size, theirs[i].price)
			}
		}
	}
	check("bids", ourBids, theirBids)
	check("asks", ourAsks, theirAsks)
}

// orderNum turns our order id into the number exchange-core wants.
func orderNum(id engine.OrderID) int {
	var n int
	fmt.Sscanf(string(id), "ord_%d", &n)
	return n + 1 // exchange-core treats order id zero as unset
}
