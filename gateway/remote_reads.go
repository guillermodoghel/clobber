package gateway

import (
	"context"

	"github.com/clobberhq/clobber/internal/boundary"
)

// RemoteReads is every typed read of this package answered by an engine on the other side of the
// boundary: each method marshals its request, sends one query, and unmarshals the response,
// with the codecs the *_wire.go files wrote for exactly this. It implements the eight read
// interfaces the handlers already call through their accessors (e.reads(), a.adminReads() and
// the rest), so swapping it in behind those accessors changes no handler. The in-process
// answers are the *Cell methods; (*Cell).Query in query_dispatch.go is what answers these on
// the engine side, kind by kind, with the same methods.
type RemoteReads struct {
	eng boundary.Engine
}

// NewRemoteReads wraps an engine connection (a boundary.Client, or anything that answers
// Query) as the read interfaces.
func NewRemoteReads(eng boundary.Engine) *RemoteReads { return &RemoteReads{eng: eng} }

var (
	_ MarketOrderReads = (*RemoteReads)(nil)
	_ EndpointReads    = (*RemoteReads)(nil)
	_ AdminReads       = (*RemoteReads)(nil)
	_ MetricsReads     = (*RemoteReads)(nil)
	_ HistoryReads     = (*RemoteReads)(nil)
	_ AccountReads     = (*RemoteReads)(nil)
	_ WebhookReads     = (*RemoteReads)(nil)
	_ FeedReads        = (*RemoteReads)(nil)
	_ SplitReads       = (*RemoteReads)(nil)
	_ HandoverReads    = (*RemoteReads)(nil)
)

// remoteCall is one read over the wire. The read interfaces carry no context, exactly as
// Cell.Read carried none: a read waits for its turn on the engine and for nothing else, and a
// dead connection fails it through the client rather than through a deadline.
func remoteCall[Req, Resp any](r *RemoteReads, kind boundary.QueryKind, req Req,
	enc func([]byte, Req) []byte, dec func([]byte) (Resp, error)) (Resp, error) {
	out, err := r.eng.Query(context.Background(), kind, enc(nil, req))
	if err != nil {
		var zero Resp
		return zero, err
	}
	return dec(out)
}

func (r *RemoteReads) ListMarkets(req ListMarketsReq) (ListMarketsResp, error) {
	return remoteCall(r, boundary.QueryListMarkets, req, EncodeListMarketsReq, DecodeListMarketsResp)
}

func (r *RemoteReads) MarketDetail(req MarketDetailReq) (MarketDetailResp, error) {
	return remoteCall(r, boundary.QueryMarketDetail, req, EncodeMarketDetailReq, DecodeMarketDetailResp)
}

func (r *RemoteReads) BookSnapshot(req BookSnapshotReq) (BookSnapshotResp, error) {
	return remoteCall(r, boundary.QueryBookSnapshot, req, EncodeBookSnapshotReq, DecodeBookSnapshotResp)
}

func (r *RemoteReads) ListOrders(req ListOrdersReq) (ListOrdersResp, error) {
	return remoteCall(r, boundary.QueryListOrders, req, EncodeListOrdersReq, DecodeListOrdersResp)
}

func (r *RemoteReads) MarketScales(req MarketScalesReq) (MarketScalesResp, error) {
	return remoteCall(r, boundary.QueryMarketScales, req, EncodeMarketScalesReq, DecodeMarketScalesResp)
}

func (r *RemoteReads) ReadOrder(req ReadOrderReq) (ReadOrderResp, error) {
	return remoteCall(r, boundary.QueryReadOrder, req, EncodeReadOrderReq, DecodeReadOrderResp)
}

func (r *RemoteReads) OrderByClientID(req OrderByClientIDReq) (OrderByClientIDResp, error) {
	return remoteCall(r, boundary.QueryOrderByClientID, req, EncodeOrderByClientIDReq, DecodeOrderByClientIDResp)
}

func (r *RemoteReads) MarketByID(req MarketByIDReq) (MarketByIDResp, error) {
	return remoteCall(r, boundary.QueryMarketByID, req, EncodeMarketByIDReq, DecodeMarketByIDResp)
}

func (r *RemoteReads) IdemLookup(req IdemLookupReq) (IdemLookupResp, error) {
	return remoteCall(r, boundary.QueryIdemLookup, req, EncodeIdemLookupReq, DecodeIdemLookupResp)
}

func (r *RemoteReads) CurrencyScale(req CurrencyScaleReq) (CurrencyScaleResp, error) {
	return remoteCall(r, boundary.QueryCurrencyScale, req, EncodeCurrencyScaleReq, DecodeCurrencyScaleResp)
}

func (r *RemoteReads) LookupMarket(req LookupMarketReq) (LookupMarketResp, error) {
	return remoteCall(r, boundary.QueryLookupMarket, req, EncodeLookupMarketReq, DecodeLookupMarketResp)
}

func (r *RemoteReads) CashBalance(req CashBalanceReq) (CashBalanceResp, error) {
	return remoteCall(r, boundary.QueryCashBalance, req, EncodeCashBalanceReq, DecodeCashBalanceResp)
}

func (r *RemoteReads) Balances(req BalancesReq) (BalancesResp, error) {
	return remoteCall(r, boundary.QueryBalances, req, EncodeBalancesReq, DecodeBalancesResp)
}

func (r *RemoteReads) ListCurrencies(req ListCurrenciesReq) (ListCurrenciesResp, error) {
	return remoteCall(r, boundary.QueryListCurrencies, req, EncodeListCurrenciesReq, DecodeListCurrenciesResp)
}

func (r *RemoteReads) ListTenants(req ListTenantsReq) (ListTenantsResp, error) {
	return remoteCall(r, boundary.QueryListTenants, req, EncodeListTenantsReq, DecodeListTenantsResp)
}

func (r *RemoteReads) OpenMarkets(req OpenMarketsReq) (OpenMarketsResp, error) {
	return remoteCall(r, boundary.QueryOpenMarkets, req, EncodeOpenMarketsReq, DecodeOpenMarketsResp)
}

func (r *RemoteReads) MarketStatus(req MarketStatusReq) (MarketStatusResp, error) {
	return remoteCall(r, boundary.QueryMarketStatus, req, EncodeMarketStatusReq, DecodeMarketStatusResp)
}

func (r *RemoteReads) SnapshotTenant(req SnapshotTenantReq) (SnapshotTenantResp, error) {
	return remoteCall(r, boundary.QuerySnapshotTenant, req, EncodeSnapshotTenantReq, DecodeSnapshotTenantResp)
}

func (r *RemoteReads) TenantHash(req TenantHashReq) (TenantHashResp, error) {
	return remoteCall(r, boundary.QueryTenantHash, req, EncodeTenantHashReq, DecodeTenantHashResp)
}

func (r *RemoteReads) TenantGauge(req TenantGaugeReq) (TenantGaugeResp, error) {
	return remoteCall(r, boundary.QueryTenantGauge, req, EncodeTenantGaugeReq, DecodeTenantGaugeResp)
}

func (r *RemoteReads) AccountExists(req AccountExistsReq) (AccountExistsResp, error) {
	return remoteCall(r, boundary.QueryAccountExists, req, EncodeAccountExistsReq, DecodeAccountExistsResp)
}

func (r *RemoteReads) Positions(req PositionsReq) (PositionsResp, error) {
	return remoteCall(r, boundary.QueryPositions, req, EncodePositionsReq, DecodePositionsResp)
}

func (r *RemoteReads) ListAccounts(req ListAccountsReq) (ListAccountsResp, error) {
	return remoteCall(r, boundary.QueryListAccounts, req, EncodeListAccountsReq, DecodeListAccountsResp)
}

func (r *RemoteReads) LedgerScales(req LedgerScalesReq) (LedgerScalesResp, error) {
	return remoteCall(r, boundary.QueryLedgerScales, req, EncodeLedgerScalesReq, DecodeLedgerScalesResp)
}

func (r *RemoteReads) ListWebhooks(req ListWebhooksReq) (ListWebhooksResp, error) {
	return remoteCall(r, boundary.QueryListWebhooks, req, EncodeListWebhooksReq, DecodeListWebhooksResp)
}

func (r *RemoteReads) WebhookByID(req WebhookByIDReq) (WebhookByIDResp, error) {
	return remoteCall(r, boundary.QueryWebhookByID, req, EncodeWebhookByIDReq, DecodeWebhookByIDResp)
}

func (r *RemoteReads) TopOfBook(req TopOfBookReq) (TopOfBookResp, error) {
	return remoteCall(r, boundary.QueryTopOfBook, req, EncodeTopOfBookReq, DecodeTopOfBookResp)
}

func (r *RemoteReads) EngineStatus(req EngineStatusReq) (EngineStatusResp, error) {
	return remoteCall(r, boundary.QueryEngineStatus, req, EncodeEngineStatusReq, DecodeEngineStatusResp)
}

func (r *RemoteReads) KeyView(req KeyViewReq) (KeyViewResp, error) {
	return remoteCall(r, boundary.QueryKeyView, req, EncodeKeyViewReq, DecodeKeyViewResp)
}

func (r *RemoteReads) FeedAnchor(req FeedAnchorReq) (FeedAnchorResp, error) {
	return remoteCall(r, boundary.QueryFeedAnchor, req, EncodeFeedAnchorReq, DecodeFeedAnchorResp)
}

func (r *RemoteReads) DueTenants(req DueTenantsReq) (DueTenantsResp, error) {
	return remoteCall(r, boundary.QueryDueTenants, req, EncodeDueTenantsReq, DecodeDueTenantsResp)
}

func (r *RemoteReads) EngineNanos(req EngineNanosReq) (EngineNanosResp, error) {
	return remoteCall(r, boundary.QueryEngineNanos, req, EncodeEngineNanosReq, DecodeEngineNanosResp)
}

func (r *RemoteReads) Promote(req PromoteReq) (PromoteResp, error) {
	return remoteCall(r, boundary.QueryPromote, req, EncodePromoteReq, DecodePromoteResp)
}

func (r *RemoteReads) Demote(req DemoteReq) (DemoteResp, error) {
	return remoteCall(r, boundary.QueryDemote, req, EncodeDemoteReq, DecodeDemoteResp)
}

func (r *RemoteReads) RecentResults(req RecentResultsReq) (RecentResultsResp, error) {
	return remoteCall(r, boundary.QueryRecentResults, req, EncodeRecentResultsReq, DecodeRecentResultsResp)
}
