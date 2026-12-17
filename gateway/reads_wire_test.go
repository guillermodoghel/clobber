package gateway

import (
	"bytes"
	"reflect"
	"testing"
	"testing/iotest"

	"github.com/clobberhq/clobber/engine"
	"github.com/clobberhq/clobber/internal/wire"
)

// roundTrip encodes v after a prefix (the encoders append), decodes it back, and then insists on
// the two refusals the format promises: a trailing byte is an error, and so is every strict
// prefix of the encoding, so a decoder can never mistake part of a message for the whole of it.
func roundTrip[T any](t *testing.T, name string, v T, enc func([]byte, T) []byte, dec func([]byte) (T, error)) {
	t.Helper()
	const prefix = "already-there"
	b := enc([]byte(prefix), v)
	if !bytes.HasPrefix(b, []byte(prefix)) {
		t.Fatalf("%s: the encoder did not append to dst", name)
	}
	body := b[len(prefix):]
	got, err := dec(body)
	if err != nil {
		t.Fatalf("%s: decode: %v", name, err)
	}
	if !reflect.DeepEqual(got, v) {
		t.Fatalf("%s: the round trip changed the value:\n got %+v\nwant %+v", name, got, v)
	}
	if _, err := dec(append(append([]byte(nil), body...), 0)); err == nil {
		t.Fatalf("%s: a trailing byte decoded", name)
	}
	for i := 0; i < len(body); i++ {
		if _, err := dec(body[:i]); err == nil {
			t.Fatalf("%s: truncated to %d of %d bytes still decoded", name, i, len(body))
		}
	}
}

func sampleMarketInfo() marketInfo {
	return marketInfo{
		ID:                 "mkt_01J8",
		Symbol:             "BTC-100K",
		Kind:               engine.MarketKindScalar,
		Status:             engine.MarketStatusHalted,
		SettlementCurrency: "USDC",
		BaseCurrency:       "BTC",
		TickSize:           100,
		LotSize:            1000,
		QtyScale:           3,
		Scale:              6,
		MinPrice:           -5_000_000,
		MaxPrice:           250_000_000,
		MakerFeeBps:        -3,
		TakerFeeBps:        25,
		ClosesAt:           1_800_000_000_000_000_000,
		HaltReason:         "oracle down",
		CreatedAt:          1_756_000_000_000_000_000,
	}
}

func sampleOrderSnap() orderSnap {
	return orderSnap{
		ID:            "ord_01J8",
		ClientOrderID: "cid-7",
		Account:       "acc_9",
		MarketSymbol:  "BTC-100K",
		Side:          "sell",
		Type:          "limit",
		HasPrice:      true,
		Price:         610_000,
		Qty:           5_000,
		Filled:        1_250,
		Remaining:     3_750,
		Status:        "partially_filled",
		TIF:           "gtc",
		FeesPaid:      -12,
		ExpiresAt:     1_800_000_000_000_000_000,
		CreatedAt:     1_756_000_000_000_000_000,
		QtyScale:      3,
		PriceScale:    6,
		AvgFill:       61_000_012,
		HasAvgFill:    true,
	}
}

func TestReadsWireRoundTrips(t *testing.T) {
	roundTrip(t, "ListMarketsReq", ListMarketsReq{
		Tenant: "t_1", Status: engine.MarketStatusOpen, Kind: engine.MarketKindBinary, SymbolPrefix: "BTC-",
	}, EncodeListMarketsReq, DecodeListMarketsReq)
	roundTrip(t, "ListMarketsReq/unfiltered", ListMarketsReq{Tenant: "t_1"},
		EncodeListMarketsReq, DecodeListMarketsReq)
	roundTrip(t, "ListMarketsResp", ListMarketsResp{
		Markets: []marketInfo{sampleMarketInfo(), {ID: "mkt_2", Symbol: "ETH-5K", Kind: engine.MarketKindBinary}},
	}, EncodeListMarketsResp, DecodeListMarketsResp)
	roundTrip(t, "ListMarketsResp/empty", ListMarketsResp{}, EncodeListMarketsResp, DecodeListMarketsResp)

	roundTrip(t, "MarketDetailReq", MarketDetailReq{Tenant: "t_1", Ref: "BTC-100K"},
		EncodeMarketDetailReq, DecodeMarketDetailReq)
	roundTrip(t, "MarketDetailResp", MarketDetailResp{
		Found: true, Info: sampleMarketInfo(), HasBid: true, BestBid: 600_000, HasAsk: false, BestAsk: 0,
	}, EncodeMarketDetailResp, DecodeMarketDetailResp)
	roundTrip(t, "MarketDetailResp/missing", MarketDetailResp{}, EncodeMarketDetailResp, DecodeMarketDetailResp)

	roundTrip(t, "BookSnapshotReq", BookSnapshotReq{Tenant: "t_1", Ref: "mkt_01J8", Depth: 500},
		EncodeBookSnapshotReq, DecodeBookSnapshotReq)
	roundTrip(t, "BookSnapshotResp", BookSnapshotResp{
		Found: true, Symbol: "BTC-100K", Seq: 1 << 40, Scale: 6, QtyScale: 3,
		Bids: []engine.Level{{Price: 610_000, Size: 5_000}, {Price: 600_000, Size: 12_000}},
		Asks: []engine.Level{{Price: 620_000, Size: 1}},
	}, EncodeBookSnapshotResp, DecodeBookSnapshotResp)
	roundTrip(t, "BookSnapshotResp/one-sided", BookSnapshotResp{
		Found: true, Symbol: "BTC-100K", Bids: []engine.Level{{Price: 1, Size: 1}},
	}, EncodeBookSnapshotResp, DecodeBookSnapshotResp)
	roundTrip(t, "BookSnapshotResp/missing", BookSnapshotResp{}, EncodeBookSnapshotResp, DecodeBookSnapshotResp)

	roundTrip(t, "ListOrdersReq", ListOrdersReq{
		Tenant: "t_1", Account: "acc_9", Market: "mkt_01J8", Status: "open", ClientOrderID: "cid-7",
	}, EncodeListOrdersReq, DecodeListOrdersReq)
	roundTrip(t, "ListOrdersReq/admin-across-accounts", ListOrdersReq{Tenant: "t_1"},
		EncodeListOrdersReq, DecodeListOrdersReq)
	roundTrip(t, "ListOrdersResp", ListOrdersResp{
		AccountFound: true, Orders: []orderSnap{sampleOrderSnap(), {ID: "ord_2", Side: "buy", Type: "market"}},
	}, EncodeListOrdersResp, DecodeListOrdersResp)
	roundTrip(t, "ListOrdersResp/no-account", ListOrdersResp{}, EncodeListOrdersResp, DecodeListOrdersResp)
	roundTrip(t, "ListOrdersResp/account-without-orders", ListOrdersResp{AccountFound: true},
		EncodeListOrdersResp, DecodeListOrdersResp)

	roundTrip(t, "MarketScalesReq", MarketScalesReq{Tenant: "t_1", Markets: []engine.MarketID{"mkt_1", "mkt_2"}},
		EncodeMarketScalesReq, DecodeMarketScalesReq)
	roundTrip(t, "MarketScalesReq/none", MarketScalesReq{Tenant: "t_1"}, EncodeMarketScalesReq, DecodeMarketScalesReq)
	roundTrip(t, "MarketScalesResp", MarketScalesResp{Scales: []MarketScale{
		{Market: "mkt_1", Symbol: "BTC-100K", Scale: 6, QtyScale: 3},
		{Market: "mkt_2", Symbol: "ETH-5K", Scale: 2, QtyScale: 0},
	}}, EncodeMarketScalesResp, DecodeMarketScalesResp)
	roundTrip(t, "MarketScalesResp/none", MarketScalesResp{}, EncodeMarketScalesResp, DecodeMarketScalesResp)

	roundTrip(t, "ReadOrderReq", ReadOrderReq{Tenant: "t_1", Order: "ord_01J8"}, EncodeReadOrderReq, DecodeReadOrderReq)
	roundTrip(t, "ReadOrderResp", ReadOrderResp{Found: true, Order: sampleOrderSnap()},
		EncodeReadOrderResp, DecodeReadOrderResp)
	roundTrip(t, "ReadOrderResp/missing", ReadOrderResp{}, EncodeReadOrderResp, DecodeReadOrderResp)

	roundTrip(t, "OrderByClientIDReq", OrderByClientIDReq{Tenant: "t_1", Account: "acc_9", ClientOrderID: "cid-7"},
		EncodeOrderByClientIDReq, DecodeOrderByClientIDReq)
	roundTrip(t, "OrderByClientIDResp", OrderByClientIDResp{Found: true, Order: "ord_01J8"},
		EncodeOrderByClientIDResp, DecodeOrderByClientIDResp)
	roundTrip(t, "OrderByClientIDResp/missing", OrderByClientIDResp{},
		EncodeOrderByClientIDResp, DecodeOrderByClientIDResp)

	roundTrip(t, "MarketByIDReq", MarketByIDReq{Tenant: "t_1", Market: "mkt_01J8"}, EncodeMarketByIDReq, DecodeMarketByIDReq)
	roundTrip(t, "MarketByIDResp", MarketByIDResp{Found: true, Info: sampleMarketInfo()},
		EncodeMarketByIDResp, DecodeMarketByIDResp)
	roundTrip(t, "MarketByIDResp/missing", MarketByIDResp{}, EncodeMarketByIDResp, DecodeMarketByIDResp)
}

// The process split reads these off a socket through wire's stream decoder, one bounded window
// at a time. A one-byte reader is the worst case for that path: every value is split across
// refills.
func TestReadsWireDecodesFromAStream(t *testing.T) {
	want := ListOrdersResp{AccountFound: true, Orders: []orderSnap{sampleOrderSnap(), sampleOrderSnap(), {ID: "ord_3"}}}
	raw := EncodeListOrdersResp(nil, want)
	d := wire.NewStreamDecoder(iotest.OneByteReader(bytes.NewReader(raw)))
	got := decodeListOrdersResp(d)
	if err := d.Done(); err != nil {
		t.Fatalf("stream decode: %v", err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("stream decode changed the value:\n got %+v\nwant %+v", got, want)
	}

	book := BookSnapshotResp{Found: true, Symbol: "BTC-100K", Seq: 77, Scale: 6, QtyScale: 3,
		Bids: []engine.Level{{Price: 1, Size: 2}}, Asks: []engine.Level{{Price: 3, Size: 4}, {Price: 5, Size: 6}}}
	d = wire.NewStreamDecoder(iotest.OneByteReader(bytes.NewReader(EncodeBookSnapshotResp(nil, book))))
	gotBook := decodeBookSnapshotResp(d)
	if err := d.Done(); err != nil {
		t.Fatalf("stream decode: %v", err)
	}
	if !reflect.DeepEqual(gotBook, book) {
		t.Fatalf("stream decode changed the book:\n got %+v\nwant %+v", gotBook, book)
	}
}

// A fee that does not fit an int32 is refused, not truncated: the bytes cannot have come from
// this encoder, so they are corruption or a newer format, and both deserve an error.
func TestReadsWireRefusesAnOversizedFee(t *testing.T) {
	var e wire.Encoder
	info := sampleMarketInfo()
	e.Str(string(info.ID))
	e.Str(info.Symbol)
	e.Uint(uint64(info.Kind))
	e.Uint(uint64(info.Status))
	e.Str(string(info.SettlementCurrency))
	e.Str(string(info.BaseCurrency))
	e.Int(int64(info.TickSize))
	e.Int(int64(info.LotSize))
	e.Uint(uint64(info.QtyScale))
	e.Uint(uint64(info.Scale))
	e.Int(int64(info.MinPrice))
	e.Int(int64(info.MaxPrice))
	e.Int(1 << 40) // maker fee, does not fit
	e.Int(int64(info.TakerFeeBps))
	e.Int(info.ClosesAt)
	e.Str(info.HaltReason)
	e.Int(info.CreatedAt)
	if _, err := DecodeMarketByIDResp(append([]byte{1}, e.B...)); err == nil {
		t.Fatal("an oversized maker fee decoded")
	}
}
