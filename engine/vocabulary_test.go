package engine

import "testing"

// The strings in this test are the contract's wire values. If one of them changes, a customer's
// switch statement breaks, so this test exists to make that a deliberate act.
func TestWireStringsMatchTheContract(t *testing.T) {
	cases := []struct {
		got  string
		want string
	}{
		{SideBuy.String(), "buy"},
		{SideSell.String(), "sell"},
		{OrderTypeLimit.String(), "limit"},
		{OrderTypeMarket.String(), "market"},
		{TIFGTC.String(), "gtc"},
		{TIFIOC.String(), "ioc"},
		{TIFFOK.String(), "fok"},
		{TIFDay.String(), "day"},
		{STPCancelMaker.String(), "cancel_maker"},
		{STPCancelTaker.String(), "cancel_taker"},
		{STPDecrement.String(), "decrement"},
		{MarketKindBinary.String(), "binary"},
		{MarketKindScalar.String(), "scalar"},
		{MarketKindPair.String(), "pair"},
		{MarketStatusDraft.String(), "draft"},
		{MarketStatusOpen.String(), "open"},
		{MarketStatusHalted.String(), "halted"},
		{MarketStatusClosed.String(), "closed"},
		{MarketStatusResolved.String(), "resolved"},
		{MarketStatusSettled.String(), "settled"},
		{OrderStatusOpen.String(), "open"},
		{OrderStatusPartiallyFilled.String(), "partially_filled"},
		{OrderStatusFilled.String(), "filled"},
		{OrderStatusCancelled.String(), "cancelled"},
		{OrderStatusRejected.String(), "rejected"},
		{OrderStatusExpired.String(), "expired"},
		{LiquidityMaker.String(), "maker"},
		{LiquidityTaker.String(), "taker"},
		{OutcomeYes.String(), "yes"},
		{OutcomeNo.String(), "no"},
		{OutcomeVoid.String(), "void"},
		{KeyRoleReadOnly.String(), "read_only"},
		{KeyRoleTrading.String(), "trading"},
		{KeyRoleAdmin.String(), "admin"},
		// The webhook event names the contract lists.
		{EvMarketSettled.String(), "market.settled"},
		{EvBalanceChanged.String(), "account.balance_changed"},
	}
	for _, c := range cases {
		if c.got != c.want {
			t.Errorf("wire string = %q, contract says %q", c.got, c.want)
		}
	}
}

// A zero value must never look like a valid choice. Every enum here defaults to invalid so a
// forgotten field fails loudly instead of silently meaning "buy" or "open".
func TestZeroValuesAreInvalid(t *testing.T) {
	if Side(0).String() != "invalid" || OrderType(0).String() != "invalid" ||
		TimeInForce(0).String() != "invalid" || SelfTradePrevention(0).String() != "invalid" ||
		MarketKind(0).String() != "invalid" || MarketStatus(0).String() != "invalid" ||
		OrderStatus(0).String() != "invalid" || Liquidity(0).String() != "invalid" ||
		OutcomeKind(0).String() != "invalid" || CancelReason(0).String() != "invalid" ||
		BalanceChangeReason(0).String() != "invalid" || CommandKind(0).String() != "invalid" ||
		EventKind(0).String() != "invalid" {
		t.Error("a zero enum value must render as invalid")
	}
}

func TestTerminalOrderStates(t *testing.T) {
	terminal := []OrderStatus{OrderStatusFilled, OrderStatusCancelled, OrderStatusRejected, OrderStatusExpired}
	live := []OrderStatus{OrderStatusOpen, OrderStatusPartiallyFilled}
	for _, s := range terminal {
		if !s.Terminal() {
			t.Errorf("%s should be terminal", s)
		}
	}
	for _, s := range live {
		if s.Terminal() {
			t.Errorf("%s should not be terminal", s)
		}
	}
}

func TestOnlyOpenMarketsAcceptOrders(t *testing.T) {
	for _, s := range []MarketStatus{
		MarketStatusDraft, MarketStatusHalted, MarketStatusClosed,
		MarketStatusResolved, MarketStatusSettled,
	} {
		if s.AcceptsOrders() {
			t.Errorf("%s must not accept orders", s)
		}
	}
	if !MarketStatusOpen.AcceptsOrders() {
		t.Error("open must accept orders")
	}
}

func TestSideOpposite(t *testing.T) {
	if SideBuy.Opposite() != SideSell || SideSell.Opposite() != SideBuy {
		t.Error("buy and sell must be each other's opposite")
	}
	if SideInvalid.Opposite() != SideInvalid {
		t.Error("the invalid side has no opposite")
	}
}

// Every command and event body must report the kind it is registered under. A copy/paste error
// here would journal a command as the wrong kind and corrupt replay, which is exactly the kind of
// bug that is invisible until a restore.
func TestBodiesReportTheirOwnKind(t *testing.T) {
	commands := map[CommandKind]CommandBody{
		CmdCreateMarket:      CreateMarket{},
		CmdUpdateMarket:      UpdateMarket{},
		CmdCreateAccount:     CreateAccount{},
		CmdCredit:            Credit{},
		CmdPlaceOrder:        PlaceOrder{},
		CmdCancelOrder:       CancelOrder{},
		CmdCancelAll:         CancelAll{},
		CmdResolveMarket:     ResolveMarket{},
		CmdTick:              Tick{},
		CmdSetLimits:         SetLimits{},
		CmdCreateAPIKey:      CreateAPIKey{},
		CmdRevokeAPIKey:      RevokeAPIKey{},
		CmdConfigureCurrency: ConfigureCurrency{},
		CmdCreateWebhook:     CreateWebhook{},
		CmdDeleteWebhook:     DeleteWebhook{},
		CmdMergeTenant:       MergeTenant{},
		CmdEvictTenant:       EvictTenant{},
	}
	for k := CmdInvalid + 1; k < cmdKindMax; k++ {
		if _, ok := commands[k]; !ok {
			t.Fatalf("command kind %d has no body registered here, so nothing checks that it is "+
				"named, encoded and handled", k)
		}
	}
	for want, body := range commands {
		if got := body.Kind(); got != want {
			t.Errorf("%T reports kind %v, registered as %v", body, got, want)
		}
		if got := (Command{Body: body}).Kind(); got != want {
			t.Errorf("Command{%T}.Kind() = %v, want %v", body, got, want)
		}
		if want.String() == "invalid" {
			t.Errorf("command kind %d has no wire name", want)
		}
	}
	if (Command{}).Kind() != CmdInvalid {
		t.Error("a command with no body must be invalid")
	}

	events := map[EventKind]EventBody{
		EvMarketCreated:      MarketCreated{},
		EvMarketUpdated:      MarketUpdated{},
		EvMarketResolved:     MarketResolved{},
		EvMarketSettled:      MarketSettled{},
		EvAccountCreated:     AccountCreated{},
		EvBalanceChanged:     BalanceChanged{},
		EvOrderAccepted:      OrderAccepted{},
		EvOrderRejected:      OrderRejected{},
		EvOrderCancelled:     OrderCancelled{},
		EvOrderExpired:       OrderExpired{},
		EvFill:               Fill{},
		EvTrade:              Trade{},
		EvBookDelta:          BookDelta{},
		EvLimitsChanged:      LimitsChanged{},
		EvAPIKeyCreated:      APIKeyCreated{},
		EvAPIKeyRevoked:      APIKeyRevoked{},
		EvCurrencyConfigured: CurrencyConfigured{},
		EvWebhookCreated:     WebhookCreated{},
		EvWebhookDeleted:     WebhookDeleted{},
		EvTenantMerged:       TenantMerged{},
		EvTenantEvicted:      TenantEvicted{},
	}
	for k := EvInvalid + 1; k < evKindMax; k++ {
		if _, ok := events[k]; !ok {
			t.Fatalf("event kind %d has no body registered here, so nothing checks that it is "+
				"named, encoded and handled", k)
		}
	}
	for want, body := range events {
		if got := body.Kind(); got != want {
			t.Errorf("%T reports kind %v, registered as %v", body, got, want)
		}
		if got := (Event{Body: body}).Kind(); got != want {
			t.Errorf("Event{%T}.Kind() = %v, want %v", body, got, want)
		}
		if want.String() == "invalid" {
			t.Errorf("event kind %d has no wire name", want)
		}
	}
	if (Event{}).Kind() != EvInvalid {
		t.Error("an event with no body must be invalid")
	}
}
