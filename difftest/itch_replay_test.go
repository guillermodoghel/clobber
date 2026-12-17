package difftest

// The ITCH 5.0 replay: a full production day of real exchange order flow through the
// engine, as a correctness oracle and a throughput measurement. See difftest/itch for what is
// modelled, what is approximated and what the counters mean.
//
//	CLOBBER_ITCH=.data/itch/<the sample day, as published>.gz \
//	  go test -tags debug -run TestItchReplay -v -timeout 600m ./difftest/
//
// or: make itch-replay. The debug tag compiles in the engine invariant checker, which then runs
// after every one of the hundreds of millions of commands; that is the point of the run and also
// what makes it take hours, because the order count check walks every book. Drop the tag when the
// question is throughput rather than correctness.
//
// CLOBBER_ITCH_OUT overrides where the JSON report lands; the default is next to the input file.
// The data file is not committed (5.6 GB compressed) and nothing here runs without it: the unit
// tests that always run live in difftest/itch and carry their own hand built fixtures.

import (
	"bufio"
	"compress/gzip"
	"encoding/json"
	"os"
	"testing"

	"github.com/clobberhq/clobber/difftest/itch"
)

func TestItchReplay(t *testing.T) {
	path := os.Getenv("CLOBBER_ITCH")
	if path == "" {
		t.Skip("set CLOBBER_ITCH to a TotalView-ITCH 5.0 .gz file, or run make itch-replay")
	}

	f, err := os.Open(path)
	if err != nil {
		t.Fatalf("open %s: %v", path, err)
	}
	defer f.Close()
	gz, err := gzip.NewReader(bufio.NewReaderSize(f, 1<<20))
	if err != nil {
		t.Fatalf("gzip %s: %v", path, err)
	}
	defer gz.Close()

	rep, err := itch.Run(gz, itch.Options{Logf: t.Logf})
	if err != nil {
		t.Fatalf("replay: %v", err)
	}
	rep.Input = path

	out := os.Getenv("CLOBBER_ITCH_OUT")
	if out == "" {
		out = path + ".report.json"
	}
	blob, err := json.MarshalIndent(rep, "", "  ")
	if err != nil {
		t.Fatalf("marshal report: %v", err)
	}
	if err := os.WriteFile(out, append(blob, '\n'), 0o644); err != nil {
		t.Fatalf("write %s: %v", out, err)
	}
	t.Logf("report written to %s", out)
	t.Logf("messages: %d (%d unknown), peak %d/s in ITCH time",
		rep.TotalMessages, rep.UnknownMessages, rep.PeakMessagesPerSecond)
	t.Logf("commands: %d issued, %d rejected, %d/s over %d ms",
		rep.CommandsIssued, rep.CommandsRejected, rep.CommandsPerSecond, rep.WallClockMillis)
	t.Logf("oracle: %d executions, %d matched (%d bps), %d mismatched",
		rep.Oracle.Executions, rep.Oracle.Matched, rep.Oracle.MatchRateBps, rep.Oracle.Mismatched)
	t.Logf("books: %d symbols, %d equal, %d clean divergent, %d approx, %d anomaly",
		rep.Books.Symbols, rep.Books.Equal, rep.Books.DivergentClean,
		rep.Books.DivergentApprox, rep.Books.DivergentAnomaly)

	// A truncated stream is a truncated measurement: everything above still describes the part
	// that was read, but the run must not pass as a full day.
	if rep.Truncated {
		t.Errorf("stream ended mid frame (%s): incomplete download?", rep.ParseError)
	}
	// The pass criterion. Divergences with a counted cause (the X and C approximations, the pre
	// open crossed book, oracle mismatches) are quantified in the report; a divergence on a
	// symbol none of those touched has no excuse and is a matching or bookkeeping bug.
	if rep.Books.DivergentClean > 0 {
		t.Errorf("%d symbols diverge from the reference book with no known cause: %v",
			rep.Books.DivergentClean, rep.Books.CleanDivergent)
	}
}
