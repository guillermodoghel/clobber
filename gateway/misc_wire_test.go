package gateway

import (
	"testing"

	"github.com/clobberhq/clobber/engine"
)

func sampleWebhook() engine.Webhook {
	return engine.Webhook{
		ID: "wh_01J8", URL: "https://example.test/hooks", Events: []string{"fill", "order.cancelled"},
		Description: "everything the bot cares about", CreatedAt: 1_756_000_000_000_000_000,
	}
}

func TestMiscWireRoundTrips(t *testing.T) {
	roundTrip(t, "PositionsReq", PositionsReq{Tenant: "t_1", Account: "acc_9"}, EncodePositionsReq, DecodePositionsReq)
	roundTrip(t, "PositionsResp", PositionsResp{
		Found: true,
		Views: []engine.PositionView{
			{Market: "mkt_1", Symbol: "BTC-100K", Qty: -5_000, Basis: 3_050_000, LastTrade: 610_000, QtyScale: 3, Currency: "USDC", MinPrice: 0, MaxPrice: 1_000_000},
			{Market: "mkt_2", Symbol: "ETH-5K", Qty: 12, Basis: 0, LastTrade: 0, QtyScale: 0, Currency: "ARS", MinPrice: -100, MaxPrice: 100},
		},
		Scales: []ScaleRow{{Currency: "USDC", Scale: 6}, {Currency: "ARS", Scale: 2}},
	}, EncodePositionsResp, DecodePositionsResp)
	roundTrip(t, "PositionsResp/flat-account", PositionsResp{Found: true}, EncodePositionsResp, DecodePositionsResp)
	roundTrip(t, "PositionsResp/no-account", PositionsResp{}, EncodePositionsResp, DecodePositionsResp)

	roundTrip(t, "ListAccountsReq", ListAccountsReq{Tenant: "t_1", Reference: "user-42"}, EncodeListAccountsReq, DecodeListAccountsReq)
	roundTrip(t, "ListAccountsReq/all", ListAccountsReq{Tenant: "t_1"}, EncodeListAccountsReq, DecodeListAccountsReq)
	roundTrip(t, "ListAccountsResp", ListAccountsResp{Accounts: []engine.Account{
		{ID: "acc_1", Reference: "user-1", CreatedAt: 1_756_000_000_000_000_000},
		{ID: "acc_2", Reference: "", CreatedAt: 1},
	}}, EncodeListAccountsResp, DecodeListAccountsResp)
	roundTrip(t, "ListAccountsResp/none", ListAccountsResp{}, EncodeListAccountsResp, DecodeListAccountsResp)

	roundTrip(t, "LedgerScalesReq", LedgerScalesReq{Tenant: "t_1", Markets: []engine.MarketID{"mkt_1", "mkt_2"}, Currencies: []engine.CurrencyCode{"USDC"}},
		EncodeLedgerScalesReq, DecodeLedgerScalesReq)
	roundTrip(t, "LedgerScalesReq/currencies-only", LedgerScalesReq{Tenant: "t_1", Currencies: []engine.CurrencyCode{"USDC", "ARS"}},
		EncodeLedgerScalesReq, DecodeLedgerScalesReq)
	roundTrip(t, "LedgerScalesReq/empty-page", LedgerScalesReq{Tenant: "t_1"}, EncodeLedgerScalesReq, DecodeLedgerScalesReq)
	roundTrip(t, "LedgerScalesResp", LedgerScalesResp{
		Symbols: []MarketSymbol{{Market: "mkt_1", Symbol: "BTC-100K"}},
		Scales:  []ScaleRow{{Currency: "USDC", Scale: 6}, {Currency: "XYZ", Scale: 2}},
	}, EncodeLedgerScalesResp, DecodeLedgerScalesResp)
	roundTrip(t, "LedgerScalesResp/empty", LedgerScalesResp{}, EncodeLedgerScalesResp, DecodeLedgerScalesResp)

	roundTrip(t, "ListWebhooksReq", ListWebhooksReq{Tenant: "t_1"}, EncodeListWebhooksReq, DecodeListWebhooksReq)
	roundTrip(t, "ListWebhooksResp", ListWebhooksResp{Webhooks: []engine.Webhook{sampleWebhook(), {ID: "wh_2", URL: "https://b.test"}}},
		EncodeListWebhooksResp, DecodeListWebhooksResp)
	roundTrip(t, "ListWebhooksResp/none", ListWebhooksResp{}, EncodeListWebhooksResp, DecodeListWebhooksResp)

	roundTrip(t, "WebhookByIDReq", WebhookByIDReq{Tenant: "t_1", Webhook: "wh_01J8"}, EncodeWebhookByIDReq, DecodeWebhookByIDReq)
	roundTrip(t, "WebhookByIDResp", WebhookByIDResp{Found: true, Webhook: sampleWebhook()}, EncodeWebhookByIDResp, DecodeWebhookByIDResp)
	roundTrip(t, "WebhookByIDResp/missing", WebhookByIDResp{}, EncodeWebhookByIDResp, DecodeWebhookByIDResp)
}
