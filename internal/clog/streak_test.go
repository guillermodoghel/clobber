package clog_test

import (
	"bytes"
	"errors"
	"testing"
	"time"

	"github.com/clobberhq/clobber/internal/clog"
)

// clock is a hand wound time source: a streak's whole behaviour is "what may this say, given how
// long it has been going", so the tests move time rather than spend it.
type clock struct{ t time.Time }

func (c *clock) now() time.Time      { return c.t }
func (c *clock) add(d time.Duration) { c.t = c.t.Add(d) }

// The failure that repeats twice a second for three minutes writes three lines, not four hundred:
// the first, one per quiet window while it lasts, and the one that says it is over.
func TestAStreakSpeaksOnceThenCountsInSilence(t *testing.T) {
	c := &clock{t: time.Unix(1756000000, 0)}
	s := &clog.Streak{Quiet: time.Minute, Clock: c.now}

	const refused = `Post "http://127.0.0.1:8080/v1/orders": connection refused`
	first := s.Fail(refused)
	if !first.Say || first.Level != clog.LevelWarn || !first.First || first.N != 1 {
		t.Fatalf("the first failure has to speak, once, as a warning: %+v", first)
	}

	said := 0
	for i := 0; i < 3*60*2; i++ { // three minutes at two passes a second
		c.add(500 * time.Millisecond)
		if r := s.Fail(refused); r.Say {
			said++
			if r.Level != clog.LevelError {
				t.Fatalf("a failure still going a quiet window later is an error, not %v", r.Level)
			}
		}
	}
	if said != 3 {
		t.Fatalf("a three minute outage wrote %d lines after the first, want one per minute", said)
	}

	n, since, ok := s.Recovered()
	if !ok || n != 361 || since != 3*time.Minute {
		t.Fatalf("the recovery has to say how big the outage was: n=%d since=%s ok=%v", n, since, ok)
	}
	if _, _, ok := s.Recovered(); ok {
		t.Fatal("a second good pass must not write a second recovery line")
	}
	if s.Failing() || s.N() != 0 {
		t.Fatal("the streak is still open after recovering")
	}
}

// A different way of failing is news even in the middle of an outage, so it speaks immediately
// and starts its own count.
func TestANewFailureShapeAlwaysSpeaks(t *testing.T) {
	c := &clock{t: time.Unix(1756000000, 0)}
	s := &clog.Streak{Quiet: time.Minute, Clock: c.now}
	s.Fail("connection refused")
	c.add(time.Second)
	if r := s.Fail("connection refused"); r.Say {
		t.Fatal("the same failure a second later must stay quiet")
	}
	c.add(time.Second)
	r := s.Fail("401 unauthorized")
	if !r.Say || !r.First || r.N != 1 || r.Level != clog.LevelWarn {
		t.Fatalf("a new failure shape has to speak and start its own count: %+v", r)
	}
}

// The streak drives the level of a run's failure line, which is the only reason FailAt exists.
func TestAStreakEscalatesARunsFailureLine(t *testing.T) {
	var buf bytes.Buffer
	c := &clock{t: time.Unix(1756000000, 0)}
	s := &clog.Streak{Quiet: time.Minute, Clock: c.now}
	r := &clog.Routine{Name: "taker", Steps: 2, Mark: "🎯", Log: clog.New(&buf, clog.Options{Level: clog.LevelInfo})}

	err := errors.New("connection refused")
	for i := 0; i < 2; i++ {
		run := r.Start("interval")
		run.Next("order")
		rep := s.Fail(err.Error())
		if rep.Say {
			run.FailAt(rep.Level, err, "taker: the order was refused", clog.F("failures", rep.N))
		}
		c.add(2 * time.Minute)
	}

	got := lines(t, &buf)
	if len(got) != 2 {
		t.Fatalf("wrote %d lines, want the first and the one a quiet window later: %s", len(got), buf.String())
	}
	if got[0]["level"] != "warn" || got[1]["level"] != "error" {
		t.Fatalf("levels are %v then %v, want warn then error", got[0]["level"], got[1]["level"])
	}
	if got[0]["message"] != "❌ 1/2 taker: the order was refused" {
		t.Fatalf("a streaked failure keeps the shape of every other failure line: %q", got[0]["message"])
	}
	if got[1]["failures"] != float64(2) {
		t.Fatalf("the escalated line does not carry the count: %v", got[1])
	}
}

// The zero value works: a caller that never set Quiet or Clock gets the default window and the
// real clock, and nothing needs a constructor.
func TestTheZeroStreakWorks(t *testing.T) {
	var s clog.Streak
	if r := s.Fail("boom"); !r.Say || r.Level != clog.LevelWarn {
		t.Fatalf("the zero streak swallowed the first failure: %+v", r)
	}
	if r := s.Fail("boom"); r.Say {
		t.Fatal("the zero streak has no quiet window")
	}
}
