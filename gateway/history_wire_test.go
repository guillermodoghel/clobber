package gateway

import "testing"

func TestHistoryWireRoundTrips(t *testing.T) {
	roundTrip(t, "AccountExistsReq", AccountExistsReq{Tenant: "t_1", Account: "acc_9"}, EncodeAccountExistsReq, DecodeAccountExistsReq)
	roundTrip(t, "AccountExistsResp", AccountExistsResp{Found: true}, EncodeAccountExistsResp, DecodeAccountExistsResp)
	roundTrip(t, "AccountExistsResp/missing", AccountExistsResp{}, EncodeAccountExistsResp, DecodeAccountExistsResp)
}
