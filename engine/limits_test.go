package engine

import (
	stderrors "errors"
	"fmt"
	"strings"
	"testing"

	"github.com/clobberhq/clobber/errors"
)

// limitsFixture is a tenant with money, a market and whatever caps the test wants.
type limitsFixture struct {
	t  *testing.T
	st *State
	n  int
}

func newLimitsFixture(t *testing.T, l Limits) *limitsFixture {
	t.Helper()
	f := &limitsFixture{t: t, st: NewState()}
	// Set the caps first, then build the fixture unmetered enough to exist. Tests that cap
	// markets or accounts set them again after the setup they need.
	f.must(SetLimits{Limits: l})
	return f
}

func (f *limitsFixture) apply(body CommandBody) error {
	f.n++
	_, err := f.st.Apply(Command{
		Tenant: "env_lim", ID: CommandID(fmt.Sprintf("req_%d", f.n)),
		IssuedAt: int64(f.n), Body: body,
	})
	return err
}

func (f *limitsFixture) must(body CommandBody) {
	f.t.Helper()
	if err := f.apply(body); err != nil {
		f.t.Fatalf("%T: %v", body, err)
	}
}

// wantLimitExceeded checks both halves of what the contract promises a caller: a code they can
// branch on, and a param telling them which field to look at.
func wantLimitExceeded(t *testing.T, err error, param string) {
	t.Helper()
	if !stderrors.Is(err, errors.Sentinel(errors.CodeLimitExceeded)) {
		t.Fatalf("expected limit_exceeded, got %v", err)
	}
	var e *errors.Error
	if stderrors.As(err, &e) && e.Param != param {
		t.Fatalf("limit_exceeded should name %q as the offending param, got %q", param, e.Param)
	}
}

// symbolFor turns a market id into something the symbol validator accepts: uppercase, digits and
// hyphens only, at least three characters.
func symbolFor(id MarketID) string {
	return "LIM-" + strings.ToUpper(strings.ReplaceAll(string(id), "_", "-"))
}

func (f *limitsFixture) market(id MarketID) CreateMarket {
	return CreateMarket{
		Market: id, Symbol: symbolFor(id), MarketKd: MarketKindPair, Status: MarketStatusOpen,
		SettlementCurrency: "USDC", BaseCurrency: "BTC",
		TickSize: 1, LotSize: 1, MinPrice: 1, MaxPrice: 1_000_000,
	}
}

func TestLimitMaxMarkets(t *testing.T) {
	f := newLimitsFixture(t, Limits{MaxMarkets: 3})
	for i := 0; i < 3; i++ {
		f.must(f.market(MarketID(fmt.Sprintf("mkt_%d", i))))
	}
	wantLimitExceeded(t, f.apply(f.market("mkt_over")), "markets")

	// The refusal must have changed nothing.
	if got := len(f.st.tenants["env_lim"].markets); got != 3 {
		t.Fatalf("a refused market was created anyway: %d markets", got)
	}
}

func TestLimitMaxAccounts(t *testing.T) {
	f := newLimitsFixture(t, Limits{MaxAccounts: 2})
	f.must(CreateAccount{Account: "acc_1", Reference: "one"})
	f.must(CreateAccount{Account: "acc_2", Reference: "two"})
	wantLimitExceeded(t, f.apply(CreateAccount{Account: "acc_3", Reference: "three"}), "accounts")

	ts := f.st.tenants["env_lim"]
	if len(ts.accounts) != 2 || len(ts.byReference) != 2 {
		t.Fatalf("a refused account left something behind: %d accounts, %d references",
			len(ts.accounts), len(ts.byReference))
	}
}

// setup builds a market and two funded accounts, then applies the caps the test cares about.
func (f *limitsFixture) tradeable(l Limits) {
	f.t.Helper()
	f.must(f.market("mkt"))
	for _, a := range []AccountID{"acc_a", "acc_b"} {
		f.must(CreateAccount{Account: a, Reference: string(a)})
		f.must(Credit{Account: a, Currency: "USDC", Amount: 1 << 40})
		f.must(Credit{Account: a, Currency: "BTC", Amount: 1 << 40})
	}
	f.must(SetLimits{Limits: l})
}

func (f *limitsFixture) order(i int, side Side, tif TimeInForce) PlaceOrder {
	price := Price(1000)
	if side == SideSell {
		price = 2000
	}
	return PlaceOrder{
		Order: OrderID(fmt.Sprintf("ord_%d", i)), Account: "acc_a", Market: "mkt",
		Side: side, OrderTp: OrderTypeLimit, TIF: tif, Price: price, Qty: 1,
	}
}

func TestLimitMaxOpenOrders(t *testing.T) {
	f := newLimitsFixture(t, Limits{})
	f.tradeable(Limits{MaxOpenOrders: 5})

	for i := 0; i < 5; i++ {
		f.must(f.order(i, SideBuy, TIFGTC))
	}
	wantLimitExceeded(t, f.apply(f.order(99, SideBuy, TIFGTC)), "open_orders")

	if got := f.st.OpenOrderCount("env_lim"); got != 5 {
		t.Fatalf("open order count after a refusal: got %d, want 5", got)
	}

	// Cancelling frees a slot, which is what makes the cap something a customer can work with
	// rather than a wall it hits once and never gets past.
	f.must(CancelOrder{Order: "ord_0"})
	if got := f.st.OpenOrderCount("env_lim"); got != 4 {
		t.Fatalf("a cancel should free a slot: got %d, want 4", got)
	}
	f.must(f.order(100, SideBuy, TIFGTC))
}

// At the cap the customer still has to be able to get out of it. An order that cannot rest cannot
// grow the book, so refusing one would only take away the way down.
func TestLimitLetsThroughOrdersThatCannotRest(t *testing.T) {
	f := newLimitsFixture(t, Limits{})
	f.tradeable(Limits{MaxOpenOrders: 3})

	for i := 0; i < 3; i++ {
		f.must(f.order(i, SideSell, TIFGTC)) // three asks at 2000
	}
	wantLimitExceeded(t, f.apply(f.order(99, SideBuy, TIFGTC)), "open_orders")

	// The same order as ioc is accepted, and it takes liquidity off the book rather than adding.
	f.must(PlaceOrder{
		Order: "ord_ioc", Account: "acc_b", Market: "mkt", Side: SideBuy,
		OrderTp: OrderTypeLimit, TIF: TIFIOC, Price: 2000, Qty: 1,
	})
	if got := f.st.OpenOrderCount("env_lim"); got != 2 {
		t.Fatalf("the ioc order should have consumed a resting ask: got %d open, want 2", got)
	}
}

func TestLimitMaxOpenOrdersPerMarket(t *testing.T) {
	f := newLimitsFixture(t, Limits{})
	f.must(f.market("mkt"))
	f.must(f.market("mkt2"))
	for _, a := range []AccountID{"acc_a", "acc_b"} {
		f.must(CreateAccount{Account: a, Reference: string(a)})
		f.must(Credit{Account: a, Currency: "USDC", Amount: 1 << 40})
	}
	f.must(SetLimits{Limits: Limits{MaxOpenOrders: 100, MaxOpenOrdersPerMarket: 2}})

	f.must(f.order(0, SideBuy, TIFGTC))
	f.must(f.order(1, SideBuy, TIFGTC))
	wantLimitExceeded(t, f.apply(f.order(2, SideBuy, TIFGTC)), "open_orders_per_market")

	// The other market is unaffected: this cap is about one book, not the environment.
	second := f.order(3, SideBuy, TIFGTC)
	second.Market = "mkt2"
	f.must(second)
}

// Zero means no limit, which is what keeps a tenant that predates limits from being retroactively
// broken by one: its snapshot decodes with the zero value. No PLAN is the zero value since
// CLO-207, so this drives Limits{} directly rather than a preset.
func TestLimitZeroMeansUnlimited(t *testing.T) {
	f := newLimitsFixture(t, Limits{})
	for i := 0; i < 300; i++ {
		f.must(f.market(MarketID(fmt.Sprintf("mkt_%d", i))))
	}
	if got := len(f.st.tenants["env_lim"].markets); got != 300 {
		t.Fatalf("unlimited should mean unlimited: %d markets", got)
	}
}

// Lowering a cap below what a tenant already holds must not destroy anything. The tenant simply
// cannot add more. Cancelling a customer's resting orders because someone edited a plan is not a
// thing an exchange gets to do on its own.
func TestLimitLoweredBelowCurrentHoldingsKeepsThem(t *testing.T) {
	f := newLimitsFixture(t, Limits{})
	f.tradeable(Limits{MaxOpenOrders: 10})
	for i := 0; i < 6; i++ {
		f.must(f.order(i, SideBuy, TIFGTC))
	}

	f.must(SetLimits{Limits: Limits{MaxOpenOrders: 2}})
	if got := f.st.OpenOrderCount("env_lim"); got != 6 {
		t.Fatalf("lowering a cap destroyed resting orders: %d left of 6", got)
	}
	wantLimitExceeded(t, f.apply(f.order(50, SideBuy, TIFGTC)), "open_orders")

	// And the tenant can still cancel its way back under, which is the only route down.
	for i := 0; i < 4; i++ {
		f.must(CancelOrder{Order: OrderID(fmt.Sprintf("ord_%d", i))})
	}
	wantLimitExceeded(t, f.apply(f.order(51, SideBuy, TIFGTC)), "open_orders")
	f.must(CancelOrder{Order: "ord_4"})
	f.must(f.order(52, SideBuy, TIFGTC))
}

func TestLimitRejectsNegative(t *testing.T) {
	f := newLimitsFixture(t, Limits{})
	err := f.apply(SetLimits{Limits: Limits{MaxMarkets: -1}})
	if !stderrors.Is(err, errors.Sentinel(errors.CodeInvalidRequest)) {
		t.Fatalf("a negative limit should be invalid_request, got %v", err)
	}
}

// The caps are per tenant, like everything else. A tenant at its ceiling must not be able to
// affect what another tenant is allowed to do.
func TestLimitsAreTenantScoped(t *testing.T) {
	st := NewState()
	n := 0
	apply := func(tenant TenantID, body CommandBody) error {
		n++
		_, err := st.Apply(Command{Tenant: tenant, ID: CommandID(fmt.Sprintf("r%d", n)),
			IssuedAt: int64(n), Body: body})
		return err
	}
	mkt := func(id MarketID) CreateMarket {
		return CreateMarket{Market: id, Symbol: symbolFor(id), MarketKd: MarketKindPair,
			Status: MarketStatusOpen, SettlementCurrency: "USDC", BaseCurrency: "BTC",
			TickSize: 1, LotSize: 1, MinPrice: 1, MaxPrice: 1_000_000}
	}

	if err := apply("env_a", SetLimits{Limits: Limits{MaxMarkets: 1}}); err != nil {
		t.Fatal(err)
	}
	if err := apply("env_a", mkt("m1")); err != nil {
		t.Fatal(err)
	}
	wantLimitExceeded(t, apply("env_a", mkt("m2")), "markets")

	// env_b never set limits, so it has the defaults, and env_a being full is not its problem.
	for i := 0; i < 10; i++ {
		if err := apply("env_b", mkt(MarketID(fmt.Sprintf("m%d", i)))); err != nil {
			t.Fatalf("tenant b refused at %d markets because tenant a is full: %v", i, err)
		}
	}
	if got := st.LimitsFor("env_a").MaxMarkets; got != 1 {
		t.Fatalf("tenant a's limits: got %d", got)
	}
	if got := st.LimitsFor("env_b").MaxMarkets; got != defaultLimits.MaxMarkets {
		t.Fatalf("tenant b should have the defaults: got %d", got)
	}
}

// The open order count is maintained by hand on the order path, so it gets its own check against a
// recount, on a flow that exercises every way an order can leave a book: cancelled, fully filled,
// partly filled then cancelled, and self trade prevented.
func TestOpenOrderCountSurvivesEveryExit(t *testing.T) {
	f := newLimitsFixture(t, Limits{})
	f.tradeable(Limits{})

	// Rest three asks, then take them in different ways.
	for i := 0; i < 3; i++ {
		f.must(PlaceOrder{Order: OrderID(fmt.Sprintf("ask_%d", i)), Account: "acc_a",
			Market: "mkt", Side: SideSell, OrderTp: OrderTypeLimit, TIF: TIFGTC,
			Price: 2000, Qty: 10})
	}
	// A full fill of one, and a partial of the next.
	f.must(PlaceOrder{Order: "take_1", Account: "acc_b", Market: "mkt", Side: SideBuy,
		OrderTp: OrderTypeLimit, TIF: TIFIOC, Price: 2000, Qty: 15})
	// A cancel of what is left.
	f.must(CancelOrder{Order: "ask_2"})
	// A resting buy that never trades, then cancelled.
	f.must(PlaceOrder{Order: "bid_1", Account: "acc_b", Market: "mkt", Side: SideBuy,
		OrderTp: OrderTypeLimit, TIF: TIFGTC, Price: 100, Qty: 1})
	f.must(CancelOrder{Order: "bid_1"})
	// Self trade prevention on the same account, which cancels the maker.
	f.must(PlaceOrder{Order: "stp_maker", Account: "acc_b", Market: "mkt", Side: SideBuy,
		OrderTp: OrderTypeLimit, TIF: TIFGTC, Price: 500, Qty: 5})
	f.must(PlaceOrder{Order: "stp_taker", Account: "acc_b", Market: "mkt", Side: SideSell,
		OrderTp: OrderTypeLimit, TIF: TIFGTC, Price: 500, Qty: 5})

	ts := f.st.tenants["env_lim"]
	want := 0
	for _, m := range ts.markets {
		want += m.book.walkLen()
	}
	if ts.openOrders != want {
		t.Fatalf("open order count drifted: says %d, books hold %d", ts.openOrders, want)
	}
	if err := f.st.checkOrderCounts(); err != nil {
		t.Fatal(err)
	}
}

// --- CLO-207: the plan ceilings, and the promise that moving the default cannot break a tenant ---

// preCLO207DefaultLimits is what defaultLimits held while the paid tier was shared and called
// Production: 200 markets, 100,000 accounts, 50,000 open orders, 25,000 per market. Frozen here as
// a literal on purpose, so the property below survives any later edit to the plan values.
var preCLO207DefaultLimits = Limits{
	MaxMarkets:             200,
	MaxAccounts:            100_000,
	MaxOpenOrders:          50_000,
	MaxOpenOrdersPerMarket: 25_000,
}

// TestDefaultLimitsNeverShrink is the checkable half of what engine/limits.go promises: a tenant is
// never retroactively broken by a cap.
//
// The default is read once, at tenant creation, and then lives in that tenant's own state and in
// the snapshot, so an existing tenant keeps its caps across any deploy. The exposure is a tenant
// created AFTER the default moves, and a from-genesis replay of a log written before it moved. Both
// are safe in exactly one direction: raising a cap cannot refuse a command that used to be
// accepted, while lowering one can. So the rule is that this value only ever grows.
//
// If a future session genuinely needs a smaller default, this test failing is the conversation, not
// the obstacle: the fix is a migration that carries existing tenants explicitly, not a smaller
// literal here.
func TestDefaultLimitsNeverShrink(t *testing.T) {
	for _, c := range []struct {
		what      string
		now, then int
	}{
		{"max_markets", defaultLimits.MaxMarkets, preCLO207DefaultLimits.MaxMarkets},
		{"max_accounts", defaultLimits.MaxAccounts, preCLO207DefaultLimits.MaxAccounts},
		{"max_open_orders", defaultLimits.MaxOpenOrders, preCLO207DefaultLimits.MaxOpenOrders},
		{"max_open_orders_per_market", defaultLimits.MaxOpenOrdersPerMarket, preCLO207DefaultLimits.MaxOpenOrdersPerMarket},
	} {
		if c.now < c.then {
			t.Errorf("the default %s went from %d down to %d; a smaller default can refuse what a tenant could do yesterday, which is the one thing limits.go promises it will not",
				c.what, c.then, c.now)
		}
	}
	if defaultLimits != LimitsBasic {
		t.Errorf("defaultLimits is %+v, want LimitsBasic %+v: an unconfigured tenant sits on the smallest paid box, and nothing in provisioning issues a SetLimits to correct it",
			defaultLimits, LimitsBasic)
	}
}

// TestPlanCeilings pins each plan's caps and the two properties they were sized against
// (docs/measurements/2026-09-01-memory-model.md, docs/PERFORMANCE.md section 3). The numbers
// themselves are a founder call recorded on CLO-207; what this test defends is that nobody moves
// one of them without noticing what it breaks.
func TestPlanCeilings(t *testing.T) {
	for _, c := range []struct {
		plan                                            string
		l                                               Limits
		markets, accounts, openOrders, openOrdersPerMkt int
	}{
		{"sandbox", LimitsSandbox, 20, 1_000, 5_000, 2_000},
		{"basic", LimitsBasic, 1_000, 250_000, 500_000, 250_000},
		{"pro", LimitsPro, 8_000, 2_000_000, 4_000_000, 2_000_000},
	} {
		t.Run(c.plan, func(t *testing.T) {
			want := Limits{
				MaxMarkets:             c.markets,
				MaxAccounts:            c.accounts,
				MaxOpenOrders:          c.openOrders,
				MaxOpenOrdersPerMarket: c.openOrdersPerMkt,
			}
			if c.l != want {
				t.Fatalf("%s caps are %+v, want %+v", c.plan, c.l, want)
			}
			// Every plan has a ceiling. A plan with no cap emits no limit_exceeded, and the
			// M5.3 circuit breaker (gateway/breaker.go) is built entirely on that refusal, so
			// an uncapped plan is a plan whose runaway market never auto halts. Pro was that
			// plan until CLO-207.
			if c.l.Unlimited(c.l.MaxOpenOrders) || c.l.Unlimited(c.l.MaxOpenOrdersPerMarket) {
				t.Errorf("%s has no open order ceiling, so the circuit breaker can never fire on it", c.plan)
			}
			if c.l.Unlimited(c.l.MaxMarkets) || c.l.Unlimited(c.l.MaxAccounts) {
				t.Errorf("%s has no market or account ceiling", c.plan)
			}
			// One book must fill before the environment does, so a market that is running
			// away trips its own cap and the breaker halts THAT market, rather than the total
			// being exhausted and the refusal landing on whichever market placed the order
			// that happened to be last.
			if c.l.MaxOpenOrdersPerMarket >= c.l.MaxOpenOrders {
				t.Errorf("%s: per market %d is not below the tenant total %d, so a runaway book cannot be told apart from a full environment",
					c.plan, c.l.MaxOpenOrdersPerMarket, c.l.MaxOpenOrders)
			}
		})
	}

	// The ladder is ordered. Sandbox exists to be tried, Basic is a 4 GiB box and Pro a 32 GiB
	// one, so every cap grows with the box it is sized from.
	for _, c := range []struct {
		what           string
		sb, basic, pro int
	}{
		{"max_markets", LimitsSandbox.MaxMarkets, LimitsBasic.MaxMarkets, LimitsPro.MaxMarkets},
		{"max_accounts", LimitsSandbox.MaxAccounts, LimitsBasic.MaxAccounts, LimitsPro.MaxAccounts},
		{"max_open_orders", LimitsSandbox.MaxOpenOrders, LimitsBasic.MaxOpenOrders, LimitsPro.MaxOpenOrders},
		{"max_open_orders_per_market", LimitsSandbox.MaxOpenOrdersPerMarket, LimitsBasic.MaxOpenOrdersPerMarket, LimitsPro.MaxOpenOrdersPerMarket},
	} {
		if !(c.sb < c.basic && c.basic < c.pro) {
			t.Errorf("%s is not sandbox < basic < pro: %d, %d, %d", c.what, c.sb, c.basic, c.pro)
		}
	}
}

// TestLimitsForPresetAcceptsBothVocabularies is the compatibility half of CLO-207 at the engine
// boundary: the ladder was renamed on 2026-09-06, and the old preset names keep resolving to the
// plans that replaced them. They arrive from an operator's hand and from runbook steps, so a name
// that worked last week and 400s today is a surprise in the middle of an incident.
func TestLimitsForPresetAcceptsBothVocabularies(t *testing.T) {
	for _, c := range []struct {
		name string
		want Limits
	}{
		{PresetSandbox, LimitsSandbox},
		{PresetBasic, LimitsBasic},
		{PresetPro, LimitsPro},
		{PresetLegacyBasic, LimitsBasic},
		{PresetLegacyPro, LimitsPro},
	} {
		got, ok := LimitsForPreset(c.name)
		if !ok {
			t.Errorf("preset %q was refused", c.name)
			continue
		}
		if got != c.want {
			t.Errorf("preset %q resolved to %+v, want %+v", c.name, got, c.want)
		}
	}
	for _, bad := range []string{"", "gold", "enterprise", "Basic", "PRO"} {
		if _, ok := LimitsForPreset(bad); ok {
			t.Errorf("preset %q was accepted; the vocabulary is exactly PresetNames", bad)
		}
	}
	// Enterprise deliberately has no preset: no box is named for it and nothing is measured, so
	// a ceiling here would be invented rather than derived.
	for _, name := range PresetNames {
		if _, ok := LimitsForPreset(name); !ok {
			t.Errorf("PresetNames lists %q, which LimitsForPreset refuses", name)
		}
	}
}

// TestEveryPlanCapRefusesAtItsCeiling is the other end of trap 2 on CLO-207: the M5.3 circuit
// breaker (gateway/breaker.go) fires on nothing but a limit_exceeded raised by a PlaceOrder, and
// Limits.check is where that error is born. A plan whose cap is the off value produces no refusal,
// so it has no breaker at all, which is what Pro looked like while it was called Dedicated and
// carried Limits{}.
//
// This drives check directly, at count == cap, rather than resting four million orders: it is the
// exact call engine/matching.go makes on the order path, with the exact param the contract's error
// shape promises the caller.
func TestEveryPlanCapRefusesAtItsCeiling(t *testing.T) {
	for _, plan := range []struct {
		name string
		l    Limits
	}{
		{"sandbox", LimitsSandbox},
		{"basic", LimitsBasic},
		{"pro", LimitsPro},
	} {
		t.Run(plan.name, func(t *testing.T) {
			// The two open order caps, the ones the breaker watches.
			wantLimitExceeded(t, plan.l.check(plan.l.MaxOpenOrders, plan.l.MaxOpenOrders,
				"open orders", "open_orders"), "open_orders")
			wantLimitExceeded(t, plan.l.check(plan.l.MaxOpenOrdersPerMarket, plan.l.MaxOpenOrdersPerMarket,
				"open orders in one market", "open_orders_per_market"), "open_orders_per_market")
			// And the two that bound the rest of the footprint.
			wantLimitExceeded(t, plan.l.check(plan.l.MaxMarkets, plan.l.MaxMarkets,
				"markets", "markets"), "markets")
			wantLimitExceeded(t, plan.l.check(plan.l.MaxAccounts, plan.l.MaxAccounts,
				"accounts", "accounts"), "accounts")
			// One below the cap is still served: a ceiling that refuses early is a support
			// ticket, not a protection.
			if err := plan.l.check(plan.l.MaxOpenOrders-1, plan.l.MaxOpenOrders, "open orders", "open_orders"); err != nil {
				t.Errorf("refused one order below the cap: %v", err)
			}
		})
	}

	// The contrast that makes the point: the off value refuses nothing, however far past it the
	// count goes, so a tenant on it can never trip the breaker.
	off := Limits{}
	if err := off.check(1<<40, off.MaxOpenOrders, "open orders", "open_orders"); err != nil {
		t.Fatalf("the off value should never refuse: %v", err)
	}
}
