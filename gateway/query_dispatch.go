package gateway

import (
	"context"
	"fmt"

	"github.com/clobberhq/clobber/internal/boundary"
)

// Query is the engine side of every typed read: the kind names the method, the payload is its
// request, the answer is its response, all through the codecs the *_wire.go files wrote. With
// it a *Cell is a boundary.Engine (Submit it already had), so boundary.Serve can put the engine
// on a socket exactly as it is, and RemoteReads on the other side answers the handlers with the
// same bytes the Cell would have.
//
// A request that does not decode is answered with an error rather than closing the connection:
// the peer sent a well framed record with a bad body, which is the peer's mistake to hear
// about, not a reason to drop every other reader's connection. A kind nobody registered is
// refused the same way the boundary refuses it.
func (c *Cell) Query(ctx context.Context, kind boundary.QueryKind, payload []byte) ([]byte, error) {
	switch kind {
	case boundary.QueryListMarkets:
		return serveQuery(payload, DecodeListMarketsReq, c.ListMarkets, EncodeListMarketsResp)
	case boundary.QueryMarketDetail:
		return serveQuery(payload, DecodeMarketDetailReq, c.MarketDetail, EncodeMarketDetailResp)
	case boundary.QueryBookSnapshot:
		return serveQuery(payload, DecodeBookSnapshotReq, c.BookSnapshot, EncodeBookSnapshotResp)
	case boundary.QueryListOrders:
		return serveQuery(payload, DecodeListOrdersReq, c.ListOrders, EncodeListOrdersResp)
	case boundary.QueryMarketScales:
		return serveQuery(payload, DecodeMarketScalesReq, c.MarketScales, EncodeMarketScalesResp)
	case boundary.QueryReadOrder:
		return serveQuery(payload, DecodeReadOrderReq, c.ReadOrder, EncodeReadOrderResp)
	case boundary.QueryOrderByClientID:
		return serveQuery(payload, DecodeOrderByClientIDReq, c.OrderByClientID, EncodeOrderByClientIDResp)
	case boundary.QueryMarketByID:
		return serveQuery(payload, DecodeMarketByIDReq, c.MarketByID, EncodeMarketByIDResp)
	case boundary.QueryIdemLookup:
		return serveQuery(payload, DecodeIdemLookupReq, c.IdemLookup, encodeIdemLookupRespOrPanic)
	case boundary.QueryCurrencyScale:
		return serveQuery(payload, DecodeCurrencyScaleReq, c.CurrencyScale, EncodeCurrencyScaleResp)
	case boundary.QueryLookupMarket:
		return serveQuery(payload, DecodeLookupMarketReq, c.LookupMarket, EncodeLookupMarketResp)
	case boundary.QueryCashBalance:
		return serveQuery(payload, DecodeCashBalanceReq, c.CashBalance, EncodeCashBalanceResp)
	case boundary.QueryBalances:
		return serveQuery(payload, DecodeBalancesReq, c.Balances, EncodeBalancesResp)
	case boundary.QueryListCurrencies:
		return serveQuery(payload, DecodeListCurrenciesReq, c.ListCurrencies, EncodeListCurrenciesResp)
	case boundary.QueryListTenants:
		return serveQuery(payload, DecodeListTenantsReq, c.ListTenants, EncodeListTenantsResp)
	case boundary.QueryOpenMarkets:
		return serveQuery(payload, DecodeOpenMarketsReq, c.OpenMarkets, EncodeOpenMarketsResp)
	case boundary.QueryMarketStatus:
		return serveQuery(payload, DecodeMarketStatusReq, c.MarketStatus, EncodeMarketStatusResp)
	case boundary.QuerySnapshotTenant:
		return serveQuery(payload, DecodeSnapshotTenantReq, c.SnapshotTenant, EncodeSnapshotTenantResp)
	case boundary.QueryTenantHash:
		return serveQuery(payload, DecodeTenantHashReq, c.TenantHash, EncodeTenantHashResp)
	case boundary.QueryTenantGauge:
		return serveQuery(payload, DecodeTenantGaugeReq, c.TenantGauge, EncodeTenantGaugeResp)
	case boundary.QueryAccountExists:
		return serveQuery(payload, DecodeAccountExistsReq, c.AccountExists, EncodeAccountExistsResp)
	case boundary.QueryPositions:
		return serveQuery(payload, DecodePositionsReq, c.Positions, EncodePositionsResp)
	case boundary.QueryListAccounts:
		return serveQuery(payload, DecodeListAccountsReq, c.ListAccounts, EncodeListAccountsResp)
	case boundary.QueryLedgerScales:
		return serveQuery(payload, DecodeLedgerScalesReq, c.LedgerScales, EncodeLedgerScalesResp)
	case boundary.QueryListWebhooks:
		return serveQuery(payload, DecodeListWebhooksReq, c.ListWebhooks, EncodeListWebhooksResp)
	case boundary.QueryWebhookByID:
		return serveQuery(payload, DecodeWebhookByIDReq, c.WebhookByID, EncodeWebhookByIDResp)
	case boundary.QueryTopOfBook:
		return serveQuery(payload, DecodeTopOfBookReq, c.TopOfBook, EncodeTopOfBookResp)
	case boundary.QueryEngineStatus:
		return serveQuery(payload, DecodeEngineStatusReq, c.EngineStatus, EncodeEngineStatusResp)
	case boundary.QueryKeyView:
		return serveQuery(payload, DecodeKeyViewReq, c.KeyView, EncodeKeyViewResp)
	case boundary.QueryFeedAnchor:
		return serveQuery(payload, DecodeFeedAnchorReq, c.FeedAnchor, EncodeFeedAnchorResp)
	case boundary.QueryDueTenants:
		return serveQuery(payload, DecodeDueTenantsReq, c.DueTenants, EncodeDueTenantsResp)
	case boundary.QueryEngineNanos:
		return serveQuery(payload, DecodeEngineNanosReq, c.EngineNanos, EncodeEngineNanosResp)
	case boundary.QueryPromote:
		return serveQuery(payload, DecodePromoteReq, c.Promote, EncodePromoteResp)
	case boundary.QueryDemote:
		return serveQuery(payload, DecodeDemoteReq, c.Demote, EncodeDemoteResp)
	case boundary.QueryRecentResults:
		return serveQuery(payload, DecodeRecentResultsReq, c.RecentResults, EncodeRecentResultsResp)
	}
	return nil, &boundary.UnknownQueryError{Kind: kind}
}

var _ boundary.Engine = (*Cell)(nil)

// serveQuery is one read answered: decode, call the Cell's method, encode.
func serveQuery[Req, Resp any](payload []byte, dec func([]byte) (Req, error),
	call func(Req) (Resp, error), enc func([]byte, Resp) []byte) ([]byte, error) {
	req, err := dec(payload)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", boundary.ErrProtocol, err)
	}
	resp, err := call(req)
	if err != nil {
		return nil, err
	}
	return enc(nil, resp), nil
}

// encodeIdemLookupRespOrPanic adapts the one encoder that can fail. It fails only on an event
// kind the engine does not know, which an engine cannot have produced, so reaching it is a bug
// in this binary, not a request to refuse.
func encodeIdemLookupRespOrPanic(dst []byte, r IdemLookupResp) []byte {
	b, err := EncodeIdemLookupResp(dst, r)
	if err != nil {
		panic("gateway: encoding an idempotency lookup the engine produced: " + err.Error())
	}
	return b
}
