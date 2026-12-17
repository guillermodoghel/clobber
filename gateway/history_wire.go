package gateway

import (
	"github.com/clobberhq/clobber/engine"
	"github.com/clobberhq/clobber/internal/wire"
)

// The typed read of gateway/history_endpoints.go that no sibling had yet: does an account
// exist. The other three reads in history_endpoints.go and tape_admin.go were reads that
// already have a method (MarketScales in reads_wire.go, MarketStatus in admin_wire.go), and the
// rule DECISIONS fixed for this campaign is same read, same method, so they call those. Same
// shape as reads_wire.go otherwise: implemented on *Cell, the closure body unchanged under
// Cell.Read, the handler going through e.historyReads(), the one line the process split
// changes. Query kind numbers are not assigned here.

// HistoryReads is the read interface of gateway/history_endpoints.go.
type HistoryReads interface {
	AccountExists(AccountExistsReq) (AccountExistsResp, error)
}

var _ HistoryReads = (*Cell)(nil)

func (e *endpoints) historyReads() HistoryReads { return e.cell }

// AccountExistsReq asks whether the account exists inside the tenant: a foreign account must be
// indistinguishable from a nonexistent one, so this is the whole question.
type AccountExistsReq struct {
	Tenant  engine.TenantID
	Account engine.AccountID
}

type AccountExistsResp struct {
	Found bool
}

func (c *Cell) AccountExists(req AccountExistsReq) (AccountExistsResp, error) {
	var resp AccountExistsResp
	err := c.Read(func(st *engine.State) {
		_, resp.Found = st.Account(req.Tenant, req.Account)
	})
	return resp, err
}

// The codec. Same conventions as reads_wire.go (encodeTo/decodeFrom live there).

func EncodeAccountExistsReq(dst []byte, r AccountExistsReq) []byte {
	return encodeTo(dst, r, encodeAccountExistsReq)
}

func DecodeAccountExistsReq(src []byte) (AccountExistsReq, error) {
	return decodeFrom(src, "AccountExistsReq", decodeAccountExistsReq)
}

func EncodeAccountExistsResp(dst []byte, r AccountExistsResp) []byte {
	return encodeTo(dst, r, encodeAccountExistsResp)
}

func DecodeAccountExistsResp(src []byte) (AccountExistsResp, error) {
	return decodeFrom(src, "AccountExistsResp", decodeAccountExistsResp)
}

func encodeAccountExistsReq(e *wire.Encoder, r AccountExistsReq) {
	e.Str(string(r.Tenant))
	e.Str(string(r.Account))
}

func decodeAccountExistsReq(d *wire.Decoder) AccountExistsReq {
	var r AccountExistsReq
	r.Tenant = engine.TenantID(d.Str())
	r.Account = engine.AccountID(d.Str())
	return r
}

func encodeAccountExistsResp(e *wire.Encoder, r AccountExistsResp) {
	e.Bool(r.Found)
}

func decodeAccountExistsResp(d *wire.Decoder) AccountExistsResp {
	return AccountExistsResp{Found: d.Bool()}
}
