package gateway

import (
	"net/http"

	"github.com/go-chi/chi/v5"

	"github.com/clobberhq/clobber/engine"
	"github.com/clobberhq/clobber/errors"
)

// GET /v1/accounts/{id}/ledger: the full double entry history for an account, newest first,
// each row the balance movement one event produced, with the seq and the market that caused it.
// Served from the projection: history is the query side's job, and a cell without one answers
// the documented 501 through the catch-all. Filters: market, currency. Cursor pagination over
// the same (at, market, seq) order the fills listing uses; the two endpoints reconcile against
// each other by seq.
func (e *endpoints) accountLedger(w http.ResponseWriter, r *http.Request) {
	tenant := tenantOf(r)
	account := engine.AccountID(chi.URLParam(r, "id"))

	exists, err := e.historyReads().AccountExists(AccountExistsReq{Tenant: tenant, Account: account})
	if err != nil {
		WriteError(w, r, err)
		return
	}
	if !exists.Found {
		WriteError(w, r, errors.New(errors.CodeNotFound,
			"no such account: %s", account).WithParam("account"))
		return
	}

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
	before, err := parseFillsCursor(cursorKey)
	if err != nil {
		WriteError(w, r, err)
		return
	}
	q := LedgerQuery{Account: account, Before: before, Limit: limit + 1}
	query := r.URL.Query()
	if m := query.Get("market"); m != "" {
		info, found, err := e.lookupMarket(tenant, m)
		if err != nil {
			WriteError(w, r, err)
			return
		}
		if !found {
			WriteError(w, r, errors.New(errors.CodeNotFound,
				"no such market: %s", m).WithParam("market"))
			return
		}
		q.Market = info.ID
	}
	if c := query.Get("currency"); c != "" {
		q.Currency = c
	}

	entries, err := e.history.Ledger(r.Context(), tenant, q)
	if err != nil {
		WriteError(w, r, historyUnavailable(err))
		return
	}
	next := ""
	if len(entries) > limit {
		entries = entries[:limit]
		last := entries[len(entries)-1]
		next = encodeFillsCursor(HistFill{At: last.At, Market: last.Market, Seq: last.Seq})
	}

	// Resolve symbols and currency scales in one typed read, like every history listing.
	var markets []engine.MarketID
	var currencies []engine.CurrencyCode
	askedMarket := map[engine.MarketID]bool{}
	askedCurrency := map[string]bool{}
	for _, en := range entries {
		if en.Market != "" && !askedMarket[en.Market] {
			askedMarket[en.Market] = true
			markets = append(markets, en.Market)
		}
		if !askedCurrency[en.Currency] {
			askedCurrency[en.Currency] = true
			currencies = append(currencies, engine.CurrencyCode(en.Currency))
		}
	}
	resolved, err := e.accountReads().LedgerScales(LedgerScalesReq{Tenant: tenant, Markets: markets, Currencies: currencies})
	if err != nil {
		WriteError(w, r, err)
		return
	}
	symbols := make(map[engine.MarketID]string, len(resolved.Symbols))
	for _, ms := range resolved.Symbols {
		symbols[ms.Market] = ms.Symbol
	}
	scales := make(map[string]uint8, len(resolved.Scales))
	for _, sc := range resolved.Scales {
		scales[string(sc.Currency)] = sc.Scale
	}

	type ledgerRowBody struct {
		Seq uint64 `json:"seq"`
		// Market is absent on environment scoped rows: a credit belongs to no market.
		Market    string `json:"market,omitempty"`
		Event     string `json:"event"`
		Currency  string `json:"currency"`
		Delta     string `json:"delta"`
		HeldDelta string `json:"held_delta"`
		Total     string `json:"total"`
		Held      string `json:"held"`
		Available string `json:"available"`
		Note      string `json:"note,omitempty"`
		CreatedAt string `json:"created_at"`
	}
	out := listEnvelope[ledgerRowBody]{Data: []ledgerRowBody{}, NextCursor: next}
	for _, en := range entries {
		sc := scales[en.Currency]
		out.Data = append(out.Data, ledgerRowBody{
			Seq:       en.Seq,
			Market:    symbols[en.Market],
			Event:     en.Reason.Wire(),
			Currency:  en.Currency,
			Delta:     FormatAmount(en.TotalDelta, sc),
			HeldDelta: FormatAmount(en.HeldDelta, sc),
			Total:     FormatAmount(en.Total, sc),
			Held:      FormatAmount(en.Held, sc),
			Available: FormatAmount(en.Total-en.Held, sc),
			Note:      en.Note,
			CreatedAt: rfc3339(en.At),
		})
	}
	WriteJSON(w, http.StatusOK, out)
}
