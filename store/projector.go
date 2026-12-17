package store

// The projector, per its obligations in DECISIONS ("The projection database is regional"):
// journal-anchored, idempotent by seq, tenant_id first, killable at any moment with zero effect
// on the engine.
//
// The journal holds commands, not events, so the projector replays them through its OWN
// engine.State and derives events byte-identical to the ones the cell emitted, seq included:
// that is what determinism means, and the reconciliation test in difftest/ is what keeps it
// honest. The cost is a second engine state in the process (measured in
// docs/measurements/2026-08-07-projection.md); the win is that the projector needs nothing from
// the live cell, not even a channel: it tails the journal files, and its restart is a seek.
//
// Failure policy: any database error abandons the in-memory pass entirely (state, tail, pending
// rows) and the next CatchUp rebuilds from sequence zero, skipping writes at or below the
// durable watermark. Rebuilding costs CPU and touches nothing: correctness never depends on
// resuming a half-flushed pass. The watermark moves only in the same transaction as the rows it
// covers.
//
// Health policy: the projection lags by design and nothing here waits for it, so the only thing
// that keeps a designed lag from becoming a three day hole is that somebody can see it. Every
// pass folds its outcome into a reading (health.go), a pass with nothing to write still proves
// the database is writable (heartbeat, below), and store/metrics.go publishes both on the cell's
// scrape.

import (
	"context"
	stderrors "errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/clobberhq/clobber/engine"
	"github.com/clobberhq/clobber/gateway"
	"github.com/clobberhq/clobber/internal/clog"
	"github.com/clobberhq/clobber/internal/otlp"
	"github.com/clobberhq/clobber/journal"
)

// Projector follows one cell's journal into the regional database.
type Projector struct {
	store *Store
	dir   string
	cell  string

	// Interval is Run's poll cadence against the journal's durable frontier. The default keeps
	// history fresh enough for a ticker without waking the disk constantly.
	Interval time.Duration
	// Log reports database trouble and recovery; the engine never hears about either. The zero
	// value is a working no-op, so a Projector built by struct literal (tests do) stays silent.
	Log clog.Logger

	// Tracer roots one span per CatchUp pass (projector.batch, service clobber-projector),
	// with the seq range it covered and the rows it wrote. A nil Tracer is a working no-op
	// (internal/otlp), so a Projector built without composition (a rebuild tool, a test, a
	// drill) traces nothing rather than panicking.
	Tracer *otlp.Tracer

	// JournalSeq, when set, reports the cell's live journal position, which is what lets the
	// projector publish the sequence lag as one number instead of leaving the subtraction to
	// whoever is reading the scrape. It is optional because the projector must keep working
	// with no cell in the process at all (a rebuild tool, a test, a drill): with it nil the
	// lag_seq gauge is simply not registered and clobber_journal_seq minus
	// clobber_projection_seq still answers the question.
	JournalSeq func() uint64

	// EngineNanosSource, when set, is polled once per flush for the cell's sampled engine time
	// per tenant and market (gateway.Metrics.DrainEngineNanosByMarket). These samples are not
	// events: they carry no seq, so they never gate on the last_seq guard the rest of
	// market_minutes uses, and they fold into whichever minute is current by wall clock at
	// flush time rather than the minute of any command. Nil disables it (a rebuild tool, a
	// test, a drill has no cell metrics to read).
	EngineNanosSource func() map[gateway.EngineMarketKey]int64

	// SkipTenants names tenants whose events are applied to the projector's engine state (the
	// state must stay exact) but never turned into rows. It exists for load tests: a tenant
	// that writes half a million commands in ten minutes would otherwise fill a regional
	// database with history nobody will read, which is how the 2026-08-26 ramp put the
	// projection's Supabase into read-only mode. Set from CLOBBER_PROJECTION_SKIP_TENANTS.
	SkipTenants map[engine.TenantID]bool

	// Heartbeat bounds how often a projector with nothing to project proves the database is
	// still there and still accepting writes. Without it the health reading has a hole exactly
	// the shape of the August incident: a pass that finds no new commands never touches the
	// database, so it succeeds against a database that is read-only, full or gone, and a quiet
	// cell reports a healthy projector for as long as it stays quiet. The probe is one
	// statement (the progress upsert, re-applied at its own sequence, which the monotone guard
	// turns into a no-op) so it costs a round trip and changes nothing. Zero disables it.
	Heartbeat time.Duration

	// Clock is where the health readings take the time from, time.Now by default. It is a
	// field so a test can freeze it. Nothing on the projection path reads it: the projected
	// rows are a pure function of the journal, exactly as they have to be for a rebuild to
	// land on the same bytes, and the engine has no clock at all.
	Clock func() time.Time

	st        *engine.State
	tail      *journal.Tail
	jr        *journal.Journal
	watermark uint64
	migrated  bool
	pend      pending
	// picked is whether this projector has stood somewhere before, which is the difference
	// between a boot and a reset in the pickup's trigger. Projector goroutine only.
	picked bool

	// fails collapses a run of failed passes: a database that is down fails every pass, and
	// the news is when it started and when it ended, not the three thousand lines in between.
	// Run's goroutine only, like the fields above.
	fails clog.Streak

	// migratedOK mirrors migrated for readers outside the projector's own goroutine (Retention
	// waits on it, see Ready). An atomic rather than hmu because it is set on the hot catch-up
	// path and read on a poll loop that must never contend with a flush.
	migratedOK atomic.Bool

	// lastAt is the IssuedAt of the last command applied in this pass, promoted into the
	// health reading when its rows commit. Projector goroutine only, like the fields above.
	lastAt int64
	// lastReplayPurge is the journal time (a command's IssuedAt) of the last idem_replays
	// purge this projector queued; see replayPurgeEvery. Projector goroutine only.
	lastReplayPurge int64
	// lastWrite is when the database last accepted a write from this projector, flush or
	// heartbeat alike. Projector goroutine only.
	lastWrite time.Time

	hmu    sync.Mutex
	health ProjectionHealth
}

func NewProjector(s *Store, journalDir, cell string) *Projector {
	p := &Projector{
		store:     s,
		dir:       journalDir,
		cell:      cell,
		Interval:  250 * time.Millisecond,
		Heartbeat: 30 * time.Second,
		Clock:     time.Now,
	}
	p.health = ProjectionHealth{
		Cell:       cell,
		Schema:     s.schema,
		Started:    time.Now(),
		DBWritable: true,
	}
	return p
}

// Ready reports whether this projector has completed its first successful schema migration.
// Retention (store/retention.go) waits on it before its very first sweep: a fresh cell's tables
// do not exist until this projector's first CatchUp creates them, and a sweep that races that
// creation dies with SQLSTATE 42P01 (undefined_table). Safe from any goroutine.
func (p *Projector) Ready() bool {
	return p.migratedOK.Load()
}

// Health is the projector's current reading, safe to call from any goroutine (the metrics
// scrape does, on the admin listener). It is a copy: the caller cannot reach into the
// projector's state through it.
func (p *Projector) Health() ProjectionHealth {
	p.hmu.Lock()
	defer p.hmu.Unlock()
	return p.health
}

// now reads the projector's clock, tolerating a zero field so a Projector built by struct
// literal (tests do) still works.
func (p *Projector) now() time.Time {
	if p.Clock == nil {
		return time.Now()
	}
	return p.Clock()
}

// flushEvery bounds how many commands accumulate in memory before their rows go to the database
// in one transaction. Catch-up after downtime processes the backlog in batches of this size, so
// progress is durable as it goes.
const flushEvery = 1024

// pending is one transaction's worth of rows, keyed for idempotent writes.
type pending struct {
	trades     []tradeRow
	fills      []fillRow
	ledger     []ledgerRow
	deliveries []deliveryRow
	dropped    map[endpointKey]int64 // events a suspended endpoint was not queued (the breaker)
	forgotten  []endpointKey         // registrations deleted in this batch, whose breaker row goes
	replays    []replayRow
	orders     map[ordKey]orderRow // last snapshot in the batch wins, the upsert keeps it monotone
	markets    map[ordKey]marketRow
	candles    map[candleKey]struct{}  // 1m buckets touched by this batch's trades, recomputed at flush
	minutes    map[minuteKey]minuteRow // market_minutes deltas, added to the stored row at flush
	n          int                     // commands since the last flush
}

// candleKey names one 1m bucket of one market's tape. bucket is the unix second of the minute's
// open; the division is integer arithmetic on the trade's nanosecond timestamp, so buckets align
// to UTC by construction and two computations of the same bucket agree exactly.
type candleKey struct {
	tenant engine.TenantID
	market engine.MarketID
	bucket int64
}

// bucketOf floors a trade timestamp (unix nanos) to its 1m bucket (unix seconds).
func bucketOf(atNanos int64) int64 {
	sec := atNanos / int64(time.Second)
	return sec - sec%60
}

type ordKey struct {
	tenant engine.TenantID
	id     string
}

// replayRow is one keyed command's stored response for the idem_replays table: the events it
// produced, in the engine's own encoding, under the key hash the engine stores.
type replayRow struct {
	tenant engine.TenantID
	key    [32]byte
	seq    uint64
	n      int
	enc    []byte
	at     int64
}

// replayPurgeEvery is how often the projector purges cold replays past the window, on the
// journal's clock; replayKeepNanos is the contract's 24 hours plus an hour of grace, so the
// projection never drops a response the engine would still call a replay.
const (
	replayPurgeEvery = int64(time.Hour)
	replayKeepNanos  = int64(25 * time.Hour)
)

type ledgerRow struct {
	tenant     engine.TenantID
	market     engine.MarketID // empty for environment scoped entries
	seq        uint64
	account    engine.AccountID
	currency   string
	reason     string
	totalDelta engine.Amount
	heldDelta  engine.Amount
	total      engine.Amount
	held       engine.Amount
	note       string
	at         int64
}

type tradeRow struct {
	tenant  engine.TenantID
	market  engine.MarketID
	seq     uint64
	tradeID string
	price   engine.Price
	qty     engine.Qty
	side    string
	at      int64
}

type fillRow struct {
	tenant    engine.TenantID
	market    engine.MarketID
	seq       uint64
	fillID    string
	tradeID   string
	order     engine.OrderID
	account   engine.AccountID
	side      string
	price     engine.Price
	qty       engine.Qty
	liquidity string
	fee       engine.Amount
	at        int64
}

type orderRow struct {
	tenant        engine.TenantID
	order         engine.OrderID
	market        engine.MarketID
	account       engine.AccountID
	clientOrderID string
	side          string
	orderType     string
	price         engine.Price
	qty           engine.Qty
	filled        engine.Qty
	status        string
	tif           string
	feesPaid      engine.Amount
	createdAt     int64
	updatedAt     int64
	seq           uint64
}

type marketRow struct {
	tenant     engine.TenantID
	market     engine.MarketID
	symbol     string
	kind       string
	status     string
	settlement engine.CurrencyCode
	priceScale uint8
	qtyScale   uint8
	createdAt  int64
	seq        uint64
}

// projectorPickupSteps is what a projector picking up is made of. It happens at boot and again
// after every reset, and the line it used to end on ("projector replaying") was the answer to a
// question whose three inputs were invisible: which schema, which watermark, which snapshot.
//
//	1 migrate    the schema brought up to date, on the first pass of a process
//	2 watermark  where the query side had got to, which is where writes resume from
//	3 snapshot   which snapshot the replay stands on, and whether one bridges the watermark
//	4 done       the sequence the tail opens at
const projectorPickupSteps = 4

func projectorPickup(lg clog.Logger) *clog.Routine {
	return &clog.Routine{
		Name:   "projector-pickup",
		Steps:  projectorPickupSteps,
		Mark:   "🗄️",
		Glyphs: map[string]string{"migrate": "🧱", "watermark": "📍", "snapshot": "📸"},
		Log:    lg,
	}
}

// Run follows the journal until the context ends. Database errors are logged and retried by
// rebuilding; they never propagate anywhere that could matter to trading.
func (p *Projector) Run(ctx context.Context) {
	backoff := time.Second
	for {
		err := p.CatchUp(ctx)
		wait := p.Interval
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			h := p.Health()
			// A database that is down fails every pass, and the backoff caps at 30 s, so the
			// old line was a wall of identical errors with the news (when it started, when it
			// ended) nowhere in it. The streak keeps the first, one a minute after that, and
			// the count.
			if rep := p.fails.Fail(err.Error()); rep.Say {
				p.Log.At(rep.Level).Uint64("seq", h.Seq).Float64("lag_seconds", h.LagSeconds(p.now())).
					Str("sqlstate", h.LastState).Uint64("errors", h.Errors).
					Int("failures", rep.N).Float64("failing_for_ms", clog.MS(rep.Since)).
					Dur("retry_in", backoff).Err(err).
					Msg("❌ store: projector pass failed")
			}
			wait = backoff
			if backoff < 30*time.Second {
				backoff *= 2
			}
		} else {
			if n, since, ok := p.fails.Recovered(); ok {
				p.Log.Info().Int("failed_passes", n).Float64("failing_for_ms", clog.MS(since)).
					Msg("✅ store: projector passes are landing again")
			}
			backoff = time.Second
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
	}
}

// CatchUp projects everything durable in the journal and returns at the frontier. The first call
// (and any call after an error) replays the whole journal through a fresh engine state, writing
// only rows past the watermark; steady-state calls read exactly what is new.
//
// Every pass, whoever drives it (Run, a rebuild tool, a test), is accounted for in the health
// reading: that is why the work lives in catchUp and this wrapper exists.
func (p *Projector) CatchUp(ctx context.Context) error {
	err := p.catchUp(ctx)
	p.record(err)
	return err
}

// record folds one pass's outcome into the health reading, and says out loud the two
// transitions an operator cares about: the database starting to refuse writes, and the database
// accepting them again. Steady-state failures are Run's to log, once per backoff; these two are
// logged once per transition, so a three day outage is two lines and not a wall.
func (p *Projector) record(err error) {
	now := p.now()
	var refused, recovered bool
	var refusedState string
	var refusedErr error

	p.hmu.Lock()
	switch {
	case err == nil:
		wasBroken := !p.health.DBWritable
		p.health.Passes++
		p.health.LastOK = now
		p.health.Seq = p.watermark
		p.health.At = p.lastAt
		p.health.DBWritable = true
		p.health.LastError, p.health.LastState = "", ""
		recovered = wasBroken
	case stderrors.Is(err, context.Canceled), stderrors.Is(err, context.DeadlineExceeded):
		// A cancelled pass is a shutdown, not a fault. It moves nothing.
	default:
		kind, state := classifyDBError(err)
		wasRefusing := !p.health.DBWritable && isRefusedState(p.health.LastState)
		p.health.Errors++
		p.health.DBWritable = false
		p.health.LastError = err.Error()
		p.health.LastState = state
		if kind == failRefused {
			p.health.WriteRefusals++
			refused = !wasRefusing
			refusedState, refusedErr = state, err
		}
	}
	h := p.health
	p.hmu.Unlock()

	// The log call is made outside the lock, since a zerolog write may do anything, including
	// ask for a reading.
	if refused {
		p.Log.Error().Str("sqlstate", refusedState).Uint64("seq", h.Seq).
			Float64("lag_seconds", h.LagSeconds(now)).Err(refusedErr).
			Msg("store: projector database refused the write; this does not clear by retrying, " +
				"the projection is frozen until an operator acts")
	}
	if recovered {
		p.Log.Info().Uint64("seq", h.Seq).Float64("lag_seconds", h.LagSeconds(now)).
			Uint64("errors", h.Errors).
			Msg("store: projector database is accepting writes again")
	}
}

// catchUp is one projection pass: it's wrapped in a root span (projector.batch, service
// clobber-projector) with the seq range this pass covered and the rows it wrote, so an
// operator can pivot from a slow request trace to the pass that projected it. seqFrom is the
// watermark this pass started from; seqTo is p.watermark once the pass returns, moved or not.
func (p *Projector) catchUp(ctx context.Context) (err error) {
	span := p.Tracer.Start("projector.batch", otlp.KindInternal).SetService("clobber-projector")
	// Every statement this pass runs hangs off it: the pool's QueryTracer (store/trace.go)
	// reads the parent out of the context.
	ctx = otlp.WithSpan(ctx, span)
	seqFrom := p.watermark
	rows := 0
	defer func() {
		span.Set(otlp.Int("seq.from", int64(seqFrom)), otlp.Int("seq.to", int64(p.watermark)),
			otlp.Int("rows", int64(rows)))
		if err != nil {
			span.Error(err.Error())
		}
		span.End()
	}()
	// A pass that has somewhere to pick up from is silent, as it always was: this is a 250 ms
	// loop and the pass itself is accounted for by the span and the gauges. The pickup, which
	// happens at boot and again after every reset, is the process worth narrating: until now it
	// was one line at the end of four decisions, and the three that lead to it (which schema,
	// which watermark, which snapshot) were the ones that explained the fourth.
	pickup := p.st == nil || !p.migrated
	var run *clog.Run
	// The FIRST pickup of a process speaks; every one after it is quiet. A projector whose
	// database is refusing writes picks up again on every pass, and a bracket that announced
	// each of those would be the wall of identical lines this whole change exists to remove.
	// The failure itself is already reported once, by the streak in Run.
	lv := clog.LevelInfo
	if p.picked {
		lv = clog.LevelDebug
	}
	if pickup {
		trigger := "boot"
		if p.picked {
			trigger = "reset"
		}
		run = projectorPickup(p.Log).Start(trigger, clog.F("cell_id", string(p.cell)))
		run.AnnounceAt(lv, "the projector is picking up where the query side left off")
		p.picked = true
	}
	if !p.migrated {
		if err := p.store.Migrate(ctx); err != nil {
			return err
		}
		p.migrated = true
		p.migratedOK.Store(true)
		run.Next("migrate")
		run.Send(run.Event(lv).Str("schema", schemaLabel(p.store.schema)), "store: projector schema migrated")
	} else {
		run.Skip("migrate")
	}
	if p.st == nil {
		wm, err := p.store.watermark(ctx, p.cell)
		if err != nil {
			return err
		}
		run.Next("watermark")
		run.Send(run.Debug().Uint64("watermark", wm), "store: projector read its watermark")
		jr, err := journal.OpenReadOnly(p.dir)
		if err != nil {
			return err
		}
		// The tail scan behind LastSeq is deferred to its first call now (CLO-172), so this is
		// where a corrupt tail (a decode failure past the checksum, not the ordinary torn tail
		// of a live cell mid-append) would first show up; checked before `known` below is
		// trusted for the watermark comparison.
		if err := jr.LastSeqErr(); err != nil {
			jr.Close()
			return err
		}
		// The projector's engine state stands on a snapshot, and WHICH one is what keeps
		// history whole. The newest snapshot at or before the watermark lets the tail
		// re-apply the already projected span (the seq guard below emits nothing for it) and
		// then project everything since, so a projector that fell behind closes the gap
		// instead of skipping it. Only when no snapshot bridges the watermark to the log's
		// floor (the span below was sealed or trimmed away) does it stand on the newest one
		// and say, once and loudly, what the query side is missing. Found live on
		// 2026-08-16, twice: first the tail asked for sequence 1 of a log that starts at
		// 375908, forever; then the fix stood on the newest snapshot unconditionally and
		// silently skipped the span between the watermark and the shutdown snapshot.
		st := engine.NewState()
		from := uint64(0)
		floor, err := journal.FloorSeq(p.dir)
		if err != nil {
			return err
		}
		snaps, err := journal.Snapshots(p.dir)
		if err != nil {
			return err
		}
		// A watermark strictly past everything this directory ever recorded, live segments and
		// snapshots both, is not lag, it is a reused cell id: no incarnation of this journal
		// wrote that sequence, so the watermark belongs to a previous one (CLO-40; the case a
		// sealed segment leaves behind is exactly why snapshots count too, since a sealed
		// journal's live segments alone report zero). Continuing would either stand on a bogus
		// position forever (every cmd.Seq stays at or below wm, so nothing is ever seen as new
		// and the log is skipped in its entirety, silently) or overwrite rows that belong to
		// the old incarnation, which is worse. Refuse the pass loudly instead: Run's retry loop
		// backs this off like any other failed pass, the dedup in p.fails keeps the log from
		// becoming a wall, and the message names the fix so an operator does not have to
		// reconstruct it: call Store.ResetCell for this cell id before it can project.
		known := jr.LastSeq()
		for _, path := range snaps {
			if s := journal.SnapshotSeq(path); s > known {
				known = s
			}
		}
		if wm > known {
			jr.Close()
			p.Log.Error().Str("cell", p.cell).Uint64("watermark", wm).Uint64("journal_last_seq", known).
				Msg("store: projector watermark is past the end of its journal; this cell id was " +
					"reused for a new journal and the old incarnation's watermark is still in " +
					"progress. Call Store.ResetCell(ctx, cell) to clear the stale row before this " +
					"projector can run; it will not proceed against it")
			return fmt.Errorf("store: projector for cell %s has watermark %d past the journal's "+
				"last known sequence %d: this cell id was reused for a new journal; call "+
				"Store.ResetCell(ctx, %q) to clear the stale progress row before the projector "+
				"can run", p.cell, wm, known, p.cell)
		}
		restore := func(path string) bool {
			f, ferr := os.Open(path)
			if ferr != nil {
				p.Log.Warn().Str("snapshot", path).Err(ferr).
					Msg("store: projector snapshot does not open")
				return false
			}
			defer f.Close()
			// Keys-only: the projector only ever arbitrates a replay (Apply's idempotency
			// check, on the tail below) to throw the events away again, since a replay hit's
			// row upserts land at the original occurrence's seq and are already there. Holding
			// the window's stored event bytes here just to discard them on every hit is the
			// second copy CLO-15 found: a full RestoreState here was retaining roughly a
			// gigabyte the projector never reads.
			restored, rseq, rerr := engine.RestoreStateKeysOnly(f)
			if rerr != nil {
				p.Log.Warn().Str("snapshot", path).Err(rerr).
					Msg("store: projector snapshot does not restore")
				return false
			}
			st, from = restored, rseq
			return true
		}
		bridge := ""
		var bridgeSeq uint64
		for _, path := range snaps {
			// A bridge must sit at or below the watermark and still be continuable from
			// this log: its next command, seq+1, has to be at or past the floor.
			if s := journal.SnapshotSeq(path); s <= wm && s+1 >= floor && (bridge == "" || s > bridgeSeq) {
				bridge, bridgeSeq = path, s
			}
		}
		stood := bridge != "" && restore(bridge)
		run.Next("snapshot")
		switch {
		case stood:
			run.Send(run.Event(lv).Str("snapshot", filepath.Base(bridge)).Uint64("seq", bridgeSeq),
				"store: projector stood on the snapshot that bridges its watermark")
		case len(snaps) == 0:
			run.Send(run.Debug(), "store: projector found no snapshot, replaying the whole log")
		}
		if !stood && floor > 1 && len(snaps) > 0 {
			// No bridge: the span between the watermark and the floor is gone from here
			// (sealed segments or local retention hold it). Stand on the newest snapshot
			// rather than looping forever against a position that no longer exists.
			if restore(snaps[len(snaps)-1]) && wm < from {
				p.Log.Error().Uint64("watermark", wm).Uint64("seq", from).
					Msg("store: projector watermark is behind the journal's snapshot floor; " +
						"the gap cannot be projected from this journal (the sealed segments " +
						"hold it) and history between the two is missing from the query side")
			}
		}
		// With neither path taken and a floor at the top, from stays zero: the original
		// full replay, which also serves a fresh projection meeting an unsealed journal.
		p.jr = jr
		p.tail = jr.Tail(from)
		p.st = st
		p.watermark = wm
		p.pend = pending{}
		p.lastAt = 0
		// The line that says where a projector picked up. Without it the only evidence a
		// restart left behind was the rows it wrote, which is no evidence at all on a cell
		// that had nothing to write.
		run.Send(run.Done().Uint64("seq", from+1).Str("schema", schemaLabel(p.store.schema)).
			Uint64("watermark", wm).Uint64("floor", floor).Int("snapshots", len(snaps)),
			"store: projector replaying")
		p.hmu.Lock()
		if wm > p.health.Seq {
			p.health.Seq = wm
		}
		p.hmu.Unlock()
	}

	for {
		cmd, ok, err := p.tail.Next()
		if err != nil {
			p.reset()
			return err
		}
		if !ok {
			break
		}
		// The gateway stamped this command's clock before it was journaled, so it is the one
		// honest wall clock reading the projection has: how far behind real time the query
		// side is running. A refused command carries a timestamp too and moves the reading
		// just as much, which is right, because projecting it (to nothing) is still progress.
		p.lastAt = cmd.IssuedAt
		events, err := p.st.Apply(cmd)
		if err != nil && !stderrors.Is(err, engine.ErrIdemReplay) && !stderrors.Is(err, engine.ErrIdemReplayCold) {
			// A refused command emits nothing and projects nothing; ErrIdemReplay returns the
			// original's events, whose rows the upserts turn into no-ops, and ErrIdemReplayCold
			// returns none (the projector restores keys-only, so every replay it meets is cold).
			continue
		}
		if cmd.Seq > p.watermark && !p.SkipTenants[cmd.Tenant] {
			p.collect(cmd, events)
			// Only the original occurrence records, exactly as the engine does: a replay hit
			// has err set and a rejection never gets here.
			if err == nil && cmd.IdemKey != "" {
				p.collectReplay(cmd, events)
			}
		}
		p.pend.n++
		if p.pend.n >= flushEvery {
			rows += p.pend.n
			if err := p.flush(ctx, cmd.Seq); err != nil {
				p.reset()
				return err
			}
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
	}
	rows += p.pend.n
	if err := p.flush(ctx, p.tailSeq()); err != nil {
		p.reset()
		return err
	}
	if err := p.heartbeat(ctx); err != nil {
		p.reset()
		return err
	}
	return nil
}

// heartbeat proves the database is reachable and writable when the pass had nothing to write.
// It re-applies the progress row at the sequence it already holds: the monotone guard makes the
// update a no-op, so the only thing this can change is whether the projector knows it is broken.
// A flush counts as a heartbeat, so a busy projector never runs it.
func (p *Projector) heartbeat(ctx context.Context) error {
	if p.Heartbeat <= 0 {
		return nil
	}
	now := p.now()
	if !p.lastWrite.IsZero() && now.Sub(p.lastWrite) < p.Heartbeat {
		return nil
	}
	_, err := p.store.pool.Exec(ctx, `INSERT INTO progress (cell, seq) VALUES ($1, $2)
		ON CONFLICT (cell) DO UPDATE SET seq = excluded.seq
		WHERE excluded.seq > progress.seq`, p.cell, int64(p.watermark))
	if err != nil {
		return fmt.Errorf("store: heartbeat for %s at seq %d: %w", p.cell, p.watermark, err)
	}
	p.lastWrite = now
	return nil
}

// tailSeq is the journal sequence of the last command applied to the projector's state.
func (p *Projector) tailSeq() uint64 {
	return p.tail.Delivered()
}

// reset abandons the in-memory pass so the next CatchUp rebuilds from scratch. The watermark in
// the database still names everything durably projected, so nothing is lost and nothing doubles.
func (p *Projector) reset() {
	if p.tail != nil {
		p.tail.Close()
	}
	if p.jr != nil {
		p.jr.Close()
	}
	p.st, p.tail, p.jr = nil, nil, nil
	p.pend = pending{}
}

// collect turns one command's events into pending rows. Mutable rows (orders, markets) are
// snapshotted from the engine state right after the apply, so their content is a deterministic
// function of the seq that guards them.
// collectReplay stages a keyed command's response for idem_replays. The encoding is the
// engine's, so what comes back out of the table decodes with engine.DecodeEvents into the same
// events the original handler rendered; an encode failure here is the same impossibility the
// engine treats as fatal, and the projector treats it the same way rather than store a row it
// could not serve.
func (p *Projector) collectReplay(cmd engine.Command, events []engine.Event) {
	enc, err := engine.EncodeEvents(events)
	if err != nil {
		panic(fmt.Sprintf("store: idempotency replay cannot encode an event the engine emitted: %v", err))
	}
	if enc == nil {
		// Belt and braces with EncodeEvents: the column is NOT NULL and a nil slice is NULL to
		// the driver, which is a flush that fails forever.
		enc = []byte{}
	}
	p.pend.replays = append(p.pend.replays, replayRow{
		tenant: cmd.Tenant, key: engine.IdemKeyHash(cmd.IdemKey), seq: cmd.Seq,
		n: len(events), enc: enc, at: cmd.IssuedAt,
	})
}

func (p *Projector) collect(cmd engine.Command, events []engine.Event) {
	p.collectWebhooks(events)
	touchedOrders := map[engine.OrderID]uint64{}
	touchedMarkets := map[engine.MarketID]uint64{}
	for i := range events {
		ev := &events[i]
		switch b := ev.Body.(type) {
		case engine.Trade:
			p.pend.trades = append(p.pend.trades, tradeRow{
				tenant: ev.Tenant, market: ev.Market, seq: ev.Seq,
				tradeID: b.Trade, price: b.Price, qty: b.Qty,
				side: b.TakerSide.String(), at: ev.At,
			})
			if p.pend.candles == nil {
				p.pend.candles = map[candleKey]struct{}{}
			}
			p.pend.candles[candleKey{ev.Tenant, ev.Market, bucketOf(ev.At)}] = struct{}{}
			p.pend.addMinute(ev.Tenant, ev.Market, ev.At, ev.Seq, func(m *minuteRow) {
				m.trades++
			})
		case engine.Fill:
			p.pend.fills = append(p.pend.fills, fillRow{
				tenant: ev.Tenant, market: ev.Market, seq: ev.Seq,
				fillID: b.Fill, tradeID: b.Trade, order: b.Order, account: b.Account,
				side: b.Side.String(), price: b.Price, qty: b.Qty,
				liquidity: b.Liquidity.String(), fee: b.Fee, at: ev.At,
			})
			touchedOrders[b.Order] = ev.Seq
			// Volume and notional come from the taker fill only: a trade produces one taker
			// fill and one maker fill at the same price and qty, and counting both would
			// double every number here. The taker fill is exactly the trade's quantity and
			// price, so this is the same figure the tape shows, computed from the fill stream
			// as the card asks.
			if b.Liquidity == engine.LiquidityTaker {
				if mkt, ok := p.st.Market(ev.Tenant, ev.Market); ok {
					if notional, err := engine.Notional(b.Price, b.Qty, mkt.QtyScale); err == nil {
						p.pend.addMinute(ev.Tenant, ev.Market, ev.At, ev.Seq, func(m *minuteRow) {
							m.volumeLots += int64(b.Qty)
							m.notionalMinor += int64(notional)
						})
					}
				}
			}
		case engine.BalanceChanged:
			// Contract assets never reach the ledger listing: a position is not a balance,
			// which is the same reading the balances channel serves.
			if b.Asset.IsCurrency() {
				p.pend.ledger = append(p.pend.ledger, ledgerRow{
					tenant: ev.Tenant, market: ev.Market, seq: ev.Seq,
					account: b.Account, currency: string(b.Asset.Currency),
					reason:     b.Reason.String(),
					totalDelta: b.TotalDelta, heldDelta: b.HeldDelta,
					total: b.Total, held: b.Held, note: b.Note, at: ev.At,
				})
			}
		case engine.OrderAccepted:
			touchedOrders[b.Order] = ev.Seq
			p.pend.addMinute(ev.Tenant, ev.Market, ev.At, ev.Seq, func(m *minuteRow) {
				m.orders++
			})
		case engine.OrderCancelled:
			touchedOrders[b.Order] = ev.Seq
			p.pend.addMinute(ev.Tenant, ev.Market, ev.At, ev.Seq, func(m *minuteRow) {
				m.cancels++
			})
		case engine.OrderExpired:
			touchedOrders[b.Order] = ev.Seq
		case engine.WebhookDeleted:
			// The breaker's row is about a URL nobody will be called at again. Forgetting it
			// here keeps the suspended endpoints reading (store/metrics.go) honest, which a
			// deleted registration left suspended forever would not.
			p.store.Breaker().forget(endpointKey{ev.Tenant, b.Webhook})
			p.pend.forgotten = append(p.pend.forgotten, endpointKey{ev.Tenant, b.Webhook})
		case engine.MarketCreated:
			touchedMarkets[b.Market] = ev.Seq
		case engine.MarketUpdated:
			touchedMarkets[b.Market] = ev.Seq
		case engine.MarketResolved:
			touchedMarkets[b.Market] = ev.Seq
		case engine.MarketSettled:
			touchedMarkets[b.Market] = ev.Seq
		}
		// Balance history, account rows and currency configuration are later slices
		// (docs/GAPS.md); book deltas and key events are never projected.
	}

	for id, seq := range touchedOrders {
		o, ok := p.st.Order(cmd.Tenant, id)
		if !ok {
			continue // evicted in the same command batch: impossible today, harmless if not
		}
		if p.pend.orders == nil {
			p.pend.orders = map[ordKey]orderRow{}
		}
		key := ordKey{cmd.Tenant, string(id)}
		row := orderRow{
			tenant: cmd.Tenant, order: o.ID, market: o.Market, account: o.Account,
			clientOrderID: o.ClientOrderID, side: o.Side.String(), orderType: o.Type.String(),
			price: o.Price, qty: o.Qty, filled: o.Filled, status: o.Status.String(),
			tif: o.TIF.String(), feesPaid: o.FeesPaid,
			createdAt: o.CreatedAt, updatedAt: cmd.IssuedAt, seq: seq,
		}
		if prev, dup := p.pend.orders[key]; !dup || seq >= prev.seq {
			p.pend.orders[key] = row
		}
	}
	for id, seq := range touchedMarkets {
		m, ok := p.st.Market(cmd.Tenant, id)
		if !ok {
			continue
		}
		if p.pend.markets == nil {
			p.pend.markets = map[ordKey]marketRow{}
		}
		key := ordKey{cmd.Tenant, string(id)}
		scale, _ := p.st.CurrencyScale(cmd.Tenant, m.SettlementCurrency)
		row := marketRow{
			tenant: cmd.Tenant, market: m.ID, symbol: m.Symbol, kind: m.Kind.String(),
			status: m.Status.String(), settlement: m.SettlementCurrency,
			priceScale: scale, qtyScale: m.QtyScale, createdAt: m.CreatedAt, seq: seq,
		}
		if prev, dup := p.pend.markets[key]; !dup || seq >= prev.seq {
			p.pend.markets[key] = row
		}
	}
}

// flush writes the pending rows and the new watermark in one transaction. Idempotency does the
// rest: append rows conflict away, mutable rows upsert monotonically.
func (p *Projector) flush(ctx context.Context, upTo uint64) error {
	// Sampled engine time is drained here, not gated on upTo/watermark below: it carries no seq
	// (it is not an event), so a replay pass standing still at a watermark it has already
	// passed (rebuilding in-memory state from an old snapshot) must not swallow it. A quiet
	// flush with nothing new AND nothing sampled still takes neither statement nor transaction.
	var engineNanos map[gateway.EngineMarketKey]int64
	if p.EngineNanosSource != nil {
		engineNanos = p.EngineNanosSource()
	}
	if upTo <= p.watermark && len(engineNanos) == 0 {
		p.pend = pending{}
		return nil
	}
	b := &pgx.Batch{}
	for _, r := range p.pend.trades {
		b.Queue(`INSERT INTO trades (tenant_id, market_id, seq, trade_id, price, qty, taker_side, at)
			VALUES ($1,$2,$3,$4,$5,$6,$7,$8) ON CONFLICT DO NOTHING`,
			r.tenant, r.market, int64(r.seq), r.tradeID, int64(r.price), int64(r.qty), r.side, r.at)
	}
	for _, r := range p.pend.fills {
		b.Queue(`INSERT INTO fills (tenant_id, market_id, seq, fill_id, trade_id, order_id,
			account_id, side, price, qty, liquidity, fee, at)
			VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13) ON CONFLICT DO NOTHING`,
			r.tenant, r.market, int64(r.seq), r.fillID, r.tradeID, r.order,
			r.account, r.side, int64(r.price), int64(r.qty), r.liquidity, int64(r.fee), r.at)
	}
	for _, r := range p.pend.deliveries {
		b.Queue(`INSERT INTO webhook_deliveries (tenant_id, webhook_id, event_id, cell, url,
			event_type, payload, next_at, created_at)
			VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9) ON CONFLICT DO NOTHING`,
			r.tenant, r.webhook, r.eventID, p.cell, r.url, r.eventType, r.payload, r.at, r.at)
	}
	for _, k := range p.pend.forgotten {
		b.Queue(`DELETE FROM webhook_endpoints WHERE tenant_id = $1 AND webhook_id = $2`,
			k.tenant, k.webhook)
	}
	// What the breaker did not queue, counted per registration so the customer can see it on
	// the registration itself. In the flush transaction with the deliveries it replaces, so the
	// count and the rows can never disagree by more than a failed batch.
	for k, n := range p.pend.dropped {
		b.Queue(`INSERT INTO webhook_endpoints (tenant_id, webhook_id, suspended, since, dropped)
			VALUES ($1,$2,true,$3,$4)
			ON CONFLICT (tenant_id, webhook_id) DO UPDATE
			SET dropped = webhook_endpoints.dropped + EXCLUDED.dropped`,
			k.tenant, k.webhook, p.lastAt, n)
	}
	for _, r := range p.pend.replays {
		b.Queue(`INSERT INTO idem_replays (tenant_id, key_hash, seq, num_events, events, at)
			VALUES ($1,$2,$3,$4,$5,$6) ON CONFLICT DO NOTHING`,
			r.tenant, r.key[:], int64(r.seq), r.n, r.enc, r.at)
	}
	// The purge rides the journal's clock, like the engine's own expiry: p.lastAt is the
	// newest command's IssuedAt, so a replayed or restored projector purges at the same
	// points as the one it replaced, and a cell with no retention configured still never
	// keeps a response past the window it could be asked for.
	if p.lastAt > 0 && p.lastAt-p.lastReplayPurge >= replayPurgeEvery {
		b.Queue(`DELETE FROM idem_replays WHERE ctid IN
			(SELECT ctid FROM idem_replays WHERE at < $1 LIMIT 50000)`, p.lastAt-replayKeepNanos)
		p.lastReplayPurge = p.lastAt
	}
	for _, r := range p.pend.ledger {
		b.Queue(`INSERT INTO ledger_entries (tenant_id, market_id, seq, account_id, currency,
			reason, total_delta, held_delta, total, held, note, at)
			VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12) ON CONFLICT DO NOTHING`,
			r.tenant, r.market, int64(r.seq), r.account, r.currency, r.reason,
			int64(r.totalDelta), int64(r.heldDelta), int64(r.total), int64(r.held), r.note, r.at)
	}
	// Candle buckets are recomputed whole from the trades table, inside this same transaction, so
	// the aggregate sees the trades queued above. Recomputing rather than merging is what makes
	// the write idempotent: volume is never added to, it is derived again from deduplicated rows.
	// The last_seq guard refuses a stale recompute (one derived from fewer trades), which is the
	// only way two overlapping projectors of the same cell can disagree.
	for k := range p.pend.candles {
		fromNanos := k.bucket * int64(time.Second)
		toNanos := (k.bucket + 60) * int64(time.Second)
		b.Queue(`INSERT INTO candles_1m (tenant_id, market_id, bucket,
				open, high, low, close, volume, trades, first_seq, last_seq)
			SELECT $1, $2, $3,
				(SELECT price FROM trades WHERE tenant_id = $1 AND market_id = $2
				   AND at >= $4 AND at < $5 ORDER BY seq ASC LIMIT 1),
				MAX(price), MIN(price),
				(SELECT price FROM trades WHERE tenant_id = $1 AND market_id = $2
				   AND at >= $4 AND at < $5 ORDER BY seq DESC LIMIT 1),
				COALESCE(SUM(qty), 0)::bigint, COUNT(*), MIN(seq), MAX(seq)
			FROM trades WHERE tenant_id = $1 AND market_id = $2 AND at >= $4 AND at < $5
			HAVING COUNT(*) > 0
			ON CONFLICT (tenant_id, market_id, bucket) DO UPDATE SET
				open = excluded.open, high = excluded.high, low = excluded.low,
				close = excluded.close, volume = excluded.volume, trades = excluded.trades,
				first_seq = excluded.first_seq, last_seq = excluded.last_seq
			WHERE excluded.last_seq >= candles_1m.last_seq`,
			k.tenant, k.market, k.bucket, fromNanos, toNanos)
	}
	// market_minutes is a sum, not a snapshot, so the update adds this batch's deltas to
	// whatever is stored rather than overwriting it (contrast the markets and orders upserts
	// just below, which replace the row). last_seq is still the guard: collect only ever folds a
	// given command's events into pending once (the seq > watermark gate in catchUp), so in the
	// ordinary path this WHERE never fires, but it protects the same way the other tables'
	// guards do against a stale or duplicate flush landing twice.
	for k, r := range p.pend.minutes {
		var levelsEnd any
		if r.bookLevelsEnd != nil {
			levelsEnd = *r.bookLevelsEnd
		}
		b.Queue(`INSERT INTO market_minutes (tenant_id, market_id, minute, orders, cancels,
				trades, volume_lots, notional_minor, book_levels_end, ws_subs_end, last_seq)
			VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,NULL,$10)
			ON CONFLICT (tenant_id, market_id, minute) DO UPDATE SET
				orders = market_minutes.orders + excluded.orders,
				cancels = market_minutes.cancels + excluded.cancels,
				trades = market_minutes.trades + excluded.trades,
				volume_lots = market_minutes.volume_lots + excluded.volume_lots,
				notional_minor = market_minutes.notional_minor + excluded.notional_minor,
				book_levels_end = COALESCE(excluded.book_levels_end, market_minutes.book_levels_end),
				last_seq = excluded.last_seq
			WHERE excluded.last_seq > market_minutes.last_seq`,
			k.tenant, k.market, minuteTime(k.minute), r.orders, r.cancels, r.trades,
			r.volumeLots, r.notionalMinor, levelsEnd, int64(r.lastSeq))
	}
	// engine_nanos is folded in separately from the deltas above: it has no seq of its own, so
	// it is never covered by the last_seq guard, and it lands in the minute current at flush
	// time (wall clock) rather than any minute an event chose. A market with sampled time but
	// no other activity this flush still gets a row, defaulted everywhere else.
	if len(engineNanos) > 0 {
		bucket := minuteTime(bucketOf(p.now().UnixNano()))
		for k, nanos := range engineNanos {
			if nanos == 0 {
				continue
			}
			b.Queue(`INSERT INTO market_minutes (tenant_id, market_id, minute, engine_nanos)
				VALUES ($1,$2,$3,$4)
				ON CONFLICT (tenant_id, market_id, minute) DO UPDATE SET
					engine_nanos = market_minutes.engine_nanos + excluded.engine_nanos`,
				k.Tenant, k.Market, bucket, nanos)
		}
	}
	for _, r := range p.pend.markets {
		b.Queue(`INSERT INTO markets (tenant_id, market_id, symbol, kind, status,
			settlement_currency, price_scale, qty_scale, created_at, seq)
			VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10)
			ON CONFLICT (tenant_id, market_id) DO UPDATE SET
				symbol = excluded.symbol, kind = excluded.kind, status = excluded.status,
				settlement_currency = excluded.settlement_currency,
				price_scale = excluded.price_scale, qty_scale = excluded.qty_scale,
				seq = excluded.seq
			WHERE excluded.seq > markets.seq`,
			r.tenant, r.market, r.symbol, r.kind, r.status,
			r.settlement, int32(r.priceScale), int32(r.qtyScale), r.createdAt, int64(r.seq))
	}
	for _, r := range p.pend.orders {
		b.Queue(`INSERT INTO orders (tenant_id, order_id, market_id, account_id, client_order_id,
			side, order_type, price, qty, filled_qty, status, tif, fees_paid,
			created_at, updated_at, seq)
			VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16)
			ON CONFLICT (tenant_id, order_id) DO UPDATE SET
				filled_qty = excluded.filled_qty, status = excluded.status,
				fees_paid = excluded.fees_paid, updated_at = excluded.updated_at,
				seq = excluded.seq
			WHERE excluded.seq > orders.seq`,
			r.tenant, r.order, r.market, r.account, r.clientOrderID,
			r.side, r.orderType, int64(r.price), int64(r.qty), int64(r.filled), r.status, r.tif,
			int64(r.feesPaid), r.createdAt, r.updatedAt, int64(r.seq))
	}
	b.Queue(`INSERT INTO progress (cell, seq) VALUES ($1, $2)
		ON CONFLICT (cell) DO UPDATE SET seq = excluded.seq
		WHERE excluded.seq > progress.seq`, p.cell, int64(upTo))

	tx, err := p.store.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("store: beginning flush: %w", err)
	}
	defer tx.Rollback(context.WithoutCancel(ctx))
	if err := tx.SendBatch(ctx, b).Close(); err != nil {
		return fmt.Errorf("store: flushing %d commands to seq %d: %w", p.pend.n, upTo, err)
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("store: committing flush to seq %d: %w", upTo, err)
	}
	// An engine-nanos-only flush (upTo <= p.watermark, taken past the early return above
	// because the hook had something to add) must never move the watermark or the published
	// seq backward: those two still describe the journal position, which sampled engine time
	// carries no opinion about.
	if upTo > p.watermark {
		p.watermark = upTo
	}
	p.pend = pending{}
	// Publish the new durable position now rather than at the end of the pass: a projector
	// working through a long backlog in flushEvery batches is making visible progress, and a
	// gauge that only moved when the whole backlog cleared would look identical to one that
	// was stuck.
	now := p.now()
	p.lastWrite = now
	p.hmu.Lock()
	if p.watermark > p.health.Seq {
		p.health.Seq = p.watermark
	}
	p.health.At = p.lastAt
	p.health.LastFlush = now
	p.hmu.Unlock()
	return nil
}
