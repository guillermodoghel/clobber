package main

// The step counter and the trigger, for the loops in this binary that repeat forever.
//
// Copied from clobberd's internal/clog (routine.go there) rather than imported, for the reason
// log.go's level ladder is copied: sim_test.go's import test forbids this binary from depending
// on anything of the platform, and that rule is what makes clobbersim honest dogfooding. So the
// vocabulary is duplicated on purpose and kept deliberately identical, because an operator
// reading both logs in one New Relic query should not have to learn two shapes.
//
// What it is for. A line that repeats forever has to answer "why is this here again" by itself.
// `faucet: acc_LP2i1xEJ9jZQ topped up: PLAY +75394.09 from 24605.91 (level 100000)` says what
// happened and nothing about why: not that a pass runs every 30 seconds, not that a refused
// order can ask for one out of band, not that an account is only refilled once it has fallen
// under a quarter of the level, and above all not that the bots burned that 75,394.09 in the
// time since the last one. With those, the line stops being a mystery that recurs and becomes a
// drain rate, which is a number somebody can act on.

import (
	"fmt"
	"time"
)

// routine is one repeating loop in this process: a name, how many steps a pass has, and a glyph
// per step.
type routine struct {
	name   string
	steps  int
	mark   string
	glyphs map[string]string
	logf   func(string, ...any)
}

// pass is one run of a routine, from one trigger.
type pass struct {
	r       *routine
	trigger string
	step    int
	name    string
	started time.Time
}

func (r *routine) start(trigger string) *pass {
	if r == nil {
		return nil
	}
	return &pass{r: r, trigger: trigger, started: time.Now()}
}

// A nil *pass is a working no-op, the way a nil *clog.Run is: a bot's shutdown sweep runs
// outside any cycle, and a test drives one call with no choreography around it. Neither should
// have to guard, and neither should panic.

// at moves the counter: the pass is now at step n, called name.
func (u *pass) at(n int, name string) *pass {
	if u == nil {
		return nil
	}
	u.step, u.name = n, name
	return u
}

// announce is the line before step 1: what is about to happen and what set it off. Every loop
// here runs on a cadence measured in seconds, so this is a debug line at every call site; it is
// the place the cadence and the rule are written down for whoever turns the level up.
func (u *pass) announce(format string, args ...any) {
	if u == nil {
		return
	}
	debugf(u.r.logf, "%s %s [%s]: %s", u.r.mark, u.r.name, u.trigger, fmt.Sprintf(format, args...))
}

// say writes one line of the pass at info, with the glyph and the fraction in front of the words
// the line already said, so anything that greps for those words keeps working.
func (u *pass) say(format string, args ...any) {
	if u == nil {
		return
	}
	u.r.logf("%s %s", u.prefix(), fmt.Sprintf(format, args...))
}

// note is say at debug, for the steps a healthy pass takes silently.
func (u *pass) note(format string, args ...any) {
	if u == nil {
		return
	}
	debugf(u.r.logf, "%s %s", u.prefix(), fmt.Sprintf(format, args...))
}

// fail reports one step that did not work. The pass is a loop, so this ends one pass and not the
// process, and the line has to say how far into it the failure was.
func (u *pass) fail(format string, args ...any) {
	if u == nil {
		return
	}
	u.r.logf("❌ %d/%d %s", u.step, u.r.steps, fmt.Sprintf(format, args...))
}

func (u *pass) prefix() string {
	if u == nil {
		return ""
	}
	glyph := u.r.glyphs[u.name]
	if glyph == "" {
		glyph = u.r.mark
	}
	if u.step <= 0 {
		return glyph
	}
	return fmt.Sprintf("%s %d/%d", glyph, u.step, u.r.steps)
}

// done is the other half of announce: the line that says the pass finished rather than stopped.
// It moves the counter to the last step, so the fraction reads m/m whatever the steps did.
func (u *pass) done(format string, args ...any) {
	if u == nil {
		return
	}
	u.at(u.r.steps, "done")
	u.r.logf("%s %s", u.prefix(), fmt.Sprintf(format, args...))
}

// doneAt is done at a chosen level, for the loops that close their bracket quietly: a maker
// requoting every second cannot afford an info line per pass, and a bracket nobody can afford is
// a bracket nobody writes.
func (u *pass) doneAt(l level, format string, args ...any) {
	if u == nil {
		return
	}
	u.at(u.r.steps, "done")
	atf(u.r.logf, l, "%s %s", u.prefix(), fmt.Sprintf(format, args...))
}

// failAt is fail at a chosen level, which is what lets a streak decide how loud a repeated
// failure is.
func (u *pass) failAt(l level, format string, args ...any) {
	if u == nil {
		return
	}
	atf(u.r.logf, l, "❌ %d/%d %s", u.step, u.r.steps, fmt.Sprintf(format, args...))
}

// Streaks: what a failure that repeats is allowed to say.
//
// Copied from internal/clog/streak.go, for the reason the rest of this file is copied, and it is
// the piece this binary needed most. The demo cell stopped for three minutes and both bots on
// each of five markets went on asking anyway, one line per attempt, all at info:
//
//	clobbersim: maker on TEMP-BA-0831: Post ".../orders": dial tcp: connection refused
//	clobbersim: taker on RAIN-BA-0831: Get ".../book?depth=2": dial tcp: connection refused
//	... (the same handful, forever, at two per second)
//
// Every line true, the set of them useless, and the event worth knowing (the cell went away at
// 21:01:19 and came back at 21:04:02) spelled out nowhere.
//
// One streak per bot per market: a dead market must not silence a live one. Not safe for
// concurrent use, which costs nothing, since each bot's cycle is sequential.
type streak struct {
	// quiet is how long the streak stays silent between lines once it has spoken. Zero means
	// defaultStreakQuiet.
	quiet time.Duration
	// now is where the streak reads the time; nil means time.Now. Tests set it.
	now func() time.Time

	n     int
	first time.Time
	said  time.Time
	sig   string
}

// defaultStreakQuiet matches clog.DefaultStreakQuiet: long enough that a two-per-second loop
// writes one line a minute rather than a hundred and twenty, short enough that somebody watching
// a terminal sees the thing is still broken before it fixes itself.
const defaultStreakQuiet = time.Minute

// repeat is what fail decided about one failure.
type repeat struct {
	say   bool
	level level
	n     int
	since time.Duration
	first bool
}

func (s *streak) clock() time.Time {
	if s.now == nil {
		return time.Now()
	}
	return s.now()
}

// fail records one failed attempt, keyed by signature (the error's text, which for the failures
// that actually repeat is stable and names the endpoint). A failure of a different shape always
// speaks and starts its own count, because a new way of failing is news even mid-outage.
func (s *streak) fail(signature string) repeat {
	now := s.clock()
	first := s.n == 0 || signature != s.sig
	if first {
		s.n, s.first, s.sig = 0, now, signature
	}
	s.n++
	r := repeat{n: s.n, since: now.Sub(s.first), first: first}
	q := s.quiet
	if q <= 0 {
		q = defaultStreakQuiet
	}
	switch {
	case first:
		r.say, r.level = true, levelWarn
	case now.Sub(s.said) >= q:
		// Still going a whole quiet window later is an outage, not a blip.
		r.say, r.level = true, levelError
	}
	if r.say {
		s.said = now
	}
	return r
}

// recovered ends a streak, reporting how many attempts it ate and how long it lasted. Only the
// attempt that ends an outage writes the line that closes it.
func (s *streak) recovered() (n int, since time.Duration, ok bool) {
	if s.n == 0 {
		return 0, 0, false
	}
	n, since = s.n, s.clock().Sub(s.first)
	s.n, s.sig, s.said = 0, "", time.Time{}
	return n, since, true
}

// announceAt is announce at a chosen level, for the one process here that runs once rather than
// forever: an operator who starts this binary is watching it come up, and a bracket they cannot
// see at the default level is a bracket that does not exist for them.
func (u *pass) announceAt(l level, format string, args ...any) {
	if u == nil {
		return
	}
	atf(u.r.logf, l, "%s %s [%s]: %s", u.r.mark, u.r.name, u.trigger, fmt.Sprintf(format, args...))
}

// failure is an error that names the step it happened on, for a process whose CALLER decides how
// loud a failure is. The setup loop retries every thirty seconds against a cell that may not be
// up yet, and it holds the streak; this pass only knows which of its five steps did not work, so
// it puts that in the error and writes no line at all.
func (u *pass) failure(format string, args ...any) error {
	err := fmt.Errorf(format, args...)
	if u == nil {
		return err
	}
	return fmt.Errorf("%d/%d %w", u.step, u.r.steps, err)
}

// animateSteps is what this binary does before its first quote, against one environment.
//
//	1 currencies  the scales every price and size on the wire is built from
//	2 accounts    the maker's and the taker's, minted fresh per run
//	3 faucet      the loop that holds both at the bankroll for as long as the bots run
//	4 stats       the activity window, which is also the heartbeat of a healthy sim
//	5 discovery   the first pass: what is open, and a maker and a taker on each of them
//
// At info, unlike every loop in this binary: this happens once, an operator is watching it, and
// until now the only evidence that it had worked was an order going through.
const animateSteps = 5

func animateRoutine(logf func(string, ...any)) *routine {
	return &routine{
		name:  "animate",
		steps: animateSteps,
		mark:  "🤖",
		glyphs: map[string]string{
			"currencies": "💱", "accounts": "👛", "faucet": "🚰", "stats": "📊", "done": "✅",
		},
		logf: logf,
	}
}

// discoverySteps is what one discovery pass is made of: what is open, a maker and a taker on
// anything new, and the bots of a market that closed wound down. The bracket is at debug (it
// repeats on the discovery interval for the life of the process) but the lines that say a bot
// started or stopped stay at info, because those are the ones that explain the tape.
const discoverySteps = 3

func discoveryRoutine(logf func(string, ...any)) *routine {
	return &routine{
		name:   "discovery",
		steps:  discoverySteps,
		mark:   "🔭",
		glyphs: map[string]string{"markets": "🔭", "spawn": "🤖", "reap": "🧹", "done": "✅"},
		logf:   logf,
	}
}
