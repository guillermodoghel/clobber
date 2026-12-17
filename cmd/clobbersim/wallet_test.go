package main

// The wallet's tests: what a view says, when it stops being an answer, and what a failed read
// leaves behind. Against the fake API, no network.

import (
	"context"
	"net/http/httptest"
	"testing"
	"time"
)

func walletFixture(t *testing.T) (*fakeAPI, *wallet) {
	t.Helper()
	fake := newFakeAPI()
	fake.currencies["PLAY"] = 2
	fake.currencies["GEMS"] = 2
	ts := httptest.NewServer(fake)
	t.Cleanup(ts.Close)
	return fake, newWallet(newClient(ts.URL, "ck_test_wallet", 500), "acc_m", time.Second,
		func(string, ...any) {})
}

// One pass answers for every market of the account, which is the whole reason this is a wallet and
// not a per market poll: the endpoint is per account and the bots share one.
func TestOnePassAnswersForEveryMarket(t *testing.T) {
	fake, w := walletFixture(t)
	fake.setPosition("acc_m", "RAIN-BA", "12")
	fake.setPosition("acc_m", "TEMP-BA", "-4")
	fake.setBalance("acc_m", "PLAY", 100_000_00)
	fake.setHeld("acc_m", "PLAY", 10_000_00)

	if !w.refresh(context.Background(), "test") {
		t.Fatal("the opening pass failed")
	}
	view, fresh := w.snapshot()
	if !fresh {
		t.Fatal("the view a pass just published is not fresh")
	}

	if got := fake.countCalls("GET /v1/accounts/acc_m/positions"); got != 1 {
		t.Errorf("one pass made %d positions reads, want one for the whole account", got)
	}
	for _, tc := range []struct{ market, qty string }{{"RAIN-BA", "12"}, {"TEMP-BA", "-4"}} {
		raw, listed := view.position(tc.market)
		if !listed || raw != tc.qty {
			t.Errorf("%s reads %q (listed %v), want %q", tc.market, raw, listed, tc.qty)
		}
	}
	// A market the listing omits is a market the account is flat in, which is an answer.
	if _, listed := view.position("GEMS-PLAY"); listed {
		t.Error("a market with no position was listed anyway")
	}
	// Available is total minus held, and the two are not interchangeable: the budget reads one
	// and the pair maker's position reads the other.
	if b := view.balances["PLAY"]; b.Total != "100000.00" || b.Available != "90000.00" {
		t.Errorf("PLAY reads total %q available %q, want 100000.00 and 90000.00", b.Total, b.Available)
	}
}

// A signed quantity is the one negative number this binary reads, and it has to survive the trip
// into lots.
func TestASignedPositionParsesIntoLots(t *testing.T) {
	mk := binaryGrid()
	for _, tc := range []struct {
		raw  string
		want int64
	}{{"0", 0}, {"7", 7}, {"-7", -7}, {"-100", -100}} {
		got, err := mk.qtyLotsSigned(tc.raw)
		if err != nil || got != tc.want {
			t.Errorf("qtyLotsSigned(%q) = %d, %v; want %d", tc.raw, got, err, tc.want)
		}
	}
	// parseDec itself stays strict: a negative price or size anywhere else is a bug.
	if _, err := parseDec("-7", 0); err == nil {
		t.Error("parseDec accepted a negative number; only the positions surface reports one")
	}
	// A fractional grid, so the scale is exercised rather than assumed away.
	fine := &marketMath{symbol: "X", kind: "scalar", priceScale: 2, qtyScale: 3, tick: 1, lot: 100}
	got, err := fine.qtyLotsSigned("-1.500")
	if err != nil || got != -15 {
		t.Errorf("a -1.500 position on a 0.100 lot is %d, %v; want -15", got, err)
	}
}

// A pair market's position is a base currency balance, so the conversion out of minor units has to
// round the way baseMinorOf rounds into them.
func TestABaseBalanceConvertsIntoLots(t *testing.T) {
	// GEMS at scale 2, one lot per whole unit: 100,000.00 GEMS is 100,000 lots.
	got, err := lotsOfBaseMinor(10_000_000, 1, 0, 2)
	if err != nil || got != 100_000 {
		t.Errorf("100,000.00 GEMS in whole lots is %d, %v; want 100000", got, err)
	}
	// A partial lot is not a lot: rounding down is what keeps a covered ladder covered.
	got, err = lotsOfBaseMinor(10_050, 1, 0, 2)
	if err != nil || got != 100 {
		t.Errorf("100.50 GEMS in whole lots is %d, %v; want 100", got, err)
	}
	// And a lot finer than the currency, which is the case baseMinorOf was written for.
	got, err = lotsOfBaseMinor(1_000_000, 100, 3, 6)
	if err != nil || got != 10 {
		t.Errorf("1.000000 of a currency at scale 6, in 0.100 lots, is %d, %v; want 10", got, err)
	}
	if _, err := lotsOfBaseMinor(-1, 1, 0, 2); err == nil {
		t.Error("a negative base balance was accepted; there is no such thing")
	}
}

// The staleness horizon. A view too old to trust is reported as unknown rather than acted on,
// because a stale position is more dangerous than a missing one: it looks like an answer, and the
// ladder it produces is the one the engine refuses.
func TestAStaleViewIsReportedAsUnknown(t *testing.T) {
	fake, w := walletFixture(t)
	fake.setPosition("acc_m", "RAIN-BA", "12")
	if !w.refresh(context.Background(), "test") {
		t.Fatal("the opening pass failed")
	}
	if _, fresh := w.snapshot(); !fresh {
		t.Fatal("a view just published is not fresh")
	}

	horizon := time.Duration(w.stale) * w.every
	w.mu.Lock()
	w.view.at = time.Now().Add(-horizon + 100*time.Millisecond)
	w.mu.Unlock()
	if _, fresh := w.snapshot(); !fresh {
		t.Error("a view inside the horizon was reported as stale")
	}

	w.mu.Lock()
	w.view.at = time.Now().Add(-horizon - time.Millisecond)
	w.mu.Unlock()
	view, fresh := w.snapshot()
	if fresh {
		t.Error("a view past the horizon was reported as fresh")
	}
	// The content is still handed back, so a caller that wants to log what it last saw can;
	// what it must not do is plan on it, and the bool is what says so.
	if raw, listed := view.position("RAIN-BA"); !listed || raw != "12" {
		t.Errorf("the stale view lost its content: %q, %v", raw, listed)
	}
}

// A failed read keeps the last view rather than publishing half of one. A view assembled from a
// failed positions call would report every market flat, and a maker that believes it is flat lays
// shorts it cannot back, which is the exact failure this whole file exists to end.
func TestAFailedReadKeepsTheLastView(t *testing.T) {
	fake, w := walletFixture(t)
	fake.setPosition("acc_m", "RAIN-BA", "12")
	if !w.refresh(context.Background(), "test") {
		t.Fatal("the opening pass failed")
	}

	fake.positionsDown = &apiError{Status: 503, Code: "service_unavailable", Message: "away"}
	if w.refresh(context.Background(), "test") {
		t.Error("a pass whose positions read failed reported success")
	}
	view, _ := w.snapshot()
	if raw, listed := view.position("RAIN-BA"); !listed || raw != "12" {
		t.Errorf("a failed pass overwrote the last good view: %q, %v", raw, listed)
	}

	// Nothing at all was ever read: unknown from the start, which is the consolidated path.
	_, fresh := newWallet(w.c, "acc_other", time.Second, func(string, ...any) {}).snapshot()
	if fresh {
		t.Error("a wallet that has never read anything reported a fresh view")
	}
}

// The out of band ask, floored: every refused sell asks, and three markets refuse in the same
// second when something is wrong, so a burst of asks must not become a burst of reads.
func TestAskingRepeatedlyIsFlooredOnTheWalletToo(t *testing.T) {
	fake, w := walletFixture(t)
	w.every = time.Hour // only an ask can drive a pass here
	w.floor = time.Hour

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go w.run(ctx)
	for i := 0; i < 50; i++ {
		w.ask()
	}
	time.Sleep(200 * time.Millisecond)
	// One for the opening pass run() takes before its first select, and none for the asks.
	if got := fake.countCalls("GET /v1/accounts/acc_m/positions"); got > 1 {
		t.Errorf("50 asks inside the floor produced %d positions reads, want at most the opening one", got)
	}
}

// And an ask outside the floor does drive a pass, promptly: a maker holding a wrong belief is
// quoting one ask until this lands.
func TestAnAskRefreshesTheViewOutOfBand(t *testing.T) {
	fake, w := walletFixture(t)
	w.every = time.Hour
	w.floor = 0

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go w.run(ctx)

	fake.setPosition("acc_m", "RAIN-BA", "40")
	w.ask()
	deadline := time.After(5 * time.Second)
	for {
		view, fresh := w.snapshot()
		if raw, listed := view.position("RAIN-BA"); fresh && listed && raw == "40" {
			return
		}
		select {
		case <-deadline:
			t.Fatal("an ask never produced a pass")
		case <-time.After(10 * time.Millisecond):
		}
	}
}
