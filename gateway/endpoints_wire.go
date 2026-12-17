package gateway

import (
	"fmt"

	"github.com/clobberhq/clobber/engine"
	"github.com/clobberhq/clobber/internal/wire"
)

// The typed reads of gateway/endpoints.go: the idempotency pre-check, the two shared lookups
// (a currency's scale, a market by symbol or id), one account's cash balance, its balance
// listing, and the currency listing. Same shape as reads_wire.go, and for the same reason: a
// closure over *engine.State does not cross a process, so each read is a named method with an
// explicit request and response and the codec that carries both. The implementation is on
// *Cell, the closure bodies unchanged, still under Cell.Read; the handlers format after, from
// plain values, exactly what they used to format inside the closure.
//
// Codec rules are engine/eventcodec.go's, as in reads_wire.go: fields appended and never
// reordered, enums as varints, collections count prefixed, trailing bytes refused. Query kind
// numbers are not assigned here; internal/boundary's registry is where CLO-133 gives them out.

// EndpointReads is the read interface of gateway/endpoints.go.
type EndpointReads interface {
	IdemLookup(IdemLookupReq) (IdemLookupResp, error)
	CurrencyScale(CurrencyScaleReq) (CurrencyScaleResp, error)
	LookupMarket(LookupMarketReq) (LookupMarketResp, error)
	CashBalance(CashBalanceReq) (CashBalanceResp, error)
	Balances(BalancesReq) (BalancesResp, error)
	ListCurrencies(ListCurrenciesReq) (ListCurrenciesResp, error)
}

var _ EndpointReads = (*Cell)(nil)

// endpointReads is what the handlers in endpoints.go call: the in-process Cell today, the
// socket-backed implementation once the process split wires it, and nothing else changes.
func (e *endpoints) endpointReads() EndpointReads { return e.cell }

// IdemLookupReq is the idempotency pre-check: does the engine hold a record for this key.
type IdemLookupReq struct {
	Tenant engine.TenantID
	Key    string
}

// IdemLookupResp carries the engine's own IdemLookup: found or not, the request hash the key was
// first used with, the stored events when the engine still holds them, and Cold when it does
// not (the projection has them).
type IdemLookupResp struct {
	Look engine.IdemLookup
}

// CurrencyScaleReq resolves a tenant's configured scale for a currency code, strictly: no
// legacy fallback, Found false for a code nobody configured.
type CurrencyScaleReq struct {
	Tenant engine.TenantID
	Code   engine.CurrencyCode
}

type CurrencyScaleResp struct {
	Scale uint8
	Found bool
}

// LookupMarketReq resolves a symbol or a market id inside the tenant, the contract's "symbol or
// market id" rule.
type LookupMarketReq struct {
	Tenant engine.TenantID
	Ref    string
}

type LookupMarketResp struct {
	Found bool
	Info  marketInfo
}

// CashBalanceReq is one account's balance in one currency, the credit ceiling's input.
type CashBalanceReq struct {
	Tenant   engine.TenantID
	Account  engine.AccountID
	Currency engine.CurrencyCode
}

type CashBalanceResp struct {
	Total engine.Amount
	Held  engine.Amount
}

// BalancesReq lists one account's currency balances, in the ledger's key order.
type BalancesReq struct {
	Tenant  engine.TenantID
	Account engine.AccountID
}

// BalanceRow is one currency's balance with the scale it renders at.
type BalanceRow struct {
	Currency engine.CurrencyCode
	Total    engine.Amount
	Held     engine.Amount
	Scale    uint8
}

// BalancesResp: Found is false when the account does not exist, and Rows is then empty.
type BalancesResp struct {
	Found bool
	Rows  []BalanceRow
}

// ListCurrenciesReq lists a tenant's configured currencies, sorted by code.
type ListCurrenciesReq struct {
	Tenant engine.TenantID
}

type ListCurrenciesResp struct {
	Currencies []engine.Currency
}

// The in-process implementation: the closure bodies endpoints.go used to inline, unchanged.

func (c *Cell) IdemLookup(req IdemLookupReq) (IdemLookupResp, error) {
	var resp IdemLookupResp
	err := c.Read(func(st *engine.State) {
		resp.Look = st.IdemLookup(req.Tenant, req.Key)
	})
	return resp, err
}

func (c *Cell) CurrencyScale(req CurrencyScaleReq) (CurrencyScaleResp, error) {
	var resp CurrencyScaleResp
	err := c.Read(func(st *engine.State) {
		resp.Scale, resp.Found = st.CurrencyScale(req.Tenant, req.Code)
	})
	return resp, err
}

func (c *Cell) LookupMarket(req LookupMarketReq) (LookupMarketResp, error) {
	var resp LookupMarketResp
	err := c.Read(func(st *engine.State) {
		m, ok := st.MarketBySymbol(req.Tenant, req.Ref)
		if !ok {
			m, ok = st.Market(req.Tenant, engine.MarketID(req.Ref))
		}
		if ok {
			resp.Info, resp.Found = infoOf(st, req.Tenant, m), true
		}
	})
	return resp, err
}

func (c *Cell) CashBalance(req CashBalanceReq) (CashBalanceResp, error) {
	var resp CashBalanceResp
	err := c.Read(func(st *engine.State) {
		b := st.Ledger().Balance(req.Tenant, req.Account, engine.Cash(req.Currency))
		resp.Total, resp.Held = b.Total, b.Held
	})
	return resp, err
}

func (c *Cell) Balances(req BalancesReq) (BalancesResp, error) {
	var resp BalancesResp
	err := c.Read(func(st *engine.State) {
		if _, ok := st.Account(req.Tenant, req.Account); !ok {
			return
		}
		resp.Found = true
		// Keys() is sorted, so the listing is stable across requests and restarts.
		for _, k := range st.Ledger().Keys() {
			if k.Tenant != req.Tenant || k.Account != req.Account || !k.Asset.IsCurrency() {
				continue
			}
			b := st.Ledger().Balance(req.Tenant, req.Account, k.Asset)
			resp.Rows = append(resp.Rows, BalanceRow{
				Currency: k.Asset.Currency,
				Total:    b.Total,
				Held:     b.Held,
				Scale:    scaleIn(st, req.Tenant, k.Asset.Currency),
			})
		}
	})
	return resp, err
}

func (c *Cell) ListCurrencies(req ListCurrenciesReq) (ListCurrenciesResp, error) {
	var resp ListCurrenciesResp
	err := c.Read(func(st *engine.State) {
		// Currencies() is sorted by code, so the listing is stable across requests and
		// restarts. Copied, because nothing a read closure is given may outlive it.
		if cs := st.Currencies(req.Tenant); len(cs) > 0 {
			resp.Currencies = append([]engine.Currency(nil), cs...)
		}
	})
	return resp, err
}

// The codec. Same conventions as reads_wire.go (encodeTo/decodeFrom live there). The one
// response that carries events, IdemLookupResp, encodes them with engine.EncodeEvents and so
// can refuse an event kind it does not know, which is why that encoder alone returns an error,
// the shape engine.EncodeEvent itself has.

func EncodeIdemLookupReq(dst []byte, r IdemLookupReq) []byte {
	return encodeTo(dst, r, encodeIdemLookupReq)
}

func DecodeIdemLookupReq(src []byte) (IdemLookupReq, error) {
	return decodeFrom(src, "IdemLookupReq", decodeIdemLookupReq)
}

func EncodeIdemLookupResp(dst []byte, r IdemLookupResp) ([]byte, error) {
	blob, err := engine.EncodeEvents(r.Look.Events)
	if err != nil {
		return nil, err
	}
	e := wire.Encoder{B: dst}
	e.Bool(r.Look.Found)
	e.Str(string(r.Look.RequestHash[:]))
	e.Bool(r.Look.Cold)
	e.Uint(uint64(len(r.Look.Events)))
	e.Uint(uint64(len(blob)))
	e.B = append(e.B, blob...)
	return e.B, nil
}

func DecodeIdemLookupResp(src []byte) (IdemLookupResp, error) {
	return decodeFrom(src, "IdemLookupResp", decodeIdemLookupResp)
}

func EncodeCurrencyScaleReq(dst []byte, r CurrencyScaleReq) []byte {
	return encodeTo(dst, r, encodeCurrencyScaleReq)
}

func DecodeCurrencyScaleReq(src []byte) (CurrencyScaleReq, error) {
	return decodeFrom(src, "CurrencyScaleReq", decodeCurrencyScaleReq)
}

func EncodeCurrencyScaleResp(dst []byte, r CurrencyScaleResp) []byte {
	return encodeTo(dst, r, encodeCurrencyScaleResp)
}

func DecodeCurrencyScaleResp(src []byte) (CurrencyScaleResp, error) {
	return decodeFrom(src, "CurrencyScaleResp", decodeCurrencyScaleResp)
}

func EncodeLookupMarketReq(dst []byte, r LookupMarketReq) []byte {
	return encodeTo(dst, r, encodeLookupMarketReq)
}

func DecodeLookupMarketReq(src []byte) (LookupMarketReq, error) {
	return decodeFrom(src, "LookupMarketReq", decodeLookupMarketReq)
}

func EncodeLookupMarketResp(dst []byte, r LookupMarketResp) []byte {
	return encodeTo(dst, r, encodeLookupMarketResp)
}

func DecodeLookupMarketResp(src []byte) (LookupMarketResp, error) {
	return decodeFrom(src, "LookupMarketResp", decodeLookupMarketResp)
}

func EncodeCashBalanceReq(dst []byte, r CashBalanceReq) []byte {
	return encodeTo(dst, r, encodeCashBalanceReq)
}

func DecodeCashBalanceReq(src []byte) (CashBalanceReq, error) {
	return decodeFrom(src, "CashBalanceReq", decodeCashBalanceReq)
}

func EncodeCashBalanceResp(dst []byte, r CashBalanceResp) []byte {
	return encodeTo(dst, r, encodeCashBalanceResp)
}

func DecodeCashBalanceResp(src []byte) (CashBalanceResp, error) {
	return decodeFrom(src, "CashBalanceResp", decodeCashBalanceResp)
}

func EncodeBalancesReq(dst []byte, r BalancesReq) []byte {
	return encodeTo(dst, r, encodeBalancesReq)
}

func DecodeBalancesReq(src []byte) (BalancesReq, error) {
	return decodeFrom(src, "BalancesReq", decodeBalancesReq)
}

func EncodeBalancesResp(dst []byte, r BalancesResp) []byte {
	return encodeTo(dst, r, encodeBalancesResp)
}

func DecodeBalancesResp(src []byte) (BalancesResp, error) {
	return decodeFrom(src, "BalancesResp", decodeBalancesResp)
}

func EncodeListCurrenciesReq(dst []byte, r ListCurrenciesReq) []byte {
	return encodeTo(dst, r, encodeListCurrenciesReq)
}

func DecodeListCurrenciesReq(src []byte) (ListCurrenciesReq, error) {
	return decodeFrom(src, "ListCurrenciesReq", decodeListCurrenciesReq)
}

func EncodeListCurrenciesResp(dst []byte, r ListCurrenciesResp) []byte {
	return encodeTo(dst, r, encodeListCurrenciesResp)
}

func DecodeListCurrenciesResp(src []byte) (ListCurrenciesResp, error) {
	return decodeFrom(src, "ListCurrenciesResp", decodeListCurrenciesResp)
}

func encodeIdemLookupReq(e *wire.Encoder, r IdemLookupReq) {
	e.Str(string(r.Tenant))
	e.Str(r.Key)
}

func decodeIdemLookupReq(d *wire.Decoder) IdemLookupReq {
	var r IdemLookupReq
	r.Tenant = engine.TenantID(d.Str())
	r.Key = d.Str()
	return r
}

func decodeIdemLookupResp(d *wire.Decoder) IdemLookupResp {
	var r IdemLookupResp
	r.Look.Found = d.Bool()
	hash := d.Str()
	if d.Err == nil && len(hash) != len(r.Look.RequestHash) {
		d.Err = fmt.Errorf("request hash is %d bytes, not %d", len(hash), len(r.Look.RequestHash))
		return r
	}
	copy(r.Look.RequestHash[:], hash)
	r.Look.Cold = d.Bool()
	n := d.Count()
	blobLen := d.Uint()
	if d.Err != nil {
		return r
	}
	if blobLen > uint64(len(d.B)) {
		d.Err = wire.ErrShort
		return r
	}
	blob := d.Raw(int(blobLen))
	if n == 0 {
		// Nil, as the engine hands it back: a cold record, or a command that produced none.
		return r
	}
	events, err := engine.DecodeEvents(blob, int(n))
	if err != nil {
		d.Err = err
		return r
	}
	r.Look.Events = events
	return r
}

func encodeCurrencyScaleReq(e *wire.Encoder, r CurrencyScaleReq) {
	e.Str(string(r.Tenant))
	e.Str(string(r.Code))
}

func decodeCurrencyScaleReq(d *wire.Decoder) CurrencyScaleReq {
	var r CurrencyScaleReq
	r.Tenant = engine.TenantID(d.Str())
	r.Code = engine.CurrencyCode(d.Str())
	return r
}

func encodeCurrencyScaleResp(e *wire.Encoder, r CurrencyScaleResp) {
	e.Uint(uint64(r.Scale))
	e.Bool(r.Found)
}

func decodeCurrencyScaleResp(d *wire.Decoder) CurrencyScaleResp {
	var r CurrencyScaleResp
	r.Scale = d.Byte()
	r.Found = d.Bool()
	return r
}

func encodeLookupMarketReq(e *wire.Encoder, r LookupMarketReq) {
	e.Str(string(r.Tenant))
	e.Str(r.Ref)
}

func decodeLookupMarketReq(d *wire.Decoder) LookupMarketReq {
	var r LookupMarketReq
	r.Tenant = engine.TenantID(d.Str())
	r.Ref = d.Str()
	return r
}

func encodeLookupMarketResp(e *wire.Encoder, r LookupMarketResp) {
	e.Bool(r.Found)
	encodeMarketInfo(e, r.Info)
}

func decodeLookupMarketResp(d *wire.Decoder) LookupMarketResp {
	var r LookupMarketResp
	r.Found = d.Bool()
	r.Info = decodeMarketInfo(d)
	return r
}

func encodeCashBalanceReq(e *wire.Encoder, r CashBalanceReq) {
	e.Str(string(r.Tenant))
	e.Str(string(r.Account))
	e.Str(string(r.Currency))
}

func decodeCashBalanceReq(d *wire.Decoder) CashBalanceReq {
	var r CashBalanceReq
	r.Tenant = engine.TenantID(d.Str())
	r.Account = engine.AccountID(d.Str())
	r.Currency = engine.CurrencyCode(d.Str())
	return r
}

func encodeCashBalanceResp(e *wire.Encoder, r CashBalanceResp) {
	e.Int(int64(r.Total))
	e.Int(int64(r.Held))
}

func decodeCashBalanceResp(d *wire.Decoder) CashBalanceResp {
	var r CashBalanceResp
	r.Total = engine.Amount(d.Int())
	r.Held = engine.Amount(d.Int())
	return r
}

func encodeBalancesReq(e *wire.Encoder, r BalancesReq) {
	e.Str(string(r.Tenant))
	e.Str(string(r.Account))
}

func decodeBalancesReq(d *wire.Decoder) BalancesReq {
	var r BalancesReq
	r.Tenant = engine.TenantID(d.Str())
	r.Account = engine.AccountID(d.Str())
	return r
}

func encodeBalancesResp(e *wire.Encoder, r BalancesResp) {
	e.Bool(r.Found)
	e.Uint(uint64(len(r.Rows)))
	for _, b := range r.Rows {
		e.Str(string(b.Currency))
		e.Int(int64(b.Total))
		e.Int(int64(b.Held))
		e.Uint(uint64(b.Scale))
	}
}

func decodeBalancesResp(d *wire.Decoder) BalancesResp {
	var r BalancesResp
	r.Found = d.Bool()
	n := d.Count()
	if d.Err != nil || n == 0 {
		return r
	}
	r.Rows = make([]BalanceRow, 0, wire.PreallocClamp(n))
	for i := uint64(0); i < n && d.Err == nil; i++ {
		var b BalanceRow
		b.Currency = engine.CurrencyCode(d.Str())
		b.Total = engine.Amount(d.Int())
		b.Held = engine.Amount(d.Int())
		b.Scale = d.Byte()
		r.Rows = append(r.Rows, b)
	}
	return r
}

func encodeListCurrenciesReq(e *wire.Encoder, r ListCurrenciesReq) {
	e.Str(string(r.Tenant))
}

func decodeListCurrenciesReq(d *wire.Decoder) ListCurrenciesReq {
	var r ListCurrenciesReq
	r.Tenant = engine.TenantID(d.Str())
	return r
}

func encodeListCurrenciesResp(e *wire.Encoder, r ListCurrenciesResp) {
	e.Uint(uint64(len(r.Currencies)))
	for _, c := range r.Currencies {
		e.Str(string(c.Code))
		e.Uint(uint64(c.Scale))
		e.Str(c.Name)
		e.Int(c.CreatedAt)
	}
}

func decodeListCurrenciesResp(d *wire.Decoder) ListCurrenciesResp {
	var r ListCurrenciesResp
	n := d.Count()
	if d.Err != nil || n == 0 {
		return r
	}
	r.Currencies = make([]engine.Currency, 0, wire.PreallocClamp(n))
	for i := uint64(0); i < n && d.Err == nil; i++ {
		var c engine.Currency
		c.Code = engine.CurrencyCode(d.Str())
		c.Scale = d.Byte()
		c.Name = d.Str()
		c.CreatedAt = d.Int()
		r.Currencies = append(r.Currencies, c)
	}
	return r
}
