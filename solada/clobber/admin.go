package clobber

import (
	"context"
	"net/http"
)

// The two setup calls a corridor needs before it can trade: configure the
// currencies and create the market. soladad itself never calls them (the demo
// bootstrap owns setup), but a client that cannot express them would push the
// end to end test into curl, and the daemon's own tests are the first customer.

// CreateCurrency configures a currency in the environment. Scale is immutable
// once created. Requires an admin key.
func (c *Client) CreateCurrency(ctx context.Context, code string, scale int, idemKey string) (Currency, error) {
	body := struct {
		Code  string `json:"code"`
		Scale int    `json:"scale"`
	}{code, scale}
	var out Currency
	err := c.do(ctx, request{
		method: http.MethodPost, path: "/v1/currencies", body: body, idemKey: idemKey,
	}, &out)
	return out, err
}

// CreateMarketRequest is the market definition, in the contract's decimal
// strings: a corridor's grids are configuration, not arithmetic, so they stay
// strings end to end.
type CreateMarketRequest struct {
	Symbol             string `json:"symbol"`
	Kind               string `json:"kind"`
	TickSize           string `json:"tick_size"`
	LotSize            string `json:"lot_size,omitempty"`
	SettlementCurrency string `json:"settlement_currency"`
	BaseCurrency       string `json:"base_currency,omitempty"`
	MinPrice           string `json:"min_price,omitempty"`
	MaxPrice           string `json:"max_price,omitempty"`
	MakerFeeBps        int32  `json:"maker_fee_bps,omitempty"`
	TakerFeeBps        int32  `json:"taker_fee_bps,omitempty"`
}

// CreateMarket creates a market. Requires an admin key.
func (c *Client) CreateMarket(ctx context.Context, req CreateMarketRequest, idemKey string) (Market, error) {
	var out Market
	err := c.do(ctx, request{
		method: http.MethodPost, path: "/v1/markets", body: req, idemKey: idemKey,
	}, &out)
	return out, err
}
