package gateway

import (
	"strings"
	"testing"

	"github.com/clobberhq/clobber/engine"
)

func sampleHash() [32]byte {
	var h [32]byte
	for i := range h {
		h[i] = byte(255 - i)
	}
	return h
}

func TestAdminWireRoundTrips(t *testing.T) {
	roundTrip(t, "ListTenantsReq", ListTenantsReq{}, EncodeListTenantsReq, DecodeListTenantsReq)
	roundTrip(t, "ListTenantsResp", ListTenantsResp{Tenants: []TenantLimits{
		{ID: "env_demo", Limits: engine.Limits{MaxMarkets: 100, MaxAccounts: 10_000, MaxOpenOrders: 50_000, MaxOpenOrdersPerMarket: 1_000}},
		{ID: "env_solada", Limits: engine.Limits{MaxMarkets: -1, MaxAccounts: 0, MaxOpenOrders: 1, MaxOpenOrdersPerMarket: 2}},
	}}, EncodeListTenantsResp, DecodeListTenantsResp)
	roundTrip(t, "ListTenantsResp/empty-cell", ListTenantsResp{}, EncodeListTenantsResp, DecodeListTenantsResp)

	roundTrip(t, "OpenMarketsReq", OpenMarketsReq{Tenant: "env_demo"}, EncodeOpenMarketsReq, DecodeOpenMarketsReq)
	roundTrip(t, "OpenMarketsResp", OpenMarketsResp{Markets: []MarketRef{{ID: "mkt_1", Symbol: "BTC-100K"}, {ID: "mkt_2", Symbol: "ETH-5K"}}},
		EncodeOpenMarketsResp, DecodeOpenMarketsResp)
	roundTrip(t, "OpenMarketsResp/none-open", OpenMarketsResp{}, EncodeOpenMarketsResp, DecodeOpenMarketsResp)

	roundTrip(t, "MarketStatusReq", MarketStatusReq{Tenant: "env_demo", Symbol: "BTC-100K"}, EncodeMarketStatusReq, DecodeMarketStatusReq)
	roundTrip(t, "MarketStatusResp", MarketStatusResp{Found: true, Market: "mkt_1", Status: engine.MarketStatusHalted},
		EncodeMarketStatusResp, DecodeMarketStatusResp)
	roundTrip(t, "MarketStatusResp/missing", MarketStatusResp{}, EncodeMarketStatusResp, DecodeMarketStatusResp)

	roundTrip(t, "SnapshotTenantReq", SnapshotTenantReq{Tenant: "env_demo"}, EncodeSnapshotTenantReq, DecodeSnapshotTenantReq)
	roundTrip(t, "SnapshotTenantResp", SnapshotTenantResp{Seen: true, Snapshot: []byte{0, 1, 2, 250, 251, 252}, Hash: sampleHash()},
		EncodeSnapshotTenantResp, DecodeSnapshotTenantResp)
	roundTrip(t, "SnapshotTenantResp/failed", SnapshotTenantResp{Seen: true, Hash: sampleHash(), Failure: "the ledger is mid-settlement"},
		EncodeSnapshotTenantResp, DecodeSnapshotTenantResp)
	roundTrip(t, "SnapshotTenantResp/unknown-tenant", SnapshotTenantResp{}, EncodeSnapshotTenantResp, DecodeSnapshotTenantResp)

	roundTrip(t, "TenantHashReq", TenantHashReq{Tenant: "env_demo"}, EncodeTenantHashReq, DecodeTenantHashReq)
	roundTrip(t, "TenantHashResp", TenantHashResp{Hash: sampleHash()}, EncodeTenantHashResp, DecodeTenantHashResp)
	roundTrip(t, "TenantHashResp/zero", TenantHashResp{}, EncodeTenantHashResp, DecodeTenantHashResp)
}

// A fingerprint is thirty two bytes or it is not a fingerprint.
func TestAdminWireRefusesAShortHash(t *testing.T) {
	b := EncodeTenantHashResp(nil, TenantHashResp{Hash: sampleHash()})
	if b[0] != 32 {
		t.Fatalf("layout changed: hash length prefix is %d", b[0])
	}
	short := append([]byte{31}, b[1:32]...)
	if _, err := DecodeTenantHashResp(short); err == nil || !strings.Contains(err.Error(), "31 bytes, not 32") {
		t.Fatalf("a 31 byte hash decoded: %v", err)
	}
}
