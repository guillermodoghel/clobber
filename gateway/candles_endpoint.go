package gateway

// GET /v1/markets/{symbol}/candles, per the contract's Candles section and the readings recorded
// in DECISIONS ("Candles: the published readings"): interval mandatory and exactly one of the
// four, buckets aligned to UTC by integer arithmetic, from inclusive and to exclusive, defaults
// of now and 500 buckets back, a hard cap of 1000 candles named on from, empty buckets omitted,
// the forming candle included and marked closed false, and an empty market answering 200 with an
// empty array. The clock is read here, at the edge, never in the engine or the store.

import (
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/clobberhq/clobber/errors"
)

// candleIntervals is the contract's exact vocabulary. Arbitrary durations are never accepted:
// they would break the rollup.
var candleIntervals = map[string]int64{
	"1m": 60,
	"5m": 300,
	"1h": 3600,
	"1d": 86400,
}

const (
	candlesDefaultBuckets = 500
	candlesMaxBuckets     = 1000
)

type candleBody struct {
	Time   string `json:"time"`
	Open   string `json:"open"`
	High   string `json:"high"`
	Low    string `json:"low"`
	Close  string `json:"close"`
	Volume string `json:"volume"`
	Trades int64  `json:"trades"`
	Closed bool   `json:"closed"`
}

func (e *endpoints) listCandles(w http.ResponseWriter, r *http.Request) {
	query := r.URL.Query()
	interval := query.Get("interval")
	step, ok := candleIntervals[interval]
	if !ok {
		WriteError(w, r, errors.New(errors.CodeInvalidRequest,
			"interval is required and must be exactly 1m, 5m, 1h or 1d").WithParam("interval"))
		return
	}

	now := time.Now().Unix()
	toSec := now
	if s := query.Get("to"); s != "" {
		ts, err := time.Parse(time.RFC3339, s)
		if err != nil {
			WriteError(w, r, errors.New(errors.CodeInvalidRequest,
				"to must be an RFC 3339 timestamp").WithParam("to"))
			return
		}
		toSec = ts.Unix()
	}
	fromSec := toSec - candlesDefaultBuckets*step
	if s := query.Get("from"); s != "" {
		ts, err := time.Parse(time.RFC3339, s)
		if err != nil {
			WriteError(w, r, errors.New(errors.CodeInvalidRequest,
				"from must be an RFC 3339 timestamp").WithParam("from"))
			return
		}
		fromSec = ts.Unix()
	}
	if fromSec >= toSec {
		WriteError(w, r, errors.New(errors.CodeInvalidRequest,
			"from must be before to").WithParam("from"))
		return
	}

	alignedFrom, alignedTo := candleRange(fromSec, toSec, step, query.Get("to") == "")
	if (alignedTo-alignedFrom)/step > candlesMaxBuckets {
		WriteError(w, r, errors.New(errors.CodeInvalidRequest,
			"the range holds more than %d %s candles; narrow from",
			candlesMaxBuckets, interval).WithParam("from"))
		return
	}

	info, found, err := e.lookupMarket(tenantOf(r), chi.URLParam(r, "symbol"))
	if err != nil {
		WriteError(w, r, err)
		return
	}
	if !found {
		WriteError(w, r, errors.New(errors.CodeNotFound,
			"no such market: %s", chi.URLParam(r, "symbol")).WithParam("market"))
		return
	}

	candles, err := e.history.Candles(r.Context(), tenantOf(r), info.ID, step, alignedFrom, alignedTo)
	if err != nil {
		WriteError(w, r, historyUnavailable(err))
		return
	}
	out := make([]candleBody, 0, len(candles))
	for _, c := range candles {
		out = append(out, candleBody{
			Time:   time.Unix(c.Bucket, 0).UTC().Format(time.RFC3339),
			Open:   FormatPrice(c.Open, info.Scale),
			High:   FormatPrice(c.High, info.Scale),
			Low:    FormatPrice(c.Low, info.Scale),
			Close:  FormatPrice(c.Close, info.Scale),
			Volume: FormatQty(c.Volume, info.QtyScale),
			Trades: c.Trades,
			Closed: c.Bucket+step <= now,
		})
	}
	WriteJSON(w, http.StatusOK, struct {
		Market   string       `json:"market"`
		Interval string       `json:"interval"`
		Candles  []candleBody `json:"candles"`
	}{info.Symbol, interval, out})
}

// mod is the arithmetic modulo for bucket alignment: non-negative for any input, so timestamps
// before the epoch (nothing sane, but nothing exploitable either) still align down.
// candleRange aligns a requested window onto bucket boundaries and returns the half open
// [alignedFrom, alignedTo) the store is asked for.
//
// A bucket is returned whole or not at all: from aligns down, so the bucket containing from is
// included, and to selects by a bucket's open, so a bucket that started before to is included in
// full. Slicing a bucket would make the same candle differ between two requests.
//
// The default range carries one extra rule, and it is the reason this is a function with a test
// rather than six lines in the handler. With no to given, to is now, and a now that lands exactly
// on a bucket's opening second (the first second of every minute for 1m) aligns to itself: the
// bucket forming right now did not start BEFORE to, so the general rule drops it and the caller
// gets a range that ends where the previous bucket closed. For an explicit to that is correct and
// wanted, and it is what "to is exclusive" means. For the default it is a hole: the contract's
// default range is meant to reach the present, and the response even marks the last candle as the
// forming one, so a trade a second old must be in it. So the defaulted range always runs through
// the bucket that is forming now. Found 2026-08-26 by a store test that failed inside that
// one second window per minute.
func candleRange(fromSec, toSec, step int64, toDefaulted bool) (alignedFrom, alignedTo int64) {
	alignedFrom = fromSec - mod(fromSec, step)
	alignedTo = toSec - mod(toSec, step)
	if alignedTo < toSec || toDefaulted {
		alignedTo += step
	}
	return alignedFrom, alignedTo
}

func mod(a, m int64) int64 {
	r := a % m
	if r < 0 {
		r += m
	}
	return r
}
