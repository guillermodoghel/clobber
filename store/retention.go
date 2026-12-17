package store

import (
	"context"
	stderrors "errors"
	"fmt"
	"sync"
	"time"

	"github.com/clobberhq/clobber/internal/clog"
	"github.com/clobberhq/clobber/internal/otlp"
)

// Retention bounds the projection's history, which is what keeps a shared database (the
// sandbox rides Supabase's free tier) from filling at the bots' write rate: measured on
// 2026-08-16, one day of demo traffic is ~137 MB of projected rows, most of it terminal
// orders. History is a per-cell configuration, zero means keep everything, and what a paid
// tier promises is a pricing decision that stays open; the sandbox's own posture is already
// published ("resettable, no guarantees") and its demo resets daily, so yesterday's history
// there is dead weight by construction.
//
// What a sweep touches, and what it never touches:
//
//   - trades older than the history age: gone. Trades are the market-facing history:
//     volume_24h and the candle recomputes read them, so their window must cover what those
//     numbers claim (24h, on any cell that serves them).
//   - fills and ledger_entries older than the ACCOUNT history age: gone. These are the
//     account-scoped firehose, the bulk of the projection's bytes at bot cadence (measured
//     2026-08-18: ledger_entries alone was 57% of a 1.5 GB database), and nothing published
//     derives a market number from them, so their window is allowed to be shorter.
//   - TERMINAL orders whose last touch is older than the account history age: gone. An open
//     or partially filled order is live state and is never deleted, whatever its age.
//   - candles older than their own age (default 30 days, the M5.4 raw-minutes retention):
//     gone. The recompute guard (last_seq monotone) means a stale recompute against
//     already-trimmed trades refuses itself, so trimming trades cannot corrupt candles.
//   - webhook deliveries that finished (delivered, cancelled, failed) older than their own
//     age: gone. Pending rows are never touched; the 24 hour giving-up point is the
//     dispatcher's job, not retention's.
//   - markets and progress: never. Both are tiny and load-bearing.
//
// Deletes run in bounded batches so a sweep never holds a long transaction against the pooler,
// and hourly, so the high-water mark (dead tuples autovacuum will recycle but not shrink) stays
// close to the steady state instead of spiking.
type Retention struct {
	store *Store

	// HistoryAge bounds trades, and is the default for everything below. Zero disables the
	// whole sweeper: a cell that promised full history configures nothing.
	HistoryAge time.Duration
	// AccountHistoryAge bounds fills, ledger entries and terminal orders: the account-scoped
	// firehose, which is where the bytes are. Zero means HistoryAge, so a one-knob cell
	// changes nothing.
	AccountHistoryAge time.Duration
	// CandleAge bounds candles_1m. Defaults to 30 days.
	CandleAge time.Duration
	// DeliveryAge bounds finished webhook deliveries. Defaults to 3 days.
	DeliveryAge time.Duration
	// MinutesAge bounds market_minutes, M5.4's "raw minutes" retention. Defaults to 30 days.
	// A minute row older than this is only ever deleted once its hour has an upserted
	// market_hours row (see rollHours in rollups.go): the rollup must exist before its only
	// remaining source is trimmed.
	MinutesAge time.Duration
	// HoursAge bounds market_hours, M5.4's "hourly rollups" retention. Defaults to 395 days
	// (13 months, what the docs promise billing).
	HoursAge time.Duration

	// Interval is the sweep cadence; the first sweep runs immediately on Run once Ready allows.
	Interval time.Duration

	// BatchPause is the gap left after every full batch (never after the short batch that ends
	// a step): default 250ms from NewRetention, so the roughly 18 full batches an hourly sweep
	// on sandbox-1 was measured to run back to back (docs/measurements/2026-08-28-status-page-
	// distributions.md, the projection lag's hourly spikes) spread four seconds of deletes over
	// close to a minute instead of the pooler taking it all at once. Zero, the struct literal
	// default every existing test still gets, disables the pause so tests stay fast.
	BatchPause time.Duration
	// Sleep is the pause primitive BatchPause uses, swappable so a test can record pauses
	// without waiting on them. Nil (the default) waits on BatchPause or ctx ending, whichever
	// comes first.
	Sleep func(ctx context.Context, d time.Duration)

	// Ready, when set, gates the first sweep on the projector's first successful migration. A
	// fresh cell's projector creates the schema on its own first pass (store/projector.go); a
	// sweep that races that creation dies with SQLSTATE 42P01 (undefined_table), which used to
	// land as a permanent entry in clobber_retention_errors even though nothing was actually
	// wrong (docs/GAPS.md). Waiting here, rather than special-casing that SQLSTATE in record, is
	// the fix: the counter stays a true count of sweeps that failed for a real reason. Nil means
	// always ready, which is what a drill or a test wired straight at a migrated database wants.
	Ready func() bool
	// Log is where the sweeper reports itself. The zero value is a working no-op, so a
	// Retention built without composition (a test, a drill) stays silent rather than nil
	// panicking.
	Log clog.Logger

	// Tracer roots one span per sweep (retention.sweep, service clobber-retention), with one
	// child per step and the rows it deleted. A nil Tracer is a working no-op (internal/otlp),
	// so a Retention built without composition (a test, a drill) traces nothing.
	Tracer *otlp.Tracer

	// Clock is where the health readings take the time from, time.Now by default. The cut-off
	// times a sweep computes come from Sweep's own argument, not from here, so freezing this
	// in a test changes what is reported and never what is deleted.
	Clock func() time.Time

	hmu    sync.Mutex
	health RetentionHealth
}

// NewRetention builds a sweeper with the defaults around one history age.
func NewRetention(st *Store, history time.Duration) *Retention {
	return &Retention{
		store:       st,
		HistoryAge:  history,
		CandleAge:   30 * 24 * time.Hour,
		DeliveryAge: 3 * 24 * time.Hour,
		MinutesAge:  30 * 24 * time.Hour,
		HoursAge:    395 * 24 * time.Hour,
		Interval:    time.Hour,
		BatchPause:  250 * time.Millisecond,
		Clock:       time.Now,
		health:      RetentionHealth{Started: time.Now()},
	}
}

// Health is the sweeper's current reading, safe from any goroutine. The sweep is where the
// 2026-08-18 incident landed (the database went read-only mid-cleanup), so a sweeper that only
// spoke on success was the difference between a bad hour and three lost days.
func (r *Retention) Health() RetentionHealth {
	r.hmu.Lock()
	defer r.hmu.Unlock()
	return r.health
}

func (r *Retention) now() time.Time {
	if r.Clock == nil {
		return time.Now()
	}
	return r.Clock()
}

// readyPoll is how often Run checks Ready before its first sweep. Short, because a fresh cell's
// projector normally clears its first migration inside one pass.
const readyPoll = 50 * time.Millisecond

// waitReady blocks until Ready reports true or ctx ends. It reports whether Ready was reached
// (false means ctx ended first, and Run must not sweep).
func (r *Retention) waitReady(ctx context.Context) bool {
	if r.Ready == nil || r.Ready() {
		return true
	}
	r.Log.Info().Msg("retention: waiting for the projector's first migration")
	for {
		select {
		case <-ctx.Done():
			return false
		case <-time.After(readyPoll):
			if r.Ready() {
				return true
			}
		}
	}
}

// The retention routine: eight steps, and a trigger that says which of the three things that
// can start a sweep did. internal/clog/routine.go is the vocabulary.
//
//	1 trades              the market-facing history, the only window a published number reads
//	2 fills               \
//	3 ledger_entries       > the account-scoped firehose, where the bytes are
//	4 orders              /
//	5 candles_1m          the recompute's raw minutes
//	6 webhook_deliveries  finished deliveries only, never pending ones
//	7 rollup              hours built from complete minutes, then both trimmed to their windows
//	8 done                what the whole pass deleted
//
// A step that deleted nothing logs at debug and the counter still advances, so a quiet sweep
// stays quiet and the steps that DID delete keep an honest fraction. Six of eight steps deleting
// nothing is the normal case on a cell with a short history and a slow day, and lines that say
// nothing are what teach an operator to stop reading the ones that do.
const retentionSteps = 8

// routine is the shape a sweep reports itself in. Built per sweep rather than held on the
// struct because Log is injected by composition after the Retention is constructed.
func (r *Retention) routine() *clog.Routine {
	return &clog.Routine{
		Name:  "retention",
		Steps: retentionSteps,
		Mark:  "🧹",
		Glyphs: map[string]string{
			"trades":             "🧹",
			"fills":              "🧹",
			"ledger_entries":     "🧹",
			"orders":             "🧹",
			"candles_1m":         "🧹",
			"webhook_deliveries": "🧹",
			"rollup":             "🧮",
			"done":               "✅",
		},
		Log: r.Log,
	}
}

// Run sweeps immediately (once Ready allows) and then on the cadence until ctx ends.
//
// HistoryAge <= 0 means "keep everything", and it used to mean this loop did not run at all.
// That was a mistake with a quiet consequence: the hourly rollup that builds market_hours, the
// only series with the 13 month window billing needs, lives inside the sweep. A cell configured
// to keep its history therefore built no rollup, and nothing said so until somebody needed a
// month that was no longer in market_minutes. The rollup now runs on the same cadence whatever
// the retention setting is, and the setting gates the deletions alone.
func (r *Retention) Run(ctx context.Context) {
	if !r.waitReady(ctx) {
		return
	}
	if r.HistoryAge <= 0 {
		r.Log.Info().Dur("interval", r.Interval).Dur("hours_age", r.HoursAge).
			Msg("retention: rolling up only, this cell keeps its history and deletes nothing")
	}
	r.Log.Info().Dur("interval", r.Interval).Dur("trades_age", r.HistoryAge).
		Dur("account_age", r.accountAge()).Dur("candle_age", r.CandleAge).
		Dur("delivery_age", r.DeliveryAge).Dur("minutes_age", r.MinutesAge).
		Dur("hours_age", r.HoursAge).Msg("retention: sweeping")
	// The first pass is "boot", the rest are "interval". They are the same work, and telling
	// them apart is worth a word: a boot sweep runs against whatever the cell was away for,
	// which is why it is the one that deletes a day's rows in one go and takes minutes.
	trigger := "boot"
	for {
		started := r.now()
		run := r.routine().Start(trigger, clog.F("interval", r.Interval.String()))
		run.Announce("%s, deleting in batches of %d: trades past %s, account rows past %s, candles past %s, finished deliveries past %s",
			sweepWhy(trigger, r.Interval), sweepBatch, r.HistoryAge, r.accountAge(), r.CandleAge, r.DeliveryAge)
		n, err := r.sweepRun(ctx, time.Now(), run)
		took := r.now().Sub(started)
		trigger = "interval"
		switch {
		case err != nil && ctx.Err() != nil:
			// A sweep cut short by shutdown is not a fault and says nothing.
		case err != nil:
			h := r.Health()
			run.Fail(err, "retention: sweep failed",
				clog.F("rows", n), clog.F("duration_ms", clog.MS(took)),
				clog.F("sqlstate", h.LastState), clog.F("errors", h.Errors),
				clog.F("healthy_age_seconds", h.SweepAge(r.now())))
		default:
			// Always, now, and not only when rows went. A sweep that announced itself and
			// then said nothing reads like a sweep that hung, which is the exact confusion
			// the counter exists to remove: 8/8 is how a pass says it finished.
			ev := run.At(retentionSteps, "done").
				Info().Int64("rows", n).Float64("duration_ms", clog.MS(took)).
				Dur("trades_age", r.HistoryAge)
			if r.AccountHistoryAge > 0 && r.AccountHistoryAge != r.HistoryAge {
				ev = ev.Dur("account_age", r.AccountHistoryAge)
			}
			run.Send(ev, "retention: trimmed")
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(r.Interval):
		}
	}
}

// sweepWhy is the prose half of the trigger: the announce line has to teach a reader who has
// never opened this file that the sweep is periodic, and how periodic.
func sweepWhy(trigger string, every time.Duration) string {
	if trigger == "boot" {
		return fmt.Sprintf("the first sweep since this cell started, then one every %s", every)
	}
	return fmt.Sprintf("the sweep that runs every %s", every)
}

// accountAge is the window fills, ledger entries and terminal orders actually get, resolving
// the "zero means HistoryAge" default in one place.
func (r *Retention) accountAge() time.Duration {
	if r.AccountHistoryAge > 0 {
		return r.AccountHistoryAge
	}
	return r.HistoryAge
}

// sweepBatch is how many rows one DELETE takes; small enough to stay polite to the pooler.
const sweepBatch = 10_000

// pause leaves BatchPause between one full batch and the next, so a sweep with many full
// batches does not hold the pooler back to back. A no-op when BatchPause is zero (every
// existing test's default) or after a short batch, which already means the step is done.
func (r *Retention) pause(ctx context.Context) {
	if r.BatchPause <= 0 {
		return
	}
	if r.Sleep != nil {
		r.Sleep(ctx, r.BatchPause)
		return
	}
	select {
	case <-ctx.Done():
	case <-time.After(r.BatchPause):
	}
}

// Sweep deletes everything past the windows as of now and reports how many rows went.
// Exported so a drill or a test can run it synchronously; the accounting happens here rather
// than in Run so every caller moves the same readings.
func (r *Retention) Sweep(ctx context.Context, now time.Time) (int64, error) {
	// The "direct" trigger: a drill or a test asked for this one, and saying so is the whole
	// point of the field. Run opens its own with the trigger it knows.
	return r.sweepRun(ctx, now, r.routine().Start("direct"))
}

// sweepRun is Sweep with the run already open, so the caller that knows what started this sweep
// gets to say so on every line it writes.
func (r *Retention) sweepRun(ctx context.Context, now time.Time, run *clog.Run) (int64, error) {
	// Always sampled: hourly, and its absence is the alert (see otlp.Tracer.StartAlways).
	span := r.Tracer.StartAlways("retention.sweep", otlp.KindInternal).SetService("clobber-retention")
	ctx = otlp.WithSpan(ctx, span)
	n, minutesRows, hoursRows, err := r.sweep(ctx, now, span, run)
	span.Set(otlp.Int("rows", n), otlp.Int("minutes_rows", minutesRows), otlp.Int("hours_rows", hoursRows))
	if err != nil {
		span.Error(err.Error())
	}
	span.End()
	r.record(n, minutesRows, hoursRows, err)
	// After the trim, not before: the number worth publishing is what the projection weighs
	// once retention has done its pass. Two cheap catalog reads on the sweep's cadence, and a
	// failure here is not a failed sweep: the rows are already gone either way, so it records
	// nothing and leaves the previous reading standing.
	r.measure(ctx)
	return n, err
}

// measure reads how much disk the projection occupies. Best effort by design.
func (r *Retention) measure(ctx context.Context) {
	if ctx.Err() != nil {
		return
	}
	var dbBytes int64
	if err := r.store.pool.QueryRow(ctx,
		`SELECT pg_database_size(current_database())`).Scan(&dbBytes); err != nil {
		return
	}
	// The schema's own share. current_schema() rather than a stored name, so a pool pinned
	// with WithSchema and one running on the default search path both measure what they write.
	var schemaBytes int64
	if err := r.store.pool.QueryRow(ctx,
		`SELECT coalesce(sum(pg_total_relation_size(c.oid)), 0)
		   FROM pg_class c
		   JOIN pg_namespace n ON n.oid = c.relnamespace
		  WHERE n.nspname = current_schema()
		    AND c.relkind IN ('r', 'm', 'p')`).Scan(&schemaBytes); err != nil {
		return
	}
	at := r.now()
	r.hmu.Lock()
	r.health.DatabaseBytes = dbBytes
	r.health.SchemaBytes = schemaBytes
	r.health.SizedAt = at
	r.hmu.Unlock()
}

// record folds one sweep's outcome into the health reading. A sweep cut short by shutdown
// counts as neither a success nor a failure.
func (r *Retention) record(rows, minutesRows, hoursRows int64, err error) {
	at := r.now()
	r.hmu.Lock()
	defer r.hmu.Unlock()
	r.health.Rows += rows
	r.health.MinutesRows += minutesRows
	r.health.HoursRows += hoursRows
	switch {
	case err == nil:
		r.health.Sweeps++
		r.health.LastSweep = at
		r.health.LastError, r.health.LastState = "", ""
	case stderrors.Is(err, context.Canceled), stderrors.Is(err, context.DeadlineExceeded):
	default:
		_, state := classifyDBError(err)
		r.health.Errors++
		r.health.LastError = err.Error()
		r.health.LastState = state
	}
}

func (r *Retention) sweep(ctx context.Context, now time.Time, parent *otlp.Span, run *clog.Run) (total, minutesRows, hoursRows int64, err error) {
	// deleting is the whole reason HistoryAge exists; the rollup below is not, and runs either
	// way. See Run's comment: the 13 month series is built here, and gating it on a deletion
	// window is how a cell that keeps everything ended up with no long series at all.
	deleting := r.HistoryAge > 0

	historyCut := now.Add(-r.HistoryAge).UnixNano()
	accountCut := historyCut
	if r.AccountHistoryAge > 0 {
		accountCut = now.Add(-r.AccountHistoryAge).UnixNano()
	}
	candleCut := now.Add(-r.CandleAge).Unix()
	deliveryCut := now.Add(-r.DeliveryAge).UnixNano()

	steps := []struct {
		name string
		sql  string
		arg  int64
	}{
		{"trades", `DELETE FROM trades WHERE ctid IN
			(SELECT ctid FROM trades WHERE at < $1 LIMIT 10000)`, historyCut},
		{"fills", `DELETE FROM fills WHERE ctid IN
			(SELECT ctid FROM fills WHERE at < $1 LIMIT 10000)`, accountCut},
		{"ledger_entries", `DELETE FROM ledger_entries WHERE ctid IN
			(SELECT ctid FROM ledger_entries WHERE at < $1 LIMIT 10000)`, accountCut},
		{"orders", `DELETE FROM orders WHERE ctid IN
			(SELECT ctid FROM orders
			 WHERE status IN ('filled','cancelled','rejected','expired') AND updated_at < $1
			 LIMIT 10000)`, accountCut},
		{"candles_1m", `DELETE FROM candles_1m WHERE ctid IN
			(SELECT ctid FROM candles_1m WHERE bucket < $1 LIMIT 10000)`, candleCut},
		{"webhook_deliveries", `DELETE FROM webhook_deliveries WHERE ctid IN
			(SELECT ctid FROM webhook_deliveries
			 WHERE status <> 'pending' AND created_at < $1 LIMIT 10000)`, deliveryCut},
	}
	if !deleting {
		// Every deletion step is skipped by name, so the step counter still reads honestly and
		// a reader sees which passes were declined rather than a sweep that seems to have
		// nothing in it.
		for _, step := range steps {
			run.Skip(step.name, clog.F("rows", int64(0)))
		}
		steps = nil
	}
	for _, step := range steps {
		stepSpan := parent.Child("retention.step", otlp.KindInternal).SetService("clobber-retention")
		stepSpan.Set(otlp.String("step", step.name))
		var stepRows int64
		var batches int
		for {
			tag, execErr := r.store.pool.Exec(ctx, step.sql, step.arg)
			if execErr != nil {
				stepSpan.Set(otlp.Int("rows", stepRows))
				stepSpan.Error(execErr.Error())
				stepSpan.End()
				return total, 0, 0, fmt.Errorf("store: retention on %s: %w", step.name, execErr)
			}
			total += tag.RowsAffected()
			stepRows += tag.RowsAffected()
			batches++
			if tag.RowsAffected() < sweepBatch {
				break
			}
			if ctx.Err() != nil {
				stepSpan.Set(otlp.Int("rows", stepRows))
				stepSpan.Error(ctx.Err().Error())
				stepSpan.End()
				return total, 0, 0, ctx.Err()
			}
			r.pause(ctx)
		}
		stepSpan.Set(otlp.Int("rows", stepRows))
		stepSpan.End()
		// A step that deleted nothing goes to debug: on a cell with a short history that is
		// most steps of most sweeps, and it is the noise that would make the rest unreadable.
		// The batch count is on the line because batches, not rows, are what the pooler feels
		// (each full one is followed by BatchPause, which is why a big step takes minutes).
		if stepRows == 0 {
			run.Skip(step.name, clog.F("rows", int64(0)))
			continue
		}
		run.Next(step.name)
		run.Send(run.Info().Int64("rows", stepRows).Int("batches", batches),
			"retention: %d %s deleted", stepRows, step.name)
	}

	// Hourly rollup, then the two new windows: market_hours built from every complete hour
	// still in market_minutes (rollHours in rollups.go), market_minutes trimmed past its
	// window but only where already rolled, market_hours trimmed past its own, longer window.
	// Runs after the steps above so a row that just turned complete gets rolled in the same
	// pass that later trims it.
	rollCutoff := now.Add(-time.Hour - time.Minute)
	rolled, rollErr := r.rollHours(ctx, rollCutoff)
	if rollErr != nil {
		return total, 0, 0, rollErr
	}

	// The two windows below are deletions like any other, so a cell that keeps everything keeps
	// these too: it gets the rollup and loses no row. Trimming minutes on a cell configured to
	// keep its history would be the setting deleting exactly what it promised to hold.
	if deleting {
		minutesCut := now.Add(-r.MinutesAge)
		minutesRows, err = r.deleteRolledMinutes(ctx, minutesCut)
		total += minutesRows
		if err != nil {
			return total, minutesRows, 0, err
		}

		hoursCut := now.Add(-r.HoursAge)
		hoursRows, err = r.deleteOldHours(ctx, hoursCut)
		total += hoursRows
		if err != nil {
			return total, minutesRows, hoursRows, err
		}
	}

	if rolled == 0 && minutesRows == 0 && hoursRows == 0 {
		run.Skip("rollup")
		return total, minutesRows, hoursRows, nil
	}
	run.Next("rollup")
	run.Send(run.Info().Int64("rolled", rolled).Int64("minutes_rows", minutesRows).
		Int64("hours_rows", hoursRows), "retention: hourly rollup")
	return total, minutesRows, hoursRows, nil
}
