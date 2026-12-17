package gateway

import (
	"context"
	"fmt"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/clobberhq/clobber/engine"
	"github.com/clobberhq/clobber/internal/boundary"
)

// demoteFakeEngine answers QueryDemote after delay, WasActive as configured, and refuses
// everything else with an UnknownQueryError: demoteRetiring only ever sends QueryDemote, so
// that is all this needs to answer.
type demoteFakeEngine struct {
	delay     time.Duration
	wasActive bool
}

func (f *demoteFakeEngine) Submit(context.Context, engine.Command) ([]engine.Event, error) {
	return nil, nil
}

func (f *demoteFakeEngine) Query(_ context.Context, kind boundary.QueryKind, payload []byte) ([]byte, error) {
	if kind != boundary.QueryDemote {
		return nil, &boundary.UnknownQueryError{Kind: kind}
	}
	if f.delay > 0 {
		time.Sleep(f.delay)
	}
	return EncodeDemoteResp(nil, DemoteResp{WasActive: f.wasActive}), nil
}

// dialFakeEngine wires a *boundary.Client to eng over an in-memory pipe, exactly the shape
// demoteRetiring is handed by switchTo (a live connection to the retiring slot).
func dialFakeEngine(t *testing.T, eng boundary.Engine) *boundary.Client {
	t.Helper()
	server, client := net.Pipe()
	go func() { _ = boundary.ServeConn(server, eng) }()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c, err := boundary.Dial(ctx, client)
	if err != nil {
		t.Fatalf("dialing the fake engine: %v", err)
	}
	t.Cleanup(func() { c.Close() })
	return c
}

// TestDemoteRetiringDoesNotWaitPastItsBound is CLO-172's landing test: the placement bug was
// that switchTo's onRetire ran the Demote call to completion, unbounded, and on a busy cell
// that call alone (the retiring slot reopening its journal reader synchronously) cost ~185 ms,
// which is 98% of a handover's held window (docs/measurements/
// 2026-09-04-handover-phase-split.md). demoteRetiring is what onRetire calls now: this pins
// that a slot slower than demoteWait no longer gets to decide how long the caller waits.
func TestDemoteRetiringDoesNotWaitPastItsBound(t *testing.T) {
	slow := &demoteFakeEngine{delay: 10 * demoteWait, wasActive: true}
	c := dialFakeEngine(t, slow)

	var logged []string
	log := func(format string, args ...any) { logged = append(logged, fmt.Sprintf(format, args...)) }

	start := time.Now()
	demoted := demoteRetiring(c, "unix:///slow-slot.sock", log)
	elapsed := time.Since(start)

	// The bound is demoteWait; give the select and the scheduler some room without letting a
	// regression back to the unbounded wait (10x demoteWait, above) pass unnoticed.
	if elapsed > demoteWait*3 {
		t.Fatalf("demoteRetiring waited %s for a slot answering in %s, want at most about %s",
			elapsed, slow.delay, demoteWait)
	}
	if demoted {
		t.Fatalf("demoteRetiring reported demoted=true before the slow slot ever answered")
	}
	if len(logged) != 1 || !strings.Contains(logged[0], "did not answer inside") {
		t.Fatalf("demoteRetiring logged %v, want one line about not answering inside the bound", logged)
	}
}

// TestDemoteRetiringReportsWhatTheSlotSaid is the fast-path complement: a slot that answers
// well inside demoteWait still gets its answer reported, both when it says it was active and
// when it says it was not (already warm).
func TestDemoteRetiringReportsWhatTheSlotSaid(t *testing.T) {
	for _, wasActive := range []bool{true, false} {
		fast := &demoteFakeEngine{wasActive: wasActive}
		c := dialFakeEngine(t, fast)

		var logged []string
		log := func(format string, args ...any) { logged = append(logged, fmt.Sprintf(format, args...)) }

		start := time.Now()
		demoted := demoteRetiring(c, "unix:///fast-slot.sock", log)
		elapsed := time.Since(start)

		if elapsed >= demoteWait {
			t.Fatalf("demoteRetiring took %s answering a fast slot, want well under demoteWait (%s)", elapsed, demoteWait)
		}
		if demoted != wasActive {
			t.Fatalf("demoteRetiring reported %v, want the slot's own answer (%v)", demoted, wasActive)
		}
		if len(logged) != 0 {
			t.Fatalf("demoteRetiring logged %v for a demote that answered cleanly", logged)
		}
	}
}

// TestDemoteRetiringLogsAndSurvivesADeadConnection is the third leg: a connection that fails
// outright (as one about to be closed by switchTo could, in the unbounded-wait window this
// bound also protects against) is logged and reported false, never panics, never blocks past
// demoteWait.
func TestDemoteRetiringLogsAndSurvivesADeadConnection(t *testing.T) {
	server, client := net.Pipe()
	go func() { _ = boundary.ServeConn(server, &demoteFakeEngine{wasActive: true}) }()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c, err := boundary.Dial(ctx, client)
	if err != nil {
		t.Fatalf("dialing the fake engine: %v", err)
	}
	// Dead before demoteRetiring ever sends anything on it: exactly what an old connection
	// looks like the instant after switchTo's own close beats a slow reply to the punch.
	c.Close()
	<-c.Done()

	var logged []string
	log := func(format string, args ...any) { logged = append(logged, fmt.Sprintf(format, args...)) }

	start := time.Now()
	demoted := demoteRetiring(c, "unix:///dead-slot.sock", log)
	elapsed := time.Since(start)

	if elapsed >= demoteWait {
		t.Fatalf("demoteRetiring took %s on an already-dead connection, want it to fail at once", elapsed)
	}
	if demoted {
		t.Fatalf("demoteRetiring reported demoted=true over a dead connection")
	}
	if len(logged) != 1 || !strings.Contains(logged[0], "failed") {
		t.Fatalf("demoteRetiring logged %v, want one line about the demote failing", logged)
	}
}
