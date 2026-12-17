package gateway

import (
	"fmt"
	"math"
	"strings"

	"github.com/clobberhq/clobber/engine"
	"github.com/clobberhq/clobber/internal/wire"
)

// The typed reads of gateway/reads.go.
//
// Every handler in reads.go used to hand the engine a closure over *engine.State and copy plain
// values out of it. A closure does not cross a process, and the gateway/engine split (CLO-98,
// docs/gateway-engine-split.md) puts the engine in one, so each of those reads is now a named
// method with an explicit request, an explicit response, and the codec that carries both over
// the wire. The methods are implemented on *Cell with the closure bodies exactly as they were,
// still under Cell.Read, still serialized between commands on the engine goroutine: nothing
// observable changes at this step. The process split swaps what sits behind MarketOrderReads
// for an implementation that marshals the same values to the engine process; the handlers do
// not move again.
//
// The codec follows engine/eventcodec.go's rules, because it is the same kind of contract: during
// a deploy window an old gateway talks to a new engine. Fields are appended and never reordered
// or removed, enums travel as varints, every collection is count prefixed, and a decoder refuses
// trailing bytes. marketInfo and orderSnap are declared elsewhere in this package and may grow: a
// new field goes at the END of its encoder and its decoder here, in the same commit.
//
// No query kind number is assigned here. The envelope that tags a request with its kind belongs
// to the process split, kept in one registry so that seven handler groups cannot pick colliding
// numbers in seven files.

// MarketOrderReads is the read interface of gateway/reads.go: markets, the book and orders.
// Sibling handler groups declare their own interface in their own wire file, and the process
// split composes them into the engine connection.
type MarketOrderReads interface {
	ListMarkets(ListMarketsReq) (ListMarketsResp, error)
	MarketDetail(MarketDetailReq) (MarketDetailResp, error)
	BookSnapshot(BookSnapshotReq) (BookSnapshotResp, error)
	ListOrders(ListOrdersReq) (ListOrdersResp, error)
	MarketScales(MarketScalesReq) (MarketScalesResp, error)
	ReadOrder(ReadOrderReq) (ReadOrderResp, error)
	OrderByClientID(OrderByClientIDReq) (OrderByClientIDResp, error)
	MarketByID(MarketByIDReq) (MarketByIDResp, error)
}

var _ MarketOrderReads = (*Cell)(nil)

// reads is what the handlers in reads.go call. It is the in-process Cell today; the process
// split changes what this returns, and nothing else in reads.go.
func (e *endpoints) reads() MarketOrderReads { return e.cell }

// ListMarketsReq is GET /v1/markets: the tenant's markets through the contract's three filters.
// The zero Status and Kind (the Invalid sentinels) mean no filter, exactly as the handler's
// parsed values do.
type ListMarketsReq struct {
	Tenant       engine.TenantID
	Status       engine.MarketStatus
	Kind         engine.MarketKind
	SymbolPrefix string
}

// ListMarketsResp carries the matching markets in the engine's iteration order; the handler
// paginates by symbol after.
type ListMarketsResp struct {
	Markets []marketInfo
}

// MarketDetailReq is GET /v1/markets/{symbol}: one market by symbol or id, plus its top of book.
type MarketDetailReq struct {
	Tenant engine.TenantID
	Ref    string
}

type MarketDetailResp struct {
	Found   bool
	Info    marketInfo
	HasBid  bool
	BestBid engine.Price
	HasAsk  bool
	BestAsk engine.Price
}

// BookSnapshotReq is GET /v1/markets/{symbol}/book: the aggregated levels, Depth per side.
type BookSnapshotReq struct {
	Tenant engine.TenantID
	Ref    string
	Depth  int
}

type BookSnapshotResp struct {
	Found    bool
	Symbol   string
	Seq      uint64
	Scale    uint8
	QtyScale uint8
	Bids     []engine.Level
	Asks     []engine.Level
}

// ListOrdersReq is GET /v1/orders against engine state: the orders the engine still holds,
// filtered. An empty Account lists across accounts (the admin case); an empty Market, Status or
// ClientOrderID is no filter.
type ListOrdersReq struct {
	Tenant        engine.TenantID
	Account       engine.AccountID
	Market        engine.MarketID
	Status        string
	ClientOrderID string
}

// ListOrdersResp: AccountFound is false when a named account does not exist, in which case
// Orders is empty and the handler answers not_found.
type ListOrdersResp struct {
	AccountFound bool
	Orders       []orderSnap
}

// MarketScalesReq resolves the symbol and the two scales of each named market, for rendering
// rows that came from the projection rather than the engine.
type MarketScalesReq struct {
	Tenant  engine.TenantID
	Markets []engine.MarketID
}

// MarketScale is one market's rendering parameters.
type MarketScale struct {
	Market   engine.MarketID
	Symbol   string
	Scale    uint8
	QtyScale uint8
}

// MarketScalesResp holds one entry per market that exists, in request order; a market the engine
// does not know is simply absent.
type MarketScalesResp struct {
	Scales []MarketScale
}

// ReadOrderReq copies one order out of engine state, inside the tenant.
type ReadOrderReq struct {
	Tenant engine.TenantID
	Order  engine.OrderID
}

type ReadOrderResp struct {
	Found bool
	Order orderSnap
}

// OrderByClientIDReq resolves a client_order_id through the engine's per-account index.
type OrderByClientIDReq struct {
	Tenant        engine.TenantID
	Account       engine.AccountID
	ClientOrderID string
}

type OrderByClientIDResp struct {
	Found bool
	Order engine.OrderID
}

// MarketByIDReq re-reads one market by id, the shape PATCH needs after a configuration edit.
type MarketByIDReq struct {
	Tenant engine.TenantID
	Market engine.MarketID
}

type MarketByIDResp struct {
	Found bool
	Info  marketInfo
}

// The in-process implementation: the closure bodies reads.go used to inline, unchanged.

func (c *Cell) ListMarkets(req ListMarketsReq) (ListMarketsResp, error) {
	var resp ListMarketsResp
	err := c.Read(func(st *engine.State) {
		for _, m := range st.Markets(req.Tenant) {
			if req.Status != engine.MarketStatusInvalid && m.Status != req.Status {
				continue
			}
			if req.Kind != engine.MarketKindInvalid && m.Kind != req.Kind {
				continue
			}
			if req.SymbolPrefix != "" && !strings.HasPrefix(m.Symbol, req.SymbolPrefix) {
				continue
			}
			resp.Markets = append(resp.Markets, infoOf(st, req.Tenant, m))
		}
	})
	return resp, err
}

func (c *Cell) MarketDetail(req MarketDetailReq) (MarketDetailResp, error) {
	var resp MarketDetailResp
	err := c.Read(func(st *engine.State) {
		m, ok := st.MarketBySymbol(req.Tenant, req.Ref)
		if !ok {
			m, ok = st.Market(req.Tenant, engine.MarketID(req.Ref))
		}
		if !ok {
			return
		}
		resp.Info, resp.Found = infoOf(st, req.Tenant, m), true
		resp.BestBid, resp.HasBid = m.Book().BestPrice(engine.SideBuy)
		resp.BestAsk, resp.HasAsk = m.Book().BestPrice(engine.SideSell)
	})
	return resp, err
}

func (c *Cell) BookSnapshot(req BookSnapshotReq) (BookSnapshotResp, error) {
	var resp BookSnapshotResp
	err := c.Read(func(st *engine.State) {
		m, ok := st.MarketBySymbol(req.Tenant, req.Ref)
		if !ok {
			m, ok = st.Market(req.Tenant, engine.MarketID(req.Ref))
		}
		if !ok {
			return
		}
		resp.Found = true
		resp.Symbol, resp.Seq = m.Symbol, m.Seq()
		resp.Scale, resp.QtyScale = scaleIn(st, req.Tenant, m.SettlementCurrency), m.QtyScale
		// Depth copies plain price and size pairs out of the levels, best first, without touching
		// the book, which is exactly what a read closure is allowed to carry out.
		resp.Bids, resp.Asks = m.Book().Depth(req.Depth)
	})
	return resp, err
}

func (c *Cell) ListOrders(req ListOrdersReq) (ListOrdersResp, error) {
	var resp ListOrdersResp
	err := c.Read(func(st *engine.State) {
		if req.Account != "" {
			if _, ok := st.Account(req.Tenant, req.Account); !ok {
				return
			}
		}
		resp.AccountFound = true
		for _, o := range st.Orders(req.Tenant) {
			if req.Account != "" && o.Account != req.Account {
				continue
			}
			if req.Market != "" && o.Market != req.Market {
				continue
			}
			if req.Status != "" && o.Status.String() != req.Status {
				continue
			}
			if req.ClientOrderID != "" && o.ClientOrderID != req.ClientOrderID {
				continue
			}
			if m, ok := st.Market(req.Tenant, o.Market); ok {
				resp.Orders = append(resp.Orders, snapOf(o, m, scaleIn(st, req.Tenant, m.SettlementCurrency)))
			}
		}
	})
	return resp, err
}

func (c *Cell) MarketScales(req MarketScalesReq) (MarketScalesResp, error) {
	var resp MarketScalesResp
	err := c.Read(func(st *engine.State) {
		for _, id := range req.Markets {
			if m, ok := st.Market(req.Tenant, id); ok {
				resp.Scales = append(resp.Scales, MarketScale{
					Market:   id,
					Symbol:   m.Symbol,
					Scale:    scaleIn(st, req.Tenant, m.SettlementCurrency),
					QtyScale: m.QtyScale,
				})
			}
		}
	})
	return resp, err
}

func (c *Cell) ReadOrder(req ReadOrderReq) (ReadOrderResp, error) {
	var resp ReadOrderResp
	err := c.Read(func(st *engine.State) {
		o, ok := st.Order(req.Tenant, req.Order)
		if !ok {
			return
		}
		m, ok := st.Market(req.Tenant, o.Market)
		if !ok {
			return
		}
		resp.Order, resp.Found = snapOf(o, m, scaleIn(st, req.Tenant, m.SettlementCurrency)), true
	})
	return resp, err
}

func (c *Cell) OrderByClientID(req OrderByClientIDReq) (OrderByClientIDResp, error) {
	var resp OrderByClientIDResp
	err := c.Read(func(st *engine.State) {
		if o, ok := st.OrderByClientID(req.Tenant, req.Account, req.ClientOrderID); ok {
			resp.Order, resp.Found = o.ID, true
		}
	})
	return resp, err
}

func (c *Cell) MarketByID(req MarketByIDReq) (MarketByIDResp, error) {
	var resp MarketByIDResp
	err := c.Read(func(st *engine.State) {
		if m, ok := st.Market(req.Tenant, req.Market); ok {
			resp.Info, resp.Found = infoOf(st, req.Tenant, m), true
		}
	})
	return resp, err
}

// The codec. Exported pairs append to dst and read back exactly what was written; the unexported
// halves work on an open encoder or decoder, so a value can sit inline in a larger stream and be
// consumed by a stream decoder one window at a time.

func encodeTo[T any](dst []byte, v T, f func(*wire.Encoder, T)) []byte {
	e := wire.Encoder{B: dst}
	f(&e, v)
	return e.B
}

func decodeFrom[T any](src []byte, what string, f func(*wire.Decoder) T) (T, error) {
	d := wire.Decoder{B: src}
	v := f(&d)
	if err := d.Done(); err != nil {
		return v, fmt.Errorf("gateway: decoding %s: %w", what, err)
	}
	return v, nil
}

func EncodeListMarketsReq(dst []byte, r ListMarketsReq) []byte {
	return encodeTo(dst, r, encodeListMarketsReq)
}

func DecodeListMarketsReq(src []byte) (ListMarketsReq, error) {
	return decodeFrom(src, "ListMarketsReq", decodeListMarketsReq)
}

func EncodeListMarketsResp(dst []byte, r ListMarketsResp) []byte {
	return encodeTo(dst, r, encodeListMarketsResp)
}

func DecodeListMarketsResp(src []byte) (ListMarketsResp, error) {
	return decodeFrom(src, "ListMarketsResp", decodeListMarketsResp)
}

func EncodeMarketDetailReq(dst []byte, r MarketDetailReq) []byte {
	return encodeTo(dst, r, encodeMarketDetailReq)
}

func DecodeMarketDetailReq(src []byte) (MarketDetailReq, error) {
	return decodeFrom(src, "MarketDetailReq", decodeMarketDetailReq)
}

func EncodeMarketDetailResp(dst []byte, r MarketDetailResp) []byte {
	return encodeTo(dst, r, encodeMarketDetailResp)
}

func DecodeMarketDetailResp(src []byte) (MarketDetailResp, error) {
	return decodeFrom(src, "MarketDetailResp", decodeMarketDetailResp)
}

func EncodeBookSnapshotReq(dst []byte, r BookSnapshotReq) []byte {
	return encodeTo(dst, r, encodeBookSnapshotReq)
}

func DecodeBookSnapshotReq(src []byte) (BookSnapshotReq, error) {
	return decodeFrom(src, "BookSnapshotReq", decodeBookSnapshotReq)
}

func EncodeBookSnapshotResp(dst []byte, r BookSnapshotResp) []byte {
	return encodeTo(dst, r, encodeBookSnapshotResp)
}

func DecodeBookSnapshotResp(src []byte) (BookSnapshotResp, error) {
	return decodeFrom(src, "BookSnapshotResp", decodeBookSnapshotResp)
}

func EncodeListOrdersReq(dst []byte, r ListOrdersReq) []byte {
	return encodeTo(dst, r, encodeListOrdersReq)
}

func DecodeListOrdersReq(src []byte) (ListOrdersReq, error) {
	return decodeFrom(src, "ListOrdersReq", decodeListOrdersReq)
}

func EncodeListOrdersResp(dst []byte, r ListOrdersResp) []byte {
	return encodeTo(dst, r, encodeListOrdersResp)
}

func DecodeListOrdersResp(src []byte) (ListOrdersResp, error) {
	return decodeFrom(src, "ListOrdersResp", decodeListOrdersResp)
}

func EncodeMarketScalesReq(dst []byte, r MarketScalesReq) []byte {
	return encodeTo(dst, r, encodeMarketScalesReq)
}

func DecodeMarketScalesReq(src []byte) (MarketScalesReq, error) {
	return decodeFrom(src, "MarketScalesReq", decodeMarketScalesReq)
}

func EncodeMarketScalesResp(dst []byte, r MarketScalesResp) []byte {
	return encodeTo(dst, r, encodeMarketScalesResp)
}

func DecodeMarketScalesResp(src []byte) (MarketScalesResp, error) {
	return decodeFrom(src, "MarketScalesResp", decodeMarketScalesResp)
}

func EncodeReadOrderReq(dst []byte, r ReadOrderReq) []byte {
	return encodeTo(dst, r, encodeReadOrderReq)
}

func DecodeReadOrderReq(src []byte) (ReadOrderReq, error) {
	return decodeFrom(src, "ReadOrderReq", decodeReadOrderReq)
}

func EncodeReadOrderResp(dst []byte, r ReadOrderResp) []byte {
	return encodeTo(dst, r, encodeReadOrderResp)
}

func DecodeReadOrderResp(src []byte) (ReadOrderResp, error) {
	return decodeFrom(src, "ReadOrderResp", decodeReadOrderResp)
}

func EncodeOrderByClientIDReq(dst []byte, r OrderByClientIDReq) []byte {
	return encodeTo(dst, r, encodeOrderByClientIDReq)
}

func DecodeOrderByClientIDReq(src []byte) (OrderByClientIDReq, error) {
	return decodeFrom(src, "OrderByClientIDReq", decodeOrderByClientIDReq)
}

func EncodeOrderByClientIDResp(dst []byte, r OrderByClientIDResp) []byte {
	return encodeTo(dst, r, encodeOrderByClientIDResp)
}

func DecodeOrderByClientIDResp(src []byte) (OrderByClientIDResp, error) {
	return decodeFrom(src, "OrderByClientIDResp", decodeOrderByClientIDResp)
}

func EncodeMarketByIDReq(dst []byte, r MarketByIDReq) []byte {
	return encodeTo(dst, r, encodeMarketByIDReq)
}

func DecodeMarketByIDReq(src []byte) (MarketByIDReq, error) {
	return decodeFrom(src, "MarketByIDReq", decodeMarketByIDReq)
}

func EncodeMarketByIDResp(dst []byte, r MarketByIDResp) []byte {
	return encodeTo(dst, r, encodeMarketByIDResp)
}

func DecodeMarketByIDResp(src []byte) (MarketByIDResp, error) {
	return decodeFrom(src, "MarketByIDResp", decodeMarketByIDResp)
}

func encodeListMarketsReq(e *wire.Encoder, r ListMarketsReq) {
	e.Str(string(r.Tenant))
	e.Uint(uint64(r.Status))
	e.Uint(uint64(r.Kind))
	e.Str(r.SymbolPrefix)
}

func decodeListMarketsReq(d *wire.Decoder) ListMarketsReq {
	var r ListMarketsReq
	r.Tenant = engine.TenantID(d.Str())
	r.Status = engine.MarketStatus(d.Byte())
	r.Kind = engine.MarketKind(d.Byte())
	r.SymbolPrefix = d.Str()
	return r
}

func encodeListMarketsResp(e *wire.Encoder, r ListMarketsResp) {
	e.Uint(uint64(len(r.Markets)))
	for _, m := range r.Markets {
		encodeMarketInfo(e, m)
	}
}

func decodeListMarketsResp(d *wire.Decoder) ListMarketsResp {
	var r ListMarketsResp
	n := d.Count()
	if d.Err != nil || n == 0 {
		return r
	}
	r.Markets = make([]marketInfo, 0, wire.PreallocClamp(n))
	for i := uint64(0); i < n && d.Err == nil; i++ {
		r.Markets = append(r.Markets, decodeMarketInfo(d))
	}
	return r
}

func encodeMarketDetailReq(e *wire.Encoder, r MarketDetailReq) {
	e.Str(string(r.Tenant))
	e.Str(r.Ref)
}

func decodeMarketDetailReq(d *wire.Decoder) MarketDetailReq {
	var r MarketDetailReq
	r.Tenant = engine.TenantID(d.Str())
	r.Ref = d.Str()
	return r
}

func encodeMarketDetailResp(e *wire.Encoder, r MarketDetailResp) {
	e.Bool(r.Found)
	encodeMarketInfo(e, r.Info)
	e.Bool(r.HasBid)
	e.Int(int64(r.BestBid))
	e.Bool(r.HasAsk)
	e.Int(int64(r.BestAsk))
}

func decodeMarketDetailResp(d *wire.Decoder) MarketDetailResp {
	var r MarketDetailResp
	r.Found = d.Bool()
	r.Info = decodeMarketInfo(d)
	r.HasBid = d.Bool()
	r.BestBid = engine.Price(d.Int())
	r.HasAsk = d.Bool()
	r.BestAsk = engine.Price(d.Int())
	return r
}

func encodeBookSnapshotReq(e *wire.Encoder, r BookSnapshotReq) {
	e.Str(string(r.Tenant))
	e.Str(r.Ref)
	e.Int(int64(r.Depth))
}

func decodeBookSnapshotReq(d *wire.Decoder) BookSnapshotReq {
	var r BookSnapshotReq
	r.Tenant = engine.TenantID(d.Str())
	r.Ref = d.Str()
	r.Depth = int(d.Int())
	return r
}

func encodeBookSnapshotResp(e *wire.Encoder, r BookSnapshotResp) {
	e.Bool(r.Found)
	e.Str(r.Symbol)
	e.Uint(r.Seq)
	e.Uint(uint64(r.Scale))
	e.Uint(uint64(r.QtyScale))
	encodeLevels(e, r.Bids)
	encodeLevels(e, r.Asks)
}

func decodeBookSnapshotResp(d *wire.Decoder) BookSnapshotResp {
	var r BookSnapshotResp
	r.Found = d.Bool()
	r.Symbol = d.Str()
	r.Seq = d.Uint()
	r.Scale = d.Byte()
	r.QtyScale = d.Byte()
	r.Bids = decodeLevels(d)
	r.Asks = decodeLevels(d)
	return r
}

func encodeListOrdersReq(e *wire.Encoder, r ListOrdersReq) {
	e.Str(string(r.Tenant))
	e.Str(string(r.Account))
	e.Str(string(r.Market))
	e.Str(r.Status)
	e.Str(r.ClientOrderID)
}

func decodeListOrdersReq(d *wire.Decoder) ListOrdersReq {
	var r ListOrdersReq
	r.Tenant = engine.TenantID(d.Str())
	r.Account = engine.AccountID(d.Str())
	r.Market = engine.MarketID(d.Str())
	r.Status = d.Str()
	r.ClientOrderID = d.Str()
	return r
}

func encodeListOrdersResp(e *wire.Encoder, r ListOrdersResp) {
	e.Bool(r.AccountFound)
	e.Uint(uint64(len(r.Orders)))
	for _, o := range r.Orders {
		encodeOrderSnap(e, o)
	}
}

func decodeListOrdersResp(d *wire.Decoder) ListOrdersResp {
	var r ListOrdersResp
	r.AccountFound = d.Bool()
	n := d.Count()
	if d.Err != nil || n == 0 {
		return r
	}
	r.Orders = make([]orderSnap, 0, wire.PreallocClamp(n))
	for i := uint64(0); i < n && d.Err == nil; i++ {
		r.Orders = append(r.Orders, decodeOrderSnap(d))
	}
	return r
}

func encodeMarketScalesReq(e *wire.Encoder, r MarketScalesReq) {
	e.Str(string(r.Tenant))
	e.Uint(uint64(len(r.Markets)))
	for _, m := range r.Markets {
		e.Str(string(m))
	}
}

func decodeMarketScalesReq(d *wire.Decoder) MarketScalesReq {
	var r MarketScalesReq
	r.Tenant = engine.TenantID(d.Str())
	n := d.Count()
	if d.Err != nil || n == 0 {
		return r
	}
	r.Markets = make([]engine.MarketID, 0, wire.PreallocClamp(n))
	for i := uint64(0); i < n && d.Err == nil; i++ {
		r.Markets = append(r.Markets, engine.MarketID(d.Str()))
	}
	return r
}

func encodeMarketScalesResp(e *wire.Encoder, r MarketScalesResp) {
	e.Uint(uint64(len(r.Scales)))
	for _, s := range r.Scales {
		e.Str(string(s.Market))
		e.Str(s.Symbol)
		e.Uint(uint64(s.Scale))
		e.Uint(uint64(s.QtyScale))
	}
}

func decodeMarketScalesResp(d *wire.Decoder) MarketScalesResp {
	var r MarketScalesResp
	n := d.Count()
	if d.Err != nil || n == 0 {
		return r
	}
	r.Scales = make([]MarketScale, 0, wire.PreallocClamp(n))
	for i := uint64(0); i < n && d.Err == nil; i++ {
		var s MarketScale
		s.Market = engine.MarketID(d.Str())
		s.Symbol = d.Str()
		s.Scale = d.Byte()
		s.QtyScale = d.Byte()
		r.Scales = append(r.Scales, s)
	}
	return r
}

func encodeReadOrderReq(e *wire.Encoder, r ReadOrderReq) {
	e.Str(string(r.Tenant))
	e.Str(string(r.Order))
}

func decodeReadOrderReq(d *wire.Decoder) ReadOrderReq {
	var r ReadOrderReq
	r.Tenant = engine.TenantID(d.Str())
	r.Order = engine.OrderID(d.Str())
	return r
}

func encodeReadOrderResp(e *wire.Encoder, r ReadOrderResp) {
	e.Bool(r.Found)
	encodeOrderSnap(e, r.Order)
}

func decodeReadOrderResp(d *wire.Decoder) ReadOrderResp {
	var r ReadOrderResp
	r.Found = d.Bool()
	r.Order = decodeOrderSnap(d)
	return r
}

func encodeOrderByClientIDReq(e *wire.Encoder, r OrderByClientIDReq) {
	e.Str(string(r.Tenant))
	e.Str(string(r.Account))
	e.Str(r.ClientOrderID)
}

func decodeOrderByClientIDReq(d *wire.Decoder) OrderByClientIDReq {
	var r OrderByClientIDReq
	r.Tenant = engine.TenantID(d.Str())
	r.Account = engine.AccountID(d.Str())
	r.ClientOrderID = d.Str()
	return r
}

func encodeOrderByClientIDResp(e *wire.Encoder, r OrderByClientIDResp) {
	e.Bool(r.Found)
	e.Str(string(r.Order))
}

func decodeOrderByClientIDResp(d *wire.Decoder) OrderByClientIDResp {
	var r OrderByClientIDResp
	r.Found = d.Bool()
	r.Order = engine.OrderID(d.Str())
	return r
}

func encodeMarketByIDReq(e *wire.Encoder, r MarketByIDReq) {
	e.Str(string(r.Tenant))
	e.Str(string(r.Market))
}

func decodeMarketByIDReq(d *wire.Decoder) MarketByIDReq {
	var r MarketByIDReq
	r.Tenant = engine.TenantID(d.Str())
	r.Market = engine.MarketID(d.Str())
	return r
}

func encodeMarketByIDResp(e *wire.Encoder, r MarketByIDResp) {
	e.Bool(r.Found)
	encodeMarketInfo(e, r.Info)
}

func decodeMarketByIDResp(d *wire.Decoder) MarketByIDResp {
	var r MarketByIDResp
	r.Found = d.Bool()
	r.Info = decodeMarketInfo(d)
	return r
}

// The shared shapes: a market as the handlers keep it, an order as the handlers keep it, and a
// slice of book levels. Field order is the declaration order at the time each codec was written,
// and it is frozen: append, never reorder.

func encodeMarketInfo(e *wire.Encoder, i marketInfo) {
	e.Str(string(i.ID))
	e.Str(i.Symbol)
	e.Uint(uint64(i.Kind))
	e.Uint(uint64(i.Status))
	e.Str(string(i.SettlementCurrency))
	e.Str(string(i.BaseCurrency))
	e.Int(int64(i.TickSize))
	e.Int(int64(i.LotSize))
	e.Uint(uint64(i.QtyScale))
	e.Uint(uint64(i.Scale))
	e.Int(int64(i.MinPrice))
	e.Int(int64(i.MaxPrice))
	e.Int(int64(i.MakerFeeBps))
	e.Int(int64(i.TakerFeeBps))
	e.Int(i.ClosesAt)
	e.Str(i.HaltReason)
	e.Int(i.CreatedAt)
}

func decodeMarketInfo(d *wire.Decoder) marketInfo {
	var i marketInfo
	i.ID = engine.MarketID(d.Str())
	i.Symbol = d.Str()
	i.Kind = engine.MarketKind(d.Byte())
	i.Status = engine.MarketStatus(d.Byte())
	i.SettlementCurrency = engine.CurrencyCode(d.Str())
	i.BaseCurrency = engine.CurrencyCode(d.Str())
	i.TickSize = engine.Price(d.Int())
	i.LotSize = engine.Qty(d.Int())
	i.QtyScale = d.Byte()
	i.Scale = d.Byte()
	i.MinPrice = engine.Price(d.Int())
	i.MaxPrice = engine.Price(d.Int())
	i.MakerFeeBps = int32Of(d)
	i.TakerFeeBps = int32Of(d)
	i.ClosesAt = d.Int()
	i.HaltReason = d.Str()
	i.CreatedAt = d.Int()
	return i
}

func encodeOrderSnap(e *wire.Encoder, s orderSnap) {
	e.Str(string(s.ID))
	e.Str(s.ClientOrderID)
	e.Str(string(s.Account))
	e.Str(s.MarketSymbol)
	e.Str(s.Side)
	e.Str(s.Type)
	e.Bool(s.HasPrice)
	e.Int(int64(s.Price))
	e.Int(int64(s.Qty))
	e.Int(int64(s.Filled))
	e.Int(int64(s.Remaining))
	e.Str(s.Status)
	e.Str(s.TIF)
	e.Int(int64(s.FeesPaid))
	e.Int(s.ExpiresAt)
	e.Int(s.CreatedAt)
	e.Uint(uint64(s.QtyScale))
	e.Uint(uint64(s.PriceScale))
	e.Int(int64(s.AvgFill))
	e.Bool(s.HasAvgFill)
}

func decodeOrderSnap(d *wire.Decoder) orderSnap {
	var s orderSnap
	s.ID = engine.OrderID(d.Str())
	s.ClientOrderID = d.Str()
	s.Account = engine.AccountID(d.Str())
	s.MarketSymbol = d.Str()
	s.Side = d.Str()
	s.Type = d.Str()
	s.HasPrice = d.Bool()
	s.Price = engine.Price(d.Int())
	s.Qty = engine.Qty(d.Int())
	s.Filled = engine.Qty(d.Int())
	s.Remaining = engine.Qty(d.Int())
	s.Status = d.Str()
	s.TIF = d.Str()
	s.FeesPaid = engine.Amount(d.Int())
	s.ExpiresAt = d.Int()
	s.CreatedAt = d.Int()
	s.QtyScale = d.Byte()
	s.PriceScale = d.Byte()
	s.AvgFill = engine.Amount(d.Int())
	s.HasAvgFill = d.Bool()
	return s
}

func encodeLevels(e *wire.Encoder, levels []engine.Level) {
	e.Uint(uint64(len(levels)))
	for _, l := range levels {
		e.Int(int64(l.Price))
		e.Int(int64(l.Size))
	}
}

func decodeLevels(d *wire.Decoder) []engine.Level {
	n := d.Count()
	if d.Err != nil || n == 0 {
		return nil
	}
	out := make([]engine.Level, 0, wire.PreallocClamp(n))
	for i := uint64(0); i < n && d.Err == nil; i++ {
		out = append(out, engine.Level{Price: engine.Price(d.Int()), Size: engine.Qty(d.Int())})
	}
	return out
}

// int32Of reads a value that has to fit an int32 and refuses one that does not, rather than
// truncating it: the same rule wire.Decoder.OptInt32 applies, for the same fields (fees in
// basis points).
func int32Of(d *wire.Decoder) int32 {
	v := d.Int()
	if d.Err != nil {
		return 0
	}
	if v > math.MaxInt32 || v < math.MinInt32 {
		d.Err = wire.ErrRange
		return 0
	}
	return int32(v)
}
