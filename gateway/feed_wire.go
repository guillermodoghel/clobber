package gateway

import (
	"github.com/clobberhq/clobber/engine"
	"github.com/clobberhq/clobber/internal/wire"
)

// The typed read the WS feed needed and no sibling had: one consistent cut of the top of book
// across the markets a ticker sweep found dirty. It lives here rather than in feed/ because the
// in-process implementation is a method on *Cell, and feed imports gateway, not the other way.
// The feed's other three reads (does the account exist, a market's symbol and scales, a
// currency's scale) are reads that already have a method here, and feed calls those: same read,
// same method. feed/reads_wire.go holds the interface feed consumes. Query kind numbers are not
// assigned here.

// FeedReads is the read interface the WS feed adds on top of the sibling groups.
type FeedReads interface {
	TopOfBook(TopOfBookReq) (TopOfBookResp, error)
}

var _ FeedReads = (*Cell)(nil)

// TopOfBookReq asks for the best bid and ask of each named market, all as of one moment on the
// engine goroutine, plus each market's seq, so a ticker frame can carry the seq its prices
// belong to.
type TopOfBookReq struct {
	Tenant  engine.TenantID
	Markets []engine.MarketID
}

// MarketTop is one market's top of book. A side with no resting orders has Has false and a zero
// level.
type MarketTop struct {
	Market engine.MarketID
	Seq    uint64
	HasBid bool
	Bid    engine.Level
	HasAsk bool
	Ask    engine.Level
}

// TopOfBookResp holds one entry per market that exists, in request order; a market the engine
// does not know is simply absent.
type TopOfBookResp struct {
	Tops []MarketTop
}

func (c *Cell) TopOfBook(req TopOfBookReq) (TopOfBookResp, error) {
	var resp TopOfBookResp
	err := c.Read(func(st *engine.State) {
		for _, id := range req.Markets {
			m, ok := st.Market(req.Tenant, id)
			if !ok {
				continue
			}
			bids, asks := m.Book().Depth(1)
			t := MarketTop{Market: id, Seq: m.Seq()}
			if len(bids) > 0 {
				t.Bid, t.HasBid = bids[0], true
			}
			if len(asks) > 0 {
				t.Ask, t.HasAsk = asks[0], true
			}
			resp.Tops = append(resp.Tops, t)
		}
	})
	return resp, err
}

// The codec. Same conventions as reads_wire.go (encodeTo/decodeFrom live there).

func EncodeTopOfBookReq(dst []byte, r TopOfBookReq) []byte {
	return encodeTo(dst, r, encodeTopOfBookReq)
}

func DecodeTopOfBookReq(src []byte) (TopOfBookReq, error) {
	return decodeFrom(src, "TopOfBookReq", decodeTopOfBookReq)
}

func EncodeTopOfBookResp(dst []byte, r TopOfBookResp) []byte {
	return encodeTo(dst, r, encodeTopOfBookResp)
}

func DecodeTopOfBookResp(src []byte) (TopOfBookResp, error) {
	return decodeFrom(src, "TopOfBookResp", decodeTopOfBookResp)
}

func encodeTopOfBookReq(e *wire.Encoder, r TopOfBookReq) {
	e.Str(string(r.Tenant))
	e.Uint(uint64(len(r.Markets)))
	for _, m := range r.Markets {
		e.Str(string(m))
	}
}

func decodeTopOfBookReq(d *wire.Decoder) TopOfBookReq {
	var r TopOfBookReq
	r.Tenant = engine.TenantID(d.Str())
	if n := d.Count(); d.Err == nil && n > 0 {
		r.Markets = make([]engine.MarketID, 0, wire.PreallocClamp(n))
		for i := uint64(0); i < n && d.Err == nil; i++ {
			r.Markets = append(r.Markets, engine.MarketID(d.Str()))
		}
	}
	return r
}

func encodeTopOfBookResp(e *wire.Encoder, r TopOfBookResp) {
	e.Uint(uint64(len(r.Tops)))
	for _, t := range r.Tops {
		e.Str(string(t.Market))
		e.Uint(t.Seq)
		e.Bool(t.HasBid)
		e.Int(int64(t.Bid.Price))
		e.Int(int64(t.Bid.Size))
		e.Bool(t.HasAsk)
		e.Int(int64(t.Ask.Price))
		e.Int(int64(t.Ask.Size))
	}
}

func decodeTopOfBookResp(d *wire.Decoder) TopOfBookResp {
	var r TopOfBookResp
	n := d.Count()
	if d.Err != nil || n == 0 {
		return r
	}
	r.Tops = make([]MarketTop, 0, wire.PreallocClamp(n))
	for i := uint64(0); i < n && d.Err == nil; i++ {
		var t MarketTop
		t.Market = engine.MarketID(d.Str())
		t.Seq = d.Uint()
		t.HasBid = d.Bool()
		t.Bid.Price = engine.Price(d.Int())
		t.Bid.Size = engine.Qty(d.Int())
		t.HasAsk = d.Bool()
		t.Ask.Price = engine.Price(d.Int())
		t.Ask.Size = engine.Qty(d.Int())
		r.Tops = append(r.Tops, t)
	}
	return r
}
