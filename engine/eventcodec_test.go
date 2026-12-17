package engine

import (
	"reflect"
	"testing"
)

// codecEvents is one populated sample per event kind. The walk below proves the sample set is
// complete, the way vocabulary_test walks command kinds: adding an event kind without a codec
// case and a sample here fails loudly instead of corrupting a snapshot silently.
func codecEvents() map[EventKind]EventBody {
	return map[EventKind]EventBody{
		EvMarketCreated: MarketCreated{
			Market: "mkt_1", Symbol: "WILL-IT-RAIN-BA", MarketKd: MarketKindBinary,
			Status: MarketStatusOpen, SettlementCurrency: "USDC",
			TickSize: 1, LotSize: 1, QtyScale: 0, MinPrice: 0, MaxPrice: 100,
			MakerFeeBps: -5, TakerFeeBps: 20, ClosesAt: 1754006400,
			Metadata: map[string]string{"z": "last", "a": "first"},
		},
		EvMarketUpdated: MarketUpdated{
			Market: "mkt_1", Status: MarketStatusHalted, ClosesAt: 99,
			MakerFeeBps: -1, TakerFeeBps: 30,
			Metadata: map[string]string{"k": "v"}, HaltReason: "circuit breaker",
		},
		EvMarketResolved: MarketResolved{
			Market: "mkt_1", Outcome: Outcome{Kind: OutcomeScalar, Value: 2500},
			EvidenceURL: "https://example.test/proof",
		},
		EvMarketSettled:  MarketSettled{Market: "mkt_1", PaidOut: 25000, Positions: 2},
		EvAccountCreated: AccountCreated{Account: "acc_1", Reference: "user_alice"},
		EvBalanceChanged: BalanceChanged{
			Account: "acc_1", Asset: Cash("USDC"), Reason: ReasonTrade,
			TotalDelta: -15250, HeldDelta: -15250, Total: 84750, Held: 0,
			Note: "sandbox top up",
		},
		EvOrderAccepted: OrderAccepted{
			Order: "ord_1", Account: "acc_1", ClientOrderID: "alice-bid-0001",
			Side: SideBuy, OrderTp: OrderTypeLimit, Price: 61, Qty: 250, FilledQty: 100,
			Status: OrderStatusPartiallyFilled, TIF: TIFGTC,
		},
		EvOrderRejected: OrderRejected{
			Order: "ord_2", Account: "acc_1", ClientOrderID: "x", Reason: "insufficient_balance",
		},
		EvOrderCancelled: OrderCancelled{
			Order: "ord_1", Account: "acc_1", ClientOrderID: "alice-bid-0001",
			RemainingQty: 150, Reason: CancelBySelfTrade,
		},
		EvOrderExpired: OrderExpired{
			Order: "ord_1", Account: "acc_1", ClientOrderID: "alice-bid-0001", RemainingQty: 150,
		},
		EvFill: Fill{
			Fill: "fill_1", Trade: "trd_1", Order: "ord_1", Account: "acc_1",
			Side: SideBuy, Price: 61, Qty: 100, Liquidity: LiquidityTaker,
			Fee: -12, RemainingQty: 150,
		},
		EvTrade: Trade{Trade: "trd_1", Price: 61, Qty: 100, TakerSide: SideBuy},
		EvBookDelta: BookDelta{
			Bids: []Level{{Price: 61, Size: 150}, {Price: 60, Size: 0}},
			Asks: []Level{{Price: 62, Size: 40}},
		},
		EvLimitsChanged:      LimitsChanged{Limits: LimitsBasic},
		EvAPIKeyCreated:      APIKeyCreated{Key: "key_1", Role: KeyRoleTrading, Live: true},
		EvAPIKeyRevoked:      APIKeyRevoked{Key: "key_1"},
		EvCurrencyConfigured: CurrencyConfigured{Code: "GEMS", Scale: 0, Name: "Gems"},
		EvWebhookCreated: WebhookCreated{
			Webhook: "wh_1", URL: "https://example.com/hook",
			Events: []string{"market.settled", "order.filled"}, Description: "primary",
		},
		EvWebhookDeleted: WebhookDeleted{Webhook: "wh_1"},
		EvTenantMerged:   TenantMerged{Tenant: "t_moved"},
		EvTenantEvicted:  TenantEvicted{Tenant: "t_moved"},
	}
}

// Every event kind has to survive a round trip exactly, because snapshots carry events inside
// idempotency records: a field written and not read back would restore a tenant whose replayed
// responses differ from the ones it acknowledged.
func TestEventCodecRoundTripsEveryKind(t *testing.T) {
	samples := codecEvents()
	for k := EvInvalid + 1; k < evKindMax; k++ {
		if _, ok := samples[k]; !ok {
			t.Fatalf("event kind %v has no codec sample registered here, so nothing proves it is "+
				"encoded and decoded", k)
		}
	}

	for kind, body := range samples {
		ev := Event{
			Seq: 42, Tenant: "env_sandbox", Market: "mkt_1",
			Cause: "req_7f3c1a90", At: 1754006400123456789, Body: body,
		}
		encoded, err := EncodeEvent(nil, ev)
		if err != nil {
			t.Fatalf("encode %v: %v", kind, err)
		}
		got, err := DecodeEvent(encoded)
		if err != nil {
			t.Fatalf("decode %v: %v", kind, err)
		}
		if !reflect.DeepEqual(got, ev) {
			t.Errorf("%v did not survive the round trip:\n got %#v\nwant %#v", kind, got, ev)
		}

		// Canonical: the same event always encodes to the same bytes, maps included.
		again, err := EncodeEvent(nil, ev)
		if err != nil {
			t.Fatalf("re-encode %v: %v", kind, err)
		}
		if string(again) != string(encoded) {
			t.Errorf("%v encoded differently twice: map iteration is leaking into the format", kind)
		}
	}
}

func TestEventCodecRefusesAnUnknownKind(t *testing.T) {
	if _, err := EncodeEvent(nil, Event{Seq: 1, Tenant: "env"}); err == nil {
		t.Error("an event with no body encoded without complaint")
	}
	encoded, err := EncodeEvent(nil, Event{Seq: 1, Tenant: "env", Body: APIKeyRevoked{Key: "k"}})
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	// The kind is the last header field; APIKeyRevoked's body is a single short string after it,
	// so the kind byte sits just before the key's length prefix.
	encoded[len(encoded)-3] = 99
	if _, err := DecodeEvent(encoded); err == nil {
		t.Error("an unknown event kind decoded without complaint")
	}
}
