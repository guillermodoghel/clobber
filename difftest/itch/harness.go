package itch

import (
	"io"
	"runtime"
	"time"

	"github.com/clobberhq/clobber/engine"
)

// The harness: parser, translator and reference book run over one stream, and everything worth
// knowing about the run collected into a Report the caller can publish as JSON.
//
// Wall clock is read here, outside the engine, which never sees a clock. The throughput numbers
// are integers throughout: this repo keeps floats out of everything near the hot path, and a
// commands per second figure loses nothing by dropping its fraction.

// Options configures a run.
type Options struct {
	// Logf, when set, receives a progress line every progressEvery messages. A full day takes
	// long enough that a silent run is indistinguishable from a hung one.
	Logf func(format string, args ...any)
}

const progressEvery = 20_000_000

// OracleSection is the E message verdict: how often the engine's matching picked exactly the
// resting order the exchange's did.
type OracleSection struct {
	Executions     uint64 `json:"executions"`
	Matched        uint64 `json:"matched"`
	Mismatched     uint64 `json:"mismatched"`
	WrongMaker     uint64 `json:"wrong_maker"`
	MultipleMakers uint64 `json:"multiple_makers"`
	UnderFilled    uint64 `json:"under_filled"`
	// MatchRateBps is matched over executions in basis points, so the headline is an integer.
	MatchRateBps uint64 `json:"match_rate_bps"`
}

// ApproxSection quantifies every place the translation is knowingly inexact.
type ApproxSection struct {
	PartialCancels         uint64 `json:"partial_cancels_x"`
	ExecutionsAtOtherPrice uint64 `json:"executions_at_other_price_c"`
	Replaces               uint64 `json:"replaces_u"`
	CrossingAdds           uint64 `json:"crossing_adds"`
	UnknownOrderRefs       uint64 `json:"unknown_order_refs"`
}

// BooksSection is the end of stream comparison between the engine's resting books and the
// reference builder's, per symbol. A clean divergence is a bug; the other buckets have a counted
// cause.
type BooksSection struct {
	Symbols          int      `json:"symbols"`
	Equal            int      `json:"equal"`
	DivergentClean   int      `json:"divergent_clean"`
	DivergentApprox  int      `json:"divergent_approx"`
	DivergentAnomaly int      `json:"divergent_anomaly"`
	CleanDivergent   []string `json:"clean_divergent_symbols,omitempty"`
}

// Report is the JSON output of a run.
type Report struct {
	GeneratedAt string `json:"generated_at"`
	Input       string `json:"input,omitempty"`
	// InvariantChecks records whether the engine's debug invariant checker was compiled in, so
	// a number in this report can never be mistaken for one earned under checks it did not run.
	InvariantChecks bool `json:"invariant_checks_enabled"`

	// Truncated means the stream ended mid frame, which is what a partial download looks like.
	// The numbers below still describe everything up to the break.
	Truncated  bool   `json:"truncated,omitempty"`
	ParseError string `json:"parse_error,omitempty"`

	Messages          map[string]uint64 `json:"messages_by_type"`
	TotalMessages     uint64            `json:"total_messages"`
	UnknownMessages   uint64            `json:"unknown_messages"`
	MalformedMessages uint64            `json:"malformed_messages"`
	// PeakMessagesPerSecond buckets by the ITCH timestamp, not wall clock: it is the market's
	// burstiness, the load a cell would have had to absorb live.
	PeakMessagesPerSecond uint64 `json:"peak_messages_per_second_itch_time"`

	CommandsIssued    uint64 `json:"commands_issued"`
	CommandsRejected  uint64 `json:"commands_rejected"`
	WallClockMillis   int64  `json:"wall_clock_millis"`
	CommandsPerSecond int64  `json:"commands_per_second"`

	Oracle OracleSection `json:"oracle"`
	Approx ApproxSection `json:"approximations"`
	Books  BooksSection  `json:"books"`

	RestingOrdersEngine    int    `json:"resting_orders_engine"`
	RestingOrdersReference int    `json:"resting_orders_reference"`
	HeapInUseBytes         uint64 `json:"heap_in_use_bytes"`
}

// Run replays one decompressed ITCH stream and returns the report. Errors from a broken stream
// are folded into the report rather than returned: a truncated day still has numbers, and the
// caller decides whether truncation fails the run.
func Run(r io.Reader, opts Options) (*Report, error) {
	p := NewParser(r)
	tr, err := NewTranslator()
	if err != nil {
		return nil, err
	}
	rb := NewRefBook()

	rep := &Report{
		GeneratedAt:     time.Now().UTC().Format(time.RFC3339),
		InvariantChecks: engine.InvariantChecksEnabled,
	}

	var counts [256]uint64
	var total uint64
	// The peak rate tracker leans on the stream being time ordered, which ITCH is: a bucket
	// closes when the first message of the next second arrives.
	bucket := int64(-1)
	var inBucket, peak uint64

	var m Msg
	start := time.Now()
	for {
		err := p.Next(&m)
		if err == io.EOF {
			break
		}
		if err != nil {
			rep.Truncated = true
			rep.ParseError = err.Error()
			break
		}
		if !m.Known {
			continue
		}
		counts[m.Type]++
		total++

		if b := int64(m.Timestamp / 1_000_000_000); b != bucket {
			if inBucket > peak {
				peak = inBucket
			}
			bucket, inBucket = b, 1
		} else {
			inBucket++
		}

		tr.Handle(&m)
		rb.Apply(&m)

		if opts.Logf != nil && total%progressEvery == 0 {
			c := tr.Counters()
			opts.Logf("itch: %d messages, %d commands, %d resting, %d oracle executions (%d mismatched)",
				total, c.CommandsIssued, tr.RestingOrders(), c.OracleExecutions, c.OracleMismatched)
		}
	}
	elapsed := time.Since(start)
	if inBucket > peak {
		peak = inBucket
	}

	rep.Messages = make(map[string]uint64)
	for t, n := range counts {
		if n > 0 {
			rep.Messages[string(rune(t))] = n
		}
	}
	rep.TotalMessages = total
	rep.UnknownMessages = p.Unknown
	rep.MalformedMessages = p.Malformed
	rep.PeakMessagesPerSecond = peak

	c := tr.Counters()
	rep.CommandsIssued = c.CommandsIssued
	rep.CommandsRejected = c.CommandsRejected
	rep.WallClockMillis = elapsed.Milliseconds()
	if ms := rep.WallClockMillis; ms > 0 {
		rep.CommandsPerSecond = int64(c.CommandsIssued) * 1000 / ms
	}

	rep.Oracle = OracleSection{
		Executions:     c.OracleExecutions,
		Matched:        c.OracleMatched,
		Mismatched:     c.OracleMismatched,
		WrongMaker:     c.OracleWrongMaker,
		MultipleMakers: c.OracleMultipleMakers,
		UnderFilled:    c.OracleUnderFilled,
	}
	if c.OracleExecutions > 0 {
		rep.Oracle.MatchRateBps = c.OracleMatched * 10_000 / c.OracleExecutions
	}
	rep.Approx = ApproxSection{
		PartialCancels:         c.PartialCancels,
		ExecutionsAtOtherPrice: c.ExecutionsAtOtherPrice,
		Replaces:               c.Replaces,
		CrossingAdds:           c.CrossingAdds,
		UnknownOrderRefs:       c.UnknownOrderRefs,
	}
	rep.Books = compareBooks(tr, rb)
	rep.RestingOrdersEngine = tr.RestingOrders()
	rep.RestingOrdersReference = rb.RestingOrders()

	var mem runtime.MemStats
	runtime.ReadMemStats(&mem)
	rep.HeapInUseBytes = mem.HeapInuse

	return rep, nil
}

// cleanDivergentCap bounds the symbol list in the report; the count is what matters, the names
// are a starting point for debugging.
const cleanDivergentCap = 25

// compareBooks holds the engine's resting book against the reference builder's, symbol by
// symbol: same price levels, same total shares per level, both sides.
func compareBooks(tr *Translator, rb *RefBook) BooksSection {
	var out BooksSection
	for locate := range tr.markets {
		slot := &tr.markets[locate]
		if !slot.created {
			continue
		}
		out.Symbols++

		var refBids, refAsks map[uint32]int64
		if s := rb.syms[uint16(locate)]; s != nil {
			refBids, refAsks = s.bids, s.asks
		}
		m, ok := tr.st.Market(itchTenant, slot.id)
		if !ok {
			continue
		}
		bids, asks := m.Book().Depth(0)
		if levelsEqual(bids, refBids) && levelsEqual(asks, refAsks) {
			out.Equal++
			continue
		}
		switch {
		case tr.taint[locate]&taintApprox != 0:
			out.DivergentApprox++
		case tr.taint[locate]&taintAnomaly != 0:
			out.DivergentAnomaly++
		default:
			out.DivergentClean++
			if len(out.CleanDivergent) < cleanDivergentCap {
				out.CleanDivergent = append(out.CleanDivergent, slot.symbol)
			}
		}
	}
	return out
}

// levelsEqual compares one engine side against one reference side. Equal lengths plus every
// engine level present in the reference at the same size is set equality: neither side keeps
// empty levels, so there is nothing a length check can miss.
func levelsEqual(levels []engine.Level, ref map[uint32]int64) bool {
	if len(levels) != len(ref) {
		return false
	}
	for _, l := range levels {
		if ref[uint32(l.Price)] != int64(l.Size) {
			return false
		}
	}
	return true
}
