package main

import (
	"strings"
	"testing"
	"time"
)

func fills(qtys ...string) orderAck {
	ack := orderAck{ID: "ord_x", Status: "filled"}
	for _, q := range qtys {
		ack.Fills = append(ack.Fills, wireFill{Qty: q})
	}
	return ack
}

// One window, every outcome an order can have, and the line it produces. The order of the markets
// is sorted rather than map order, because a line whose fields move around between minutes is a
// line nobody can diff.
func TestStatsWindow(t *testing.T) {
	s := newStats(time.Minute)
	for i := 0; i < 4; i++ {
		s.record("GEMS-PLAY", fills("3", "2"), nil)
	}
	s.record("GEMS-PLAY", orderAck{}, &apiError{Status: 422, Code: "insufficient_balance"})
	s.record("GEMS-PLAY", orderAck{}, errUnanswered{})
	s.record("SOL-ADA", fills("0.5"), nil)
	s.record("RAIN-BA", orderAck{ID: "ord_y", Status: "open"}, nil)

	// A window of exactly ten seconds, so the rate is a number the test can name.
	s.since = time.Now().Add(-10 * time.Second)
	line := s.window()

	for _, want := range []string{
		"10s:",
		"GEMS-PLAY 6 orders, 8 fills (0.80/s), 20 qty, 1 refused, 1 unanswered",
		"RAIN-BA 1 orders, 0 fills (0.00/s), 0 qty",
		"SOL-ADA 1 orders, 1 fills (0.10/s), 0.5 qty",
	} {
		if !strings.Contains(line, want) {
			t.Errorf("window line is missing %q:\n%s", want, line)
		}
	}
	if strings.Index(line, "GEMS-PLAY") > strings.Index(line, "RAIN-BA") {
		t.Errorf("markets are not in sorted order:\n%s", line)
	}

	// The window resets with the line: two consecutive reports never count one order twice.
	if next := s.window(); !strings.Contains(next, "no orders placed") {
		t.Errorf("the window did not reset: %s", next)
	}

	// A summed quantity is a float, and a float sum shows its tail: 0.003 seven times over reads
	// 0.021000000000000005 at full precision, which is true and useless.
	var sum float64
	for i := 0; i < 7; i++ {
		sum += 0.003
	}
	if got := formatQty(sum); got != "0.021" {
		t.Errorf("formatQty(%v) = %s", sum, got)
	}
}

// An instance that has never seen an order says nothing: the corridor's unit runs an animate that
// never places beside the cross maker that does, and two lines a minute where one is permanently
// empty is how a heartbeat stops being read.
func TestStatsIsQuietUntilTheFirstOrder(t *testing.T) {
	s := newStats(time.Minute)
	if line := s.window(); line != "" {
		t.Fatalf("a stats that never saw an order reported %q", line)
	}
	s.record("GEMS-PLAY", fills("1"), nil)
	if line := s.window(); !strings.Contains(line, "GEMS-PLAY 1 orders") {
		t.Fatalf("the first window reads %q", line)
	}
	if line := s.window(); !strings.Contains(line, "no orders placed") {
		t.Fatalf("after the first order, silence is news: %q", line)
	}
}

// The heartbeat. Silence is the shape the 2026-08-30 failure had (bots alive, nothing placed for
// seventeen hours), so a window with nothing in it has to say so rather than print nothing.
func TestStatsHeartbeat(t *testing.T) {
	if got := formatWindow(time.Minute, map[string]*tally{}); !strings.HasSuffix(got, "no orders placed") {
		t.Fatalf("an empty window reads %q", got)
	}
	// A market that was quiet this window is not a market to report on; the heartbeat is.
	quiet := map[string]*tally{"GEMS-PLAY": {}}
	if got := formatWindow(time.Minute, quiet); !strings.HasSuffix(got, "no orders placed") {
		t.Fatalf("a window with a quiet market reads %q", got)
	}
}

// A nil stats is what every test that builds a client by hand gets, and it must not panic: the
// counting is a log feature, never a condition of placing an order.
func TestStatsNilIsSafe(t *testing.T) {
	var s *stats
	s.record("GEMS-PLAY", fills("1"), nil)
}

func TestAccountSummary(t *testing.T) {
	balances := map[string]wireBalance{
		"PLAY": {Currency: "PLAY", Total: "100000.00"},
		"GEMS": {Currency: "GEMS", Total: "99798.260000"},
	}
	markets := []wireMarket{
		{Symbol: "RAIN-BA-0831", Kind: "binary"},
		{Symbol: "GEMS-PLAY", Kind: "pair"},
	}
	got := accountSummary("maker", "acc_h7TDkfwxwQDj", balances, markets)
	want := "maker acc_h7TDkfwxwQDj: 99798.26 GEMS | 100000 PLAY; bots: GEMS-PLAY (pair), RAIN-BA-0831 (binary)"
	if got != want {
		t.Fatalf("account summary:\n got %s\nwant %s", got, want)
	}

	// The two degenerate shapes, both of which are real: a balances read that failed, and a first
	// pass that found no open market to put a bot on.
	if got := accountSummary("taker", "acc_x", nil, markets); !strings.Contains(got, "no balances yet") {
		t.Errorf("a failed balances read reads %q", got)
	}
	if got := accountSummary("taker", "acc_x", balances, nil); !strings.HasSuffix(got, "bots: none") {
		t.Errorf("an environment with no market to quote reads %q", got)
	}
}

// errUnanswered stands in for a transport error: no answer at all, which is a different fact about
// the box than the engine refusing an order.
type errUnanswered struct{}

func (errUnanswered) Error() string { return "connection refused" }
