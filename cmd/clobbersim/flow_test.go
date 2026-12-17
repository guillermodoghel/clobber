package main

// Flow mode's rules (CLO-286): the settings resolve backward compatibly, a flow environment is
// never minted pair inventory, a trader never sells what it does not hold, its resting prices
// stay inside the market and on the right side of the book, and against a real cell whose venue
// holds the only inventory, resale emerges from the crowd alone.

import (
	"context"
	"encoding/json"
	"fmt"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestTheSpecKeepsTodayWhenNothingIsSaid(t *testing.T) {
	yes, no := true, false
	cases := []struct {
		name    string
		mode    string
		traders int
		lots    int
		mint    *bool
		want    simSpec
	}{
		{"absent", "", 0, 0, nil, simSpec{mode: modeMakerTaker, mintBase: true}},
		{"maker_taker ignores the crowd", modeMakerTaker, 12, 3, nil, simSpec{mode: modeMakerTaker, mintBase: true}},
		{"maker_taker without minting", modeMakerTaker, 0, 0, &no, simSpec{mode: modeMakerTaker, mintBase: false}},
		{"flow: five traders, one lot, nothing minted", modeFlow, 0, 0, nil, simSpec{mode: modeFlow, traders: 5, maxLots: 1}},
		{"flow may mint when asked", modeFlow, 4, 0, &yes, simSpec{mode: modeFlow, traders: 4, maxLots: 1, mintBase: true}},
		{"flow may trade bigger when asked", modeFlow, 0, 3, nil, simSpec{mode: modeFlow, traders: 5, maxLots: 3}},
		{"a crowd of one is two", modeFlow, 1, 0, nil, simSpec{mode: modeFlow, traders: minFlowTraders, maxLots: 1}},
		{"a crowd is capped", modeFlow, 500, 0, nil, simSpec{mode: modeFlow, traders: maxFlowTraders, maxLots: 1}},
	}
	for _, c := range cases {
		got, err := specFor(c.mode, c.traders, c.lots, c.mint, flowDefaults{})
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if got != c.want {
			t.Errorf("%s: got %+v, want %+v", c.name, got, c.want)
		}
	}
	// The flags stand in for an entry that does not say.
	got, _ := specFor(modeFlow, 0, 0, nil, flowDefaults{traders: 6, maxLots: 2})
	if got.traders != 6 || got.maxLots != 2 {
		t.Errorf("the flag defaults were not used: %+v", got)
	}
	if _, err := specFor("market_maker", 0, 0, nil, flowDefaults{}); err == nil {
		t.Error("an unknown mode must be refused, not guessed at")
	}
}

// An entry written before the mode existed decodes to the same spec it always meant.
func TestTheTargetsPayloadIsBackwardCompatible(t *testing.T) {
	var body struct {
		Targets []target `json:"targets"`
	}
	raw := `{"targets":[
		{"env":"env_old","key":"ck_test_a"},
		{"env":"env_rate","key":"ck_test_b","rate":0.25},
		{"env":"env_flow","key":"ck_test_c","rate":2,"mode":"flow","traders":4,"max_lots":2,"mint_base":false}
	]}`
	if err := json.Unmarshal([]byte(raw), &body); err != nil {
		t.Fatal(err)
	}
	old, flow := body.Targets[0], body.Targets[2]
	s, _ := specFor(old.Mode, old.Traders, old.MaxLots, old.MintBase, flowDefaults{})
	if s != (simSpec{mode: modeMakerTaker, mintBase: true}) {
		t.Errorf("an entry with no mode resolved to %+v", s)
	}
	if body.Targets[1].Rate != 0.25 {
		t.Errorf("rate lost: %v", body.Targets[1].Rate)
	}
	s, _ = specFor(flow.Mode, flow.Traders, flow.MaxLots, flow.MintBase, flowDefaults{})
	if s != (simSpec{mode: modeFlow, traders: 4, maxLots: 2, mintBase: false}) {
		t.Errorf("the flow entry resolved to %+v", s)
	}
}

func TestWithoutMintingThePairBaseIsNeverFunded(t *testing.T) {
	pair, bin := pairGrid(), binaryGrid()
	if got := fundedCurrencies(pair, true); len(got) != 2 {
		t.Errorf("minting: %v, want settlement and base, today's behaviour", got)
	}
	if got := fundedCurrencies(pair, false); len(got) != 1 || got[0] != pair.settlement {
		t.Errorf("not minting: %v, want only %s", got, pair.settlement)
	}
	if got := fundedCurrencies(bin, false); len(got) != 1 || got[0] != bin.settlement {
		t.Errorf("a contract market funds its settlement currency either way, got %v", got)
	}
}

// Thousands of draws over random books: the rules hold on every one of them.
func TestATraderSellsOnlyWhatItHoldsAndPricesInsideTheMarket(t *testing.T) {
	rnd := rand.New(rand.NewSource(286))
	mk := pairGrid()
	total := mk.ticksTotal()
	sawResale, sawBid, sawCross := false, false, false
	for i := 0; i < 20000; i++ {
		var b flowBook
		if rnd.Intn(4) > 0 {
			b.ask, b.hasAsk = 1+rnd.Int63n(total), true
		}
		if rnd.Intn(3) > 0 {
			top := total
			if b.hasAsk {
				top = b.ask
			}
			b.bid, b.hasBid = rnd.Int63n(top), true
		}
		held := int64(0)
		if rnd.Intn(2) == 0 {
			held = 1 + rnd.Int63n(5)
		}
		basis, last := int64(-1), int64(-1)
		if rnd.Intn(2) == 0 {
			basis = rnd.Int63n(total + 1)
		}
		if rnd.Intn(2) == 0 {
			last = rnd.Int63n(total + 1)
		}
		// Half the draws at the default of one lot, half with room for bigger orders.
		maxLots := int64(1)
		if i%2 == 1 {
			maxLots = 10
		}
		a := decideFlow(rnd, mk, b, held, basis, last, maxLots)
		if a.kind == "" {
			continue
		}
		if a.lots <= 0 || a.lots > maxLots {
			t.Fatalf("draw %d: %+v sized outside 1..%d lots", i, a, maxLots)
		}
		if a.ticks < 0 || a.ticks > total {
			t.Fatalf("draw %d: %+v priced outside the market (0..%d ticks)", i, a, total)
		}
		switch a.kind {
		case "sell_ioc", "rest_sell":
			if held == 0 || a.lots > held {
				t.Fatalf("draw %d: sold %d holding %d", i, a.lots, held)
			}
		}
		switch a.kind {
		case "rest_sell":
			sawResale = true
			if ref := max(basis, last); ref >= 0 && a.ticks < ref {
				t.Fatalf("draw %d: resting sell at %d under the reference %d", i, a.ticks, ref)
			}
			if b.hasBid && b.bid < total && a.ticks <= b.bid {
				t.Fatalf("draw %d: resting sell at %d would cross the bid %d", i, a.ticks, b.bid)
			}
		case "rest_bid":
			sawBid = true
			if b.hasAsk && a.ticks >= b.ask {
				t.Fatalf("draw %d: resting bid at %d is not under the ask %d", i, a.ticks, b.ask)
			}
		case "buy_ioc":
			sawCross = true
			if !b.hasAsk || a.ticks != b.ask {
				t.Fatalf("draw %d: a cross at %d, the ask is %d (%t)", i, a.ticks, b.ask, b.hasAsk)
			}
		case "sell_ioc":
			if !b.hasBid || a.ticks != b.bid {
				t.Fatalf("draw %d: a hit at %d, the bid is %d (%t)", i, a.ticks, b.bid, b.hasBid)
			}
		}
	}
	if !sawResale || !sawBid || !sawCross {
		t.Errorf("20,000 draws never produced every action: resale %t, bid %t, cross %t", sawResale, sawBid, sawCross)
	}
}

// The markup is a share of the price, so a table at 150.00 moves by dollars, not by one tick.
func TestTheMarkupIsAShareOfThePrice(t *testing.T) {
	mk := pairGrid()      // min 0.01, tick 0.01
	ticks := int64(14999) // 150.00
	if got := markupTicks(mk, ticks, 1000); got != 1500 {
		t.Errorf("10%% of 150.00 is %d ticks, want 1500", got)
	}
	if got := markupTicks(mk, 0, 300); got != 1 {
		t.Errorf("a markup never rounds to nothing, got %d", got)
	}
}

func TestAHolderGoesBackToItsOwnMarkets(t *testing.T) {
	rnd := rand.New(rand.NewSource(1))
	all := make([]*marketMath, 400)
	for i := range all {
		all[i] = &marketMath{symbol: fmt.Sprintf("M%03d", i)}
	}
	mine := all[7]
	hits := 0
	for i := 0; i < 10000; i++ {
		if pickMarket(rnd, all, []*marketMath{mine}) == mine {
			hits++
		}
	}
	// flowHolderBias plus the uniform share: about 40% of the picks, not 1 in 400.
	if hits < 3600 || hits > 4400 {
		t.Errorf("a holder picked its market %d times in 10,000, want about 4,000", hits)
	}
	if pickMarket(rnd, nil, nil) != nil {
		t.Error("no markets is no pick")
	}
}

func TestStaleOrdersLiveLongerInASlowEnvironment(t *testing.T) {
	if got := staleAfter(3); got != 2*time.Minute {
		t.Errorf("a busy environment: %s, want the two minute floor", got)
	}
	if got := staleAfter(1.0 / 60); got != 40*time.Minute {
		t.Errorf("one action a minute: %s, want forty minutes", got)
	}
	if got := staleAfter(1.0 / 86400); got != 6*time.Hour {
		t.Errorf("one action a day: %s, want the six hour ceiling", got)
	}
}

func TestAPairHoldingIsTheAvailableBase(t *testing.T) {
	mk := pairGrid() // base GEMS at scale 2, lot 1 at qty scale 0
	tr := newTrader("acc_x")
	tr.balances = map[string]wireBalance{"GEMS": {Currency: "GEMS", Available: "3.00"}}
	if got := tr.heldLots(mk); got != 3 {
		t.Errorf("held %d, want 3", got)
	}
	tr.adj[mk.symbol] = -3
	if got := tr.heldLots(mk); got != 0 {
		t.Errorf("after offering all of it, held %d, want 0", got)
	}
	bin := binaryGrid()
	tr.positions = map[string]string{bin.symbol: "5"}
	tr.resting = []restingOrder{{market: bin.symbol, side: "sell", lots: 2}}
	if got := tr.heldLots(bin); got != 3 {
		t.Errorf("a long of 5 with 2 offered: held %d, want 3", got)
	}
	tr.positions[bin.symbol] = "-4"
	if got := tr.heldLots(bin); got != 0 {
		t.Errorf("a short holds nothing to sell, got %d", got)
	}
}

// The end to end case: a pair market whose only inventory is a venue's six units, resting as
// asks. The fleet animates it in flow mode from a targets entry, and within a bounded time a
// trader has sold to another trader what it bought from the venue, while the base currency in
// the environment is still exactly the venue's six.
func TestResaleEmergesAgainstAVenueWithoutMintedInventory(t *testing.T) {
	url, key := cellFixture(t)
	ctx := context.Background()
	c := newClient(url, key, 500)
	if err := c.createCurrency(ctx, "TBL", 0); err != nil {
		t.Fatalf("currency: %v", err)
	}
	if _, err := c.createMarket(ctx, marketReq{
		Symbol: "TBL-USDC", Kind: "pair", BaseCurrency: "TBL", SettlementCurrency: "USDC",
		TickSize: "1.00", LotSize: "1", MinPrice: "1.00", MaxPrice: "200.00",
	}); err != nil {
		t.Fatalf("market: %v", err)
	}
	venue, err := c.createAccount(ctx, "venue")
	if err != nil {
		t.Fatalf("venue: %v", err)
	}
	if err := c.credit(ctx, venue, "TBL", "6"); err != nil {
		t.Fatalf("stock: %v", err)
	}
	for _, p := range []string{"50.00", "51.00", "52.00"} {
		if _, err := c.place(ctx, venue, orderReq{Market: "TBL-USDC", Side: "sell", Type: "limit", Price: p, Qty: "2"}); err != nil {
			t.Fatalf("venue ask at %s: %v", p, err)
		}
	}

	targets := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, `{"targets":[{"env":"env_venue","key":%q,"rate":3,"mode":"flow","traders":3}]}`, key)
	}))
	defer targets.Close()
	runCtx, cancel := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() {
		done <- run(runCtx, config{
			baseURL: url, rate: 500, seed: 286, bankroll: "100000",
			takerRate: 0.5, discover: 500 * time.Millisecond,
			out: testWriter{t}, targetsURL: targets.URL,
		})
	}()
	defer func() { cancel(); <-done }()

	type order struct {
		Account   string `json:"account"`
		Side      string `json:"side"`
		FilledQty string `json:"filled_qty"`
		Qty       string `json:"qty"`
	}
	resold := func() bool {
		var page struct {
			Data []order `json:"data"`
		}
		if err := c.do(ctx, http.MethodGet, "/v1/orders?limit=200", "", nil, &page); err != nil {
			t.Fatalf("listing orders: %v", err)
		}
		for _, o := range page.Data {
			// The default crowd trades one lot an order, buys and resales alike.
			if o.Account != venue && o.Qty != "1" {
				t.Fatalf("a crowd order of %s lots, want 1: %+v", o.Qty, o)
			}
		}
		for _, o := range page.Data {
			if o.Side == "sell" && o.Account != venue && o.FilledQty != "" && o.FilledQty != "0" {
				return true
			}
		}
		return false
	}
	deadline := time.Now().Add(60 * time.Second)
	for !resold() {
		if time.Now().After(deadline) {
			t.Fatal("no trader resold anything in 60s")
		}
		time.Sleep(250 * time.Millisecond)
	}

	// Nobody was minted a table: the environment's TBL is still the venue's six.
	var accounts struct {
		Data []struct {
			ID        string `json:"id"`
			Reference string `json:"reference"`
		} `json:"data"`
	}
	if err := c.do(ctx, http.MethodGet, "/v1/accounts?limit=200", "", nil, &accounts); err != nil {
		t.Fatalf("listing accounts: %v", err)
	}
	// Every crowd account says what it is in its reference, so a reader of the environment can
	// tell the fleet from the venue and from real visitors without asking the fleet.
	crowd := 0
	for _, a := range accounts.Data {
		if strings.HasPrefix(a.Reference, "clobbersim-trader-") {
			crowd++
		}
	}
	if crowd != 3 {
		t.Errorf("%d accounts carry the crowd's reference prefix, want the 3 traders", crowd)
	}
	var tables int64
	for _, a := range accounts.Data {
		bals, err := c.balances(ctx, a.ID)
		if err != nil {
			t.Fatalf("balances of %s: %v", a.ID, err)
		}
		if b, ok := bals["TBL"]; ok {
			n, err := parseDec(b.Total, 0)
			if err != nil {
				t.Fatalf("TBL total %q: %v", b.Total, err)
			}
			tables += n
		}
	}
	if tables != 6 {
		t.Errorf("the environment holds %d TBL across %d accounts, want the venue's 6", tables, len(accounts.Data))
	}
}
