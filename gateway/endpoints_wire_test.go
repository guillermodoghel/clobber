package gateway

import (
	"strings"
	"testing"

	"github.com/clobberhq/clobber/engine"
)

func sampleIdemLookup() engine.IdemLookup {
	var look engine.IdemLookup
	look.Found = true
	for i := range look.RequestHash {
		look.RequestHash[i] = byte(i * 7)
	}
	look.Events = []engine.Event{
		{Seq: 1, Tenant: "t_1", Cause: "cmd_1", At: 1_756_000_000_000_000_000,
			Body: engine.AccountCreated{Account: "acc_1", Reference: "u-1"}},
		{Seq: 2, Tenant: "t_1", Cause: "cmd_1", At: 1_756_000_000_000_000_000,
			Body: engine.BalanceChanged{Account: "acc_1", Asset: engine.Cash("USDC"), TotalDelta: 100, Total: 100, Note: "credit"}},
	}
	return look
}

func TestEndpointsWireRoundTrips(t *testing.T) {
	encodeLook := func(dst []byte, r IdemLookupResp) []byte {
		b, err := EncodeIdemLookupResp(dst, r)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}

	roundTrip(t, "IdemLookupReq", IdemLookupReq{Tenant: "t_1", Key: "idem-42"}, EncodeIdemLookupReq, DecodeIdemLookupReq)
	roundTrip(t, "IdemLookupResp", IdemLookupResp{Look: sampleIdemLookup()}, encodeLook, DecodeIdemLookupResp)
	cold := sampleIdemLookup()
	cold.Events, cold.Cold = nil, true
	roundTrip(t, "IdemLookupResp/cold", IdemLookupResp{Look: cold}, encodeLook, DecodeIdemLookupResp)
	roundTrip(t, "IdemLookupResp/missing", IdemLookupResp{}, encodeLook, DecodeIdemLookupResp)

	roundTrip(t, "CurrencyScaleReq", CurrencyScaleReq{Tenant: "t_1", Code: "USDC"}, EncodeCurrencyScaleReq, DecodeCurrencyScaleReq)
	roundTrip(t, "CurrencyScaleResp", CurrencyScaleResp{Scale: 6, Found: true}, EncodeCurrencyScaleResp, DecodeCurrencyScaleResp)
	roundTrip(t, "CurrencyScaleResp/missing", CurrencyScaleResp{}, EncodeCurrencyScaleResp, DecodeCurrencyScaleResp)

	roundTrip(t, "LookupMarketReq", LookupMarketReq{Tenant: "t_1", Ref: "BTC-100K"}, EncodeLookupMarketReq, DecodeLookupMarketReq)
	roundTrip(t, "LookupMarketResp", LookupMarketResp{Found: true, Info: sampleMarketInfo()}, EncodeLookupMarketResp, DecodeLookupMarketResp)
	roundTrip(t, "LookupMarketResp/missing", LookupMarketResp{}, EncodeLookupMarketResp, DecodeLookupMarketResp)

	roundTrip(t, "CashBalanceReq", CashBalanceReq{Tenant: "t_1", Account: "acc_9", Currency: "USDC"}, EncodeCashBalanceReq, DecodeCashBalanceReq)
	roundTrip(t, "CashBalanceResp", CashBalanceResp{Total: -250, Held: 100}, EncodeCashBalanceResp, DecodeCashBalanceResp)

	roundTrip(t, "BalancesReq", BalancesReq{Tenant: "t_1", Account: "acc_9"}, EncodeBalancesReq, DecodeBalancesReq)
	roundTrip(t, "BalancesResp", BalancesResp{Found: true, Rows: []BalanceRow{
		{Currency: "USDC", Total: 1_000_000, Held: 250_000, Scale: 6},
		{Currency: "ARS", Total: -5, Held: 0, Scale: 2},
	}}, EncodeBalancesResp, DecodeBalancesResp)
	roundTrip(t, "BalancesResp/account-without-balances", BalancesResp{Found: true}, EncodeBalancesResp, DecodeBalancesResp)
	roundTrip(t, "BalancesResp/no-account", BalancesResp{}, EncodeBalancesResp, DecodeBalancesResp)

	roundTrip(t, "ListCurrenciesReq", ListCurrenciesReq{Tenant: "t_1"}, EncodeListCurrenciesReq, DecodeListCurrenciesReq)
	roundTrip(t, "ListCurrenciesResp", ListCurrenciesResp{Currencies: []engine.Currency{
		{Code: "ARS", Scale: 2, Name: "Peso", CreatedAt: 1_756_000_000_000_000_000},
		{Code: "USDC", Scale: 6, Name: "", CreatedAt: 1_756_000_000_000_000_001},
	}}, EncodeListCurrenciesResp, DecodeListCurrenciesResp)
	roundTrip(t, "ListCurrenciesResp/none", ListCurrenciesResp{}, EncodeListCurrenciesResp, DecodeListCurrenciesResp)
}

// A request hash is thirty two bytes or it is not a request hash: a decoder that padded or
// truncated one would make two different requests compare equal.
func TestEndpointsWireRefusesAShortRequestHash(t *testing.T) {
	look := sampleIdemLookup()
	look.Events = nil
	b, err := EncodeIdemLookupResp(nil, IdemLookupResp{Look: look})
	if err != nil {
		t.Fatal(err)
	}
	// Found (1 byte), then the hash as a length prefixed string: shrink the length to 31 and
	// drop one byte of the hash.
	if b[1] != 32 {
		t.Fatalf("layout changed: hash length prefix is %d", b[1])
	}
	short := append([]byte{b[0], 31}, b[2:33]...)
	short = append(short, b[34:]...)
	if _, err := DecodeIdemLookupResp(short); err == nil || !strings.Contains(err.Error(), "31 bytes, not 32") {
		t.Fatalf("a 31 byte hash decoded: %v", err)
	}
}
