package gateway

import (
	"net/http"

	"github.com/go-chi/chi/v5"

	"github.com/clobberhq/clobber/engine"
	"github.com/clobberhq/clobber/errors"
)

// GET /v1/accounts/{id}/positions: open positions per market, qty negative when short,
// avg_price at the entry basis, unrealized_pnl marked against the last trade. The contract
// publishes that sentence and no schema; the shape here follows the balances endpoint's
// (account plus an array), per the designed-shapes precedent.
type positionBody struct {
	Market string `json:"market"`
	// Qty is negative when short, in the market's own quantity units.
	Qty string `json:"qty"`
	// AvgPrice carries two decimals beyond the settlement currency's scale, the same
	// convention avg_fill_price uses, because an average of on-grid prices is usually off the
	// grid. Zero when the position predates basis tracking (see DECISIONS).
	AvgPrice string `json:"avg_price"`
	// UnrealizedPnl is omitted until the market has traded: there is no honest mark before the
	// first execution.
	UnrealizedPnl string `json:"unrealized_pnl,omitempty"`
	Currency      string `json:"currency"`
}

func (e *endpoints) positions(w http.ResponseWriter, r *http.Request) {
	tenant := tenantOf(r)
	account := engine.AccountID(chi.URLParam(r, "id"))

	got, err := e.accountReads().Positions(PositionsReq{Tenant: tenant, Account: account})
	if err != nil {
		WriteError(w, r, err)
		return
	}
	if !got.Found {
		WriteError(w, r, errors.New(errors.CodeNotFound,
			"no such account: %s", account).WithParam("account"))
		return
	}

	scales := make(map[engine.CurrencyCode]uint8, len(got.Scales))
	for _, s := range got.Scales {
		scales[s.Currency] = s.Scale
	}
	rows := make([]positionBody, 0, len(got.Views))
	for _, v := range got.Views {
		scale := scales[v.Currency]
		mag := v.Qty
		if mag < 0 {
			mag = -mag
		}
		row := positionBody{
			Market:   v.Symbol,
			Qty:      FormatQty(engine.Qty(v.Qty), v.QtyScale),
			Currency: string(v.Currency),
		}
		// avg_price = basis over quantity, at two extra decimals; the basis is stored as the
		// entry notional so this is one division.
		mult := int64(1)
		for i := 0; i < int(v.QtyScale)+avgFillExtraDecimals; i++ {
			mult *= 10
		}
		if avg, aerr := engine.MulDivRound(v.Basis, engine.Amount(mult), uint64(mag)); aerr == nil {
			row.AvgPrice = FormatScaled(int64(avg), scale+avgFillExtraDecimals)
		}
		if v.LastTrade != 0 {
			if mark, merr := engine.Notional(v.LastTrade, engine.Qty(mag), v.QtyScale); merr == nil {
				pnl := mark - v.Basis
				if v.Qty < 0 {
					pnl = v.Basis - mark
				}
				row.UnrealizedPnl = FormatAmount(pnl, scale)
			}
		}
		rows = append(rows, row)
	}
	WriteJSON(w, http.StatusOK, struct {
		Account   string         `json:"account"`
		Positions []positionBody `json:"positions"`
	}{string(account), rows})
}

// GET /v1/accounts: the account listing the dashboard's search screen needed and the contract
// did not have (found 2026-08-06, designed and published 2026-08-16). Sorted by id, cursor
// paginated; `reference` filters to the exact account carrying that reference, which is the
// lookup a customer's own user id wants.
func (e *endpoints) listAccounts(w http.ResponseWriter, r *http.Request) {
	limit, err := parseLimit(r)
	if err != nil {
		WriteError(w, r, err)
		return
	}
	cursorKey, err := parseCursor(r)
	if err != nil {
		WriteError(w, r, err)
		return
	}
	reference := r.URL.Query().Get("reference")

	listed, err := e.accountReads().ListAccounts(ListAccountsReq{Tenant: tenantOf(r), Reference: reference})
	if err != nil {
		WriteError(w, r, err)
		return
	}

	page, next := paginate(listed.Accounts, func(a engine.Account) string { return string(a.ID) }, cursorKey, limit)
	type accountBody struct {
		ID        string `json:"id"`
		Reference string `json:"reference"`
		CreatedAt string `json:"created_at"`
	}
	out := listEnvelope[accountBody]{Data: []accountBody{}, NextCursor: next}
	for _, a := range page {
		out.Data = append(out.Data, accountBody{string(a.ID), a.Reference, rfc3339(a.CreatedAt)})
	}
	WriteJSON(w, http.StatusOK, out)
}
