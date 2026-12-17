package engine

import (
	goerrors "errors"
	"strings"
	"testing"

	"github.com/clobberhq/clobber/errors"
)

func TestCreateMarketValidation(t *testing.T) {
	base := quickstartMarket()
	cases := []struct {
		name   string
		mutate func(*CreateMarket)
		code   errors.Code
	}{
		{"valid", func(*CreateMarket) {}, ""},
		{"lowercase symbol", func(m *CreateMarket) { m.Symbol = "will-it-rain" }, errors.CodeInvalidRequest},
		{"symbol too short", func(m *CreateMarket) { m.Symbol = "AB" }, errors.CodeInvalidRequest},
		{"symbol too long", func(m *CreateMarket) { m.Symbol = string(make([]byte, 49)) }, errors.CodeInvalidRequest},
		{"symbol with a space", func(m *CreateMarket) { m.Symbol = "WILL IT RAIN" }, errors.CodeInvalidRequest},
		{"no settlement currency", func(m *CreateMarket) { m.SettlementCurrency = "" }, errors.CodeInvalidRequest},
		{"no id", func(m *CreateMarket) { m.Market = "" }, errors.CodeInvalidRequest},
		{"created halted", func(m *CreateMarket) { m.Status = MarketStatusHalted }, errors.CodeInvalidRequest},
		{"zero tick", func(m *CreateMarket) { m.TickSize = 0 }, errors.CodeInvalidRequest},
		{"zero lot", func(m *CreateMarket) { m.LotSize = 0 }, errors.CodeInvalidRequest},
		{"inverted range", func(m *CreateMarket) { m.MinPrice, m.MaxPrice = 100, 0 }, errors.CodeInvalidRequest},
		{"bounds off the tick grid", func(m *CreateMarket) { m.TickSize = 7 }, errors.CodeInvalidTick},
		{"fees beyond 100 percent", func(m *CreateMarket) { m.TakerFeeBps = 10001 }, errors.CodeInvalidRequest},
		{"rebate beyond 100 percent", func(m *CreateMarket) { m.MakerFeeBps = -10001 }, errors.CodeInvalidRequest},
		{"base currency on a binary market", func(m *CreateMarket) { m.BaseCurrency = "BTC" }, errors.CodeInvalidRequest},
		// The grid rule: thousandths of a contract at a one cent tick would make some fills
		// unrepresentable in cents, so the market never opens.
		{"grid not exact", func(m *CreateMarket) { m.QtyScale = 3 }, errors.CodeInvalidRequest},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			body := base
			c.mutate(&body)
			s := NewState()
			_, err := s.Apply(cmd(tenant, "req_x", 1, body))
			if got := errors.CodeOf(err); got != c.code {
				t.Errorf("got %v (code %q), want %q", err, got, c.code)
			}
		})
	}
}

// A scalar or pair market created with neither bound used to answer "max_price must be above
// min_price", which sends the caller looking for the min_price they never wrote. Only binary has a
// ceiling of its own, so the other two kinds are told the field is required, by name.
func TestScalarAndPairMarketsAreToldTheirCeilingIsRequired(t *testing.T) {
	for _, kind := range []MarketKind{MarketKindScalar, MarketKindPair} {
		t.Run(kind.String(), func(t *testing.T) {
			body := quickstartMarket()
			body.MarketKd = kind
			body.MinPrice, body.MaxPrice = 0, 0
			if kind == MarketKindPair {
				body.BaseCurrency = "BTC"
			}
			_, err := NewState().Apply(cmd(tenant, "req_x", 1, body))
			if got := errors.CodeOf(err); got != errors.CodeInvalidRequest {
				t.Fatalf("got %v (code %q), want invalid_request", err, got)
			}
			var e *errors.Error
			if !goerrors.As(err, &e) || e.Param != "max_price" {
				t.Fatalf("the error must name max_price, got %v", err)
			}
			if !strings.Contains(e.Message, "required") {
				t.Errorf("the message must say the field is required, got %q", e.Message)
			}
		})
	}

	// A binary market keeps its own defaults: the gateway fills 0 and 1 in, and nothing here asks
	// for a ceiling that the kind already knows.
	if _, err := NewState().Apply(cmd(tenant, "req_b", 1, quickstartMarket())); err != nil {
		t.Fatalf("binary market with the contract's bounds: %v", err)
	}
}

func TestPairMarketNeedsABaseCurrency(t *testing.T) {
	s := NewState()
	body := quickstartMarket()
	body.MarketKd = MarketKindPair
	_, err := s.Apply(cmd(tenant, "req_x", 1, body))
	if got := errors.CodeOf(err); got != errors.CodeInvalidRequest {
		t.Errorf("got %v (code %q), want invalid_request", err, got)
	}

	body.BaseCurrency = usdc // same as settlement
	if _, err := s.Apply(cmd(tenant, "req_y", 1, body)); errors.CodeOf(err) != errors.CodeInvalidRequest {
		t.Error("a pair market trading a currency against itself must be refused")
	}
}

func TestSymbolsAreUniquePerTenantOnly(t *testing.T) {
	s := NewState()
	mustApply(t, s, cmd(tenant, "req_1", 1, quickstartMarket()))

	// Same symbol, same tenant: refused.
	dup := quickstartMarket()
	dup.Market = "mkt_other"
	if _, err := s.Apply(cmd(tenant, "req_2", 2, dup)); errors.CodeOf(err) != errors.CodeAlreadyExists {
		t.Error("a duplicate symbol in one environment must be refused")
	}
	// Same id, same tenant: also refused.
	if _, err := s.Apply(cmd(tenant, "req_3", 3, quickstartMarket())); errors.CodeOf(err) != errors.CodeAlreadyExists {
		t.Error("a duplicate market id must be refused")
	}
	// Same symbol in another tenant: fine, and a different market.
	other := TenantID("env_other")
	mustApply(t, s, cmd(other, "req_4", 4, quickstartMarket()))
	if _, ok := s.MarketBySymbol(other, "WILL-IT-RAIN-BA"); !ok {
		t.Error("the other tenant should have its own market with that symbol")
	}
}

func TestMarketLifecycle(t *testing.T) {
	legal := []struct{ from, to MarketStatus }{
		{MarketStatusDraft, MarketStatusOpen},
		{MarketStatusOpen, MarketStatusHalted},
		{MarketStatusOpen, MarketStatusClosed},
		{MarketStatusHalted, MarketStatusOpen},
		{MarketStatusHalted, MarketStatusClosed},
		{MarketStatusClosed, MarketStatusOpen},
		{MarketStatusOpen, MarketStatusOpen}, // idempotent
	}
	for _, c := range legal {
		if err := checkTransition(c.from, c.to); err != nil {
			t.Errorf("%s to %s should be allowed: %v", c.from, c.to, err)
		}
	}

	illegal := []struct{ from, to MarketStatus }{
		{MarketStatusDraft, MarketStatusHalted},
		{MarketStatusDraft, MarketStatusClosed},
		{MarketStatusOpen, MarketStatusDraft},
		// Resolution is its own command, not an update: it has payouts to write.
		{MarketStatusClosed, MarketStatusResolved},
		{MarketStatusResolved, MarketStatusSettled},
		{MarketStatusSettled, MarketStatusOpen},
	}
	for _, c := range illegal {
		if err := checkTransition(c.from, c.to); err == nil {
			t.Errorf("%s to %s should be refused", c.from, c.to)
		}
	}
}

func TestUpdateMarket(t *testing.T) {
	s := NewState()
	mustApply(t, s, cmd(tenant, "req_1", 1, quickstartMarket()))

	halted := MarketStatusHalted
	maker, taker := int32(-5), int32(30)
	closesAt := int64(999)
	mustApply(t, s, cmd(tenant, "req_2", 2, UpdateMarket{
		Market: market, Status: &halted, MakerFeeBps: &maker, TakerFeeBps: &taker,
		ClosesAt: &closesAt, HaltReason: "circuit breaker",
	}))

	m, _ := s.Market(tenant, market)
	if m.Status != MarketStatusHalted || m.HaltReason != "circuit breaker" {
		t.Errorf("status %s reason %q", m.Status, m.HaltReason)
	}
	if m.MakerFeeBps != -5 || m.TakerFeeBps != 30 || m.ClosesAt != 999 {
		t.Errorf("fees %d/%d closesAt %d", m.MakerFeeBps, m.TakerFeeBps, m.ClosesAt)
	}

	// A nil field means "leave this alone": resuming must not reset the fees.
	open := MarketStatusOpen
	mustApply(t, s, cmd(tenant, "req_3", 3, UpdateMarket{Market: market, Status: &open}))
	if m.MakerFeeBps != -5 || m.TakerFeeBps != 30 {
		t.Errorf("a partial update reset the fees to %d/%d", m.MakerFeeBps, m.TakerFeeBps)
	}
	if m.HaltReason != "" {
		t.Errorf("halt reason survived the resume: %q", m.HaltReason)
	}
	if m.ClosesAt != 999 {
		t.Errorf("closes_at was reset to %d", m.ClosesAt)
	}
}

func TestUpdateUnknownMarket(t *testing.T) {
	s := NewState()
	open := MarketStatusOpen
	_, err := s.Apply(cmd(tenant, "req_1", 1, UpdateMarket{Market: "mkt_nope", Status: &open}))
	if got := errors.CodeOf(err); got != errors.CodeNotFound {
		t.Errorf("got %v (code %q), want not_found", err, got)
	}
}

// A market in one tenant is invisible to another, even by its exact id.
func TestMarketsAreTenantScoped(t *testing.T) {
	s := NewState()
	mustApply(t, s, cmd(tenant, "req_1", 1, quickstartMarket()))
	if _, ok := s.Market("env_attacker", market); ok {
		t.Error("another tenant can see the market")
	}
	open := MarketStatusOpen
	_, err := s.Apply(cmd("env_attacker", "req_2", 2, UpdateMarket{Market: market, Status: &open}))
	if got := errors.CodeOf(err); got != errors.CodeNotFound {
		t.Errorf("cross tenant update gave %v (code %q), want not_found", err, got)
	}
}

func TestContractValueAndCollateralSource(t *testing.T) {
	s := NewState()
	mustApply(t, s, cmd(tenant, "req_1", 1, quickstartMarket()))

	m, _ := s.Market(tenant, market)
	if got := m.ContractValue(); got != 100 {
		t.Errorf("contract value = %d, want 100 (1.00 on a two decimal currency)", got)
	}
	currency, perContract, scale, ok := s.MarketCollateral(tenant, market)
	if !ok || currency != usdc || perContract != 100 || scale != 0 {
		t.Errorf("collateral source = %v %d %d %v", currency, perContract, scale, ok)
	}
	// Pair markets mint nothing, so they have no escrow to check.
	pair := quickstartMarket()
	pair.Market, pair.Symbol, pair.MarketKd, pair.BaseCurrency = "mkt_pair", "BTC-USDC", MarketKindPair, "BTC"
	mustApply(t, s, cmd(tenant, "req_2", 2, pair))
	if _, _, _, ok := s.MarketCollateral(tenant, "mkt_pair"); ok {
		t.Error("a pair market should report no collateral requirement")
	}
	// And an unknown market is not silently treated as collateral free.
	if _, _, _, ok := s.MarketCollateral(tenant, "mkt_nope"); ok {
		t.Error("an unknown market must report false")
	}
}

// A scalar market settles inside its own range, so one contract is worth the width of that range.
func TestScalarMarketContractValue(t *testing.T) {
	s := NewState()
	scalar := quickstartMarket()
	scalar.Market, scalar.Symbol, scalar.MarketKd = "mkt_temp", "MAX-TEMP-BA", MarketKindScalar
	scalar.MinPrice, scalar.MaxPrice = 1000, 4000 // 10.00 to 40.00
	mustApply(t, s, cmd(tenant, "req_1", 1, scalar))

	m, _ := s.Market(tenant, "mkt_temp")
	if got := m.ContractValue(); got != 3000 {
		t.Errorf("contract value = %d, want 3000 (the width of the range)", got)
	}
}

// The contract's lifecycle table: a draft market's configuration is still editable. The whole
// merged shape re-judges through the creation validator, and the symbol re-indexes, which is
// what makes a mistyped symbol cost an edit instead of a symbol.
func TestDraftMarketConfigurationIsEditable(t *testing.T) {
	s := NewState()
	mkt := quickstartMarket()
	mkt.Status = MarketStatusDraft
	mustApply(t, s, cmd(tenant, "req_m", 1, mkt))

	sym := "RENAMED-MARKET"
	tick := Price(5)
	mustApply(t, s, cmd(tenant, "req_e", 2, UpdateMarket{
		Market: market, Symbol: &sym, TickSize: &tick,
	}))
	m, _ := s.Market(tenant, market)
	if m.Symbol != "RENAMED-MARKET" || m.TickSize != 5 {
		t.Fatalf("edited draft: %+v", m)
	}
	// The old symbol is free again; the new one resolves.
	if _, ok := s.MarketBySymbol(tenant, "WILL-IT-RAIN-BA"); ok {
		t.Fatal("the old symbol still resolves")
	}
	if got, ok := s.MarketBySymbol(tenant, "RENAMED-MARKET"); !ok || got.ID != market {
		t.Fatal("the new symbol does not resolve")
	}

	// An edit that merges into an invalid shape is refused whole: a tick off the price grid.
	badTick := Price(3)
	if _, err := s.Apply(cmd(tenant, "req_bad", 3, UpdateMarket{
		Market: market, TickSize: &badTick,
	})); errors.CodeOf(err) != errors.CodeInvalidTick {
		t.Fatalf("off-grid tick on a draft: %v", err)
	}

	// Open it: the configuration freezes, with the reason in the refusal.
	open := MarketStatusOpen
	mustApply(t, s, cmd(tenant, "req_open", 4, UpdateMarket{Market: market, Status: &open}))
	sym2 := "TOO-LATE"
	if _, err := s.Apply(cmd(tenant, "req_late", 5, UpdateMarket{
		Market: market, Symbol: &sym2,
	})); errors.CodeOf(err) != errors.CodeInvalidRequest {
		t.Fatalf("config edit on an open market: %v", err)
	}
}
