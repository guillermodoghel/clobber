package store

// The projection's health, made visible.
//
// The projection is query-side and it lags the journal BY DESIGN: nothing on the write path
// waits for it, and a projector a few thousand commands behind is working exactly as specified.
// What is not by design is a lag nobody can see. Between 2026-08-18 and 2026-08-21 the sandbox's
// projection database reached its free tier ceiling, went read-only in the middle of a retention
// sweep, and then crash-looped with a full disk. The write path never noticed, which is the
// whole point of the design; nobody else noticed either, which is not, and three days of history
// are simply missing from the query side. Every reading in this file exists so the difference
// between "behind, normally" and "dead since Tuesday" is a series someone can alert on.
//
// Two lags ship, and both are needed:
//
//   - Sequence lag is exact. The journal's durable position minus the projection's watermark is
//     an integer with no interpretation in it, and it is the number a reconciliation argues
//     from. It is also uncalibrated: 400,000 commands is a rounding error on a busy cell and a
//     catastrophe on a quiet one, so no single threshold alerts across cells. Worse, on its own
//     it can read ZERO for a projector that died, because a dead projector stops observing the
//     journal too. It is a lag, not a deadman.
//   - Time lag is what an operator reads. Every command carries the gateway's IssuedAt, so the
//     age of the last command durably projected costs nothing to compute, needs no clock inside
//     the engine, and grows without bound while the projector is stuck. One threshold ("more
//     than fifteen minutes behind") means the same thing on every cell, which is what makes it
//     alertable.
//
// So the time lag is the alert and the sequence lag is the evidence. The time lag has exactly
// one failure mode, an idle cell, where the newest command really is hours old and the reading
// says hours with a perfectly healthy projector. HealthyAge is the disambiguator: it stays near
// zero for a projector that is alive with nothing to do, and only grows when passes stop
// completing. Read as a triple they are unambiguous:
//
//	lag_seq 0, lag_seconds large, healthy_age small  ->  idle cell, nothing to project
//	lag_seq large, lag_seconds large                 ->  falling behind, or dead
//	healthy_age large                                ->  the projector is not completing passes
//
// None of these readings carries a tenant label. They are cell-wide positions, ages and error
// counts, so there is nothing here for one tenant to learn about another.

import (
	stderrors "errors"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
)

// ProjectionHealth is one reading of a projector's state, taken under its lock and returned by
// value. Everything in it is derived: losing it costs nothing, and nothing on the write path or
// in the engine ever reads it.
type ProjectionHealth struct {
	// Cell names the journal this projector follows.
	Cell string
	// Schema is the Postgres schema the projection writes into, empty for the connection's
	// default search path.
	Schema string

	// Seq is the highest journal sequence durably in the projection database: the watermark,
	// as of the last completed pass or flush. Subtract it from clobber_journal_seq for the
	// true lag against a live cell.
	Seq uint64
	// At is the IssuedAt (unix nanoseconds) of the last command whose rows are durable. Zero
	// when the projector has not made anything durable yet, which is also its state on a cell
	// whose journal is empty.
	At int64

	// Started is when the projector was constructed; it is the floor for HealthyAge, so a
	// projector that has never completed a pass reports the age of the process rather than
	// the age of the zero time.
	Started time.Time
	// LastOK is when the last pass completed with no error. Zero before the first one.
	LastOK time.Time
	// LastFlush is when rows were last committed. It stays put while a healthy projector idles
	// with nothing to write, which is why LastOK, not this, is the liveness signal.
	LastFlush time.Time

	// Passes and Errors count completed passes by outcome. A cancelled pass (shutdown) counts
	// as neither.
	Passes uint64
	Errors uint64
	// WriteRefusals counts the errors the database refused for a reason retrying will not
	// clear: read-only transaction, disk full, insufficient privilege, database gone. This is
	// the counter the August incident would have moved on day one.
	WriteRefusals uint64

	// DBWritable is false whenever the last pass failed to reach the database or to write it.
	DBWritable bool
	// LastError is the last failure's message, and LastState its SQLSTATE when Postgres gave
	// one. Both are diagnostics for a human, never parsed.
	LastError string
	LastState string
}

// LagSeconds is how old the last durably projected command is as of now: the operator-facing
// lag. Zero when nothing has been projected yet, and never negative (a command stamped slightly
// ahead of this clock is not a negative lag, it is a clock).
func (h ProjectionHealth) LagSeconds(now time.Time) float64 {
	if h.At == 0 {
		return 0
	}
	d := now.Sub(time.Unix(0, h.At)).Seconds()
	if d < 0 {
		return 0
	}
	return d
}

// HealthyAge is how long it has been since a pass completed cleanly: the deadman. It reads the
// age of the projector itself until the first clean pass, so a projector that never worked is
// loud from the start instead of reporting the age of the zero time.
func (h ProjectionHealth) HealthyAge(now time.Time) float64 {
	since := h.Started
	if h.LastOK.After(since) {
		since = h.LastOK
	}
	if since.IsZero() {
		return 0
	}
	d := now.Sub(since).Seconds()
	if d < 0 {
		return 0
	}
	return d
}

// LagSeq is the sequence lag against a live journal position: exact, and zero when the
// projection has caught up or when journalSeq is behind the watermark (which a cell whose
// engine has applied less than the journal holds can briefly be).
func (h ProjectionHealth) LagSeq(journalSeq uint64) uint64 {
	if journalSeq <= h.Seq {
		return 0
	}
	return journalSeq - h.Seq
}

// RetentionHealth is one reading of the retention sweeper. The sweep is where the August
// incident actually landed: the database went read-only mid-cleanup, and a sweeper that only
// spoke on success said nothing at all for three days.
type RetentionHealth struct {
	Started   time.Time
	LastSweep time.Time // last sweep that completed with no error
	Sweeps    uint64
	Errors    uint64
	Rows      int64 // rows trimmed since the process started
	LastError string
	LastState string

	// MinutesRows and HoursRows are Rows' breakdown for W6-E1's two new windows: market_minutes
	// rows trimmed (only ever past a rolled hour) and market_hours rows trimmed, since the
	// process started. Both are also folded into Rows above, same as every other table's count.
	MinutesRows int64
	HoursRows   int64

	// How big the projection actually is, measured after each sweep. Retention is the thing
	// that keeps this number flat, so the number belongs next to it: a sweep that trims
	// ninety thousand rows an hour while the size climbs anyway is a retention window that
	// stopped being enough, and that is the shape of the 2026-08-18 incident, where the
	// database hit its tier's ceiling and went read-only in the middle of a cleanup.
	//
	// Zero when no sweep has measured yet, or when the database refused to answer, which is
	// why the gauges publish nothing rather than zero.
	SchemaBytes   int64 // tables, indexes and toast in the projection's own schema
	DatabaseBytes int64 // the whole database, which is what a hosted tier bills and caps
	SizedAt       time.Time
}

// SweepAge is how long it has been since a sweep completed cleanly, floored at the sweeper's
// own start for the same reason HealthyAge is.
func (h RetentionHealth) SweepAge(now time.Time) float64 {
	since := h.Started
	if h.LastSweep.After(since) {
		since = h.LastSweep
	}
	if since.IsZero() {
		return 0
	}
	d := now.Sub(since).Seconds()
	if d < 0 {
		return 0
	}
	return d
}

// WebhookHealth is one reading of a dispatcher's state, the cell's own summary of a queue whose
// detail (which tenant is backed up, whose endpoint is failing) is published per tenant beside
// it. It exists because those per tenant series cannot speak for a healthy cell: both are built
// from maps that are empty when nothing is queued and nothing has been abandoned, so a cell
// delivering everything on time renders no samples at all.
type WebhookHealth struct {
	// Cell names the queue this dispatcher drains.
	Cell string

	// Started is when the dispatcher was constructed; it is the floor for DispatchAge, for the
	// same reason ProjectionHealth.Started is the floor for HealthyAge.
	Started time.Time
	// LastOK is when a tick last read the queue, delivered what was due and refreshed the
	// backlog with no error. Zero before the first one.
	LastOK time.Time

	// Ticks and Delivered count completed passes and the deliveries that landed in them, since
	// the process started. Monotone.
	Ticks     uint64
	Delivered uint64

	// Pending is the whole cell's backlog as of the last completed pass, and PendingKnown says
	// whether a pass has ever read it. Zero with PendingKnown false means nobody has looked.
	Pending      int64
	PendingKnown bool
	// GaveUp is deliveries this process abandoned after the 24 hour retry window, across every
	// tenant: a customer who never heard about a fill. Monotone.
	GaveUp uint64
}

// DispatchAge is how long it has been since a tick completed cleanly: the deadman. Floored at
// the dispatcher's own start like HealthyAge and SweepAge, so a dispatcher that never drained a
// queue is loud from the start instead of reporting the age of the zero time.
//
// It is the reading that separates a cell with nothing to deliver from a cell whose dispatcher
// stopped: both publish an empty queue, and only this one keeps climbing.
func (h WebhookHealth) DispatchAge(now time.Time) float64 {
	since := h.Started
	if h.LastOK.After(since) {
		since = h.LastOK
	}
	if since.IsZero() {
		return 0
	}
	d := now.Sub(since).Seconds()
	if d < 0 {
		return 0
	}
	return d
}

// dbFailure is how a projector error is classified for the operator: transient failures clear
// on their own, refusals need somebody.
type dbFailure uint8

const (
	failNone dbFailure = iota
	// failTransient covers everything a retry can plausibly fix: a dial that failed, a
	// connection reset, a pooler timeout, a database restarting.
	failTransient
	// failRefused covers the database refusing the write for a structural reason. Retrying is
	// exactly what the projector will do, and exactly what will not help.
	failRefused
)

// refusedStates are the SQLSTATEs that mean "an operator has to act". They are few on purpose:
// anything not on this list is treated as transient, because over-classifying a blip as
// structural would train people to ignore the loud line.
//
//	25006 read_only_sql_transaction  the database (or the pooler in front of it) refuses writes.
//	                                 Supabase sets this when a project passes its disk ceiling,
//	                                 which is how 2026-08-18 began.
//	53100 disk_full                  no space for the write, and none coming without help.
//	42501 insufficient_privilege     the projector's role lost the grant it needs.
//	3D000 invalid_catalog_name       the database it was pointed at is not there.
var refusedStates = map[string]struct{}{
	"25006": {},
	"53100": {},
	"42501": {},
	"3D000": {},
}

// isRefusedState reports whether a recorded SQLSTATE is one of the structural refusals, which
// is how the health reading remembers what kind of failure it is already sitting in.
func isRefusedState(state string) bool {
	if state == "" {
		return false
	}
	_, ok := refusedStates[state]
	return ok
}

// schemaLabel names a schema for a log line, including the case of no pin at all.
func schemaLabel(schema string) string {
	if schema == "" {
		return "the connection's default schema"
	}
	return "schema " + schema
}

// classifyDBError sorts an error into its bucket and reports the SQLSTATE when Postgres gave
// one. A non-Postgres error (a dial failure, a closed pool, a context deadline) is transient
// with no state.
func classifyDBError(err error) (dbFailure, string) {
	if err == nil {
		return failNone, ""
	}
	var pg *pgconn.PgError
	if stderrors.As(err, &pg) {
		if _, refused := refusedStates[pg.Code]; refused {
			return failRefused, pg.Code
		}
		return failTransient, pg.Code
	}
	return failTransient, ""
}
