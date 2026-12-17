package gateway

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"
)

// TestCloseReportsWhatEachPhaseCost (CLO-186): Close keeps what every one of its waits cost,
// so a retiring slot's drain can say which wait a slow release spent its time in, and the
// in-flight count reads zero once nothing stands between admission and its answer. A second
// Close changes nothing: the report is the first close's.
func TestCloseReportsWhatEachPhaseCost(t *testing.T) {
	g, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if rep := g.CloseReport(); rep != (CloseReport{}) {
		t.Fatalf("a report before Close: %+v", rep)
	}
	if _, err := g.CreateTenant(context.Background(), "ten_close_report"); err != nil {
		t.Fatal(err)
	}
	if n := g.InflightSubmits(); n != 0 {
		t.Fatalf("in-flight submits with nothing in flight: %d", n)
	}
	if err := g.Close(); err != nil {
		t.Fatal(err)
	}
	rep := g.CloseReport()
	if rep.TotalMs <= 0 || rep.JournalMs <= 0 {
		t.Fatalf("a close with no total or no journal phase: %+v", rep)
	}
	if rep.InflightSubmits != 0 {
		t.Fatalf("in-flight submits at close with nothing in flight: %+v", rep)
	}
	sum := rep.SubmissionsMs + rep.PumpMs + rep.AppendersMs + rep.SenderMs + rep.LinkMs + rep.LocalMs + rep.JournalMs
	if sum > rep.TotalMs+1 {
		t.Fatalf("the phases add up to more than the total: %+v", rep)
	}
	if err := g.Close(); err != nil {
		t.Fatal(err)
	}
	if again := g.CloseReport(); again != rep {
		t.Fatalf("a second Close changed the report:\n%+v\n%+v", rep, again)
	}
}

// TestCloseSaysWhatItIsWaitingOn (CLO-186): a Close that waits longer than closeWatchdogEvery
// narrates the wait through the gateway's log, naming the phase and the counts, and the
// report afterwards charges the time to that phase. testCallbackDelay stands in for a slow
// fsync under one in-flight submit, which is what a retiring slot waits on.
func TestCloseSaysWhatItIsWaitingOn(t *testing.T) {
	g, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := g.CreateTenant(context.Background(), "ten_close_watchdog"); err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var lines []string
	g.log = func(format string, args ...any) {
		mu.Lock()
		defer mu.Unlock()
		lines = append(lines, fmt.Sprintf(format, args...))
	}
	g.testCallbackDelay = 3 * closeWatchdogEvery
	done := make(chan error, 1)
	go func() {
		_, err := g.MintKey(context.Background(), "ten_close_watchdog", RoleTrading, false)
		done <- err
	}()
	// Let the submit reach its append, so Close finds it in flight.
	deadline := time.Now().Add(2 * time.Second)
	for g.InflightSubmits() == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if err := g.Close(); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatalf("the submit that Close waited on: %v", err)
	}
	rep := g.CloseReport()
	if rep.InflightSubmits != 1 {
		t.Fatalf("Close should have found one submit in flight: %+v", rep)
	}
	if rep.SubmissionsMs < ms(2*closeWatchdogEvery) {
		t.Fatalf("the wait should be charged to the submissions phase: %+v", rep)
	}
	mu.Lock()
	defer mu.Unlock()
	var said int
	for _, l := range lines {
		if strings.Contains(l, "close: still waiting in phase submissions") && strings.Contains(l, "1 submits in flight") {
			said++
		}
	}
	if said == 0 {
		t.Fatalf("Close waited %.0f ms and never said what on:\n%s", rep.SubmissionsMs, strings.Join(lines, "\n"))
	}
}
