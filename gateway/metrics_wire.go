package gateway

import (
	"fmt"

	"github.com/clobberhq/clobber/engine"
	"github.com/clobberhq/clobber/internal/wire"
)

// The typed read of gateway/metrics.go: the five engine gauges a scrape samples, one integer
// per tenant each. They are one read shape, so they are one method with a gauge kind, one
// codec, and five kinds; each scrape callback asks for its own kind, so a scrape costs exactly
// what it cost as five closures. Same shape as reads_wire.go otherwise: implemented on *Cell,
// the closure bodies unchanged under Cell.Read, and the callbacks going through
// c.metricsReads(), the one line the process split changes.
//
// Codec rules are engine/eventcodec.go's. Gauge kinds keep their numbers forever; a kind this
// build does not know is refused before the engine is asked. Query kind numbers are not
// assigned here; internal/boundary's registry is where CLO-133 gives them out.

// MetricsReads is the read interface of gateway/metrics.go.
type MetricsReads interface {
	TenantGauge(TenantGaugeReq) (TenantGaugeResp, error)
}

var _ MetricsReads = (*Cell)(nil)

func (c *Cell) metricsReads() MetricsReads { return c }

// GaugeKind names one per-tenant engine gauge.
type GaugeKind uint8

const (
	// GaugeRestingOrders is clobber_resting_orders: orders resting on the books.
	GaugeRestingOrders GaugeKind = 1 + iota
	// GaugePriceLevels is clobber_price_levels: live price levels across the tenant's books,
	// the cost driver KNOWN-ISSUES 12 names.
	GaugePriceLevels
	// GaugeIdemRecords is clobber_idem_records: keys held in the replay window.
	GaugeIdemRecords
	// GaugeIdemBytes is clobber_idem_bytes: encoded events held in the arena's live chunks.
	GaugeIdemBytes
	// GaugeRetiredOrders is clobber_retired_orders: finished orders in the eviction window.
	GaugeRetiredOrders
	// GaugeMarkets is clobber_markets: markets the tenant holds, in any status, which is what
	// the MaxMarkets cap counts.
	GaugeMarkets
	// GaugeAccounts is clobber_accounts: end user accounts the tenant holds, the MaxAccounts
	// cap's reading.
	//
	// Appended rather than inserted: these values cross the boundary, and renumbering an
	// existing one would make a gateway and an engine from different builds disagree about
	// which gauge is being asked for. A kind the other half does not know answers with an
	// error, which tenantGauge turns into no samples, so the only cost of a mixed pair during a
	// deploy is a missing series for that window.
	GaugeAccounts
)

// TenantGaugeReq asks for one gauge, every tenant.
type TenantGaugeReq struct {
	Gauge GaugeKind
}

// TenantSample is one tenant's reading. Integer on the wire, because every one of these is a
// count; the scrape renders it as the float the exposition format wants.
type TenantSample struct {
	Tenant engine.TenantID
	Value  int64
}

type TenantGaugeResp struct {
	Samples []TenantSample
}

// TenantGauge is the in-process implementation: one closure body per kind.
func (c *Cell) TenantGauge(req TenantGaugeReq) (TenantGaugeResp, error) {
	var resp TenantGaugeResp
	switch req.Gauge {
	case GaugeRestingOrders, GaugePriceLevels, GaugeIdemRecords, GaugeIdemBytes, GaugeRetiredOrders,
		GaugeMarkets, GaugeAccounts:
	default:
		return resp, fmt.Errorf("gateway: unknown gauge kind %d", req.Gauge)
	}
	err := c.Read(func(st *engine.State) {
		for _, t := range st.Tenants() {
			var v int
			switch req.Gauge {
			case GaugeRestingOrders:
				v = st.OpenOrders(t)
			case GaugePriceLevels:
				for _, m := range st.Markets(t) {
					v += m.Book().Levels()
				}
			case GaugeIdemRecords:
				v, _ = st.IdemStats(t)
			case GaugeIdemBytes:
				_, v = st.IdemStats(t)
			case GaugeRetiredOrders:
				v = st.RetiredOrders(t)
			case GaugeMarkets:
				v = st.MarketCount(t)
			case GaugeAccounts:
				v = st.AccountCount(t)
			}
			resp.Samples = append(resp.Samples, TenantSample{Tenant: t, Value: int64(v)})
		}
	})
	return resp, err
}

// tenantGauge is the scrape callback the five engine gauges share: one typed read, each
// tenant's count rendered as a sample. A read that fails (the cell is closing) samples nothing,
// exactly as the discarded error did before.
func (c *Cell) tenantGauge(kind GaugeKind) []Sample {
	got, err := c.metricsReads().TenantGauge(TenantGaugeReq{Gauge: kind})
	if err != nil {
		return nil
	}
	var out []Sample
	for _, s := range got.Samples {
		out = append(out, Sample{Tenant: string(s.Tenant), Value: float64(s.Value)})
	}
	return out
}

// The codec. Same conventions as reads_wire.go (encodeTo/decodeFrom live there).

func EncodeTenantGaugeReq(dst []byte, r TenantGaugeReq) []byte {
	return encodeTo(dst, r, encodeTenantGaugeReq)
}

func DecodeTenantGaugeReq(src []byte) (TenantGaugeReq, error) {
	return decodeFrom(src, "TenantGaugeReq", decodeTenantGaugeReq)
}

func EncodeTenantGaugeResp(dst []byte, r TenantGaugeResp) []byte {
	return encodeTo(dst, r, encodeTenantGaugeResp)
}

func DecodeTenantGaugeResp(src []byte) (TenantGaugeResp, error) {
	return decodeFrom(src, "TenantGaugeResp", decodeTenantGaugeResp)
}

func encodeTenantGaugeReq(e *wire.Encoder, r TenantGaugeReq) {
	e.Uint(uint64(r.Gauge))
}

func decodeTenantGaugeReq(d *wire.Decoder) TenantGaugeReq {
	return TenantGaugeReq{Gauge: GaugeKind(d.Byte())}
}

func encodeTenantGaugeResp(e *wire.Encoder, r TenantGaugeResp) {
	e.Uint(uint64(len(r.Samples)))
	for _, s := range r.Samples {
		e.Str(string(s.Tenant))
		e.Int(s.Value)
	}
}

func decodeTenantGaugeResp(d *wire.Decoder) TenantGaugeResp {
	var r TenantGaugeResp
	n := d.Count()
	if d.Err != nil || n == 0 {
		return r
	}
	r.Samples = make([]TenantSample, 0, wire.PreallocClamp(n))
	for i := uint64(0); i < n && d.Err == nil; i++ {
		var s TenantSample
		s.Tenant = engine.TenantID(d.Str())
		s.Value = d.Int()
		r.Samples = append(r.Samples, s)
	}
	return r
}
