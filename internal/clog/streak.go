package clog

import "time"

// Streaks: what a failure that repeats is allowed to say.
//
// The reason is one screen of the demo cell's log. The cell stopped, and everything that talks
// to it went on asking anyway, at its own cadence, one line per attempt:
//
//	clobbersim: taker on RAIN-BA-0831: Get ".../book?depth=2": dial tcp 127.0.0.1:8080: connect: connection refused
//	clobbersim: maker on TEMP-BA-0831: Post ".../orders": dial tcp 127.0.0.1:8080: connect: connection refused
//	clobbersim: maker on GEMS-PLAY: Post ".../orders/cancel_all": dial tcp 127.0.0.1:8080: connect: connection refused
//	... (the same three, forever, at two per second)
//
// Every line is true and the set of them is useless: the event worth knowing is "the cell went
// away at 21:01:19 and came back at 21:04:02", and it is spelled out nowhere. Worse, the volume
// buries the lines that DO carry news, and all of it was at info, so nothing could be filtered
// on level either.
//
// A Streak is the counter that fixes it. A loop reports every failed pass to Fail and every good
// one to Recovered, and the two decide what gets written: the first failure speaks, the repeats
// are counted in silence, one line every Quiet says it is still going and at what count, and the
// recovery says how long the outage lasted and how many passes it ate. The escalation is the
// shipper's, already in the code (DECISIONS 2026-08-26): a first failure is a warning, because
// one refused pass is normal and self healing, while the same failure still going a full quiet
// window later is a real outage and reads as an error.
//
// Not safe for concurrent use, which costs nothing: a streak belongs to one loop, and every loop
// here is sequential inside a pass. Give each independent thing its own (one per bot, per market)
// so that one dead market does not silence another.

// DefaultStreakQuiet is how long a streak stays quiet between lines. A minute: long enough that
// a two-per-second loop writes one line rather than a hundred and twenty, short enough that an
// operator watching a terminal sees the thing is still broken without waiting for the recovery.
const DefaultStreakQuiet = time.Minute

// Streak is the state of one repeating failure: how many, since when, and of what shape.
type Streak struct {
	// Quiet overrides DefaultStreakQuiet.
	Quiet time.Duration
	// Clock is where the streak reads the time, time.Now by default. Tests set it; nothing
	// else does.
	Clock func() time.Time

	n     int
	first time.Time
	said  time.Time
	sig   string
}

// Repeat is what Fail decided about one failure: whether it is worth a line, how loud, and the
// two numbers that turn a repeated line into an outage (how many, and for how long).
type Repeat struct {
	// Say is whether this particular failure should write a line. False is the common case
	// inside a streak, and the whole point.
	Say bool
	// Level is the level that line should be written at: warn for the first, error once the
	// failure has survived a quiet window.
	Level Level
	// N is how many failures the streak holds, this one included.
	N int
	// Since is how long the streak has been running.
	Since time.Duration
	// First reports whether this failure opened the streak, either because nothing was
	// failing or because this failure has a different shape from the one before it.
	First bool
}

func (s *Streak) now() time.Time {
	if s.Clock == nil {
		return time.Now()
	}
	return s.Clock()
}

func (s *Streak) quiet() time.Duration {
	if s.Quiet <= 0 {
		return DefaultStreakQuiet
	}
	return s.Quiet
}

// Fail records one failed pass and reports what it is allowed to say.
//
// signature is what makes two failures "the same failure": pass the error's text, which for the
// failures that actually repeat (a refused connection, a closed database, a 401) is stable and
// carries the endpoint. A failure whose shape differs from the one before it always speaks, at
// warn, and starts its own count, because a NEW way of failing is news even in the middle of an
// outage. Two failures alternating is the one case that beats the collapse, and a loop flapping
// between two distinct faults is worth the two lines.
func (s *Streak) Fail(signature string) Repeat {
	now := s.now()
	first := s.n == 0 || signature != s.sig
	if first {
		s.n, s.first, s.sig = 0, now, signature
	}
	s.n++
	r := Repeat{N: s.n, Since: now.Sub(s.first), First: first}
	switch {
	case first:
		r.Say, r.Level = true, LevelWarn
	case now.Sub(s.said) >= s.quiet():
		r.Say, r.Level = true, LevelError
	}
	if r.Say {
		s.said = now
	}
	return r
}

// Recovered ends a streak. It reports how many passes the failure ate and how long it lasted,
// and whether there was a streak at all: a loop calls this after every good pass, and only the
// pass that ends an outage writes the line that closes it.
func (s *Streak) Recovered() (n int, since time.Duration, ok bool) {
	if s.n == 0 {
		return 0, 0, false
	}
	n, since = s.n, s.now().Sub(s.first)
	s.n, s.sig, s.said = 0, "", time.Time{}
	return n, since, true
}

// Failing reports whether a streak is open, for the callers that decide something else from it
// (a bot that stops placing while the cell is away, a gauge).
func (s *Streak) Failing() bool { return s.n > 0 }

// N is how many failures the open streak holds, zero when nothing is failing.
func (s *Streak) N() int { return s.n }
