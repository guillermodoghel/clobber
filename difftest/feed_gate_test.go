package difftest

// The M2 gate (plan: piece 2): the reference feed client maintains its book by snapshot plus
// deltas across a large random run and matches Cell.Read on the engine's book exactly, compared
// at every block boundary; and the same client with a frame deliberately swallowed detects the
// break in the prev chain, resyncs through the documented REST snapshot, and converges again,
// while the server never notices: a resync is a client-side event, and the connection stays
// open through it.
//
// Size: CLOBBER_FEED_N sets the random command count. The default is 20000 so that a plain
// `go test ./...` stays quick; the gate proper is the 100000 MILESTONES.md states, and the step
// that actually sets it is "the M2 gate, at gate size" in .github/workflows/ci.yml. It runs on
// every push because it costs 36 seconds over the default (45.8s against 9.7s, measured
// 2026-08-08), which is cheap for the difference between a gate and a claim.

import (
	"bytes"
	"context"
	"fmt"
	"math"
	"net/http/httptest"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/clobberhq/clobber/engine"
	"github.com/clobberhq/clobber/feed"
	"github.com/clobberhq/clobber/feed/feedclient"
	"github.com/clobberhq/clobber/gateway"
)

func feedGateN() int {
	if v := os.Getenv("CLOBBER_FEED_N"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			return n
		}
	}
	return 20_000
}

const feedGateTenant = engine.TenantID("ten_feedgate")
const feedGateMarket = engine.MarketID("mkt_feedgate")
const feedGateSymbol = "FEED-GATE"

func TestFeedClientConvergesAndResyncs(t *testing.T) {
	n := feedGateN()
	ctx := context.Background()

	cell, err := gateway.Open(t.TempDir())
	if err != nil {
		t.Fatalf("new cell: %v", err)
	}
	defer cell.Close()
	admin, err := cell.CreateTenant(ctx, feedGateTenant)
	if err != nil {
		t.Fatalf("tenant: %v", err)
	}

	rest := gateway.NewServer(cell)
	gateway.RegisterV1(rest, cell)
	restSrv := httptest.NewServer(rest)
	defer restSrv.Close()
	feedSrv := httptest.NewServer(feed.NewServer(cell, cell))
	defer feedSrv.Close()
	feedURL := "ws" + strings.TrimPrefix(feedSrv.URL, "http")

	// Market and accounts, then the flow generator from the soak test, aimed at the cell.
	var cmdN atomic.Int64
	submit := func(body engine.CommandBody) error {
		_, err := cell.Submit(ctx, engine.Command{
			Tenant: feedGateTenant,
			ID:     engine.CommandID(fmt.Sprintf("req_fg_%d", cmdN.Add(1))),
			Body:   body,
		})
		return err
	}
	must := func(body engine.CommandBody) {
		t.Helper()
		if err := submit(body); err != nil {
			t.Fatalf("%T: %v", body, err)
		}
	}
	must(engine.ConfigureCurrency{Code: "USDC", Scale: 2, Name: "USD Coin"})
	must(engine.CreateMarket{
		Market: feedGateMarket, Symbol: feedGateSymbol, MarketKd: engine.MarketKindBinary,
		Status: engine.MarketStatusOpen, SettlementCurrency: "USDC",
		TickSize: 1, LotSize: 1, QtyScale: 0, MinPrice: 0, MaxPrice: 100,
		MakerFeeBps: -5, TakerFeeBps: 20,
	})
	accounts := []engine.AccountID{"acc_fg1", "acc_fg2", "acc_fg3", "acc_fg4", "acc_fg5"}
	for _, a := range accounts {
		must(engine.CreateAccount{Account: a, Reference: string(a)})
		must(engine.Credit{Account: a, Currency: "USDC", Amount: 1_000_000_000})
	}
	flow := NewFlow(20260807, FlowConfig{
		Market: feedGateMarket, Accounts: accounts,
		Mid: 50, MinPrice: 1, MaxPrice: 99,
		Resting: func(id engine.OrderID) bool {
			resting := false
			cell.LocalCell().Read(func(st *engine.State) {
				o, ok := st.Order(feedGateTenant, id)
				resting = ok && !o.Status.Terminal()
			})
			return resting
		},
	})

	// Client A follows cleanly. Client B swallows one book delta on purpose partway through
	// and must recover through the documented REST resync without the server ever knowing.
	clean := dialGateClient(t, ctx, feedclient.Config{
		FeedURL: feedURL, RESTBase: restSrv.URL, Key: admin.Secret,
	})
	dropAfter := int64(n / 20)
	if dropAfter < 100 {
		dropAfter = 100
	}
	var deltasSeen atomic.Int64
	var dropped atomic.Bool
	lossy := dialGateClient(t, ctx, feedclient.Config{
		FeedURL: feedURL, RESTBase: restSrv.URL, Key: admin.Secret,
		DropFrame: func(raw []byte) bool {
			if !bytes.Contains(raw, []byte(`"channel":"book"`)) ||
				bytes.Contains(raw, []byte(`"snapshot"`)) {
				return false
			}
			if deltasSeen.Add(1) == dropAfter && dropped.CompareAndSwap(false, true) {
				return true
			}
			return false
		},
	})

	// The random middle, driven through 16 concurrent submitters so the journal's group commit
	// keeps the wall clock sane, pausing at every block boundary to compare books.
	block := 10_000
	if block > n {
		block = n
	}
	for done := 0; done < n; {
		count := block
		if n-done < count {
			count = n - done
		}
		bodies := make(chan engine.CommandBody)
		var wg sync.WaitGroup
		for w := 0; w < 16; w++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for body := range bodies {
					// Refusals (insufficient balance, cancel of a filled order) are part
					// of the flow's texture, never a failure.
					_ = submit(body)
				}
			}()
		}
		for i := 0; i < count; i++ {
			bodies <- flow.Next()
		}
		close(bodies)
		wg.Wait()
		done += count

		want := engineBook(t, cell)
		waitBookEqual(t, clean, want, "clean client", done)
		waitBookEqual(t, lossy, want, "lossy client", done)
	}

	if !dropped.Load() {
		t.Fatalf("the run never dropped a frame: %d deltas seen, wanted to drop the %dth",
			deltasSeen.Load(), dropAfter)
	}
	if gaps := lossy.c.Gaps(); gaps < 1 {
		t.Errorf("the lossy client never detected its gap")
	}
	if resyncs := lossy.c.Resyncs(); resyncs < 1 {
		t.Errorf("the lossy client never resynced")
	}
	if gaps := clean.c.Gaps(); gaps != 0 {
		t.Errorf("the clean client detected %d gaps on a lossless connection", gaps)
	}

	// The server saw nothing: both connections are still alive and still receiving. Prove it
	// affirmatively with one more book-moving order.
	select {
	case err := <-clean.errs:
		t.Fatalf("the clean client's connection died: %v", err)
	case err := <-lossy.errs:
		t.Fatalf("the lossy client's connection died mid-run: %v", err)
	default:
	}
	must(engine.PlaceOrder{
		Order: "ord_fg_final", Account: accounts[0], Market: feedGateMarket,
		Side: engine.SideBuy, OrderTp: engine.OrderTypeLimit, TIF: engine.TIFGTC,
		Price: 1, Qty: 7,
	})
	want := engineBook(t, cell)
	waitBookEqual(t, clean, want, "clean client, after the run", n+1)
	waitBookEqual(t, lossy, want, "lossy client, after the run", n+1)
}

// gateClient is a feedclient plus the plumbing the gate needs around it.
type gateClient struct {
	c    *feedclient.Client
	errs chan error
}

func dialGateClient(t *testing.T, ctx context.Context, cfg feedclient.Config) *gateClient {
	t.Helper()
	c, err := feedclient.Dial(ctx, cfg)
	if err != nil {
		t.Fatalf("dial feed: %v", err)
	}
	t.Cleanup(func() { c.Close() })
	g := &gateClient{c: c, errs: make(chan error, 1)}
	go func() { g.errs <- c.Run(ctx) }()
	ack, err := c.Subscribe(ctx, []string{"book", "trades"}, []string{feedGateSymbol})
	if err != nil {
		t.Fatalf("subscribe: %v", err)
	}
	select {
	case <-ack:
	case err := <-g.errs:
		t.Fatalf("connection died before the subscribe ack: %v", err)
	case <-time.After(10 * time.Second):
		t.Fatalf("no subscribe ack")
	}
	return g
}

// engineBook reads the engine's book as wire-formatted levels, the oracle for both clients.
func engineBook(t *testing.T, cell *gateway.Gateway) feedclient.Book {
	t.Helper()
	want := feedclient.Book{Bids: map[string]string{}, Asks: map[string]string{}}
	err := cell.LocalCell().Read(func(st *engine.State) {
		m, ok := st.Market(feedGateTenant, feedGateMarket)
		if !ok {
			t.Fatalf("the gate market is gone")
		}
		bids, asks := m.Book().Depth(math.MaxInt32)
		for _, l := range bids {
			want.Bids[gateway.FormatPrice(l.Price, 2)] = gateway.FormatQty(l.Size, 0)
		}
		for _, l := range asks {
			want.Asks[gateway.FormatPrice(l.Price, 2)] = gateway.FormatQty(l.Size, 0)
		}
	})
	if err != nil {
		t.Fatalf("read engine book: %v", err)
	}
	return want
}

// waitBookEqual polls until the client's book matches the engine's exactly. The commands have
// stopped when this runs, so anything but convergence is a bug, and the deadline is generous
// only to absorb scheduling noise.
func waitBookEqual(t *testing.T, g *gateClient, want feedclient.Book, who string, after int) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for {
		got, ok := g.c.BookOf(feedGateSymbol)
		if ok && booksEqual(got, want) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s did not converge after %d commands:\n  got  bids %v asks %v\n  want bids %v asks %v",
				who, after, feedclient.SortedLevels(got.Bids), feedclient.SortedLevels(got.Asks),
				feedclient.SortedLevels(want.Bids), feedclient.SortedLevels(want.Asks))
		}
		select {
		case err := <-g.errs:
			t.Fatalf("%s: connection died while converging: %v", who, err)
		case <-time.After(20 * time.Millisecond):
		}
	}
}

func booksEqual(a, b feedclient.Book) bool {
	if len(a.Bids) != len(b.Bids) || len(a.Asks) != len(b.Asks) {
		return false
	}
	for p, q := range b.Bids {
		if a.Bids[p] != q {
			return false
		}
	}
	for p, q := range b.Asks {
		if a.Asks[p] != q {
			return false
		}
	}
	return true
}

// The reference client is the M6 SDK's spec, so it may only speak the published protocol: no
// imports from this module, where a private shortcut could hide. go list is the witness.
func TestFeedClientImportsOnlyThePublishedWire(t *testing.T) {
	const pkg = "github.com/clobberhq/clobber/feed/feedclient"
	out, err := exec.Command("go", "list", "-deps", pkg).CombinedOutput()
	if err != nil {
		t.Fatalf("go list -deps: %v\n%s", err, out)
	}
	for _, dep := range strings.Fields(string(out)) {
		if strings.HasPrefix(dep, "github.com/clobberhq/clobber/") && dep != pkg {
			t.Errorf("feedclient depends on %s; the reference client may only use the wire", dep)
		}
	}
}
