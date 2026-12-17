package monitor

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/clobberhq/clobber/solada"
	"github.com/clobberhq/clobber/solada/cardano"
	"github.com/clobberhq/clobber/solada/clobber"
	"github.com/clobberhq/clobber/solada/solana"
	"github.com/clobberhq/clobber/solada/swap"
)

// No test in this package touches the network: Clobber, the Solana RPC and
// Blockfrost are all httptest servers, and the state file is a temp directory.

// solVault is a valid base58 Solana pubkey, used as the vault address.
const solVault = "So11111111111111111111111111111111111111112"

// adaVault is the Cardano vault address. The fake Blockfrost does not validate
// it; the real one does, and that is the real one's job.
const adaVault = "addr_test1vqqsolada000000000000000000000000000000000000000000"

var testNow = time.Unix(1_700_000_000, 0).UTC()

// fakeClobber serves the two read endpoints the monitor uses.
type fakeClobber struct {
	t *testing.T

	mu       sync.Mutex
	accounts map[string][]clobber.Account // reference -> the answer to a lookup
	balances map[string][]clobber.Balance // account id -> balances
	fail     map[string]bool              // account id -> answer 500
	calls    map[string]int               // path -> count
}

func newFakeClobber(t *testing.T) (*fakeClobber, *clobber.Client) {
	t.Helper()
	f := &fakeClobber{
		t:        t,
		accounts: map[string][]clobber.Account{},
		balances: map[string][]clobber.Balance{},
		fail:     map[string]bool{},
		calls:    map[string]int{},
	}
	srv := httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(srv.Close)
	// One attempt: a test that retries a deliberate 500 three times is a test
	// that waits for no reason.
	return f, clobber.New(srv.URL, "ck_test", clobber.WithMaxAttempts(1))
}

func (f *fakeClobber) account(ref, id string, rows ...clobber.Balance) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.accounts[ref] = []clobber.Account{{ID: id, Reference: ref}}
	f.balances[id] = rows
}

func (f *fakeClobber) count(path string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls[path]
}

func (f *fakeClobber) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	f.calls[r.URL.Path]++
	f.mu.Unlock()

	w.Header().Set("Content-Type", "application/json")
	switch {
	case r.URL.Path == "/v1/accounts":
		f.mu.Lock()
		data := f.accounts[r.URL.Query().Get("reference")]
		f.mu.Unlock()
		_ = json.NewEncoder(w).Encode(struct {
			Data []clobber.Account `json:"data"`
		}{data})
	case strings.HasPrefix(r.URL.Path, "/v1/accounts/") && strings.HasSuffix(r.URL.Path, "/balances"):
		id := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/v1/accounts/"), "/balances")
		f.mu.Lock()
		rows, broken := f.balances[id], f.fail[id]
		f.mu.Unlock()
		if broken {
			w.WriteHeader(http.StatusInternalServerError)
			fmt.Fprint(w, `{"error":{"code":"internal","message":"no"}}`)
			return
		}
		_ = json.NewEncoder(w).Encode(struct {
			Account  string            `json:"account"`
			Balances []clobber.Balance `json:"balances"`
		}{id, rows})
	default:
		http.NotFound(w, r)
	}
}

// fakeSolanaRPC answers getBalance with a fixed number of lamports.
func fakeSolanaRPC(t *testing.T, lamports uint64) *solana.Watcher {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var req struct {
			Method string `json:"method"`
		}
		_ = json.Unmarshal(body, &req)
		if req.Method != "getBalance" {
			t.Errorf("fake rpc: unexpected method %q", req.Method)
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"jsonrpc":"2.0","id":1,"result":{"context":{"slot":9},"value":%d}}`, lamports)
	}))
	t.Cleanup(srv.Close)
	watcher, err := solana.NewWatcher(solana.WatcherConfig{RPCURL: srv.URL})
	if err != nil {
		t.Fatalf("NewWatcher: %v", err)
	}
	return watcher
}

// fakeBlockfrost answers the address endpoint with a fixed lovelace balance,
// alongside a native asset the reader must ignore.
func fakeBlockfrost(t *testing.T, lovelace int64) *cardano.Client {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.URL.Path, "/addresses/") {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"address":"%s","amount":[{"unit":"asset1solada","quantity":"7"},{"unit":"lovelace","quantity":"%d"}]}`,
			strings.TrimPrefix(r.URL.Path, "/addresses/"), lovelace)
	}))
	t.Cleanup(srv.Close)
	client, err := cardano.NewClient("preprodTestKey", cardano.WithBaseURL(srv.URL))
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	return client
}

// testStore is a real state file with the swaps a test names.
func testStore(t *testing.T, swaps ...swap.Swap) *swap.Store {
	t.Helper()
	store, err := swap.Open(filepath.Join(t.TempDir(), "soladad-state.json"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	err = store.Mutate(func(f *swap.File) error {
		for _, sw := range swaps {
			copied := sw
			f.Swaps[sw.ID] = &copied
		}
		return nil
	})
	if err != nil {
		t.Fatalf("Mutate: %v", err)
	}
	return store
}

func quiet() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

// find returns the series with that name and exactly those tags, or nil.
func find(all []series, name string, tags ...string) *series {
	for i := range all {
		s := all[i]
		if s.name != name || len(s.tags) != len(tags) {
			continue
		}
		match := true
		for j := range tags {
			if s.tags[j] != tags[j] {
				match = false
			}
		}
		if match {
			return &all[i]
		}
	}
	return nil
}

func value(t *testing.T, all []series, name string, tags ...string) float64 {
	t.Helper()
	s := find(all, name, tags...)
	if s == nil {
		t.Fatalf("no series %s%v in %v", name, tags, names(all))
	}
	return s.value
}

func names(all []series) []string {
	out := make([]string, 0, len(all))
	for _, s := range all {
		out = append(out, s.name+"{"+strings.Join(s.tags, ",")+"}")
	}
	return out
}

// corridorFixture is the whole picture wired once: SOL short of its ledger, ADA
// comfortably ahead of it.
func corridorFixture(t *testing.T) (*Monitor, *fakeClobber) {
	t.Helper()
	api, client := newFakeClobber(t)
	// The market maker: 0.100 SOL and 9000 ADA.
	api.account("solada-mm", "acct_mm",
		clobber.Balance{Currency: "SOL", Total: "0.100", Held: "0.000", Available: "0.100"},
		clobber.Balance{Currency: "ADA", Total: "9000.000000", Held: "0.000000", Available: "9000.000000"},
	)
	// One swap account with a remainder in it, plus a currency the corridor
	// does not carry, which must not land in any total.
	api.account("solada-sw_done", "acct_done",
		clobber.Balance{Currency: "SOL", Total: "0.050", Held: "0.000", Available: "0.050"},
		clobber.Balance{Currency: "ADA", Total: "40.500000", Held: "10.000000", Available: "30.500000"},
		clobber.Balance{Currency: "USD", Total: "1000.00", Held: "0.00", Available: "1000.00"},
	)

	watcher := fakeSolanaRPC(t, 90_000_000) // 90 minor units of SOL at scale 3
	blockfrost := fakeBlockfrost(t, 10_040_000_000)

	store := testStore(t,
		swap.Swap{ID: "sw_done", State: swap.StateDone, Account: "acct_done"},
		swap.Swap{ID: "sw_wait", State: swap.StateAwaitingDeposit, Account: ""},
		swap.Swap{ID: "sw_old", State: swap.StateExpired, Account: ""},
	)

	m, err := New(Config{
		Corridor: "SOL-ADA",
		Currencies: []Currency{
			{Code: "SOL", Chain: solada.ChainSolana, Scale: 3, Vault: func(ctx context.Context) (int64, error) {
				return watcher.Balance(ctx, solVault)
			}, Escrow: func(ctx context.Context) (int64, error) {
				// Both legs run in escrow mode in production; an empty escrow
				// between swaps is the common case, and it exercises the
				// dashboard's own coverage checks (dashboard_test.go) without
				// disturbing this fixture's existing margin assertions.
				return 0, nil
			}},
			{Code: "ADA", Chain: solada.ChainCardano, Scale: 6, Vault: func(ctx context.Context) (int64, error) {
				return blockfrost.AddressLovelace(ctx, adaVault)
			}, Escrow: func(ctx context.Context) (int64, error) {
				return 0, nil
			}},
		},
		MMRefs: []string{"solada-mm"},
		Swaps:  store,
		Ledger: client,
		Quote: func(context.Context) (swap.Quote, int64, error) {
			return swap.Quote{Bid: "455.000000", Ask: "465.000000"}, 220, nil
		},
		LastPolls: func() map[solada.Chain]time.Time {
			return map[solada.Chain]time.Time{
				solada.ChainSolana:  testNow.Add(-30 * time.Second),
				solada.ChainCardano: testNow.Add(-2 * time.Minute),
			}
		},
		PriceScale: 6,
		Now:        func() time.Time { return testNow },
		Log:        quiet(),
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return m, api
}

func TestCollectorReadsTheVaultsTheLedgerAndTheStore(t *testing.T) {
	m, _ := corridorFixture(t)
	all := m.readings(context.Background())

	// 90_000_000 lamports is 90 SOL minor units at scale 3, which is 0.09 SOL:
	// the scale conversion happens once, on the way out.
	if got := value(t, all, MetricVaultOnchain, "chain:solana", "corridor:SOL-ADA", "currency:SOL"); got != 0.09 {
		t.Errorf("SOL vault = %v, want 0.09", got)
	}
	if got := value(t, all, MetricVaultOnchain, "chain:cardano", "corridor:SOL-ADA", "currency:ADA"); got != 10_040 {
		t.Errorf("ADA vault = %v, want 10040", got)
	}

	// 0.100 in the market maker plus 0.050 left in a done swap.
	if got := value(t, all, MetricLedgerTotal, "corridor:SOL-ADA", "currency:SOL"); got != 0.15 {
		t.Errorf("SOL ledger = %v, want 0.15", got)
	}
	// The held ADA counts: held money is money the ledger still owes.
	if got := value(t, all, MetricLedgerTotal, "corridor:SOL-ADA", "currency:ADA"); got != 9_040.5 {
		t.Errorf("ADA ledger = %v, want 9040.5", got)
	}
	if got := value(t, all, MetricMMInventory, "corridor:SOL-ADA", "currency:SOL"); got != 0.1 {
		t.Errorf("SOL inventory = %v, want 0.1", got)
	}
	if got := value(t, all, MetricMMInventory, "corridor:SOL-ADA", "currency:ADA"); got != 9_000 {
		t.Errorf("ADA inventory = %v, want 9000", got)
	}

	// The sign is the whole point: SOL owes more than it holds, ADA does not.
	if got := value(t, all, MetricPorMargin, "corridor:SOL-ADA", "currency:SOL"); got != -0.06 {
		t.Errorf("SOL margin = %v, want -0.06", got)
	}
	if got := value(t, all, MetricPorMargin, "corridor:SOL-ADA", "currency:ADA"); got != 999.5 {
		t.Errorf("ADA margin = %v, want 999.5", got)
	}

	if got := value(t, all, MetricSwaps, "corridor:SOL-ADA", "state:done"); got != 1 {
		t.Errorf("done swaps = %v", got)
	}
	if got := value(t, all, MetricSwaps, "corridor:SOL-ADA", "state:awaiting_deposit"); got != 1 {
		t.Errorf("awaiting swaps = %v", got)
	}
	if got := value(t, all, MetricSwaps, "corridor:SOL-ADA", "state:expired"); got != 1 {
		t.Errorf("expired swaps = %v", got)
	}
	// A state nothing is in still ships, so a stacked graph has the series
	// before the first swap reaches it.
	if find(all, MetricSwaps, "corridor:SOL-ADA", "state:paying") == nil {
		t.Error("an empty state must still ship its series")
	}

	if got := value(t, all, MetricWatcherAge, "chain:solana", "corridor:SOL-ADA"); got != 30 {
		t.Errorf("solana watcher age = %v, want 30", got)
	}
	if got := value(t, all, MetricWatcherAge, "chain:cardano", "corridor:SOL-ADA"); got != 120 {
		t.Errorf("cardano watcher age = %v, want 120", got)
	}

	if got := value(t, all, MetricQuoteMid, "corridor:SOL-ADA"); got != 460 {
		t.Errorf("mid = %v, want 460", got)
	}
	if got := value(t, all, MetricQuoteSpread, "corridor:SOL-ADA"); got != 220 {
		t.Errorf("spread = %v, want 220", got)
	}
}

func TestACurrencyTheCorridorDoesNotCarryIsNotSummed(t *testing.T) {
	m, _ := corridorFixture(t)
	all := m.readings(context.Background())
	for _, s := range all {
		for _, tag := range s.tags {
			if tag == "currency:USD" {
				t.Fatalf("a currency outside the corridor reached the wire: %v", names(all))
			}
		}
	}
}

func TestAFailedBalanceReadShipsNoLedgerAtAll(t *testing.T) {
	m, api := corridorFixture(t)
	api.mu.Lock()
	api.fail["acct_done"] = true
	api.mu.Unlock()

	all := m.readings(context.Background())
	// A partial sum understates what the corridor owes, which would overstate
	// the margin: the one lie this monitor must never tell.
	if find(all, MetricLedgerTotal, "corridor:SOL-ADA", "currency:SOL") != nil {
		t.Error("a partial ledger shipped a total")
	}
	if find(all, MetricPorMargin, "corridor:SOL-ADA", "currency:SOL") != nil {
		t.Error("a partial ledger shipped a margin")
	}
	// The chain reading is independent and still ships.
	if got := value(t, all, MetricVaultOnchain, "chain:solana", "corridor:SOL-ADA", "currency:SOL"); got != 0.09 {
		t.Errorf("SOL vault = %v, want 0.09", got)
	}
}

func TestAFailedVaultReadDropsTheVaultAndTheMarginOnly(t *testing.T) {
	api, client := newFakeClobber(t)
	api.account("solada-mm", "acct_mm", clobber.Balance{Currency: "SOL", Total: "1.000", Available: "1.000"})
	m, err := New(Config{
		Corridor: "SOL-ADA",
		Currencies: []Currency{{Code: "SOL", Chain: solada.ChainSolana, Scale: 3,
			Vault: func(context.Context) (int64, error) { return 0, fmt.Errorf("devnet said no") }}},
		MMRefs: []string{"solada-mm"},
		Ledger: client,
		Now:    func() time.Time { return testNow },
		Log:    quiet(),
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	all := m.readings(context.Background())
	if find(all, MetricVaultOnchain, "chain:solana", "corridor:SOL-ADA", "currency:SOL") != nil {
		t.Error("a failed vault read shipped a zero balance, which reads as an empty vault")
	}
	if find(all, MetricPorMargin, "corridor:SOL-ADA", "currency:SOL") != nil {
		t.Error("a margin without a vault reading is a made up number")
	}
	if got := value(t, all, MetricLedgerTotal, "corridor:SOL-ADA", "currency:SOL"); got != 1 {
		t.Errorf("ledger = %v, want 1", got)
	}
}

func TestEscrowAddsToTheMarginWhenItReadsOK(t *testing.T) {
	api, client := newFakeClobber(t)
	api.account("solada-mm", "acct_mm", clobber.Balance{Currency: "SOL", Total: "1.000", Available: "1.000"})
	m, err := New(Config{
		Corridor: "SOL-ADA",
		Currencies: []Currency{{Code: "SOL", Chain: solada.ChainSolana, Scale: 3,
			Vault:  func(context.Context) (int64, error) { return 900, nil },
			Escrow: func(context.Context) (int64, error) { return 300, nil }}},
		MMRefs: []string{"solada-mm"},
		Ledger: client,
		Now:    func() time.Time { return testNow },
		Log:    quiet(),
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	all := m.readings(context.Background())
	if got := value(t, all, MetricEscrowOnchain, "chain:solana", "corridor:SOL-ADA", "currency:SOL"); got != 0.3 {
		t.Errorf("SOL escrow = %v, want 0.3", got)
	}
	// Vault 0.9 plus escrow 0.3 against a ledger owing 1.0: 0.2, not the
	// vault-only -0.1 the old formula would have reported.
	if got := value(t, all, MetricPorMargin, "corridor:SOL-ADA", "currency:SOL"); got != 0.2 {
		t.Errorf("SOL margin = %v, want 0.2", got)
	}
}

func TestAFailedEscrowReadDropsEscrowButKeepsTheVaultOnlyMargin(t *testing.T) {
	api, client := newFakeClobber(t)
	api.account("solada-mm", "acct_mm", clobber.Balance{Currency: "SOL", Total: "1.000", Available: "1.000"})
	m, err := New(Config{
		Corridor: "SOL-ADA",
		Currencies: []Currency{{Code: "SOL", Chain: solada.ChainSolana, Scale: 3,
			Vault:  func(context.Context) (int64, error) { return 900, nil },
			Escrow: func(context.Context) (int64, error) { return 0, fmt.Errorf("preprod said no") }}},
		MMRefs: []string{"solada-mm"},
		Ledger: client,
		Now:    func() time.Time { return testNow },
		Log:    quiet(),
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	all := m.readings(context.Background())
	if find(all, MetricEscrowOnchain, "chain:solana", "corridor:SOL-ADA", "currency:SOL") != nil {
		t.Error("a failed escrow read shipped a zero balance, which reads as an empty escrow")
	}
	// A failed escrow read falls back to the vault-only margin (-0.1) rather
	// than withholding it: the vault reading alone is still trustworthy, and
	// leaving escrow out only understates reserves, never overstates them.
	if got := value(t, all, MetricPorMargin, "corridor:SOL-ADA", "currency:SOL"); got != -0.1 {
		t.Errorf("SOL margin = %v, want -0.1", got)
	}
}

func TestNoVaultAddressMeansNoVaultSeries(t *testing.T) {
	api, client := newFakeClobber(t)
	api.account("solada-mm", "acct_mm", clobber.Balance{Currency: "ADA", Total: "5.000000", Available: "5.000000"})
	m, err := New(Config{
		Corridor:   "SOL-ADA",
		Currencies: []Currency{{Code: "ADA", Chain: solada.ChainCardano, Scale: 6}},
		MMRefs:     []string{"solada-mm"},
		Ledger:     client,
		Now:        func() time.Time { return testNow },
		Log:        quiet(),
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	all := m.readings(context.Background())
	if find(all, MetricVaultOnchain, "chain:cardano", "corridor:SOL-ADA", "currency:ADA") != nil {
		t.Error("a currency with no vault reader shipped a vault")
	}
	if got := value(t, all, MetricLedgerTotal, "corridor:SOL-ADA", "currency:ADA"); got != 5 {
		t.Errorf("ledger = %v, want 5", got)
	}
}

func TestCollectionIsCachedForCollectEvery(t *testing.T) {
	api, client := newFakeClobber(t)
	api.account("solada-mm", "acct_mm", clobber.Balance{Currency: "SOL", Total: "1.000", Available: "1.000"})
	now := testNow
	m, err := New(Config{
		Corridor:     "SOL-ADA",
		Currencies:   []Currency{{Code: "SOL", Chain: solada.ChainSolana, Scale: 3}},
		MMRefs:       []string{"solada-mm"},
		Ledger:       client,
		CollectEvery: time.Minute,
		Now:          func() time.Time { return now },
		Log:          quiet(),
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	for i := 0; i < 4; i++ {
		m.readings(context.Background())
	}
	if got := api.count("/v1/accounts/acct_mm/balances"); got != 1 {
		t.Fatalf("four readings inside one collection window made %d balance calls, want 1", got)
	}
	// The reference resolves once and is remembered: a reference is stable for
	// the life of a tenant.
	if got := api.count("/v1/accounts"); got != 1 {
		t.Fatalf("the market maker reference was resolved %d times, want 1", got)
	}

	now = now.Add(61 * time.Second)
	m.readings(context.Background())
	if got := api.count("/v1/accounts/acct_mm/balances"); got != 2 {
		t.Fatalf("past the window the collection did not refresh: %d balance calls", got)
	}
	if got := api.count("/v1/accounts"); got != 1 {
		t.Fatalf("the reference was resolved again: %d lookups", got)
	}
}

func TestCountersAreCumulativeAndTagged(t *testing.T) {
	m, _ := corridorFixture(t)
	m.SwapCreated()
	m.SwapCreated()
	m.SwapEntered(swap.StateFilling) // an intermediate state counts nothing
	m.SwapEntered(swap.StateDone)
	m.SwapEntered(swap.StateFailed)
	m.SwapEntered(swap.StateExpired)
	m.PayoutSent(solada.ChainSolana)
	m.PayoutSent(solada.ChainSolana)
	m.PayoutSent(solada.ChainCardano)
	m.ThrottleRejected()

	all := m.readings(context.Background())
	if got := value(t, all, MetricSwapsCreated, "corridor:SOL-ADA"); got != 2 {
		t.Errorf("created = %v, want 2", got)
	}
	for _, c := range []struct {
		name string
		want float64
	}{{MetricSwapsDone, 1}, {MetricSwapsFailed, 1}, {MetricSwapsExpired, 1}, {MetricThrottleRejections, 1}} {
		if got := value(t, all, c.name, "corridor:SOL-ADA"); got != c.want {
			t.Errorf("%s = %v, want %v", c.name, got, c.want)
		}
	}
	if got := value(t, all, MetricPayouts, "chain:solana", "corridor:SOL-ADA"); got != 2 {
		t.Errorf("solana payouts = %v, want 2", got)
	}
	if got := value(t, all, MetricPayouts, "chain:cardano", "corridor:SOL-ADA"); got != 1 {
		t.Errorf("cardano payouts = %v, want 1", got)
	}
	if s := find(all, MetricSwapsCreated, "corridor:SOL-ADA"); s == nil || s.kind != kindCounter {
		t.Fatalf("swaps_created is not a counter: %+v", s)
	}
}

func TestEveryCounterExistsBeforeItsFirstEvent(t *testing.T) {
	m, _ := corridorFixture(t)
	all := m.readings(context.Background())
	for _, name := range []string{MetricSwapsCreated, MetricSwapsDone, MetricSwapsFailed, MetricSwapsExpired, MetricThrottleRejections} {
		if s := find(all, name, "corridor:SOL-ADA"); s == nil || s.value != 0 {
			t.Errorf("%s: want a series at zero, got %+v", name, s)
		}
	}
	for _, chain := range []string{"solana", "cardano"} {
		if s := find(all, MetricPayouts, "chain:"+chain, "corridor:SOL-ADA"); s == nil || s.value != 0 {
			t.Errorf("payouts on %s: want a series at zero, got %+v", chain, s)
		}
	}
}

func TestPrometheusRenderCarriesTheSameNumbers(t *testing.T) {
	m, _ := corridorFixture(t)
	m.SwapCreated()

	rec := httptest.NewRecorder()
	m.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	body := rec.Body.String()

	if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/plain") {
		t.Errorf("content type = %q", ct)
	}
	for _, want := range []string{
		`# TYPE solada_vault_onchain gauge`,
		`solada_vault_onchain{chain="solana",corridor="SOL-ADA",currency="SOL"} 0.09`,
		`solada_ledger_total{corridor="SOL-ADA",currency="ADA"} 9040.5`,
		`solada_por_margin{corridor="SOL-ADA",currency="SOL"} -0.06`,
		`solada_mm_inventory{corridor="SOL-ADA",currency="ADA"} 9000`,
		`solada_swaps{corridor="SOL-ADA",state="done"} 1`,
		`solada_watcher_last_success_age_seconds{chain="cardano",corridor="SOL-ADA"} 120`,
		`solada_quote_mid{corridor="SOL-ADA"} 460`,
		`# TYPE solada_swaps_created_total counter`,
		`solada_swaps_created_total{corridor="SOL-ADA"} 1`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("missing %q in\n%s", want, body)
		}
	}
	// Without an exporter there is no exporter status to report.
	if strings.Contains(body, "solada_datadog_") {
		t.Error("the exporter status showed up without an exporter")
	}
}

func TestACorridorIsRequired(t *testing.T) {
	if _, err := New(Config{}); err == nil {
		t.Fatal("a monitor with no corridor tag must not start")
	}
}
