package feed

// The wire vocabulary, exactly as the contract's WebSocket section publishes it: the two client
// ops (auth, subscribe), the server frames, the channel names and the close codes. Frames carry
// market SYMBOLS, never internal ids, and every decimal is a string, rendered once at this edge
// with the market's own scales.
//
// Sequencing on the wire: every gap-checked frame carries seq (the event's position in its
// market's stream) and prev (the seq of the frame delivered before it ON THIS CONNECTION, for
// that stream). prev is what makes loss detection exact for any subscription shape: sequence
// numbers are consumed by events outside the subscription too, so seq alone cannot be dense on
// one connection. The chain starts at a book snapshot's seq, or with the stream's first frame,
// which carries no prev and is its own anchor. Derived frames (ticker) and rejected order frames
// are exempt and carry no prev.

// Channel names. ticker and candles.{interval} are derived channels: computed from trades and
// book state rather than emitted by the engine, throttled, exempt from gap checking, no prev.
const (
	chanBook     = "book"
	chanTrades   = "trades"
	chanOrders   = "orders"
	chanBalances = "balances"
	chanMarkets  = "markets"
	chanTicker   = "ticker"
)

// candleChannels maps the four published candle channel names to their bucket width in seconds.
// Arbitrary intervals are never accepted, same rule as the REST endpoint.
var candleChannels = map[string]int64{
	"candles.1m": 60,
	"candles.5m": 300,
	"candles.1h": 3600,
	"candles.1d": 86400,
}

func candleChanName(secs int64) string {
	for name, s := range candleChannels {
		if s == secs {
			return name
		}
	}
	return ""
}

// knownChannel reports whether this server serves the channel. The candle channels need the
// projection (their history base is the candles_1m materialization); on a cell without one a
// subscribe naming them is simply not accepted, and the subscribed ack says so by omission,
// mirroring the REST endpoint's 501.
func (s *Server) knownChannel(name string) bool {
	switch name {
	case chanBook, chanTrades, chanOrders, chanBalances, chanMarkets, chanTicker:
		return true
	}
	_, isCandle := candleChannels[name]
	return isCandle && s.history != nil
}

func privateChannel(name string) bool {
	return name == chanOrders || name == chanBalances
}

// Close codes, from the contract's table.
const (
	closeAuthFailed   = 4001 // bad credential, revoked key, or never identified an environment
	closePrivateNoAcc = 4003 // subscribed to a private channel without an account
	closeHeartbeat    = 4008 // three missed pongs
	closeSlowConsumer = 4009 // send buffer overflowed
	closeTooManyConns = 4029 // too many connections for this credential
	closeMigrating    = 4040 // migrating, reconnect
)

// clientOp is any client to server frame; op discriminates.
type clientOp struct {
	Op string `json:"op"`

	// auth
	Key       string `json:"key,omitempty"`
	FeedToken string `json:"feed_token,omitempty"`
	Account   string `json:"account,omitempty"`

	// subscribe
	Channels []string `json:"channels,omitempty"`
	Markets  []string `json:"markets,omitempty"`
}

// authenticatedFrame confirms identification. account appears only when the credential carries
// one.
type authenticatedFrame struct {
	Type    string `json:"type"`
	Account string `json:"account,omitempty"`
}

// subscribedFrame echoes exactly what was accepted.
type subscribedFrame struct {
	Type     string   `json:"type"`
	Channels []string `json:"channels"`
	Markets  []string `json:"markets,omitempty"`
}

// bookLevel renders as the contract's two element array: price, then size, decimal strings.
type bookLevel [2]string

// snapshotFrame mirrors GET /v1/markets/{symbol}/book field for field, plus the channel/type/
// market envelope of a frame.
type snapshotFrame struct {
	Channel string      `json:"channel"`
	Type    string      `json:"type"`
	Market  string      `json:"market"`
	Symbol  string      `json:"symbol"`
	Seq     uint64      `json:"seq"`
	Bids    []bookLevel `json:"bids"`
	Asks    []bookLevel `json:"asks"`
	AsOf    string      `json:"as_of"`
}

// deltaFrame is a book frame without "type": "snapshot": new absolute sizes, zero means gone.
type deltaFrame struct {
	Channel string      `json:"channel"`
	Market  string      `json:"market"`
	Seq     uint64      `json:"seq"`
	Prev    uint64      `json:"prev,omitempty"`
	Bids    []bookLevel `json:"bids"`
	Asks    []bookLevel `json:"asks"`
}

type tradeFrame struct {
	Channel   string `json:"channel"`
	Market    string `json:"market"`
	Seq       uint64 `json:"seq"`
	Prev      uint64 `json:"prev,omitempty"`
	Price     string `json:"price"`
	Qty       string `json:"qty"`
	TakerSide string `json:"taker_side"`
	TS        string `json:"ts"`
}

// orderFrame covers the five orders-channel events; the optional fields appear per the
// contract's table. rejected frames carry no seq and no prev.
type orderFrame struct {
	Channel       string `json:"channel"`
	Event         string `json:"event"`
	Market        string `json:"market"`
	Seq           uint64 `json:"seq,omitempty"`
	Prev          uint64 `json:"prev,omitempty"`
	Order         string `json:"order"`
	ClientOrderID string `json:"client_order_id,omitempty"`
	Side          string `json:"side,omitempty"`
	Type          string `json:"type,omitempty"`
	Price         string `json:"price,omitempty"`
	Qty           string `json:"qty,omitempty"`
	RemainingQty  string `json:"remaining_qty,omitempty"`
	Liquidity     string `json:"liquidity,omitempty"`
	Fee           string `json:"fee,omitempty"`
	Status        string `json:"status,omitempty"`
	Reason        string `json:"reason,omitempty"`
	RejectReason  string `json:"reject_reason,omitempty"`
	TS            string `json:"ts"`
}

// balanceFrame reports one account's balance after a change. A frame with a market rides that
// market's seq; one without rides the environment-scoped sequence, with its own prev chain. The
// triple mirrors GET /v1/accounts/{id}/balances. account_created frames carry no triple.
type balanceFrame struct {
	Channel   string `json:"channel"`
	Account   string `json:"account"`
	Market    string `json:"market,omitempty"`
	Seq       uint64 `json:"seq"`
	Prev      uint64 `json:"prev,omitempty"`
	Event     string `json:"event"`
	Currency  string `json:"currency,omitempty"`
	Total     string `json:"total,omitempty"`
	Held      string `json:"held,omitempty"`
	Available string `json:"available,omitempty"`
	TS        string `json:"ts"`
}

// tickerFrame is the throttled top-of-book summary, exactly the contract's shape: derived, no
// prev, seq is the market seq the folded state was read at. Fields the cell cannot answer (an
// empty book side, volume on a cell without a projection) are omitted, never guessed.
type tickerFrame struct {
	Channel   string `json:"channel"`
	Market    string `json:"market"`
	Seq       uint64 `json:"seq"`
	BestBid   string `json:"best_bid,omitempty"`
	BidQty    string `json:"bid_qty,omitempty"`
	BestAsk   string `json:"best_ask,omitempty"`
	AskQty    string `json:"ask_qty,omitempty"`
	LastPrice string `json:"last_price,omitempty"`
	Volume24h string `json:"volume_24h,omitempty"`
	TS        string `json:"ts"`
}

// candleFrame carries the forming bucket, the same object the REST endpoint returns flattened
// into a frame, so one parser serves both. seq is the market seq of the last trade included;
// derived, so no prev and no gap checking.
type candleFrame struct {
	Channel string `json:"channel"`
	Market  string `json:"market"`
	Seq     uint64 `json:"seq"`
	Time    string `json:"time"`
	Open    string `json:"open"`
	High    string `json:"high"`
	Low     string `json:"low"`
	Close   string `json:"close"`
	Volume  string `json:"volume"`
	Trades  int64  `json:"trades"`
	Closed  bool   `json:"closed"`
}

// marketFrame is a status transition on the markets channel. outcome appears on resolved and
// settled only.
type marketFrame struct {
	Channel string `json:"channel"`
	Market  string `json:"market"`
	Seq     uint64 `json:"seq"`
	Prev    uint64 `json:"prev,omitempty"`
	Event   string `json:"event"`
	Status  string `json:"status"`
	Outcome string `json:"outcome,omitempty"`
	TS      string `json:"ts"`
}
