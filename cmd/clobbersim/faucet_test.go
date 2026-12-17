package main

// The faucet's tests: the level is held and not re-credited, a bot's refusal reaches it, and the
// bots ask when the market says insufficient_balance. All against the fake API, no network.

import (
	"context"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// faucetFixture is a fake API with two currencies and two bot accounts, the shape animate builds.
func faucetFixture(t *testing.T) (*fakeAPI, *client, *faucet) {
	t.Helper()
	fake := newFakeAPI()
	fake.currencies["PLAY"] = 2
	fake.currencies["GEMS"] = 3
	ts := httptest.NewServer(fake)
	t.Cleanup(ts.Close)

	c := newClient(ts.URL, "ck_test_faucet", 500)
	f := newFaucet(c, []string{"acc_maker", "acc_taker"}, "1000",
		map[string]int{"PLAY": 2, "GEMS": 3}, func(string, ...any) {})
	return fake, c, f
}

func balanceOf(t *testing.T, fake *fakeAPI, account, currency string) int64 {
	t.Helper()
	fake.mu.Lock()
	defer fake.mu.Unlock()
	return fake.balances[account][currency]
}

// The level is a level: a drained account is brought back to it, an account already there is not
// touched, and one above it is left alone rather than clawed back. This is the whole fix, in the
// numbers the sandbox actually produced (a maker down to 202.74 of 1,000 PLAY).
func TestTheFaucetHoldsTheBankrollLevel(t *testing.T) {
	fake, _, f := faucetFixture(t)
	if !f.watch([]string{"PLAY", "GEMS"}) {
		t.Fatal("the first market's currencies were not new to the faucet")
	}
	fake.setBalance("acc_maker", "PLAY", 20274) // 202.74, the drained maker
	fake.setBalance("acc_taker", "PLAY", 26)    // 0.26, the drained taker
	fake.setBalance("acc_taker", "GEMS", 4_000_000)

	f.refill(context.Background())

	for _, want := range []struct {
		account, currency string
		minor             int64
	}{
		{"acc_maker", "PLAY", 100000},  // topped back up to 1000.00
		{"acc_maker", "GEMS", 1000000}, // never funded before: the whole level
		{"acc_taker", "PLAY", 100000},  //
		{"acc_taker", "GEMS", 4000000}, // above the level already: untouched
	} {
		if got := balanceOf(t, fake, want.account, want.currency); got != want.minor {
			t.Errorf("%s %s is %d, want %d", want.account, want.currency, got, want.minor)
		}
	}

	// A second pass over accounts that are now at the level credits nothing at all: the sandbox
	// gains only what the bots spent, so a faucet on a 30 second ticker cannot inflate it.
	credits := fake.countCalls("POST /v1/accounts/acc_maker/credits")
	f.refill(context.Background())
	if got := fake.countCalls("POST /v1/accounts/acc_maker/credits"); got != credits {
		t.Errorf("a pass over a funded account credited %d times, want 0", got-credits)
	}
}

// A currency no market uses is not stocked: the faucet funds what the bots trade, not the
// environment's whole currency list.
func TestTheFaucetOnlyStocksWhatTheBotsTrade(t *testing.T) {
	fake, _, f := faucetFixture(t)
	f.watch([]string{"PLAY"})
	f.refill(context.Background())
	if got := balanceOf(t, fake, "acc_maker", "GEMS"); got != 0 {
		t.Errorf("GEMS was credited %d before any market needed it", got)
	}
	if f.watch([]string{"PLAY"}) {
		t.Error("a second market on the same currency reported new currencies")
	}
}

// The out of band path: a refused bot asks, and the faucet refills without waiting out its
// ticker. A dry market with no quotes is the failure being fixed, so the recovery has to be
// prompt, not eventual.
func TestTheFaucetRefillsWhenABotAsks(t *testing.T) {
	fake, _, f := faucetFixture(t)
	f.every = time.Hour // only an ask can drive a pass here
	f.floor = 0
	f.watch([]string{"PLAY"})
	fake.setBalance("acc_maker", "PLAY", 26)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go f.run(ctx)
	f.ask()

	deadline := time.After(5 * time.Second)
	for {
		if balanceOf(t, fake, "acc_maker", "PLAY") == 100000 {
			return
		}
		select {
		case <-deadline:
			t.Fatal("the faucet never refilled the account that asked")
		case <-time.After(10 * time.Millisecond):
		}
	}
}

// Asks are cheap and frequent (one per refused order, on every bot at once), so they are floored:
// a market that has gone dry cannot turn a burst of refusals into a burst of balance reads.
func TestAskingRepeatedlyIsFloored(t *testing.T) {
	fake, _, f := faucetFixture(t)
	f.every = time.Hour
	f.floor = time.Hour
	f.watch([]string{"PLAY"})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go f.run(ctx)
	for i := 0; i < 50; i++ {
		f.ask()
	}
	time.Sleep(200 * time.Millisecond)
	if got := fake.countCalls("GET /v1/accounts/acc_maker/balances"); got > 1 {
		t.Errorf("50 asks inside the floor produced %d balance reads, want at most 1", got)
	}
}

// Both bots ask the faucet when the market refuses them for balance, and only then: a paused
// market or a bad request is not a funding problem.
func TestABotRefusedForBalanceAsksTheFaucet(t *testing.T) {
	broke := &apiError{Status: 422, Code: "insufficient_balance", Message: "account acc_m is short 231.51 PLAY"}
	closed := &apiError{Status: 409, Code: "market_not_open", Message: "the market is paused"}

	mk := &marketMath{symbol: "GEMS-PLAY", priceScale: 2, qtyScale: 0, tick: 1, lot: 1, min: 0, max: 10000}
	asks := 0
	m := newMaker(nil, mk, "acc_m", 3, time.Second, 1, func(string, ...any) {})
	m.ask = func() { asks++ }
	m.reactTo(broke)
	m.reactTo(broke)
	if asks != 2 {
		t.Errorf("the maker asked %d times for 2 refusals", asks)
	}
	m.reactTo(closed)
	if asks != 2 {
		t.Errorf("the maker asked the faucet for a closed market")
	}

	asks = 0
	tk := newTaker(nil, mk, "acc_t", 1, 1, func(string, ...any) {})
	tk.ask = func() { asks++ }
	tk.reactTo(broke)
	if asks != 1 {
		t.Errorf("the taker asked %d times for 1 refusal", asks)
	}
	tk.reactTo(closed)
	if asks != 1 {
		t.Errorf("the taker asked the faucet for a closed market")
	}
}

// insufficient_balance is not always about money: a short sale that would leave held contracts
// unbacked carries the same code, and the demo maker produces those regularly. An ask that
// follows a pass which credited nothing goes back to the ticker, so one such bot cannot have the
// faucet reading balances every few seconds for as long as it runs.
func TestAnAskAfterAnUnproductivePassWaitsForTheTicker(t *testing.T) {
	fake, _, f := faucetFixture(t)
	f.every = time.Hour
	f.floor = 0
	f.watch([]string{"PLAY"})

	// The first pass funds both accounts, so it is productive.
	if !f.refill(context.Background()) {
		t.Fatal("the opening pass credited nothing")
	}
	// The second finds them at the level: nothing to do, and nothing an ask can fix.
	if f.refill(context.Background()) {
		t.Fatal("a pass over funded accounts reported a credit")
	}
	reads := fake.countCalls("GET /v1/accounts/acc_maker/balances")

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go f.run(ctx)
	for i := 0; i < 20; i++ {
		f.ask()
		time.Sleep(5 * time.Millisecond)
	}
	if got := fake.countCalls("GET /v1/accounts/acc_maker/balances"); got != reads {
		t.Errorf("%d balance reads after an unproductive pass, want 0", got-reads)
	}
}

// The deadband: a bot that is merely trading is not credited a trickle on every pass, which is
// what pinning a live account to an exact level does (53 top up lines in the first four minutes
// on the sandbox, one per currency per bot per pass). It is refilled once it has actually run
// down, and then all the way back to the level.
//
// The band is half the level since 2026-09-08, not a quarter: a five deep ladder on three markets
// holds enough at once that a quarter left too little free at the bottom of the deadband. See
// faucetBand, and the arithmetic in deploy/sandbox/clobbersim.service.
func TestTheFaucetLeavesATradingAccountAlone(t *testing.T) {
	fake, _, f := faucetFixture(t)
	f.watch([]string{"PLAY"})
	fake.setBalance("acc_maker", "PLAY", 99_973) // 999.73 of 1000: a maker mid ladder
	fake.setBalance("acc_taker", "PLAY", 60_000) // 600.00: down, but still inside the band

	if f.refill(context.Background()) {
		t.Error("a pass credited an account that is only trading")
	}
	if got := balanceOf(t, fake, "acc_maker", "PLAY"); got != 99_973 {
		t.Errorf("the maker was topped up to %d inside the band", got)
	}
	if got := balanceOf(t, fake, "acc_taker", "PLAY"); got != 60_000 {
		t.Errorf("the taker was topped up to %d inside the band", got)
	}

	// Under the band, and the refill goes all the way back to the level.
	fake.setBalance("acc_taker", "PLAY", 49_999)
	if !f.refill(context.Background()) {
		t.Fatal("an account under the band was not refilled")
	}
	if got := balanceOf(t, fake, "acc_taker", "PLAY"); got != 100_000 {
		t.Errorf("the refill left %d, want the full level", got)
	}

	// The band is what faucetBand says it is, so the two cannot drift apart silently.
	if faucetBand != 2 {
		t.Errorf("faucetBand is %d: this test's numbers are written for half the level", faucetBand)
	}
}

// The maker's own tests, including the two that used to live here (the one ask a refusal used to
// force forever, and the requote that costs one request whatever its depth), are in maker_test.go
// since 2026-09-08: they need a wallet, which is a piece of machinery the faucet has nothing to do
// with.

// The line that made an operator ask "why do we keep logging this" has to answer it itself. It says
// which account of how many the pass is on, and, from the second top up onward, how long the
// bots took to burn what it is putting back, which is the drain rate the line exists to expose.
func TestTheToppedUpLineSaysWhereInThePassItIsAndHowFastItDrained(t *testing.T) {
	fake, f, said := faucetSaying(t)
	f.watch([]string{"PLAY"})

	fake.setBalance("acc_maker", "PLAY", 20274)
	f.refillOn(context.Background(), "asked")
	if len(*said) == 0 {
		t.Fatal("a pass that credited said nothing")
	}
	first := (*said)[0]
	if !strings.HasPrefix(first, "⛽ 1/2 ") {
		t.Fatalf("no glyph and no fraction: %q", first)
	}
	if !strings.HasSuffix(first, "faucet: acc_maker topped up: PLAY +797.26 from 202.74 (level 1000)") {
		t.Fatalf("the words the line always said did not survive: %q", first)
	}

	// Drain it again: now there IS a previous top up, so the line reports the interval the bots
	// took to burn what it is putting back.
	*said = nil
	fake.setBalance("acc_maker", "PLAY", 20274)
	f.refillOn(context.Background(), "interval")
	if len(*said) == 0 {
		t.Fatal("the second drain credited nothing")
	}
	if !strings.Contains((*said)[0], "from 202.74 in ") {
		t.Fatalf("the second top up did not report how long the bots took: %q", (*said)[0])
	}
}

// faucetSaying is faucetFixture with the info lines captured. The debug ones are dropped the way
// production drops them: this binary defaults its floor to debug, and every announce here is a
// debug line on purpose (a pass every 30 seconds cannot afford one at info).
func faucetSaying(t *testing.T) (*fakeAPI, *faucet, *[]string) {
	t.Helper()
	fake, _, f := faucetFixture(t)
	said := new([]string)
	f.logf = func(format string, args ...any) {
		line := fmt.Sprintf(format, args...)
		if strings.HasPrefix(line, "debug: ") {
			return
		}
		*said = append(*said, line)
	}
	return fake, f, said
}

// The taker is step 2 of 2, so the fraction is a fraction of the accounts and not a running
// count of the ones that happened to be short.
func TestTheFractionCountsAccountsNotCredits(t *testing.T) {
	fake, f, said := faucetSaying(t)
	f.watch([]string{"PLAY"})

	fake.setBalance("acc_maker", "PLAY", 100000) // at the level: nothing to do
	fake.setBalance("acc_taker", "PLAY", 26)     // drained
	f.refillOn(context.Background(), "interval")

	if len(*said) != 1 {
		t.Fatalf("wrote %d lines, want only the account that was short: %v", len(*said), *said)
	}
	if !strings.HasPrefix((*said)[0], "⛽ 2/2 ") {
		t.Fatalf("the taker is the second of two accounts: %q", (*said)[0])
	}
}
