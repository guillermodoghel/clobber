package gateway

import (
	"strings"
	"testing"
)

func TestMetricsWireRoundTrips(t *testing.T) {
	for _, kind := range []GaugeKind{GaugeRestingOrders, GaugePriceLevels, GaugeIdemRecords, GaugeIdemBytes,
		GaugeRetiredOrders, GaugeMarkets, GaugeAccounts} {
		roundTrip(t, "TenantGaugeReq", TenantGaugeReq{Gauge: kind}, EncodeTenantGaugeReq, DecodeTenantGaugeReq)
	}
	roundTrip(t, "TenantGaugeResp", TenantGaugeResp{Samples: []TenantSample{
		{Tenant: "env_demo", Value: 4_231_907},
		{Tenant: "env_solada", Value: 0},
		{Tenant: "env_ae6d95e738b1", Value: -1},
	}}, EncodeTenantGaugeResp, DecodeTenantGaugeResp)
	roundTrip(t, "TenantGaugeResp/empty-cell", TenantGaugeResp{}, EncodeTenantGaugeResp, DecodeTenantGaugeResp)
}

// A gauge kind this build does not know is refused before the engine goroutine is asked
// anything: the nil receiver proves no read happened.
func TestTenantGaugeRefusesAnUnknownKind(t *testing.T) {
	var c *Cell
	if _, err := c.TenantGauge(TenantGaugeReq{Gauge: 99}); err == nil || !strings.Contains(err.Error(), "unknown gauge kind 99") {
		t.Fatalf("kind 99: %v", err)
	}
}

// The two gauge kinds added on 2026-09-14 must keep the wire values they were appended with:
// they cross the boundary, and a renumbering would make a gateway and an engine from different
// builds disagree about which gauge is being asked for while a deploy has one of each running.
func TestGaugeKindWireValuesAreStable(t *testing.T) {
	for kind, want := range map[GaugeKind]uint8{
		GaugeRestingOrders: 1,
		GaugePriceLevels:   2,
		GaugeIdemRecords:   3,
		GaugeIdemBytes:     4,
		GaugeRetiredOrders: 5,
		GaugeMarkets:       6,
		GaugeAccounts:      7,
	} {
		if uint8(kind) != want {
			t.Fatalf("gauge kind %d moved to %d: the boundary value is part of the wire", want, kind)
		}
	}
}
