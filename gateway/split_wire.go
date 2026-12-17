package gateway

import (
	"sort"

	"github.com/clobberhq/clobber/engine"
	"github.com/clobberhq/clobber/internal/wire"
)

// The reads the process split itself needs: what a gateway asks its engine at connect, and the
// four paths of the old single-process Cell that read state directly and belong to the writer
// half now (the feed's subscribe anchor, the clock's due deadlines, the projector's engine
// time). Same shape as the sibling *_wire.go files: a request, a response, a codec on
// internal/wire under engine/eventcodec.go's rules, the implementation a method on *Cell, and
// the kind numbers in internal/boundary/kinds.go (43 to 47). RemoteReads answers them over the
// link like the other 27.

// SplitReads is the read interface of the split itself. *Gateway has it through RemoteReads.
type SplitReads interface {
	EngineStatus(EngineStatusReq) (EngineStatusResp, error)
	KeyView(KeyViewReq) (KeyViewResp, error)
	FeedAnchor(FeedAnchorReq) (FeedAnchorResp, error)
	DueTenants(DueTenantsReq) (DueTenantsResp, error)
	EngineNanos(EngineNanosReq) (EngineNanosResp, error)
}

var _ SplitReads = (*Cell)(nil)

// EngineStatusReq asks the engine where it stands: the first thing a gateway asks at connect,
// and what its healthz repeats.
type EngineStatusReq struct{}

// EngineStatusResp is the engine's position and its sticky halt. Behaviour is the engine's
// engine.BehaviourVersion, the same the handshake carried, repeated here so a status page
// needs one read.
type EngineStatusResp struct {
	Applied    uint64
	Halted     bool
	HaltSeq    uint64
	HaltReason string
	Behaviour  uint32
}

// KeyViewReq asks for the credentials the engine holds: every tenant's when Tenant is empty,
// one tenant's otherwise (after a merge, whose keys arrived inside the snapshot bytes).
type KeyViewReq struct {
	Tenant engine.TenantID
}

// KeyEntry is one credential as the gateway's auth view needs it: everything but the plaintext,
// which exists nowhere on a running cell.
type KeyEntry struct {
	Tenant  engine.TenantID
	ID      engine.KeyID
	Hash    [32]byte
	Role    engine.KeyRole
	Live    bool
	Revoked bool
}

type KeyViewResp struct {
	Keys []KeyEntry
}

// FeedAnchorReq is the WS feed's subscribe anchor: one consistent cut across the markets a
// subscription covers, resolved the way feed/render.go resolved them in its closure. Refs are
// the client's markets array (symbol or id, each); none means every market of the grant, which
// is GrantMarket alone when a feed token names one and the whole tenant otherwise. WantBook
// asks for the full depth of each market, for the book channel's snapshot frame.
type FeedAnchorReq struct {
	Tenant      engine.TenantID
	GrantMarket engine.MarketID
	Refs        []string
	WantBook    bool
}

// FeedMarketAnchor is one market at the cut: its identity, the two scales the renderer needs,
// the seq every later delta is checked against, and the book when asked for. Named says the
// market came from a ref, so the subscribed frame lists it.
type FeedMarketAnchor struct {
	ID         engine.MarketID
	Symbol     string
	PriceScale uint8
	QtyScale   uint8
	Seq        uint64
	Named      bool
	Bids       []engine.Level
	Asks       []engine.Level
}

type FeedAnchorResp struct {
	Markets []FeedMarketAnchor
}

// DueTenantsReq asks which tenants have a deadline at or before Now (unix nanoseconds): the
// engine clock's question, once a second.
type DueTenantsReq struct {
	Now int64
}

type DueTenantsResp struct {
	Tenants []engine.TenantID
}

// EngineNanosReq drains the sampled engine time per tenant and market since the last drain,
// for the projector's market_minutes.engine_nanos. A drain, not a read: asking twice gives the
// second caller nothing.
type EngineNanosReq struct{}

type EngineNanosEntry struct {
	Tenant engine.TenantID
	Market engine.MarketID
	Nanos  int64
}

type EngineNanosResp struct {
	Entries []EngineNanosEntry
}

func (c *Cell) EngineStatus(EngineStatusReq) (EngineStatusResp, error) {
	applied, err := c.Applied()
	if err != nil {
		return EngineStatusResp{}, err
	}
	halted, seq, reason := c.Halted()
	return EngineStatusResp{
		Applied:    applied,
		Halted:     halted,
		HaltSeq:    seq,
		HaltReason: reason,
		Behaviour:  engine.BehaviourVersion,
	}, nil
}

func (c *Cell) KeyView(req KeyViewReq) (KeyViewResp, error) {
	var resp KeyViewResp
	err := c.Read(func(st *engine.State) {
		st.EachAPIKey(func(t engine.TenantID, id engine.KeyID, k engine.APIKey) {
			if req.Tenant != "" && t != req.Tenant {
				return
			}
			resp.Keys = append(resp.Keys, KeyEntry{Tenant: t, ID: id, Hash: k.Hash, Role: k.Role, Live: k.Live, Revoked: k.Revoked})
		})
	})
	sort.Slice(resp.Keys, func(i, j int) bool {
		if resp.Keys[i].Tenant != resp.Keys[j].Tenant {
			return resp.Keys[i].Tenant < resp.Keys[j].Tenant
		}
		return resp.Keys[i].ID < resp.Keys[j].ID
	})
	return resp, err
}

// FeedAnchor is feed/render.go's anchor closure, verbatim in its choices: a ref resolves by
// symbol first and id second, a market outside a feed token's grant is not accepted, and with no
// refs the grant decides. The whole answer is one cut of engine state.
func (c *Cell) FeedAnchor(req FeedAnchorReq) (FeedAnchorResp, error) {
	var resp FeedAnchorResp
	err := c.Read(func(st *engine.State) {
		add := func(m *engine.Market, named bool) {
			scale, ok := st.CurrencyScale(req.Tenant, m.SettlementCurrency)
			if !ok {
				scale = 2
			}
			a := FeedMarketAnchor{ID: m.ID, Symbol: m.Symbol, PriceScale: scale, QtyScale: m.QtyScale, Seq: m.Seq(), Named: named}
			if req.WantBook {
				a.Bids, a.Asks = m.Book().Depth(feedBookDepth)
			}
			resp.Markets = append(resp.Markets, a)
		}
		if len(req.Refs) == 0 {
			if req.GrantMarket != "" {
				if m, ok := st.Market(req.Tenant, req.GrantMarket); ok {
					add(m, false)
				}
				return
			}
			for _, m := range st.Markets(req.Tenant) {
				add(m, false)
			}
			return
		}
		for _, ref := range req.Refs {
			m, ok := st.MarketBySymbol(req.Tenant, ref)
			if !ok {
				m, ok = st.Market(req.Tenant, engine.MarketID(ref))
			}
			if !ok || (req.GrantMarket != "" && m.ID != req.GrantMarket) {
				continue
			}
			add(m, true)
		}
	})
	return resp, err
}

// feedBookDepth: the feed snapshot carries the whole book. The REST endpoint's depth parameter
// exists to trim payloads for humans; a feed consumer maintains the book exactly, and a
// truncated snapshot would leave levels it never heard of.
const feedBookDepth = 1<<31 - 1

func (c *Cell) DueTenants(req DueTenantsReq) (DueTenantsResp, error) {
	var resp DueTenantsResp
	err := c.Read(func(st *engine.State) {
		for tn, at := range st.NextDeadlines() {
			if at <= req.Now {
				resp.Tenants = append(resp.Tenants, tn)
			}
		}
	})
	sort.Slice(resp.Tenants, func(i, j int) bool { return resp.Tenants[i] < resp.Tenants[j] })
	return resp, err
}

func (c *Cell) EngineNanos(EngineNanosReq) (EngineNanosResp, error) {
	var resp EngineNanosResp
	for k, v := range c.metrics.DrainEngineNanosByMarket() {
		resp.Entries = append(resp.Entries, EngineNanosEntry{Tenant: k.Tenant, Market: k.Market, Nanos: v})
	}
	sort.Slice(resp.Entries, func(i, j int) bool {
		if resp.Entries[i].Tenant != resp.Entries[j].Tenant {
			return resp.Entries[i].Tenant < resp.Entries[j].Tenant
		}
		return resp.Entries[i].Market < resp.Entries[j].Market
	})
	return resp, nil
}

// The codec.

func EncodeEngineStatusReq(dst []byte, r EngineStatusReq) []byte {
	return encodeTo(dst, r, func(*wire.Encoder, EngineStatusReq) {})
}

func DecodeEngineStatusReq(src []byte) (EngineStatusReq, error) {
	return decodeFrom(src, "EngineStatusReq", func(*wire.Decoder) EngineStatusReq { return EngineStatusReq{} })
}

func EncodeEngineStatusResp(dst []byte, r EngineStatusResp) []byte {
	return encodeTo(dst, r, func(e *wire.Encoder, r EngineStatusResp) {
		e.Uint(r.Applied)
		e.Bool(r.Halted)
		e.Uint(r.HaltSeq)
		e.Str(r.HaltReason)
		e.Uint(uint64(r.Behaviour))
	})
}

func DecodeEngineStatusResp(src []byte) (EngineStatusResp, error) {
	return decodeFrom(src, "EngineStatusResp", func(d *wire.Decoder) EngineStatusResp {
		var r EngineStatusResp
		r.Applied = d.Uint()
		r.Halted = d.Bool()
		r.HaltSeq = d.Uint()
		r.HaltReason = d.Str()
		r.Behaviour = uint32(d.Uint())
		return r
	})
}

func EncodeKeyViewReq(dst []byte, r KeyViewReq) []byte {
	return encodeTo(dst, r, func(e *wire.Encoder, r KeyViewReq) { e.Str(string(r.Tenant)) })
}

func DecodeKeyViewReq(src []byte) (KeyViewReq, error) {
	return decodeFrom(src, "KeyViewReq", func(d *wire.Decoder) KeyViewReq {
		return KeyViewReq{Tenant: engine.TenantID(d.Str())}
	})
}

func EncodeKeyViewResp(dst []byte, r KeyViewResp) []byte {
	return encodeTo(dst, r, func(e *wire.Encoder, r KeyViewResp) {
		e.Uint(uint64(len(r.Keys)))
		for _, k := range r.Keys {
			e.Str(string(k.Tenant))
			e.Str(string(k.ID))
			e.Str(string(k.Hash[:]))
			e.Uint(uint64(k.Role))
			e.Bool(k.Live)
			e.Bool(k.Revoked)
		}
	})
}

func DecodeKeyViewResp(src []byte) (KeyViewResp, error) {
	return decodeFrom(src, "KeyViewResp", func(d *wire.Decoder) KeyViewResp {
		var r KeyViewResp
		n := d.Count()
		if d.Err != nil || n == 0 {
			return r
		}
		r.Keys = make([]KeyEntry, 0, wire.PreallocClamp(n))
		for i := uint64(0); i < n && d.Err == nil; i++ {
			var k KeyEntry
			k.Tenant = engine.TenantID(d.Str())
			k.ID = engine.KeyID(d.Str())
			h := d.Str()
			if d.Err == nil && len(h) != len(k.Hash) {
				d.Err = wire.ErrRange
				return r
			}
			copy(k.Hash[:], h)
			k.Role = engine.KeyRole(d.Uint())
			k.Live = d.Bool()
			k.Revoked = d.Bool()
			r.Keys = append(r.Keys, k)
		}
		return r
	})
}

func EncodeFeedAnchorReq(dst []byte, r FeedAnchorReq) []byte {
	return encodeTo(dst, r, func(e *wire.Encoder, r FeedAnchorReq) {
		e.Str(string(r.Tenant))
		e.Str(string(r.GrantMarket))
		e.Uint(uint64(len(r.Refs)))
		for _, ref := range r.Refs {
			e.Str(ref)
		}
		e.Bool(r.WantBook)
	})
}

func DecodeFeedAnchorReq(src []byte) (FeedAnchorReq, error) {
	return decodeFrom(src, "FeedAnchorReq", func(d *wire.Decoder) FeedAnchorReq {
		var r FeedAnchorReq
		r.Tenant = engine.TenantID(d.Str())
		r.GrantMarket = engine.MarketID(d.Str())
		n := d.Count()
		if d.Err == nil && n > 0 {
			r.Refs = make([]string, 0, wire.PreallocClamp(n))
			for i := uint64(0); i < n && d.Err == nil; i++ {
				r.Refs = append(r.Refs, d.Str())
			}
		}
		r.WantBook = d.Bool()
		return r
	})
}

func EncodeFeedAnchorResp(dst []byte, r FeedAnchorResp) []byte {
	return encodeTo(dst, r, func(e *wire.Encoder, r FeedAnchorResp) {
		e.Uint(uint64(len(r.Markets)))
		for _, m := range r.Markets {
			e.Str(string(m.ID))
			e.Str(m.Symbol)
			e.Uint(uint64(m.PriceScale))
			e.Uint(uint64(m.QtyScale))
			e.Uint(m.Seq)
			e.Bool(m.Named)
			encodeLevels(e, m.Bids)
			encodeLevels(e, m.Asks)
		}
	})
}

func DecodeFeedAnchorResp(src []byte) (FeedAnchorResp, error) {
	return decodeFrom(src, "FeedAnchorResp", func(d *wire.Decoder) FeedAnchorResp {
		var r FeedAnchorResp
		n := d.Count()
		if d.Err != nil || n == 0 {
			return r
		}
		r.Markets = make([]FeedMarketAnchor, 0, wire.PreallocClamp(n))
		for i := uint64(0); i < n && d.Err == nil; i++ {
			var m FeedMarketAnchor
			m.ID = engine.MarketID(d.Str())
			m.Symbol = d.Str()
			m.PriceScale = uint8(d.Uint())
			m.QtyScale = uint8(d.Uint())
			m.Seq = d.Uint()
			m.Named = d.Bool()
			m.Bids = decodeLevels(d)
			m.Asks = decodeLevels(d)
			r.Markets = append(r.Markets, m)
		}
		return r
	})
}

func EncodeDueTenantsReq(dst []byte, r DueTenantsReq) []byte {
	return encodeTo(dst, r, func(e *wire.Encoder, r DueTenantsReq) { e.Int(r.Now) })
}

func DecodeDueTenantsReq(src []byte) (DueTenantsReq, error) {
	return decodeFrom(src, "DueTenantsReq", func(d *wire.Decoder) DueTenantsReq { return DueTenantsReq{Now: d.Int()} })
}

func EncodeDueTenantsResp(dst []byte, r DueTenantsResp) []byte {
	return encodeTo(dst, r, func(e *wire.Encoder, r DueTenantsResp) {
		e.Uint(uint64(len(r.Tenants)))
		for _, t := range r.Tenants {
			e.Str(string(t))
		}
	})
}

func DecodeDueTenantsResp(src []byte) (DueTenantsResp, error) {
	return decodeFrom(src, "DueTenantsResp", func(d *wire.Decoder) DueTenantsResp {
		var r DueTenantsResp
		n := d.Count()
		if d.Err != nil || n == 0 {
			return r
		}
		r.Tenants = make([]engine.TenantID, 0, wire.PreallocClamp(n))
		for i := uint64(0); i < n && d.Err == nil; i++ {
			r.Tenants = append(r.Tenants, engine.TenantID(d.Str()))
		}
		return r
	})
}

func EncodeEngineNanosReq(dst []byte, r EngineNanosReq) []byte {
	return encodeTo(dst, r, func(*wire.Encoder, EngineNanosReq) {})
}

func DecodeEngineNanosReq(src []byte) (EngineNanosReq, error) {
	return decodeFrom(src, "EngineNanosReq", func(*wire.Decoder) EngineNanosReq { return EngineNanosReq{} })
}

func EncodeEngineNanosResp(dst []byte, r EngineNanosResp) []byte {
	return encodeTo(dst, r, func(e *wire.Encoder, r EngineNanosResp) {
		e.Uint(uint64(len(r.Entries)))
		for _, x := range r.Entries {
			e.Str(string(x.Tenant))
			e.Str(string(x.Market))
			e.Int(x.Nanos)
		}
	})
}

func DecodeEngineNanosResp(src []byte) (EngineNanosResp, error) {
	return decodeFrom(src, "EngineNanosResp", func(d *wire.Decoder) EngineNanosResp {
		var r EngineNanosResp
		n := d.Count()
		if d.Err != nil || n == 0 {
			return r
		}
		r.Entries = make([]EngineNanosEntry, 0, wire.PreallocClamp(n))
		for i := uint64(0); i < n && d.Err == nil; i++ {
			var x EngineNanosEntry
			x.Tenant = engine.TenantID(d.Str())
			x.Market = engine.MarketID(d.Str())
			x.Nanos = d.Int()
			r.Entries = append(r.Entries, x)
		}
		return r
	})
}
