package gateway

import (
	"bytes"
	"fmt"

	"github.com/clobberhq/clobber/engine"
	"github.com/clobberhq/clobber/internal/wire"
)

// The typed reads of gateway/admin.go: the tenant listing with its caps, the open markets a halt
// closes, one market's status for a resume, the tenant snapshot a migration streams, and the
// tenant's ledger hash a migration verifies with. Same shape as reads_wire.go and
// endpoints_wire.go: a named method with an explicit request and response per read, implemented
// on *Cell with the closure body unchanged, still under Cell.Read, and the codec written once.
// The admin server calls a.adminReads(), the one line the process split changes.
//
// Codec rules are engine/eventcodec.go's, as in the sibling files. Query kind numbers are not
// assigned here; internal/boundary's registry is where CLO-133 gives them out.

// AdminReads is the read interface of gateway/admin.go.
type AdminReads interface {
	ListTenants(ListTenantsReq) (ListTenantsResp, error)
	OpenMarkets(OpenMarketsReq) (OpenMarketsResp, error)
	MarketStatus(MarketStatusReq) (MarketStatusResp, error)
	SnapshotTenant(SnapshotTenantReq) (SnapshotTenantResp, error)
	TenantHash(TenantHashReq) (TenantHashResp, error)
}

var _ AdminReads = (*Cell)(nil)

func (a *AdminServer) adminReads() AdminReads { return a.cell }

// ListTenantsReq enumerates what the cell holds, every tenant with its caps.
type ListTenantsReq struct{}

// TenantLimits is one tenant and its admission caps.
type TenantLimits struct {
	ID     engine.TenantID
	Limits engine.Limits
}

type ListTenantsResp struct {
	Tenants []TenantLimits
}

// OpenMarketsReq lists the tenant's markets that are open right now: what an operator halt
// closes.
type OpenMarketsReq struct {
	Tenant engine.TenantID
}

// MarketRef is a market by id and symbol, enough to submit against it and to name it back.
type MarketRef struct {
	ID     engine.MarketID
	Symbol string
}

type OpenMarketsResp struct {
	Markets []MarketRef
}

// MarketStatusReq is one market by symbol, inside the tenant, with its status: what a resume
// needs to decide whether the symbol is one it may reopen.
type MarketStatusReq struct {
	Tenant engine.TenantID
	Symbol string
}

type MarketStatusResp struct {
	Found  bool
	Market engine.MarketID
	Status engine.MarketStatus
}

// SnapshotTenantReq streams one tenant as a snapshot stamped with the cell's last applied seq.
type SnapshotTenantReq struct {
	Tenant engine.TenantID
}

// SnapshotTenantResp: Seen is false for a tenant the cell does not hold. Failure is the
// snapshotter's own error text when it refused, empty otherwise; the handler answers it as the
// internal fault it is, with the same words. Hash is the tenant's ledger fingerprint, taken in
// the same read as the snapshot so the two agree.
type SnapshotTenantResp struct {
	Seen     bool
	Snapshot []byte
	Hash     [32]byte
	Failure  string
}

// TenantHashReq is the tenant's ledger fingerprint on its own, the verify step of a migration.
type TenantHashReq struct {
	Tenant engine.TenantID
}

type TenantHashResp struct {
	Hash [32]byte
}

// The in-process implementation: the closure bodies admin.go used to inline, unchanged.

func (c *Cell) ListTenants(ListTenantsReq) (ListTenantsResp, error) {
	var resp ListTenantsResp
	err := c.Read(func(st *engine.State) {
		for _, id := range st.TenantIDs() {
			resp.Tenants = append(resp.Tenants, TenantLimits{ID: id, Limits: st.LimitsFor(id)})
		}
	})
	return resp, err
}

func (c *Cell) OpenMarkets(req OpenMarketsReq) (OpenMarketsResp, error) {
	var resp OpenMarketsResp
	err := c.Read(func(st *engine.State) {
		for _, m := range st.Markets(req.Tenant) {
			if m.Status == engine.MarketStatusOpen {
				resp.Markets = append(resp.Markets, MarketRef{ID: m.ID, Symbol: m.Symbol})
			}
		}
	})
	return resp, err
}

func (c *Cell) MarketStatus(req MarketStatusReq) (MarketStatusResp, error) {
	var resp MarketStatusResp
	err := c.Read(func(st *engine.State) {
		if m, ok := st.MarketBySymbol(req.Tenant, req.Symbol); ok {
			resp.Found, resp.Market, resp.Status = true, m.ID, m.Status
		}
	})
	return resp, err
}

func (c *Cell) SnapshotTenant(req SnapshotTenantReq) (SnapshotTenantResp, error) {
	var resp SnapshotTenantResp
	err := c.Read(func(st *engine.State) {
		if st.KeyCount(req.Tenant) == 0 && len(st.Markets(req.Tenant)) == 0 {
			return
		}
		resp.Seen = true
		var buf bytes.Buffer
		if serr := st.SnapshotTenant(&buf, req.Tenant, c.applied); serr != nil {
			resp.Failure = serr.Error()
		}
		resp.Snapshot = buf.Bytes()
		resp.Hash = st.Ledger().TenantHash(req.Tenant)
	})
	return resp, err
}

func (c *Cell) TenantHash(req TenantHashReq) (TenantHashResp, error) {
	var resp TenantHashResp
	err := c.Read(func(st *engine.State) {
		resp.Hash = st.Ledger().TenantHash(req.Tenant)
	})
	return resp, err
}

// The codec. Same conventions as reads_wire.go (encodeTo/decodeFrom live there).

func EncodeListTenantsReq(dst []byte, r ListTenantsReq) []byte {
	return encodeTo(dst, r, encodeListTenantsReq)
}

func DecodeListTenantsReq(src []byte) (ListTenantsReq, error) {
	return decodeFrom(src, "ListTenantsReq", decodeListTenantsReq)
}

func EncodeListTenantsResp(dst []byte, r ListTenantsResp) []byte {
	return encodeTo(dst, r, encodeListTenantsResp)
}

func DecodeListTenantsResp(src []byte) (ListTenantsResp, error) {
	return decodeFrom(src, "ListTenantsResp", decodeListTenantsResp)
}

func EncodeOpenMarketsReq(dst []byte, r OpenMarketsReq) []byte {
	return encodeTo(dst, r, encodeOpenMarketsReq)
}

func DecodeOpenMarketsReq(src []byte) (OpenMarketsReq, error) {
	return decodeFrom(src, "OpenMarketsReq", decodeOpenMarketsReq)
}

func EncodeOpenMarketsResp(dst []byte, r OpenMarketsResp) []byte {
	return encodeTo(dst, r, encodeOpenMarketsResp)
}

func DecodeOpenMarketsResp(src []byte) (OpenMarketsResp, error) {
	return decodeFrom(src, "OpenMarketsResp", decodeOpenMarketsResp)
}

func EncodeMarketStatusReq(dst []byte, r MarketStatusReq) []byte {
	return encodeTo(dst, r, encodeMarketStatusReq)
}

func DecodeMarketStatusReq(src []byte) (MarketStatusReq, error) {
	return decodeFrom(src, "MarketStatusReq", decodeMarketStatusReq)
}

func EncodeMarketStatusResp(dst []byte, r MarketStatusResp) []byte {
	return encodeTo(dst, r, encodeMarketStatusResp)
}

func DecodeMarketStatusResp(src []byte) (MarketStatusResp, error) {
	return decodeFrom(src, "MarketStatusResp", decodeMarketStatusResp)
}

func EncodeSnapshotTenantReq(dst []byte, r SnapshotTenantReq) []byte {
	return encodeTo(dst, r, encodeSnapshotTenantReq)
}

func DecodeSnapshotTenantReq(src []byte) (SnapshotTenantReq, error) {
	return decodeFrom(src, "SnapshotTenantReq", decodeSnapshotTenantReq)
}

func EncodeSnapshotTenantResp(dst []byte, r SnapshotTenantResp) []byte {
	return encodeTo(dst, r, encodeSnapshotTenantResp)
}

func DecodeSnapshotTenantResp(src []byte) (SnapshotTenantResp, error) {
	return decodeFrom(src, "SnapshotTenantResp", decodeSnapshotTenantResp)
}

func EncodeTenantHashReq(dst []byte, r TenantHashReq) []byte {
	return encodeTo(dst, r, encodeTenantHashReq)
}

func DecodeTenantHashReq(src []byte) (TenantHashReq, error) {
	return decodeFrom(src, "TenantHashReq", decodeTenantHashReq)
}

func EncodeTenantHashResp(dst []byte, r TenantHashResp) []byte {
	return encodeTo(dst, r, encodeTenantHashResp)
}

func DecodeTenantHashResp(src []byte) (TenantHashResp, error) {
	return decodeFrom(src, "TenantHashResp", decodeTenantHashResp)
}

// A request with no fields still crosses as one byte, so that an empty frame is never a valid
// record and a truncated one is never mistaken for it.
func encodeListTenantsReq(e *wire.Encoder, _ ListTenantsReq) { e.Uint(0) }

func decodeListTenantsReq(d *wire.Decoder) ListTenantsReq {
	d.Uint()
	return ListTenantsReq{}
}

func encodeListTenantsResp(e *wire.Encoder, r ListTenantsResp) {
	e.Uint(uint64(len(r.Tenants)))
	for _, t := range r.Tenants {
		e.Str(string(t.ID))
		e.Int(int64(t.Limits.MaxMarkets))
		e.Int(int64(t.Limits.MaxAccounts))
		e.Int(int64(t.Limits.MaxOpenOrders))
		e.Int(int64(t.Limits.MaxOpenOrdersPerMarket))
	}
}

func decodeListTenantsResp(d *wire.Decoder) ListTenantsResp {
	var r ListTenantsResp
	n := d.Count()
	if d.Err != nil || n == 0 {
		return r
	}
	r.Tenants = make([]TenantLimits, 0, wire.PreallocClamp(n))
	for i := uint64(0); i < n && d.Err == nil; i++ {
		var t TenantLimits
		t.ID = engine.TenantID(d.Str())
		t.Limits.MaxMarkets = int(d.Int())
		t.Limits.MaxAccounts = int(d.Int())
		t.Limits.MaxOpenOrders = int(d.Int())
		t.Limits.MaxOpenOrdersPerMarket = int(d.Int())
		r.Tenants = append(r.Tenants, t)
	}
	return r
}

func encodeOpenMarketsReq(e *wire.Encoder, r OpenMarketsReq) {
	e.Str(string(r.Tenant))
}

func decodeOpenMarketsReq(d *wire.Decoder) OpenMarketsReq {
	return OpenMarketsReq{Tenant: engine.TenantID(d.Str())}
}

func encodeOpenMarketsResp(e *wire.Encoder, r OpenMarketsResp) {
	e.Uint(uint64(len(r.Markets)))
	for _, m := range r.Markets {
		e.Str(string(m.ID))
		e.Str(m.Symbol)
	}
}

func decodeOpenMarketsResp(d *wire.Decoder) OpenMarketsResp {
	var r OpenMarketsResp
	n := d.Count()
	if d.Err != nil || n == 0 {
		return r
	}
	r.Markets = make([]MarketRef, 0, wire.PreallocClamp(n))
	for i := uint64(0); i < n && d.Err == nil; i++ {
		var m MarketRef
		m.ID = engine.MarketID(d.Str())
		m.Symbol = d.Str()
		r.Markets = append(r.Markets, m)
	}
	return r
}

func encodeMarketStatusReq(e *wire.Encoder, r MarketStatusReq) {
	e.Str(string(r.Tenant))
	e.Str(r.Symbol)
}

func decodeMarketStatusReq(d *wire.Decoder) MarketStatusReq {
	var r MarketStatusReq
	r.Tenant = engine.TenantID(d.Str())
	r.Symbol = d.Str()
	return r
}

func encodeMarketStatusResp(e *wire.Encoder, r MarketStatusResp) {
	e.Bool(r.Found)
	e.Str(string(r.Market))
	e.Uint(uint64(r.Status))
}

func decodeMarketStatusResp(d *wire.Decoder) MarketStatusResp {
	var r MarketStatusResp
	r.Found = d.Bool()
	r.Market = engine.MarketID(d.Str())
	r.Status = engine.MarketStatus(d.Byte())
	return r
}

func encodeSnapshotTenantReq(e *wire.Encoder, r SnapshotTenantReq) {
	e.Str(string(r.Tenant))
}

func decodeSnapshotTenantReq(d *wire.Decoder) SnapshotTenantReq {
	return SnapshotTenantReq{Tenant: engine.TenantID(d.Str())}
}

func encodeSnapshotTenantResp(e *wire.Encoder, r SnapshotTenantResp) {
	e.Bool(r.Seen)
	putBlob(e, r.Snapshot)
	e.Str(string(r.Hash[:]))
	e.Str(r.Failure)
}

func decodeSnapshotTenantResp(d *wire.Decoder) SnapshotTenantResp {
	var r SnapshotTenantResp
	r.Seen = d.Bool()
	r.Snapshot = takeBlob(d)
	r.Hash = takeHash(d)
	r.Failure = d.Str()
	return r
}

func encodeTenantHashReq(e *wire.Encoder, r TenantHashReq) {
	e.Str(string(r.Tenant))
}

func decodeTenantHashReq(d *wire.Decoder) TenantHashReq {
	return TenantHashReq{Tenant: engine.TenantID(d.Str())}
}

func encodeTenantHashResp(e *wire.Encoder, r TenantHashResp) {
	e.Str(string(r.Hash[:]))
}

func decodeTenantHashResp(d *wire.Decoder) TenantHashResp {
	return TenantHashResp{Hash: takeHash(d)}
}

// putBlob writes opaque bytes, length first, as they are: a snapshot crosses in exactly the
// encoding the snapshotter produced. Nil and empty both cross as a zero length and come back
// nil, so a caller compares lengths, never nil-ness.
func putBlob(e *wire.Encoder, b []byte) {
	e.Uint(uint64(len(b)))
	e.B = append(e.B, b...)
}

func takeBlob(d *wire.Decoder) []byte {
	n := d.Uint()
	if d.Err != nil || n == 0 {
		return nil
	}
	if n > uint64(len(d.B)) {
		d.Err = wire.ErrShort
		return nil
	}
	return d.Raw(int(n))
}

// takeHash reads a 32 byte fingerprint and refuses any other length: a padded or truncated
// hash would make two different ledgers compare equal, which is the one thing a hash is for.
func takeHash(d *wire.Decoder) [32]byte {
	var h [32]byte
	s := d.Str()
	if d.Err != nil {
		return h
	}
	if len(s) != len(h) {
		d.Err = fmt.Errorf("hash is %d bytes, not %d", len(s), len(h))
		return h
	}
	copy(h[:], s)
	return h
}
