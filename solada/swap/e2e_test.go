package swap

import (
	"bufio"
	"context"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/clobberhq/clobber/solada"
	"github.com/clobberhq/clobber/solada/clobber"
	"github.com/clobberhq/clobber/solada/fake"
)

// The end to end test: a real clobberd, built from the repo it lives next to,
// serving a real pair market, with the two chains faked. It is the only test
// here that proves the daemon is a Clobber client and not a client of its own
// idea of Clobber: the decimal strings, the idempotency keys, the account
// header, the hold arithmetic behind a buy and the fee that comes out of the
// proceeds are all the gateway's, not this package's.
//
// It skips rather than fails when the binary cannot be built, so a checkout
// without a Go toolchain for the core module still runs the rest of the suite.

var (
	clobberdOnce sync.Once
	clobberdPath string
	clobberdErr  error
)

func buildClobberd(t *testing.T) string {
	t.Helper()
	clobberdOnce.Do(func() {
		root, err := filepath.Abs(filepath.Join("..", ".."))
		if err != nil {
			clobberdErr = err
			return
		}
		if _, err := os.Stat(filepath.Join(root, "cmd", "clobberd")); err != nil {
			clobberdErr = err
			return
		}
		out := filepath.Join(t.TempDir(), "clobberd")
		if runtime.GOOS == "windows" {
			out += ".exe"
		}
		cmd := exec.Command("go", "build", "-o", out, "./cmd/clobberd")
		cmd.Dir = root
		if combined, err := cmd.CombinedOutput(); err != nil {
			clobberdErr = err
			t.Logf("building clobberd: %v\n%s", err, combined)
			return
		}
		clobberdPath = out
	})
	if clobberdErr != nil {
		t.Skipf("clobberd could not be built here, skipping the end to end test: %v", clobberdErr)
	}
	return clobberdPath
}

// The address the cell serves on, read off its start log. clobberd logs structured JSON since
// the logging change, so the line is the one whose message ends in "serving" and the address is its
// addr field; the prose form is what older binaries printed and is still accepted, so this
// test works against either.
var (
	servingJSON  = regexp.MustCompile(`"message":"[^"]*\bserving"`)
	servingAddr  = regexp.MustCompile(`"addr":"([0-9.]+:[0-9]+)"`)
	servingProse = regexp.MustCompile(`serving on ([0-9.]+:[0-9]+)`)
)

// servingAddress reports the address one start log line announces, or "" when it is not the
// line that announces one.
func servingAddress(line string) string {
	if servingJSON.MatchString(line) {
		if m := servingAddr.FindStringSubmatch(line); m != nil {
			return m[1]
		}
		return ""
	}
	if m := servingProse.FindStringSubmatch(line); m != nil {
		return m[1]
	}
	return ""
}

// startClobberd runs one cell all in one, on a port the kernel picks, and
// returns its base URL and the admin key its bootstrap minted.
func startClobberd(t *testing.T) (baseURL, key string) {
	t.Helper()
	bin := buildClobberd(t)
	journal := t.TempDir()
	cmd := exec.Command(bin, "-journal", journal, "-listen", "127.0.0.1:0", "-bootstrap", "env_demo")
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatalf("starting clobberd: %v", err)
	}
	t.Cleanup(func() {
		_ = cmd.Process.Signal(os.Interrupt)
		done := make(chan struct{})
		go func() { _, _ = cmd.Process.Wait(); close(done) }()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			_ = cmd.Process.Kill()
		}
	})

	keyCh, addrCh := make(chan string, 1), make(chan string, 1)
	go func() {
		s := bufio.NewScanner(stdout)
		for s.Scan() {
			if line := strings.TrimSpace(s.Text()); strings.HasPrefix(line, "ck_") {
				keyCh <- line
				return
			}
		}
	}()
	go func() {
		s := bufio.NewScanner(stderr)
		for s.Scan() {
			line := s.Text()
			if addr := servingAddress(line); addr != "" {
				addrCh <- addr
			}
			t.Logf("clobberd: %s", line)
		}
	}()

	select {
	case key = <-keyCh:
	case <-time.After(30 * time.Second):
		t.Fatal("clobberd never printed a bootstrap key")
	}
	select {
	case addr := <-addrCh:
		return "http://" + addr, key
	case <-time.After(30 * time.Second):
		t.Fatal("clobberd never reported the address it serves on")
	}
	return "", ""
}

func TestEndToEndAgainstARealClobberd(t *testing.T) {
	if testing.Short() {
		t.Skip("the end to end test builds and runs clobberd")
	}
	baseURL, key := startClobberd(t)
	ctx := context.Background()
	// One key does for the test: roles are a ladder and an admin key can trade.
	api := clobber.New(baseURL, key)

	// The corridor, set up exactly as a bootstrap would: two currencies and one
	// pair market. A pair market's lot has to carry exactly the base currency's
	// decimals and tick times lot has to land on the settlement grid, which is
	// what fixes SOL at this scale.
	if _, err := api.CreateCurrency(ctx, "SOL", solCurrencyScale, "cur-sol"); err != nil {
		t.Fatalf("creating SOL: %v", err)
	}
	if _, err := api.CreateCurrency(ctx, "ADA", adaCurrencyScale, "cur-ada"); err != nil {
		t.Fatalf("creating ADA: %v", err)
	}
	if _, err := api.CreateMarket(ctx, clobber.CreateMarketRequest{
		Symbol: "SOL-ADA", Kind: "pair", TickSize: "0.01",
		LotSize:            clobber.FormatMinor(1, solCurrencyScale),
		SettlementCurrency: "ADA", BaseCurrency: "SOL", MaxPrice: "10000",
		TakerFeeBps: 20, MakerFeeBps: -5,
	}, "mkt-sol-ada"); err != nil {
		t.Fatalf("creating the market: %v", err)
	}

	// A market maker rests an ask, which is the liquidity the swap will lift.
	mm, err := api.CreateAccount(ctx, "solada-mm", "acct-mm")
	if err != nil {
		t.Fatalf("creating the maker: %v", err)
	}
	if _, err := api.Credit(ctx, mm.ID, "SOL", 100_000, solCurrencyScale, "faucet", "mm-sol"); err != nil {
		t.Fatalf("funding the maker with SOL: %v", err)
	}
	if _, err := api.Credit(ctx, mm.ID, "ADA", 1_000_000_000, adaCurrencyScale, "faucet", "mm-ada"); err != nil {
		t.Fatalf("funding the maker with ADA: %v", err)
	}
	ask, err := api.PlaceOrder(ctx, mm.ID, clobber.OrderRequest{
		Market: "SOL-ADA", Side: "sell", Type: "limit",
		PriceMinor: 12_340_000, QtyMinor: 10_000,
		PriceScale: adaCurrencyScale, QtyScale: solCurrencyScale,
	}, "mm-ask-1")
	if err != nil {
		t.Fatalf("resting the ask: %v", err)
	}
	if ask.Status != "open" {
		t.Fatalf("the maker's ask is %s, want open", ask.Status)
	}
	bid, err := api.PlaceOrder(ctx, mm.ID, clobber.OrderRequest{
		Market: "SOL-ADA", Side: "buy", Type: "limit",
		PriceMinor: 12_300_000, QtyMinor: 10_000,
		PriceScale: adaCurrencyScale, QtyScale: solCurrencyScale,
	}, "mm-bid-1")
	if err != nil {
		t.Fatalf("resting the bid: %v", err)
	}
	if bid.Status != "open" {
		t.Fatalf("the maker's bid is %s, want open", bid.Status)
	}

	// The daemon, with both chains faked and everything else real.
	sol, ada := fake.New(solada.ChainSolana), fake.New(solada.ChainCardano)
	store, err := Open(filepath.Join(t.TempDir(), "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	market, err := DiscoverMarket(ctx, api, "SOL-ADA")
	if err != nil {
		t.Fatalf("discovering the market: %v", err)
	}
	if market.BaseScale != solCurrencyScale || market.TickMinor != 10_000 || market.TakerFeeBps != 20 {
		t.Fatalf("the market resolved to %+v", market)
	}
	now := time.Now().UTC()
	orch, err := New(Config{
		Store: store, Market: market, Admin: api, Trading: api,
		Chains: map[solada.Chain]ChainSet{
			solada.ChainSolana: {
				Chain: solada.ChainSolana, Currency: "SOL", Scale: solada.ScaleSOL, Confirmations: 1,
				MinMinor: 1, MinPayoutMinor: 1, Watcher: sol, Executor: sol, Addresses: sol,
			},
			solada.ChainCardano: {
				Chain: solada.ChainCardano, Currency: "ADA", Scale: solada.ScaleADA, Confirmations: 15,
				MinMinor: 1, MinPayoutMinor: 1, Watcher: ada, Executor: ada, Addresses: ada,
			},
		},
		SlippageBps: 50, SwapTTL: time.Hour, QuoteTTL: 0,
		Now: func() time.Time { return now },
		Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatalf("building the orchestrator: %v", err)
	}

	// A visitor swaps 100 ADA for SOL.
	sw, err := orch.Create(ctx, CreateRequest{Direction: ADAToSOL, ToAddress: "user-sol-wallet"})
	if err != nil {
		t.Fatalf("creating the swap: %v", err)
	}
	if sw.Quote.Ask != "12.340000" || sw.Quote.Bid != "12.300000" {
		t.Fatalf("the quote came off the live book as %+v", sw.Quote)
	}
	deposit := int64(100_000_000)
	depositChain, err := ToChainMinor(deposit, adaCurrencyScale, solada.ScaleADA)
	if err != nil {
		t.Fatal(err)
	}
	txid := ada.Deposit(sw.DepositAddress, depositChain)

	var final Swap
	for i := 0; i < 10; i++ {
		if got, _ := orch.Get(sw.ID); got.State.Terminal() {
			final = got
			break
		}
		if err := orch.Step(ctx); err != nil {
			t.Fatalf("step %d: %v", i, err)
		}
	}
	if final.State != StateDone {
		got, _ := orch.Get(sw.ID)
		t.Fatalf("the swap ended %s (%s)", got.State, got.FailReason)
	}

	// What the engine actually did, read back from the engine.
	if final.CreditedMinor != deposit {
		t.Errorf("credited %d, want the whole deposit", final.CreditedMinor)
	}
	order, err := api.Order(ctx, final.Account, final.OrderID)
	if err != nil {
		t.Fatalf("reading the order back: %v", err)
	}
	// The read's fills array is empty by design on a cell with no projection
	// (the engine keeps aggregates, the per-execution detail is the query
	// side's job), so the aggregates are what this asserts on.
	if order.Status != "filled" && order.Status != "expired" {
		t.Errorf("an ioc ends filled or expired, got %q", order.Status)
	}
	filled, err := clobber.ParseMinor(order.FilledQty, solCurrencyScale)
	if err != nil {
		t.Fatal(err)
	}
	if filled != final.FilledQtyMinor {
		t.Errorf("the engine says %d filled, the swap recorded %d", filled, final.FilledQtyMinor)
	}
	// The swap took the maker's ask at 12.34, better than the limit of 12.41
	// it was willing to pay, which is what the slippage allowance is for.
	if !strings.HasPrefix(final.Rate, "12.34") {
		t.Errorf("the swap filled at %q, want the resting ask at 12.34", final.Rate)
	}
	if final.LimitMinor != 12_410_000 {
		t.Errorf("the limit was %d, want the ask widened by 50 bps and rounded onto the tick", final.LimitMinor)
	}

	balances, err := api.Balances(ctx, final.Account)
	if err != nil {
		t.Fatalf("reading the swap account: %v", err)
	}
	for _, b := range balances {
		if b.Currency == "SOL" {
			v, err := clobber.ParseMinor(b.Total, solCurrencyScale)
			if err != nil {
				t.Fatal(err)
			}
			if v != 0 {
				t.Errorf("the swap account kept %s SOL: everything it bought has to leave", b.Total)
			}
		}
	}
	// The payout went out once, on the other chain, for what the fill produced.
	wantChain, err := ToChainMinor(final.PayoutMinor, solCurrencyScale, solada.ScaleSOL)
	if err != nil {
		t.Fatal(err)
	}
	amount, to, state, ok := sol.Paid("wd-" + sw.ID)
	if !ok || amount != wantChain || to != "user-sol-wallet" || state != solada.PayoutFinal {
		t.Fatalf("payout %d to %q state %s, want %d final", amount, to, state, wantChain)
	}
	if sol.SendCalls["wd-"+sw.ID] != 1 {
		t.Errorf("Send was called %d times", sol.SendCalls["wd-"+sw.ID])
	}
	if final.DepositTxID != txid {
		t.Errorf("deposit txid %q", final.DepositTxID)
	}

	// The book moved: the maker's ask is gone or smaller.
	book, err := api.BookAt(ctx, "SOL-ADA", 5)
	if err != nil {
		t.Fatalf("reading the book: %v", err)
	}
	if askPrice, askSize, ok := book.BestAsk(); ok && askPrice == "12.340000" {
		left, err := clobber.ParseMinor(askSize, solCurrencyScale)
		if err != nil {
			t.Fatal(err)
		}
		if left >= 10_000 {
			t.Errorf("the resting ask still shows %s: the swap did not trade against it", askSize)
		}
	}

	// And a replay of the same deposit changes nothing: the identity dedupes.
	before := final
	if err := orch.Step(ctx); err != nil {
		t.Fatalf("an extra step after the swap is done: %v", err)
	}
	after, _ := orch.Get(sw.ID)
	if after.PayoutMinor != before.PayoutMinor || after.State != StateDone {
		t.Errorf("a step after done changed the swap: %+v", after)
	}
}
