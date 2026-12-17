package itch

import (
	"io"
	"testing"

	"github.com/clobberhq/clobber/engine"
)

// The scripted day exercises the whole pipeline on a stream small enough to verify by hand. The
// expected books below were computed from the fixture on paper, which is what makes this a test
// of the harness rather than a snapshot of whatever it happens to do.

// replayScriptedDay drives parser, translator and reference book directly, so the test can reach
// the internals Run does not expose.
func replayScriptedDay(t *testing.T) (*Translator, *RefBook) {
	t.Helper()
	p := NewParser(scriptedDay())
	tr, err := NewTranslator()
	if err != nil {
		t.Fatalf("translator setup: %v", err)
	}
	rb := NewRefBook()
	var m Msg
	for {
		err := p.Next(&m)
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("parse: %v", err)
		}
		if !m.Known {
			continue
		}
		tr.Handle(&m)
		rb.Apply(&m)
	}
	return tr, rb
}

// wantLevels asserts one side of an engine book, exactly.
func wantLevels(t *testing.T, got []engine.Level, want map[int64]int64, what string) {
	t.Helper()
	if len(got) != len(want) {
		t.Errorf("%s: got %d levels %v, want %d", what, len(got), got, len(want))
		return
	}
	for _, l := range got {
		if want[int64(l.Price)] != int64(l.Size) {
			t.Errorf("%s: level %d has %d shares, want %d", what, l.Price, l.Size, want[int64(l.Price)])
		}
	}
}

func TestScriptedDayEngineBooks(t *testing.T) {
	tr, rb := replayScriptedDay(t)

	// TST: ref1 rests with 100-40 after the execution, ref3 was partially cancelled down to 20,
	// and the replace moved the ask to 505000 for 60. The deleted ref5 is gone.
	m, ok := tr.State().Market(itchTenant, "mkt_itch_7")
	if !ok {
		t.Fatal("TST market missing")
	}
	bids, asks := m.Book().Depth(0)
	wantLevels(t, bids, map[int64]int64{500000: 60, 495000: 20}, "TST bids")
	wantLevels(t, asks, map[int64]int64{505000: 60}, "TST asks")

	// MIS: ITCH executed the worse bid, the engine by price priority hit the better one, so the
	// engine book is the mirror of the reference: 50 remain at 510000 and 100 at 500000.
	m, ok = tr.State().Market(itchTenant, "mkt_itch_8")
	if !ok {
		t.Fatal("MIS market missing")
	}
	bids, asks = m.Book().Depth(0)
	wantLevels(t, bids, map[int64]int64{510000: 50, 500000: 100}, "MIS bids")
	wantLevels(t, asks, map[int64]int64{}, "MIS asks")

	// CEX: the C execution reduced the displayed order to 75 without a trade.
	m, ok = tr.State().Market(itchTenant, "mkt_itch_9")
	if !ok {
		t.Fatal("CEX market missing")
	}
	bids, asks = m.Book().Depth(0)
	wantLevels(t, bids, map[int64]int64{400000: 75}, "CEX bids")
	wantLevels(t, asks, map[int64]int64{}, "CEX asks")

	c := tr.Counters()
	if c.CommandsRejected != 0 {
		t.Errorf("commands rejected: got %d, want 0", c.CommandsRejected)
	}
	if c.OracleExecutions != 2 || c.OracleMatched != 1 || c.OracleMismatched != 1 || c.OracleWrongMaker != 1 {
		t.Errorf("oracle: %+v, want 2 executions, 1 matched, 1 mismatched as wrong maker", c)
	}
	if c.PartialCancels != 1 || c.ExecutionsAtOtherPrice != 1 || c.Replaces != 1 {
		t.Errorf("approximations: %+v, want one X, one C, one U", c)
	}
	if c.CrossingAdds != 0 || c.UnknownOrderRefs != 0 {
		t.Errorf("anomalies: %+v, want none", c)
	}

	// The reference builder must agree with the engine on the untouched-by-mismatch symbols and
	// disagree exactly on MIS, landing it in the anomaly bucket, while TST and CEX carry approx
	// taint but still compare equal.
	books := compareBooks(tr, rb)
	if books.Symbols != 3 || books.Equal != 2 || books.DivergentAnomaly != 1 ||
		books.DivergentClean != 0 || books.DivergentApprox != 0 {
		t.Errorf("books: %+v, want 3 symbols, 2 equal, 1 anomaly divergent", books)
	}

	if got := tr.RestingOrders(); got != 6 {
		t.Errorf("engine resting orders: got %d, want 6", got)
	}
	if got := rb.RestingOrders(); got != 6 {
		t.Errorf("reference resting orders: got %d, want 6", got)
	}
}

func TestScriptedDayThroughRun(t *testing.T) {
	rep, err := Run(scriptedDay(), Options{})
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if rep.Truncated || rep.ParseError != "" {
		t.Fatalf("run reported a broken stream: %+v", rep)
	}
	if rep.TotalMessages != 21 {
		t.Errorf("total messages: got %d, want 21", rep.TotalMessages)
	}
	if rep.UnknownMessages != 1 {
		t.Errorf("unknown messages: got %d, want 1", rep.UnknownMessages)
	}
	// The three TST adds share one ITCH second, and nothing else does.
	if rep.PeakMessagesPerSecond != 3 {
		t.Errorf("peak rate: got %d, want 3", rep.PeakMessagesPerSecond)
	}
	if rep.Messages["A"] != 6 || rep.Messages["E"] != 2 || rep.Messages["P"] != 1 ||
		rep.Messages["Q"] != 1 || rep.Messages["B"] != 1 {
		t.Errorf("per type counts: %v", rep.Messages)
	}
	if rep.Oracle.Matched != 1 || rep.Oracle.Mismatched != 1 || rep.Oracle.MatchRateBps != 5000 {
		t.Errorf("oracle section: %+v", rep.Oracle)
	}
	if rep.Books.DivergentClean != 0 || rep.Books.Equal != 2 {
		t.Errorf("books section: %+v", rep.Books)
	}
	if rep.RestingOrdersEngine != 6 || rep.RestingOrdersReference != 6 {
		t.Errorf("resting orders: engine %d reference %d, want 6 and 6",
			rep.RestingOrdersEngine, rep.RestingOrdersReference)
	}
	if rep.CommandsIssued == 0 || rep.CommandsPerSecond < 0 || rep.HeapInUseBytes == 0 {
		t.Errorf("metrics look unpopulated: %+v", rep)
	}
	if rep.InvariantChecks != engine.InvariantChecksEnabled {
		t.Errorf("invariant flag: got %v, want %v", rep.InvariantChecks, engine.InvariantChecksEnabled)
	}
}

// A message stream that references orders never added must count them and carry on: the real file
// may be truncated mid download, and the harness's job is to quantify, not to crash.
func TestUnknownReferencesAreCountedNotFatal(t *testing.T) {
	var day = scriptedDay() // reuse the builder helpers via a fresh tiny stream instead
	day.Reset()
	frame(day,
		msgR(3, 1, "GHO"),
		msgE(3, 2, 404, 10, 1),
		msgX(3, 3, 405, 5),
		msgD(3, 4, 406),
		msgU(3, 5, 407, 408, 50, 100000),
	)
	rep, err := Run(day, Options{})
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if rep.Approx.UnknownOrderRefs != 4 {
		t.Errorf("unknown refs: got %d, want 4", rep.Approx.UnknownOrderRefs)
	}
	if rep.Books.Symbols != 1 || rep.Books.Equal != 1 {
		t.Errorf("an empty book must still compare equal: %+v", rep.Books)
	}
}
