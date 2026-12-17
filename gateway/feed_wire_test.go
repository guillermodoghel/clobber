package gateway

import (
	"testing"

	"github.com/clobberhq/clobber/engine"
)

func TestFeedWireRoundTrips(t *testing.T) {
	roundTrip(t, "TopOfBookReq", TopOfBookReq{Tenant: "t_1", Markets: []engine.MarketID{"mkt_1", "mkt_2"}}, EncodeTopOfBookReq, DecodeTopOfBookReq)
	roundTrip(t, "TopOfBookReq/none-dirty", TopOfBookReq{Tenant: "t_1"}, EncodeTopOfBookReq, DecodeTopOfBookReq)
	roundTrip(t, "TopOfBookResp", TopOfBookResp{Tops: []MarketTop{
		{Market: "mkt_1", Seq: 1 << 40, HasBid: true, Bid: engine.Level{Price: 610_000, Size: 5_000}, HasAsk: true, Ask: engine.Level{Price: 620_000, Size: 1}},
		{Market: "mkt_2", Seq: 7, HasBid: false, HasAsk: true, Ask: engine.Level{Price: -5, Size: 12}},
		{Market: "mkt_3", Seq: 0},
	}}, EncodeTopOfBookResp, DecodeTopOfBookResp)
	roundTrip(t, "TopOfBookResp/unknown-markets", TopOfBookResp{}, EncodeTopOfBookResp, DecodeTopOfBookResp)
}
