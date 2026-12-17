package gateway

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/clobberhq/clobber/engine"
	"github.com/clobberhq/clobber/internal/boundary"
)

// sameAnswer asks the Cell and the remote reads the same question and insists the answers are
// the same bytes once re-encoded (nil and empty slices are the same on the wire, and that is the
// equality that matters: what the handler renders from).
func sameAnswer[Req, Resp any](t *testing.T, name string, req Req,
	local, remote func(Req) (Resp, error), enc func([]byte, Resp) []byte) {
	t.Helper()
	lr, lerr := local(req)
	rr, rerr := remote(req)
	if (lerr == nil) != (rerr == nil) {
		t.Fatalf("%s: local err %v, remote err %v", name, lerr, rerr)
	}
	if lerr != nil {
		if lerr.Error() != rerr.Error() {
			t.Fatalf("%s: local err %q, remote err %q", name, lerr, rerr)
		}
		return
	}
	lb, rb := enc(nil, lr), enc(nil, rr)
	if !bytes.Equal(lb, rb) {
		t.Fatalf("%s: the socket changed the answer\n local %+v\nremote %+v", name, lr, rr)
	}
	if len(lb) == 0 {
		t.Fatalf("%s: an empty encoding cannot be a response", name)
	}
}

// A real cell with markets, accounts, orders, a fill, a webhook, an idempotent command and a
// second tenant, served over a Unix socket, answers every one of the 27 typed reads exactly as
// it answers in-process.
func TestRemoteReadsMatchTheCell(t *testing.T) {
	cell, s, key, alice, bob := seededBook(t)
	tenant := engine.TenantID("ten_a")
	ctx := context.Background()

	// A crossing order, so positions and fills exist; one with a client id, so the cid lookup
	// resolves; a webhook; an idempotent credit; a second tenant with nothing in it.
	mustPlaceOrder(t, s, key, alice, `{ "market": "WILL-IT-RAIN-BA", "side": "buy", "type": "limit", "price": "0.62", "qty": "40", "client_order_id": "cid-1" }`)
	if _, err := cell.Submit(ctx, engine.Command{Tenant: tenant, Body: engine.CreateWebhook{
		Webhook: "wh_1", URL: "https://example.test/hooks", Events: []string{"order.filled"}, Description: "fills",
	}}); err != nil {
		t.Fatal(err)
	}
	var hash [32]byte
	copy(hash[:], "0123456789abcdef0123456789abcdef")
	if _, err := cell.Submit(ctx, engine.Command{Tenant: tenant, IdemKey: "idem-1", RequestHash: hash, Body: engine.Credit{
		Account: engine.AccountID(alice), Currency: "USDC", Amount: 500, Reason: "test",
	}}); err != nil {
		t.Fatal(err)
	}
	bootstrapTenant(t, cell, "ten_b")

	market, err := cell.LookupMarket(LookupMarketReq{Tenant: tenant, Ref: "WILL-IT-RAIN-BA"})
	if err != nil || !market.Found {
		t.Fatalf("market: %+v %v", market, err)
	}
	id := market.Info.ID
	orders, err := cell.ListOrders(ListOrdersReq{Tenant: tenant, Account: engine.AccountID(bob)})
	if err != nil || len(orders.Orders) == 0 {
		t.Fatalf("orders: %+v %v", orders, err)
	}
	orderID := orders.Orders[0].ID

	dir, err := os.MkdirTemp("/tmp", "rr")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	path := filepath.Join(dir, "engine.sock")
	ln, err := boundary.ListenUnix(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() { _ = boundary.Serve(ln, cell.LocalCell()) }()
	dctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	client, err := boundary.DialUnix(dctx, path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { client.Close() })
	remote := NewRemoteReads(client)

	acc := engine.AccountID(alice)
	sameAnswer(t, "ListMarkets", ListMarketsReq{Tenant: tenant}, cell.LocalCell().ListMarkets, remote.ListMarkets, EncodeListMarketsResp)
	sameAnswer(t, "ListMarkets/filtered-out", ListMarketsReq{Tenant: tenant, Status: engine.MarketStatusHalted}, cell.LocalCell().ListMarkets, remote.ListMarkets, EncodeListMarketsResp)
	sameAnswer(t, "ListMarkets/other-tenant", ListMarketsReq{Tenant: "ten_b"}, cell.LocalCell().ListMarkets, remote.ListMarkets, EncodeListMarketsResp)
	sameAnswer(t, "MarketDetail", MarketDetailReq{Tenant: tenant, Ref: "WILL-IT-RAIN-BA"}, cell.LocalCell().MarketDetail, remote.MarketDetail, EncodeMarketDetailResp)
	sameAnswer(t, "MarketDetail/missing", MarketDetailReq{Tenant: tenant, Ref: "NOPE"}, cell.LocalCell().MarketDetail, remote.MarketDetail, EncodeMarketDetailResp)
	sameAnswer(t, "BookSnapshot", BookSnapshotReq{Tenant: tenant, Ref: string(id), Depth: 20}, cell.LocalCell().BookSnapshot, remote.BookSnapshot, EncodeBookSnapshotResp)
	sameAnswer(t, "ListOrders", ListOrdersReq{Tenant: tenant, Account: acc}, cell.LocalCell().ListOrders, remote.ListOrders, EncodeListOrdersResp)
	sameAnswer(t, "ListOrders/all", ListOrdersReq{Tenant: tenant}, cell.LocalCell().ListOrders, remote.ListOrders, EncodeListOrdersResp)
	sameAnswer(t, "ListOrders/no-account", ListOrdersReq{Tenant: tenant, Account: "acc_nope"}, cell.LocalCell().ListOrders, remote.ListOrders, EncodeListOrdersResp)
	sameAnswer(t, "MarketScales", MarketScalesReq{Tenant: tenant, Markets: []engine.MarketID{id, "mkt_nope"}}, cell.LocalCell().MarketScales, remote.MarketScales, EncodeMarketScalesResp)
	sameAnswer(t, "ReadOrder", ReadOrderReq{Tenant: tenant, Order: orderID}, cell.LocalCell().ReadOrder, remote.ReadOrder, EncodeReadOrderResp)
	sameAnswer(t, "ReadOrder/missing", ReadOrderReq{Tenant: tenant, Order: "ord_nope"}, cell.LocalCell().ReadOrder, remote.ReadOrder, EncodeReadOrderResp)
	sameAnswer(t, "OrderByClientID", OrderByClientIDReq{Tenant: tenant, Account: acc, ClientOrderID: "cid-1"}, cell.LocalCell().OrderByClientID, remote.OrderByClientID, EncodeOrderByClientIDResp)
	sameAnswer(t, "MarketByID", MarketByIDReq{Tenant: tenant, Market: id}, cell.LocalCell().MarketByID, remote.MarketByID, EncodeMarketByIDResp)
	sameAnswer(t, "IdemLookup", IdemLookupReq{Tenant: tenant, Key: "idem-1"}, cell.LocalCell().IdemLookup, remote.IdemLookup, encodeIdemLookupRespOrPanic)
	sameAnswer(t, "IdemLookup/missing", IdemLookupReq{Tenant: tenant, Key: "idem-nope"}, cell.LocalCell().IdemLookup, remote.IdemLookup, encodeIdemLookupRespOrPanic)
	sameAnswer(t, "CurrencyScale", CurrencyScaleReq{Tenant: tenant, Code: "USDC"}, cell.LocalCell().CurrencyScale, remote.CurrencyScale, EncodeCurrencyScaleResp)
	sameAnswer(t, "CurrencyScale/missing", CurrencyScaleReq{Tenant: tenant, Code: "XYZ"}, cell.LocalCell().CurrencyScale, remote.CurrencyScale, EncodeCurrencyScaleResp)
	sameAnswer(t, "LookupMarket", LookupMarketReq{Tenant: tenant, Ref: "WILL-IT-RAIN-BA"}, cell.LocalCell().LookupMarket, remote.LookupMarket, EncodeLookupMarketResp)
	sameAnswer(t, "CashBalance", CashBalanceReq{Tenant: tenant, Account: acc, Currency: "USDC"}, cell.LocalCell().CashBalance, remote.CashBalance, EncodeCashBalanceResp)
	sameAnswer(t, "Balances", BalancesReq{Tenant: tenant, Account: acc}, cell.LocalCell().Balances, remote.Balances, EncodeBalancesResp)
	sameAnswer(t, "Balances/no-account", BalancesReq{Tenant: tenant, Account: "acc_nope"}, cell.LocalCell().Balances, remote.Balances, EncodeBalancesResp)
	sameAnswer(t, "ListCurrencies", ListCurrenciesReq{Tenant: tenant}, cell.LocalCell().ListCurrencies, remote.ListCurrencies, EncodeListCurrenciesResp)
	sameAnswer(t, "ListTenants", ListTenantsReq{}, cell.LocalCell().ListTenants, remote.ListTenants, EncodeListTenantsResp)
	sameAnswer(t, "OpenMarkets", OpenMarketsReq{Tenant: tenant}, cell.LocalCell().OpenMarkets, remote.OpenMarkets, EncodeOpenMarketsResp)
	sameAnswer(t, "MarketStatus", MarketStatusReq{Tenant: tenant, Symbol: "WILL-IT-RAIN-BA"}, cell.LocalCell().MarketStatus, remote.MarketStatus, EncodeMarketStatusResp)
	sameAnswer(t, "SnapshotTenant", SnapshotTenantReq{Tenant: tenant}, cell.LocalCell().SnapshotTenant, remote.SnapshotTenant, EncodeSnapshotTenantResp)
	sameAnswer(t, "SnapshotTenant/unknown", SnapshotTenantReq{Tenant: "ten_nope"}, cell.LocalCell().SnapshotTenant, remote.SnapshotTenant, EncodeSnapshotTenantResp)
	sameAnswer(t, "TenantHash", TenantHashReq{Tenant: tenant}, cell.LocalCell().TenantHash, remote.TenantHash, EncodeTenantHashResp)
	for _, kind := range []GaugeKind{GaugeRestingOrders, GaugePriceLevels, GaugeIdemRecords, GaugeIdemBytes,
		GaugeRetiredOrders, GaugeMarkets, GaugeAccounts} {
		sameAnswer(t, "TenantGauge", TenantGaugeReq{Gauge: kind}, cell.LocalCell().TenantGauge, remote.TenantGauge, EncodeTenantGaugeResp)
	}
	sameAnswer(t, "AccountExists", AccountExistsReq{Tenant: tenant, Account: acc}, cell.LocalCell().AccountExists, remote.AccountExists, EncodeAccountExistsResp)
	sameAnswer(t, "AccountExists/missing", AccountExistsReq{Tenant: tenant, Account: "acc_nope"}, cell.LocalCell().AccountExists, remote.AccountExists, EncodeAccountExistsResp)
	sameAnswer(t, "Positions", PositionsReq{Tenant: tenant, Account: acc}, cell.LocalCell().Positions, remote.Positions, EncodePositionsResp)
	sameAnswer(t, "ListAccounts", ListAccountsReq{Tenant: tenant}, cell.LocalCell().ListAccounts, remote.ListAccounts, EncodeListAccountsResp)
	sameAnswer(t, "ListAccounts/by-reference", ListAccountsReq{Tenant: tenant, Reference: "user_alice"}, cell.LocalCell().ListAccounts, remote.ListAccounts, EncodeListAccountsResp)
	sameAnswer(t, "LedgerScales", LedgerScalesReq{Tenant: tenant, Markets: []engine.MarketID{id}, Currencies: []engine.CurrencyCode{"USDC", "XYZ"}}, cell.LocalCell().LedgerScales, remote.LedgerScales, EncodeLedgerScalesResp)
	sameAnswer(t, "ListWebhooks", ListWebhooksReq{Tenant: tenant}, cell.LocalCell().ListWebhooks, remote.ListWebhooks, EncodeListWebhooksResp)
	sameAnswer(t, "WebhookByID", WebhookByIDReq{Tenant: tenant, Webhook: "wh_1"}, cell.LocalCell().WebhookByID, remote.WebhookByID, EncodeWebhookByIDResp)
	sameAnswer(t, "WebhookByID/missing", WebhookByIDReq{Tenant: tenant, Webhook: "wh_nope"}, cell.LocalCell().WebhookByID, remote.WebhookByID, EncodeWebhookByIDResp)
	sameAnswer(t, "TopOfBook", TopOfBookReq{Tenant: tenant, Markets: []engine.MarketID{id, "mkt_nope"}}, cell.LocalCell().TopOfBook, remote.TopOfBook, EncodeTopOfBookResp)

	// The two cap gauges added on 2026-09-14 carry real counts across, not an empty slice that
	// would compare equal on both sides and prove nothing: the fixture has a market and accounts.
	for _, tc := range []struct {
		name string
		kind GaugeKind
	}{{"clobber_markets", GaugeMarkets}, {"clobber_accounts", GaugeAccounts}} {
		got, err := remote.TenantGauge(TenantGaugeReq{Gauge: tc.kind})
		if err != nil {
			t.Fatalf("%s over the socket: %v", tc.name, err)
		}
		var found bool
		for _, sample := range got.Samples {
			if sample.Tenant == tenant && sample.Value > 0 {
				found = true
			}
		}
		if !found {
			t.Fatalf("%s crossed with no positive sample for %s: %+v", tc.name, tenant, got.Samples)
		}
	}

	// The answers were not all empty: the fixture put state behind every one of them.
	if snap, _ := remote.SnapshotTenant(SnapshotTenantReq{Tenant: tenant}); !snap.Seen || len(snap.Snapshot) == 0 {
		t.Fatalf("the tenant snapshot did not cross: %+v", snap)
	}
	if pos, _ := remote.Positions(PositionsReq{Tenant: tenant, Account: acc}); len(pos.Views) == 0 {
		t.Fatal("the crossing order left no position to read")
	}

	// A kind nobody registered and a body that does not decode are both answered with an
	// error, and the connection survives both.
	if _, err := client.Query(ctx, 999, nil); err == nil || !strings.Contains(err.Error(), "unknown query kind 999") {
		t.Fatalf("kind 999: %v", err)
	}
	if _, err := client.Query(ctx, boundary.QueryListMarkets, []byte{0xff, 0xff}); err == nil || !strings.Contains(err.Error(), "protocol violation") {
		t.Fatalf("a malformed request: %v", err)
	}
	sameAnswer(t, "ListMarkets/after-the-refusals", ListMarketsReq{Tenant: tenant}, cell.LocalCell().ListMarkets, remote.ListMarkets, EncodeListMarketsResp)
}
