package main

// The maker's tests: what it quotes, what a refusal costs it, and what it does when it cannot
// find out what it holds. Against the fake API, no network, no engine.
//
// Two of these were in faucet_test.go until 2026-09-08. They moved because the behaviour they
// cover moved: a maker now reads its position instead of inferring it from a refusal, so the
// fixture needs a wallet, which the faucet has nothing to do with.

import (
	"context"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// makerFixture is the shape a real maker starts in: the wallet's opening pass has already run
// (animate starts it before the first bot is spawned), so the first cycle plans on a real reading.
func makerFixture(t *testing.T, fake *fakeAPI, mk *marketMath, levels int) (*maker, *wallet) {
	t.Helper()
	ts := httptest.NewServer(fake)
	t.Cleanup(ts.Close)
	c := newClient(ts.URL, "ck_test_maker", 500)
	w := newWallet(c, "acc_m", time.Second, func(string, ...any) {})
	w.refresh(context.Background(), "test")
	m := newMaker(c, mk, "acc_m", levels, time.Second, 7, func(string, ...any) {})
	m.wallet = w
	m.reread = w.ask
	return m, w
}

// sidesIn counts what was attempted from index `from` on, refusals included: the fake records an
// order whether it accepts it or not, so a test can tell "did not try" from "tried and was told no".
func sidesIn(t *testing.T, fake *fakeAPI, from int) (buys, sells int) {
	t.Helper()
	fake.mu.Lock()
	defer fake.mu.Unlock()
	for _, o := range fake.orders[from:] {
		if o.Side == "buy" {
			buys++
		} else {
			sells++
		}
	}
	return buys, sells
}

func placed(fake *fakeAPI) int {
	fake.mu.Lock()
	defer fake.mu.Unlock()
	return len(fake.orders)
}

// A requote is one request whatever the ladder's depth. This is the property that decides whether
// the demo's books look alive: the old maker spent a placement per level, so three markets at
// three levels a side did not fit the request budget, the ladder was rebuilt slower than the
// takers ate it, and the book spent most of its time half empty. Depth is free now.
func TestARequoteIsOneRequestWhateverTheDepth(t *testing.T) {
	fake := newFakeAPI()
	fake.currencies["USDC"] = 2
	m, _ := makerFixture(t, fake, binaryGrid(), 5)

	m.cycle(context.Background())

	fake.mu.Lock()
	defer fake.mu.Unlock()
	if fake.batches != 1 {
		t.Errorf("the cycle sent %d batches, want exactly one", fake.batches)
	}
	if len(fake.orders) != 10 {
		t.Errorf("the ladder carried %d orders, want five levels a side", len(fake.orders))
	}
	if fake.cancels != 1 {
		t.Errorf("the cycle sent %d cancel_all, want exactly one", fake.cancels)
	}
	// The ids the acks carried are what the next cancel sweeps, so a batch that placed has to
	// leave the maker holding them.
	if len(m.resting) != 10 {
		t.Errorf("the maker tracked %d resting orders, want the ten it placed", len(m.resting))
	}
	if m.bids != 5 || m.asks != 5 {
		t.Errorf("the maker counted %d bids and %d asks standing, want five a side", m.bids, m.asks)
	}
}

// A refused entry never takes the rest of the ladder down with it: the batch answers positionally,
// so the bids stand even when every ask is refused.
func TestARefusedEntryDoesNotTakeTheLadderDown(t *testing.T) {
	fake := newFakeAPI()
	fake.currencies["USDC"] = 2
	fake.refuse = func(o orderReq) *apiError {
		if o.Side != "sell" {
			return nil
		}
		return &apiError{Status: 422, Code: "insufficient_balance", Message: "no"}
	}
	m, _ := makerFixture(t, fake, binaryGrid(), 3)

	m.cycle(context.Background())

	if len(m.resting) != 3 {
		t.Errorf("the maker kept %d resting orders, want the three bids that were accepted", len(m.resting))
	}
	if m.bids != 3 || m.asks != 0 {
		t.Errorf("the maker counted %d bids and %d asks, want three and none", m.bids, m.asks)
	}
}

// The card's own failure, and the one this whole change is about: a sell refused for balance used
// to latch a flag that was never cleared, so that market quoted ONE ask for the life of the
// process. The demo's binary and scalar books read three bids and one ask for that reason, from
// seconds after every start.
//
// Now the refusal buys a bounded window: the ask side consolidates to the one order that is legal
// under every position, the wallet is asked to re-read, and the ladder comes back on its own.
func TestARefusalNoLongerDegradesTheMarketForever(t *testing.T) {
	if consolidationWindow <= 0 || consolidationWindow > 5*time.Minute {
		t.Fatalf("the consolidation window is %s: it has to be bounded and short", consolidationWindow)
	}
	fake := newFakeAPI()
	fake.currencies["USDC"] = 2
	fake.refuse = func(o orderReq) *apiError {
		if o.Side != "sell" {
			return nil
		}
		return &apiError{Status: 422, Code: "insufficient_balance",
			Message: "selling 10 short would leave 2 of contract:mkt_sim reserved by resting orders unbacked"}
	}
	m, _ := makerFixture(t, fake, binaryGrid(), 3)
	rereads := 0
	m.reread = func() { rereads++ }
	ctx := context.Background()

	// Flat and knowing it, the opening cycle lays the whole short ladder.
	m.cycle(ctx)
	if _, sells := sidesIn(t, fake, 0); sells != 3 {
		t.Fatalf("the opening cycle attempted %d asks, want the three level ladder", sells)
	}
	if rereads == 0 {
		t.Error("a refused sell did not ask the wallet to re-read")
	}
	if !time.Now().Before(m.consolidateTil) {
		t.Fatal("a refused sell did not open a consolidation window")
	}
	if til := time.Until(m.consolidateTil); til > consolidationWindow {
		t.Errorf("the window runs for %s, longer than the %s it is defined as", til, consolidationWindow)
	}

	// Inside the window: one order for the whole size, which is what the engine's own message
	// asks for and what is legal under every position.
	mark := placed(fake)
	m.cycle(ctx)
	if _, sells := sidesIn(t, fake, mark); sells != 1 {
		t.Errorf("inside the window the cycle attempted %d asks, want one order for the whole size", sells)
	}

	// The window closes and the market is quotable again. This is the assertion the old flag
	// could never have passed: it had no way back.
	fake.refuse = nil
	m.consolidateTil = time.Now().Add(-time.Millisecond)
	mark = placed(fake)
	m.cycle(ctx)
	buys, sells := sidesIn(t, fake, mark)
	if buys != 3 || sells != 3 {
		t.Fatalf("after the window the cycle attempted %d bids and %d asks, want the full ladder back",
			buys, sells)
	}
	if m.asks != 3 {
		t.Errorf("the maker has %d asks standing after the window, want three", m.asks)
	}
}

// A position read that never lands leaves the maker quoting, not wedged: bids plus the one ask
// that is legal whatever it turns out to hold. Consolidated is the honest answer to "I do not
// know", and it is a quote rather than a silence.
func TestAFailedPositionReadLeavesTheMakerQuoting(t *testing.T) {
	fake := newFakeAPI()
	fake.currencies["USDC"] = 2
	fake.positionsDown = &apiError{Status: 503, Code: "service_unavailable", Message: "the cell is away"}
	m, w := makerFixture(t, fake, binaryGrid(), 5)

	if _, fresh := w.snapshot(); fresh {
		t.Fatal("a wallet whose positions read failed reported a fresh view")
	}
	m.cycle(context.Background())

	buys, sells := sidesIn(t, fake, 0)
	if buys != 5 {
		t.Errorf("the bid side lost depth to a failed position read: %d levels", buys)
	}
	if sells != 1 {
		t.Errorf("the ask side attempted %d orders, want the single consolidated one", sells)
	}
	if m.bids != 5 || m.asks != 1 {
		t.Errorf("the maker is standing %d bids and %d asks, want five and one", m.bids, m.asks)
	}
	if m.lastMode != "consolidated" {
		t.Errorf("the plan's mode is %q, want consolidated", m.lastMode)
	}
}

// The same, for a view that arrived and then aged out. A stale position is more dangerous than a
// missing one (it looks like an answer), so the horizon reports it as unknown rather than letting
// a plan stand on it.
func TestAStalePositionReadLeavesTheMakerQuoting(t *testing.T) {
	fake := newFakeAPI()
	fake.currencies["USDC"] = 2
	fake.setPosition("acc_m", "RAIN-BA", "40")
	m, w := makerFixture(t, fake, binaryGrid(), 5)

	if _, fresh := w.snapshot(); !fresh {
		t.Fatal("the opening pass did not produce a fresh view")
	}
	w.mu.Lock()
	w.view.at = time.Now().Add(-time.Hour)
	w.mu.Unlock()
	if _, fresh := w.snapshot(); fresh {
		t.Fatal("a view an hour old was reported as fresh")
	}

	m.cycle(context.Background())
	buys, sells := sidesIn(t, fake, 0)
	if buys != 5 || sells != 1 {
		t.Errorf("a stale view quoted %d bids and %d asks, want five and the one consolidated ask",
			buys, sells)
	}
}

// A known position is used, and the covered ladder it produces stays inside it. The maker holds
// forty lots, so it may ladder up to the haircut and never past the position itself.
func TestAKnownPositionLaddersTheAskSide(t *testing.T) {
	fake := newFakeAPI()
	fake.currencies["USDC"] = 2
	fake.setPosition("acc_m", "RAIN-BA", "40")
	m, _ := makerFixture(t, fake, binaryGrid(), 5)

	m.cycle(context.Background())
	if m.lastMode != "covered" {
		t.Fatalf("a forty lot position planned a %q ask side, want covered", m.lastMode)
	}
	buys, sells := sidesIn(t, fake, 0)
	if buys != 5 || sells != 5 {
		t.Fatalf("attempted %d bids and %d asks, want five a side", buys, sells)
	}
	var laid int64
	fake.mu.Lock()
	for _, o := range fake.orders {
		if o.Side != "sell" {
			continue
		}
		lots, err := m.mk.qtyLots(o.Qty)
		if err != nil {
			t.Errorf("ask qty %q: %v", o.Qty, err)
			continue
		}
		laid += lots
	}
	fake.mu.Unlock()
	if laid > coveredCap(40) {
		t.Errorf("the covered ladder laid %d lots against a 40 lot position, over the %d lot haircut: the tail would be a short",
			laid, coveredCap(40))
	}
	if m.position != 40 {
		t.Errorf("the maker read its position as %d, want 40", m.position)
	}
}

// A negative qty is the one place this binary reads one, and it means short, which is the state
// that may lay the full short ladder.
func TestAShortPositionStillLaysTheWholeLadder(t *testing.T) {
	fake := newFakeAPI()
	fake.currencies["USDC"] = 2
	fake.setPosition("acc_m", "RAIN-BA", "-30")
	m, _ := makerFixture(t, fake, binaryGrid(), 5)

	m.cycle(context.Background())
	if m.position != -30 {
		t.Errorf("the maker read a short position as %d, want -30", m.position)
	}
	if m.lastMode != "short" {
		t.Errorf("a short position planned a %q ask side, want short", m.lastMode)
	}
	if buys, sells := sidesIn(t, fake, 0); buys != 5 || sells != 5 {
		t.Errorf("attempted %d bids and %d asks, want five a side", buys, sells)
	}
}

// A pair market never appears on the positions surface: what it moves is the base currency, so its
// position is a balance. Total and not available, which is what keeps the maker from reading its
// own resting asks as a shortage.
func TestThePairMakerReadsItsPositionFromTheBaseBalance(t *testing.T) {
	fake := newFakeAPI()
	fake.currencies["PLAY"] = 2
	fake.currencies["GEMS"] = 2
	fake.setBalance("acc_m", "GEMS", 10_000_000) // 100,000.00 GEMS
	fake.setHeld("acc_m", "GEMS", 5_000_000)     // half of it reserved by a resting ladder
	fake.setBalance("acc_m", "PLAY", 10_000_000)
	m, _ := makerFixture(t, fake, pairGrid(), 5)

	m.cycle(context.Background())
	if m.position != 100_000 {
		t.Errorf("the pair maker read its position as %d lots, want the 100,000 its TOTAL holds",
			m.position)
	}
	if m.lastMode != "covered" {
		t.Errorf("a stocked pair maker planned a %q ask side, want covered", m.lastMode)
	}
	if buys, sells := sidesIn(t, fake, 0); buys != 5 || sells != 5 {
		t.Errorf("attempted %d bids and %d asks, want five a side", buys, sells)
	}
}

// The skew leans from where the maker started, not from zero. A pair maker's opening position is
// the bankroll's worth of base currency; read as a raw position it would saturate the skew on the
// first cycle and never let go.
func TestTheSkewLeansFromWhereTheMakerStarted(t *testing.T) {
	m := newMaker(nil, pairGrid(), "acc_m", 5, time.Second, 7, func(string, ...any) {})
	const spread = 50

	if got := m.skewTicks(spread); got != 0 {
		t.Errorf("a maker that knows nothing skewed %d ticks, want none", got)
	}

	// The opening reading anchors it: a hundred thousand lots of stock is not a hundred
	// thousand lots of drift.
	m.anchor, m.anchored, m.position = 100_000, true, 100_000
	if got := m.skewTicks(spread); got != 0 {
		t.Errorf("the opening position skewed %d ticks, want none: it is the anchor", got)
	}

	// Drift from it does move the quote, and saturates at a full spread either way.
	m.position = 100_000 + m.maxInventory()
	if got := m.skewTicks(spread); got != spread {
		t.Errorf("a saturating drift skewed %d ticks, want %d", got, spread)
	}
	m.position = 100_000 - 10*m.maxInventory()
	if got := m.skewTicks(spread); got != -spread {
		t.Errorf("a saturating drift the other way skewed %d ticks, want %d", got, -spread)
	}
	m.position = 100_000 + m.maxInventory()/2
	if got := m.skewTicks(spread); got != spread/2 {
		t.Errorf("half a saturating drift skewed %d ticks, want %d", got, spread/2)
	}
}

// The heartbeat is what a monitor reads, so its two phrases are load bearing: "maker heartbeat"
// selects the lines and "quoting both sides" counts a healthy one. If either changes here, the
// condition in deploy/newrelic/monitors.json changes with it.
func TestTheHeartbeatSaysWhetherBothSidesAreUp(t *testing.T) {
	fake := newFakeAPI()
	fake.currencies["USDC"] = 2
	var said []string
	m, _ := makerFixture(t, fake, binaryGrid(), 3)
	// The debug lines are dropped the way production drops them: this binary runs at info, and
	// every line inside a requote is a debug line on purpose (see maker.go, makerSteps).
	m.logf = func(format string, args ...any) {
		line := fmt.Sprintf(format, args...)
		if strings.HasPrefix(line, "debug: ") {
			return
		}
		said = append(said, line)
	}

	// Before the first requote, the heartbeat still speaks, and says so.
	m.beat()
	if len(said) != 1 || !strings.Contains(said[0], "maker heartbeat") {
		t.Fatalf("the opening heartbeat is %q, want a line naming itself", said)
	}
	if !strings.Contains(said[0], "not quoting") || strings.Contains(said[0], "quoting both sides") {
		t.Errorf("a maker that has never quoted reported %q", said[0])
	}

	said = nil
	m.cycle(context.Background())
	m.beat()
	if len(said) != 1 {
		t.Fatalf("one requote wrote %d heartbeat lines: %v", len(said), said)
	}
	line := said[0]
	for _, want := range []string{"maker heartbeat", "RAIN-BA", "quoting both sides", "3 bids and 3 asks", "short ask side"} {
		if !strings.Contains(line, want) {
			t.Errorf("the healthy heartbeat is missing %q: %s", want, line)
		}
	}

	// One sided is a distinct phrase, so the monitor's count of healthy lines drops when a
	// market goes half empty even though the other markets keep beating.
	said = nil
	m.asks = 0
	m.beat()
	if strings.Contains(said[0], "quoting both sides") {
		t.Errorf("a one sided book was reported as healthy: %s", said[0])
	}
	if !strings.Contains(said[0], "one sided") {
		t.Errorf("a one sided book did not say so: %s", said[0])
	}
}

// The window's normal exit is not the timer, it is the wallet. A refusal means the belief the plan
// stood on was wrong; once the wallet has read again, planning on it is no longer a guess, and
// holding the book to one ask past that point would be the sticky flag under a new name.
func TestTheWalletsRereadEndsTheConsolidationWindow(t *testing.T) {
	fake := newFakeAPI()
	fake.currencies["USDC"] = 2
	m, w := makerFixture(t, fake, binaryGrid(), 3)
	ctx := context.Background()

	// A refusal, driven straight at the handler so the test owns the timing.
	m.pass = m.routine().start("test")
	m.noteRefusal("sell", &apiError{Status: 422, Code: "insufficient_balance", Message: "no"})
	view, fresh := w.snapshot()
	if !m.consolidating(view, fresh) {
		t.Fatal("a fresh refusal did not consolidate")
	}

	// The view the refusal contradicted is the one the wallet already had: re-reading it is what
	// clears the window, and a view from BEFORE the refusal is not a re-read.
	w.mu.Lock()
	w.view.at = m.refusedAt.Add(-time.Second)
	w.mu.Unlock()
	view, fresh = w.snapshot()
	if !m.consolidating(view, fresh) {
		t.Error("a view older than the refusal cleared the window")
	}

	if !w.refresh(ctx, "asked") {
		t.Fatal("the out of band pass failed")
	}
	view, fresh = w.snapshot()
	if m.consolidating(view, fresh) {
		t.Fatal("a wallet pass after the refusal did not end the window")
	}

	// And the ladder is back on the next cycle, well inside the cap.
	if !time.Now().Before(m.consolidateTil) {
		t.Fatal("the cap expired on its own; this test would prove nothing")
	}
	mark := placed(fake)
	m.cycle(ctx)
	if buys, sells := sidesIn(t, fake, mark); buys != 3 || sells != 3 {
		t.Errorf("after the re-read the cycle attempted %d bids and %d asks, want the full ladder", buys, sells)
	}

	// A wallet that never answers again cannot pin the market to one ask forever: the cap is
	// what covers that, and it is bounded.
	m.refusedAt = time.Now()
	m.consolidateTil = time.Now().Add(-time.Millisecond)
	if m.consolidating(walletView{}, false) {
		t.Error("the cap did not close a window whose wallet never answered")
	}
}
