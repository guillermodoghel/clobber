package clog

import (
	"fmt"
	"time"
)

// Routines: the background loops, and how they narrate themselves.
//
// A cell writes very few info lines in a quiet hour, and almost all of them come from a handful
// of loops nobody starts by hand: the snapshotter, the shipper, the retention sweeper, the
// simulator's faucet. Read as a stream they were a list of unrelated facts:
//
//	retention: hourly rollup
//	retention: trimmed
//	snapshot started
//	snapshot written
//	snapshot shipped: 00000000000018064424.snap (seq 18064424, 363.8 MB in 3.7 s)
//	local snapshot pruned, the bucket holds it: 00000000000018021335.snap (363.8 MB)
//
// Six lines, three routines, two cadences, and nothing on any line says which routine it belongs
// to, how far through that routine is, or what set it off. An operator who has not read the
// source cannot tell that the first two are one hourly sweep, that the next two are one hourly
// snapshot, that the last two are two different five second shipping passes picking up after it,
// or that any of them are periodic at all rather than a reaction to something that happened.
//
// So every loop that logs declares itself here: a name, how many steps one run takes, and a
// glyph per step. Then each run says what triggered it, and every line it writes carries where
// in the run it came from:
//
//	🧹 retention: the hourly sweep, trades past 24h0m0s and account rows past 6h0m0s
//	🧮 7/8 retention: hourly rollup
//	✅ 8/8 retention: trimmed
//	📸 snapshot: 1h0m2s since seq 18021335 (a minute ticker checks; due every 1h0m0s or 10000000 commands)
//	🧮 1/4 ledger proved, nothing encodes until it is
//	✍️ 2/4 snapshot started
//	💾 3/4 snapshot written
//	✅ 4/4 snapshot done, the shipper puts it in the bucket on its next pass
//	📤 1/3 snapshot shipped: 00000000000018064424.snap (seq 18064424, 363.8 MB in 3.7 s)
//	🧹 3/3 local snapshot pruned, the bucket holds it: 00000000000018021335.snap (363.8 MB)
//
// A run is BRACKETED: Announce opens it and Done closes it. The pair is what makes a process
// readable without knowing its steps, because the two questions an operator actually has are
// "did this finish" and "how long did it take", and a run that only writes its steps answers
// neither. A pass that announces and then goes quiet reads exactly like a pass that hung, which
// is how a 119 second stop and a stop that was never going to finish came to look identical
// (KNOWN-ISSUES 16).
//
// The counter is the idea the migration choreography already uses (controlplane/migrate.go, its
// "4/9" while somebody watches their maintenance window): the eye finds a glyph and a fraction
// before it finds a word, and a fraction says whether a thing is finished without the reader
// having to know the step names. The trigger is the other half, and the half a repeating line
// needs most: "why is this here again" has to be answerable from the line, because the
// alternative is reading the source, and whoever is reading the log at 3am will not.
//
// The message keeps the words it had. A glyph and a fraction go in FRONT of the existing text
// and nothing is renamed, so every monitor, saved query and runbook grep that matched "snapshot
// written" still matches it. The step's short name is a field, not part of the sentence.
//
// Field vocabulary, shared with the rest of the package:
//
//	routine     which loop wrote the line (snapshot, retention, ship, faucet)
//	trigger     what started this run (interval, commands, shutdown, cadence, asked, boot)
//	step        which step of the run, 1 based
//	steps       how many steps the run has, so step/steps is a fraction
//	name        the step's own short name
//	elapsed_ms  wall clock since the run started, on every line of it

// doneStep is the name the closing step carries, and doneGlyph the shape it wears when the
// routine has not given it one of its own. Named rather than spelled at each call site because
// a facet on name=done is how a query asks "which runs finished".
const (
	doneStep  = "done"
	doneGlyph = "✅"
)

// Field is one extra key on a routine's line: the count, the size or the age that makes that
// particular step worth reading. Same shape, and the same reason, as the migration's logField.
type Field struct {
	K string
	V any
}

// F builds a Field. Short on purpose: these come several to a call.
func F(k string, v any) Field { return Field{k, v} }

// Routine describes one background loop. Declared next to the loop it describes, so the step
// names and the count live where somebody changing the loop will see them.
type Routine struct {
	// Name is the routine's own name and the value of the routine field: one word, lowercase,
	// stable, because monitors get built on it.
	Name string
	// Steps is how long one run is. It is what turns a line into a fraction.
	Steps int
	// Glyphs gives each step name a shape. A step with no entry of its own wears Mark.
	Glyphs map[string]string
	// Mark is the glyph the announce line wears, and the fallback for an unlisted step.
	Mark string
	// Log is where the routine reports itself. The zero value is a working no-op, so a routine
	// built without composition (a test, a drill) stays silent rather than nil panicking.
	Log Logger
}

// Run is one execution of a routine, from one trigger. Not safe for concurrent use, which costs
// nothing: a run is one pass of one loop, and every loop here is sequential inside a pass. A nil
// *Run is a working no-op, so an offline caller can pass nothing and log nothing.
type Run struct {
	r       *Routine
	trigger string
	fields  []Field
	step    int
	name    string
	started time.Time
}

// Start opens a run. It logs nothing by itself: a loop that runs every five seconds cannot
// afford a line per pass, and an hourly one wants to say more than "starting" anyway. Announce
// is the line that says what is about to happen and why.
//
// trigger is the machine readable reason (interval, commands, shutdown, cadence, asked): one
// word, from a small closed set per routine, because it is what a facet counts. Prose goes to
// Announce.
//
// extra are the fields every line of this run repeats, which is what makes a search on one of
// them return one whole run and nothing else.
func (r *Routine) Start(trigger string, extra ...Field) *Run {
	if r == nil {
		return nil
	}
	return &Run{r: r, trigger: trigger, fields: extra, started: time.Now()}
}

// Elapsed is the wall clock since Start.
func (u *Run) Elapsed() time.Duration {
	if u == nil {
		return 0
	}
	return time.Since(u.started)
}

// Trigger is what started this run.
func (u *Run) Trigger() string {
	if u == nil {
		return ""
	}
	return u.trigger
}

// At moves the counter: the run is now at step n, called name. Steps are numbered explicitly
// rather than only incremented, so a pass that skips work still reports the true fraction,
// which is the whole point of printing one.
func (u *Run) At(n int, name string) *Run {
	if u == nil {
		return nil
	}
	u.step, u.name = n, name
	return u
}

// Next advances one step, for loops whose steps always run in order.
func (u *Run) Next(name string) *Run {
	if u == nil {
		return nil
	}
	return u.At(u.step+1, name)
}

// Event starts a line at lv, stamped with everything that identifies this run and this step.
// Finish it with Send rather than Msg: Send is what puts the glyph and the fraction in front.
func (u *Run) Event(lv Level) *Event {
	if u == nil {
		return nil
	}
	ev := u.r.Log.At(lv).
		Str("routine", u.r.Name).
		Str("trigger", u.trigger).
		Int("steps", u.r.Steps).
		Float64("elapsed_ms", MS(u.Elapsed()))
	if u.step > 0 {
		ev = ev.Int("step", u.step).Str("name", u.name)
	}
	for _, f := range u.fields {
		ev = ev.Interface(f.K, f.V)
	}
	return ev
}

// Info and Debug are Event at the two levels a healthy pass uses, and Warn the one a pass uses
// when it did its work but not the way it wanted to (a listener that outlived the drain budget,
// a bootstrap that found the tenant already there). A pass that did NOT do its work goes through
// Fail, which is the only place an error line about a routine is built.
func (u *Run) Info() *Event  { return u.Event(LevelInfo) }
func (u *Run) Debug() *Event { return u.Event(LevelDebug) }
func (u *Run) Warn() *Event  { return u.Event(LevelWarn) }

// Send finishes a line built by Event, putting the glyph and the fraction in front of the
// message. The message itself is whatever the line already said, which is why nothing that
// greps for it breaks.
func (u *Run) Send(ev *Event, format string, args ...any) {
	if u == nil {
		return
	}
	msg := fmt.Sprintf(format, args...)
	if p := u.prefix(); p != "" {
		msg = p + " " + msg
	}
	ev.Msg(msg)
}

// Step is the short form: one step finished, with nothing to say beyond its fields, so the step
// name is the message. The migration's lines are this shape.
func (u *Run) Step(name string, extra ...Field) {
	if u == nil {
		return
	}
	u.At(u.step+1, name).send(LevelInfo, extra, "%s", name)
}

// Skip records a step that had no work to do. Debug, because six of a sweep's ten steps
// deleting nothing is the normal case, and those are the lines that teach an operator to stop
// reading the rest. The counter still advances, so the steps that DO speak keep a true fraction.
func (u *Run) Skip(name string, extra ...Field) {
	if u == nil {
		return
	}
	u.At(u.step+1, name).send(LevelDebug, extra, "%s", name)
}

// Fail ends the run where it stands. Every routine here is a loop, so a failure ends one pass
// and not the process, and the line has to say which pass and how far into it.
//
// msg is the words the line should say, and it is a parameter rather than a template because
// every one of these routines already had a failure line somebody greps for ("snapshot failed",
// "retention: sweep failed"). An empty msg falls back to "<routine> failed".
func (u *Run) Fail(err error, msg string, extra ...Field) {
	if u == nil {
		return
	}
	if msg == "" {
		msg = u.r.Name + " failed"
	}
	u.FailAt(LevelError, err, msg, extra...)
}

// FailAt is Fail at a chosen level, for the callers that decide how loud a failure is from how
// long it has been going (see Streak): the first refused pass is a warning, the same refusal a
// minute later is not.
func (u *Run) FailAt(lv Level, err error, msg string, extra ...Field) {
	if u == nil {
		return
	}
	if msg == "" {
		msg = u.r.Name + " failed"
	}
	ev := with(u.Event(lv), extra).Err(err)
	if u.step <= 0 {
		ev.Msgf("❌ %s", msg)
		return
	}
	ev.Msgf("❌ %d/%d %s", u.step, u.r.Steps, msg)
}

// Done is the other half of the bracket Announce opens: the line that says the run finished
// rather than stopped, with whatever the whole pass amounts to. It moves the counter to the last
// step, so the fraction reads m/m, which is how a pass says it got to the end; elapsed_ms on it
// is the run's total, because Event stamps every line with the time since Start.
//
// It returns the Event rather than taking the words, so the summary fields go on in the caller's
// own vocabulary and the line is finished with Send, like every other line of a run:
//
//	run.Send(run.Done().Int("rows", n), "retention: swept")
func (u *Run) Done() *Event { return u.DoneAt(LevelInfo) }

// DoneAt is Done at a chosen level, for the loops whose cadence is measured in seconds: the
// shipper closes its bracket at debug for the same reason it opens it there, 17,280 passes a day
// (DECISIONS 2026-08-26).
func (u *Run) DoneAt(lv Level) *Event {
	if u == nil {
		return nil
	}
	return u.At(u.r.Steps, doneStep).Event(lv)
}

// Announce is the line before step 1: what is about to happen, and what set it off. It is where
// the cadence gets written down, so a reader who has never opened the source learns from the log
// itself that this loop is hourly, and what else would have woken it early.
//
// It is Send before step 1 and nothing more: a line built before the counter moves wears
// "<mark> <name>:" instead of a fraction, which is what makes it read as an opening. So a run
// whose opening line carries facts no other line repeats (which builds a migration moves
// between, which cadence a loop is on) builds its own event and sends it:
//
//	run.Send(run.Info().Str("kind", kind), "starting (%s)", kind)
func (u *Run) Announce(format string, args ...any) {
	u.AnnounceAt(LevelInfo, format, args...)
}

// AnnounceAt is Announce at a chosen level, for the loops whose cadence is measured in seconds:
// the shipper announces every pass at debug, because 17,280 of them a day at info is the exact
// noise the heartbeat was demoted for (DECISIONS 2026-08-26).
func (u *Run) AnnounceAt(lv Level, format string, args ...any) {
	if u == nil {
		return
	}
	u.Send(u.Event(lv), format, args...)
}

// prefix is "<glyph> <n>/<m>", or "<mark> <name>:" before step 1, which is the shape of an
// opening line.
func (u *Run) prefix() string {
	if u.step <= 0 {
		return u.r.Mark + " " + u.r.Name + ":"
	}
	glyph := u.r.Glyphs[u.name]
	if glyph == "" && u.name == doneStep {
		glyph = doneGlyph
	}
	if glyph == "" {
		glyph = u.r.Mark
	}
	return fmt.Sprintf("%s %d/%d", glyph, u.step, u.r.Steps)
}

func (u *Run) send(lv Level, extra []Field, format string, args ...any) {
	if u == nil {
		return
	}
	u.Send(with(u.Event(lv), extra), format, args...)
}

func with(ev *Event, extra []Field) *Event {
	for _, f := range extra {
		ev = ev.Interface(f.K, f.V)
	}
	return ev
}
