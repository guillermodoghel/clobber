package clobber

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
)

// Account is one end user account in the environment.
type Account struct {
	ID        string `json:"id"`
	Reference string `json:"reference"`
	CreatedAt string `json:"created_at"`
}

// CreateAccount creates an account carrying your own identifier. The reference
// is unique per environment, so a repeat with the same reference answers
// already_exists; AccountByReference is how you resolve it afterwards.
// Requires an admin key.
func (c *Client) CreateAccount(ctx context.Context, reference, idemKey string) (Account, error) {
	var out Account
	body := struct {
		Reference string `json:"reference"`
	}{reference}
	err := c.do(ctx, request{
		method: http.MethodPost, path: "/v1/accounts", body: body, idemKey: idemKey,
	}, &out)
	return out, err
}

// AccountByReference resolves your own user identifier to its account. The
// second result is false when no account carries that reference.
func (c *Client) AccountByReference(ctx context.Context, reference string) (Account, bool, error) {
	var out struct {
		Data []Account `json:"data"`
	}
	err := c.do(ctx, request{
		method: http.MethodGet, path: "/v1/accounts",
		query: url.Values{"reference": {reference}},
	}, &out)
	if err != nil || len(out.Data) == 0 {
		return Account{}, false, err
	}
	return out.Data[0], true, nil
}

// Balance is one currency's position in an account, in decimal strings.
type Balance struct {
	Currency  string `json:"currency"`
	Total     string `json:"total"`
	Held      string `json:"held"`
	Available string `json:"available"`
}

// Balances lists one entry per currency the account holds.
func (c *Client) Balances(ctx context.Context, accountID string) ([]Balance, error) {
	var out struct {
		Account  string    `json:"account"`
		Balances []Balance `json:"balances"`
	}
	err := c.do(ctx, request{
		method: http.MethodGet, path: "/v1/accounts/" + url.PathEscape(accountID) + "/balances",
	}, &out)
	return out.Balances, err
}

// AvailableMinor returns the account's available balance in one currency, in
// minor units at the given scale. A currency the account does not hold is zero,
// not an error.
func (c *Client) AvailableMinor(ctx context.Context, accountID, currency string, scale uint8) (int64, error) {
	rows, err := c.Balances(ctx, accountID)
	if err != nil {
		return 0, err
	}
	for _, b := range rows {
		if b.Currency == currency {
			v, err := ParseMinor(b.Available, scale)
			if err != nil {
				return 0, fmt.Errorf("clobber: available balance %q of %s: %w", b.Available, currency, err)
			}
			return v, nil
		}
	}
	return 0, nil
}

// CreditResult is the answer to a credit, including the account's position in
// that currency once the credit applied.
type CreditResult struct {
	Account   string  `json:"account"`
	Currency  string  `json:"currency"`
	Amount    string  `json:"amount"`
	Reason    string  `json:"reason"`
	Balance   Balance `json:"balance"`
	CreatedAt string  `json:"created_at"`
}

// Credit moves value into or out of an account: a positive amountMinor credits,
// a negative one debits. The amount goes on the wire as a decimal string at the
// currency's scale, which is the only conversion this daemon performs.
// Requires an admin key.
func (c *Client) Credit(ctx context.Context, accountID, currency string, amountMinor int64, scale uint8, reason, idemKey string) (CreditResult, error) {
	var out CreditResult
	body := struct {
		Currency string `json:"currency"`
		Amount   string `json:"amount"`
		Reason   string `json:"reason,omitempty"`
	}{currency, FormatMinor(amountMinor, scale), reason}
	err := c.do(ctx, request{
		method: http.MethodPost, path: "/v1/accounts/" + url.PathEscape(accountID) + "/credits",
		body: body, idemKey: idemKey,
	}, &out)
	return out, err
}

// OrderRequest is one order in minor units. The client renders price and
// quantity as decimal strings at the scales given, so nothing above this line
// ever formats a number itself.
type OrderRequest struct {
	Market string
	Side   string // buy or sell
	Type   string // limit or market
	// PriceMinor is required for a limit order and forbidden for a market one.
	PriceMinor int64
	QtyMinor   int64
	PriceScale uint8
	QtyScale   uint8
	// TimeInForce is gtc, ioc, fok or day. Empty sends the contract's default.
	TimeInForce   string
	PostOnly      bool
	ClientOrderID string
	// MaxSlippageBps caps how far from the top of book a market order sweeps.
	// It belongs to market orders only: the gateway rejects it on a limit.
	MaxSlippageBps int32
}

// Fill is one side's private view of a trade.
type Fill struct {
	ID        string `json:"id"`
	Price     string `json:"price"`
	Qty       string `json:"qty"`
	Liquidity string `json:"liquidity"`
}

// Order is the order object the contract returns, decimal strings and all.
type Order struct {
	ID            string `json:"id"`
	ClientOrderID string `json:"client_order_id"`
	Account       string `json:"account"`
	Market        string `json:"market"`
	Side          string `json:"side"`
	Type          string `json:"type"`
	Price         string `json:"price"`
	Qty           string `json:"qty"`
	FilledQty     string `json:"filled_qty"`
	RemainingQty  string `json:"remaining_qty"`
	AvgFillPrice  string `json:"avg_fill_price"`
	Status        string `json:"status"`
	TimeInForce   string `json:"time_in_force"`
	FeesPaid      string `json:"fees_paid"`
	Seq           uint64 `json:"seq"`
	CreatedAt     string `json:"created_at"`
	Fills         []Fill `json:"fills"`
}

type placeOrderBody struct {
	Market         string `json:"market"`
	Side           string `json:"side"`
	Type           string `json:"type"`
	Qty            string `json:"qty"`
	Price          string `json:"price,omitempty"`
	TimeInForce    string `json:"time_in_force,omitempty"`
	PostOnly       bool   `json:"post_only,omitempty"`
	ClientOrderID  string `json:"client_order_id,omitempty"`
	MaxSlippageBps int32  `json:"max_slippage_bps,omitempty"`
}

// PlaceOrder submits an order on behalf of an account. The response already
// reflects the fills the order took on entry, which is what lets a swap read
// its own execution off the ack. Requires a trading key.
func (c *Client) PlaceOrder(ctx context.Context, accountID string, req OrderRequest, idemKey string) (Order, error) {
	body := placeOrderBody{
		Market:        req.Market,
		Side:          req.Side,
		Type:          req.Type,
		Qty:           FormatMinor(req.QtyMinor, req.QtyScale),
		TimeInForce:   req.TimeInForce,
		PostOnly:      req.PostOnly,
		ClientOrderID: req.ClientOrderID,
	}
	switch req.Type {
	case "limit":
		body.Price = FormatMinor(req.PriceMinor, req.PriceScale)
	case "market":
		body.MaxSlippageBps = req.MaxSlippageBps
	}
	var out Order
	err := c.do(ctx, request{
		method: http.MethodPost, path: "/v1/orders", body: body,
		account: accountID, idemKey: idemKey,
	}, &out)
	return out, err
}

// Order fetches one order and its fills. Pass "cid:<client_order_id>" to look
// one up by your own identifier.
func (c *Client) Order(ctx context.Context, accountID, id string) (Order, error) {
	var out Order
	err := c.do(ctx, request{
		method: http.MethodGet, path: "/v1/orders/" + url.PathEscape(id), account: accountID,
	}, &out)
	return out, err
}

// Book is a point-in-time snapshot of one market, aggregated by price level:
// each level is a two element array of decimal strings, price then size.
type Book struct {
	Symbol string     `json:"symbol"`
	Seq    uint64     `json:"seq"`
	Bids   [][]string `json:"bids"`
	Asks   [][]string `json:"asks"`
	AsOf   string     `json:"as_of"`
}

// BestBid returns the top bid price and size, false when the side is empty.
func (b Book) BestBid() (price, size string, ok bool) { return top(b.Bids) }

// BestAsk returns the top ask price and size, false when the side is empty.
func (b Book) BestAsk() (price, size string, ok bool) { return top(b.Asks) }

func top(levels [][]string) (string, string, bool) {
	if len(levels) == 0 || len(levels[0]) < 2 {
		return "", "", false
	}
	return levels[0][0], levels[0][1], true
}

// BookAt fetches the book for a market, capping levels per side at depth
// (0 leaves the contract's default of 20).
func (c *Client) BookAt(ctx context.Context, symbol string, depth int) (Book, error) {
	q := url.Values{}
	if depth > 0 {
		q.Set("depth", strconv.Itoa(depth))
	}
	var out Book
	err := c.do(ctx, request{
		method: http.MethodGet, path: "/v1/markets/" + url.PathEscape(symbol) + "/book", query: q,
	}, &out)
	return out, err
}

// Market is the market object, decimal strings as the contract renders them.
type Market struct {
	ID                 string `json:"id"`
	Symbol             string `json:"symbol"`
	Kind               string `json:"kind"`
	Status             string `json:"status"`
	TickSize           string `json:"tick_size"`
	LotSize            string `json:"lot_size"`
	MinPrice           string `json:"min_price"`
	MaxPrice           string `json:"max_price"`
	SettlementCurrency string `json:"settlement_currency"`
	BaseCurrency       string `json:"base_currency"`
	MakerFeeBps        int32  `json:"maker_fee_bps"`
	TakerFeeBps        int32  `json:"taker_fee_bps"`
}

// Market fetches one market by symbol or id.
func (c *Client) Market(ctx context.Context, symbol string) (Market, error) {
	var out Market
	err := c.do(ctx, request{
		method: http.MethodGet, path: "/v1/markets/" + url.PathEscape(symbol),
	}, &out)
	return out, err
}

// Currency is a code plus the number of decimals its minor units carry.
type Currency struct {
	Code  string `json:"code"`
	Scale int    `json:"scale"`
	Name  string `json:"name"`
}

// Currencies lists the currencies configured in this environment.
func (c *Client) Currencies(ctx context.Context) ([]Currency, error) {
	var out struct {
		Data []Currency `json:"data"`
	}
	err := c.do(ctx, request{method: http.MethodGet, path: "/v1/currencies"}, &out)
	return out.Data, err
}
