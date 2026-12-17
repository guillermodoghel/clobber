package difftest

import (
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"testing"

	"github.com/clobberhq/clobber/engine"
)

// The frozen behaviour corpus: the guard that makes engine.BehaviourVersion mechanical.
//
// behaviour.go states exactly when the version must be bumped (matching order, fee rounding, hold
// sizing, collateral and settlement arithmetic, which events are emitted and in what order, how a
// seq is assigned, validation that starts accepting or refusing) and when it must not. Nothing
// enforced it. The rule was a comment and the guard was a person's memory, which is the one thing
// the whole BehaviourVersion mechanism exists to stop being true: a behaviour change that nobody
// declares produces a plausible wrong answer with nothing wrong on disk to notice.
//
// What the suite could already catch, and what it could not (checked 2026-09-02):
//
//   - TestDeterminismSameCommandsSameState runs one script four times IN ONE PROCESS. That catches
//     non determinism. It cannot catch a behaviour change: alter the fee rounding and all four runs
//     move together and it stays green.
//   - corpus_test.go pins real semantics with the expected books written out by hand, but it is
//     exchange-core's corpus: pair markets, tick and lot of one, no fees, no ledger, no events and
//     no seq, and none of the binary or scalar mechanics.
//
// So this compares against a value recorded PER BEHAVIOUR VERSION, on disk, in git. Two failures,
// and they are different mistakes with different remedies, so they say different things.
//
// The script is hand written on purpose. A generated or seeded one would change when the generator
// changed, and the test would be measuring the generator rather than the engine.

var updateCorpus = flag.Bool("update-corpus", false,
	"record the corpus hashes for the CURRENT engine.BehaviourVersion (refuses to overwrite)")

const corpusPath = "testdata/behaviour-corpus.json"

type corpusRecord struct {
	Ledger string `json:"ledger"`
	Events string `json:"events"`
	Note   string `json:"note,omitempty"`
}

// behaviourCorpus is a fixed script that touches what the bump rule names. Every line here is a
// behaviour the rule says must not change silently, so adding to it is welcome and reordering it
// is a version bump.
func behaviourCorpus() []engine.CommandBody {
	const (
		usd  = engine.CurrencyCode("USDC")
		btc  = engine.CurrencyCode("BTC")
		bin  = engine.MarketID("mkt_binary")
		scal = engine.MarketID("mkt_scalar")
		pair = engine.MarketID("mkt_pair")
		void = engine.MarketID("mkt_void")
	)
	a, b, c := engine.AccountID("acc_1"), engine.AccountID("acc_2"), engine.AccountID("acc_3")

	s := []engine.CommandBody{
		// Three market kinds, and a fourth binary one that exists only to be voided, so the
		// refund and the fee reversal are covered as well as the payout.
		engine.CreateMarket{
			Market: bin, Symbol: "BIN", MarketKd: engine.MarketKindBinary,
			Status: engine.MarketStatusOpen, SettlementCurrency: usd,
			TickSize: 1, LotSize: 1, QtyScale: 0, MinPrice: 0, MaxPrice: 100,
			MakerFeeBps: -5, TakerFeeBps: 20,
		},
		engine.CreateMarket{
			Market: void, Symbol: "VOID", MarketKd: engine.MarketKindBinary,
			Status: engine.MarketStatusOpen, SettlementCurrency: usd,
			TickSize: 1, LotSize: 1, QtyScale: 0, MinPrice: 0, MaxPrice: 100,
			MakerFeeBps: 10, TakerFeeBps: 30,
		},
		engine.CreateMarket{
			Market: scal, Symbol: "SCAL", MarketKd: engine.MarketKindScalar,
			Status: engine.MarketStatusOpen, SettlementCurrency: usd,
			TickSize: 1, LotSize: 1, QtyScale: 0, MinPrice: 100, MaxPrice: 200,
			MakerFeeBps: 0, TakerFeeBps: 15,
		},
		engine.CreateMarket{
			Market: pair, Symbol: "BTC-USDC", MarketKd: engine.MarketKindPair,
			Status: engine.MarketStatusOpen, SettlementCurrency: usd, BaseCurrency: btc,
			TickSize: 1, LotSize: 1, QtyScale: 0, MinPrice: 1, MaxPrice: 1_000_000,
			MakerFeeBps: 2, TakerFeeBps: 7,
		},
	}
	for _, acct := range []engine.AccountID{a, b, c} {
		s = append(s,
			engine.CreateAccount{Account: acct, Reference: string(acct)},
			engine.Credit{Account: acct, Currency: usd, Amount: 1_000_000},
			engine.Credit{Account: acct, Currency: btc, Amount: 5_000},
		)
	}

	// Binary: a long buyer against a short seller mints contracts, at a price with a remainder so
	// the fee rounding is exercised rather than assumed. Then a partial fill, then the taker.
	s = append(s,
		engine.PlaceOrder{Order: "o_b1", Account: a, Market: bin, Side: engine.SideBuy,
			OrderTp: engine.OrderTypeLimit, TIF: engine.TIFGTC, Price: 37, Qty: 130},
		engine.PlaceOrder{Order: "o_b2", Account: b, Market: bin, Side: engine.SideSell,
			OrderTp: engine.OrderTypeLimit, TIF: engine.TIFGTC, Price: 37, Qty: 45},
		engine.PlaceOrder{Order: "o_b3", Account: c, Market: bin, Side: engine.SideSell,
			OrderTp: engine.OrderTypeLimit, TIF: engine.TIFGTC, Price: 36, Qty: 200},
		// Selling contracts you hold is a transfer, not a mint. a has 175 of them by now.
		engine.PlaceOrder{Order: "o_b4", Account: a, Market: bin, Side: engine.SideSell,
			OrderTp: engine.OrderTypeLimit, TIF: engine.TIFGTC, Price: 39, Qty: 20},
		engine.PlaceOrder{Order: "o_b5", Account: b, Market: bin, Side: engine.SideBuy,
			OrderTp: engine.OrderTypeLimit, TIF: engine.TIFGTC, Price: 41, Qty: 20},
	)

	// Self trade prevention, all three modes, each with the account crossing itself.
	for i, mode := range []engine.SelfTradePrevention{
		engine.STPCancelMaker, engine.STPCancelTaker, engine.STPDecrement,
	} {
		maker := engine.OrderID(fmt.Sprintf("o_stp_m%d", i))
		taker := engine.OrderID(fmt.Sprintf("o_stp_t%d", i))
		s = append(s,
			engine.PlaceOrder{Order: maker, Account: c, Market: bin, Side: engine.SideBuy,
				OrderTp: engine.OrderTypeLimit, TIF: engine.TIFGTC, Price: 30, Qty: 11, STP: mode},
			engine.PlaceOrder{Order: taker, Account: c, Market: bin, Side: engine.SideSell,
				OrderTp: engine.OrderTypeLimit, TIF: engine.TIFGTC, Price: 30, Qty: 7, STP: mode},
		)
	}

	// The modifiers, each of which was a refusal before a version bump made it a behaviour.
	s = append(s,
		engine.PlaceOrder{Order: "o_po", Account: a, Market: bin, Side: engine.SideBuy,
			OrderTp: engine.OrderTypeLimit, TIF: engine.TIFGTC, Price: 90, Qty: 5, PostOnly: true},
		engine.PlaceOrder{Order: "o_ro", Account: b, Market: bin, Side: engine.SideSell,
			OrderTp: engine.OrderTypeLimit, TIF: engine.TIFGTC, Price: 20, Qty: 9_999, ReduceOnly: true},
		engine.PlaceOrder{Order: "o_mk", Account: c, Market: bin, Side: engine.SideBuy,
			OrderTp: engine.OrderTypeMarket, TIF: engine.TIFIOC, Qty: 13, MaxSlippageBps: 250},
		engine.PlaceOrder{Order: "o_fok", Account: a, Market: bin, Side: engine.SideBuy,
			OrderTp: engine.OrderTypeLimit, TIF: engine.TIFFOK, Price: 38, Qty: 10_000},
		// An order that expires, plus the Tick that expires it: the retirement window decides
		// what state a replay ends up holding, which the rule names explicitly.
		engine.PlaceOrder{Order: "o_exp", Account: b, Market: bin, Side: engine.SideBuy,
			OrderTp: engine.OrderTypeLimit, TIF: engine.TIFGTC, Price: 12, Qty: 4,
			ExpiresAt: 50 * 1_000_000},
		engine.CancelOrder{Order: "o_b1", Account: a},
		engine.CancelAll{Account: c},
		engine.Tick{},
	)

	// Scalar: same mechanics, payout normalised inside [min_price, max_price].
	s = append(s,
		engine.PlaceOrder{Order: "o_s1", Account: a, Market: scal, Side: engine.SideBuy,
			OrderTp: engine.OrderTypeLimit, TIF: engine.TIFGTC, Price: 143, Qty: 17},
		engine.PlaceOrder{Order: "o_s2", Account: b, Market: scal, Side: engine.SideSell,
			OrderTp: engine.OrderTypeLimit, TIF: engine.TIFGTC, Price: 143, Qty: 17},
	)

	// Pair: plain spot, you must hold the asset you sell, and it never resolves.
	s = append(s,
		engine.PlaceOrder{Order: "o_p1", Account: a, Market: pair, Side: engine.SideSell,
			OrderTp: engine.OrderTypeLimit, TIF: engine.TIFGTC, Price: 61, Qty: 30},
		engine.PlaceOrder{Order: "o_p2", Account: b, Market: pair, Side: engine.SideBuy,
			OrderTp: engine.OrderTypeLimit, TIF: engine.TIFGTC, Price: 61, Qty: 30},
		// And the refusal: c sells more BTC than it holds.
		engine.PlaceOrder{Order: "o_p3", Account: c, Market: pair, Side: engine.SideSell,
			OrderTp: engine.OrderTypeLimit, TIF: engine.TIFGTC, Price: 61, Qty: 1_000_000},
	)

	// The three resolutions: a payout, a scalar value, and a void with its fee reversal.
	open := engine.MarketStatusOpen
	return append(s,
		engine.UpdateMarket{Market: bin, Status: &open},
		engine.ResolveMarket{Market: bin,
			Outcome: engine.Outcome{Kind: engine.OutcomeYes}, CancelResting: true},
		engine.UpdateMarket{Market: scal, Status: &open},
		engine.ResolveMarket{Market: scal,
			Outcome: engine.Outcome{Kind: engine.OutcomeScalar, Value: 172}, CancelResting: true},
		engine.PlaceOrder{Order: "o_v1", Account: a, Market: void, Side: engine.SideBuy,
			OrderTp: engine.OrderTypeLimit, TIF: engine.TIFGTC, Price: 55, Qty: 23},
		engine.PlaceOrder{Order: "o_v2", Account: b, Market: void, Side: engine.SideSell,
			OrderTp: engine.OrderTypeLimit, TIF: engine.TIFGTC, Price: 55, Qty: 23},
		engine.UpdateMarket{Market: void, Status: &open},
		engine.ResolveMarket{Market: void,
			Outcome: engine.Outcome{Kind: engine.OutcomeVoid}, CancelResting: true},
	)
}

func readCorpus(t *testing.T) map[string]corpusRecord {
	t.Helper()
	raw, err := os.ReadFile(corpusPath)
	if os.IsNotExist(err) {
		return map[string]corpusRecord{}
	}
	if err != nil {
		t.Fatalf("reading %s: %v", corpusPath, err)
	}
	var m map[string]corpusRecord
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatalf("parsing %s: %v", corpusPath, err)
	}
	return m
}

func TestBehaviourCorpus(t *testing.T) {
	ledger, events := run(behaviourCorpus())
	gotLedger, gotEvents := hex.EncodeToString(ledger[:]), hex.EncodeToString(events[:])
	version := fmt.Sprintf("%d", engine.BehaviourVersion)
	recorded := readCorpus(t)

	if *updateCorpus {
		if old, ok := recorded[version]; ok {
			t.Fatalf("BehaviourVersion %s already has recorded hashes (%s...). Refusing to "+
				"overwrite: if the engine's behaviour changed, the version has to change with it, "+
				"and if it did not, this run disagrees with the recorded one for a reason worth "+
				"finding. Delete the entry by hand only if you are certain the recorded value was "+
				"wrong.", version, old.Ledger[:12])
		}
		recorded[version] = corpusRecord{Ledger: gotLedger, Events: gotEvents,
			Note: "recorded by go test ./difftest/ -run TestBehaviourCorpus -update-corpus"}
		keys := make([]string, 0, len(recorded))
		for k := range recorded {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		out, err := json.MarshalIndent(recorded, "", "  ")
		if err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Dir(corpusPath), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(corpusPath, append(out, '\n'), 0o644); err != nil {
			t.Fatal(err)
		}
		t.Logf("recorded BehaviourVersion %s: ledger %s events %s", version, gotLedger, gotEvents)
		return
	}

	want, ok := recorded[version]
	if !ok {
		t.Fatalf("BehaviourVersion %s has no recorded corpus hash.\n"+
			"If you just bumped the version, record it:\n"+
			"    go test ./difftest/ -run TestBehaviourCorpus -update-corpus\n"+
			"and commit %s with the behaviour.go paragraph that explains the bump.",
			version, corpusPath)
	}
	if want.Ledger != gotLedger || want.Events != gotEvents {
		t.Fatalf("the corpus moved and engine.BehaviourVersion did not.\n"+
			"  ledger  want %s\n          got  %s\n"+
			"  events  want %s\n          got  %s\n\n"+
			"You changed what the engine DOES with a command: matching, fee or hold arithmetic, "+
			"settlement, which events are emitted or in what order, how a seq is assigned, or a "+
			"validation that now accepts or refuses what it did not. Either bump "+
			"engine.BehaviourVersion with its paragraph in engine/behaviour.go and record the new "+
			"hashes, or revert the change. Do not edit %s to match.",
			want.Ledger, gotLedger, want.Events, gotEvents, corpusPath)
	}
}

// The corpus is worth nothing if the script does not actually exercise the engine, so this is the
// canary on the canary: a different script must produce a different answer.
func TestBehaviourCorpusIsNotConstant(t *testing.T) {
	ledger, events := run(behaviourCorpus())
	short := behaviourCorpus()
	short = short[:len(short)-1] // one fewer resolution
	otherLedger, otherEvents := run(short)
	if ledger == otherLedger && events == otherEvents {
		t.Fatal("dropping the last command changed nothing, so this corpus proves nothing")
	}
}
