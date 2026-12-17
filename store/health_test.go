package store_test

// The projection's health readings against a real database and a real journal. Every test here
// is one shape of the 2026-08-18 incident, in which the sandbox's projection database reached
// its free tier ceiling, went read-only during a retention sweep, then crash-looped with a full
// disk, and nobody saw any of it for three days.

import (
	"bytes"
	"context"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/clobberhq/clobber/gateway"
	"github.com/clobberhq/clobber/internal/clog"
	"github.com/clobberhq/clobber/store"
	"github.com/clobberhq/clobber/store/storetest"
)

// journalSeq is what composition wires into Projector.JournalSeq: the cell's live position.
func journalSeq(f *fixture) func() uint64 {
	return func() uint64 {
		seq, err := f.cell.Applied()
		if err != nil {
			return 0
		}
		return seq
	}
}

// The central number: the projection's watermark against the journal's position, in sequences
// and in seconds. A projector that has caught up reports zero of both (give or take the age of
// the last command); one that stops reports exactly how far behind it fell.
func TestProjectionLagIsMeasuredInSequencesAndInSeconds(t *testing.T) {
	f := newFixture(t)
	f.proj.JournalSeq = journalSeq(f)
	key := f.bootstrap(t, "ten_lag")
	f.mustPost(t, "/v1/markets", key, "", rainMarket)
	alice := f.account(t, key, "alice")
	f.order(t, key, alice, "buy", "0.61", "10")
	f.catchUp(t)

	live := journalSeq(f)()
	h := f.proj.Health()
	if h.Seq != live {
		t.Fatalf("after catching up the projection is at %d, the journal at %d", h.Seq, live)
	}
	if got := h.LagSeq(live); got != 0 {
		t.Fatalf("sequence lag after catching up = %d, want 0", got)
	}
	if got := h.LagSeconds(time.Now()); got > 60 {
		t.Fatalf("time lag after catching up = %vs, want a fresh command", got)
	}
	if h.At == 0 {
		t.Fatal("the projection reports no durably projected command after projecting one")
	}
	caughtUpAt, caughtUpSeq := h.At, h.Seq

	// Trade on, project nothing. This is the designed lag: the write path never waits, so the
	// journal runs ahead and the query side is behind on purpose.
	bob := f.account(t, key, "bob")
	for i := 0; i < 5; i++ {
		f.order(t, key, bob, "sell", "0.61", "1")
	}
	live = journalSeq(f)()
	h = f.proj.Health()
	if h.Seq != caughtUpSeq {
		t.Fatalf("the projection moved without a pass: %d, was %d", h.Seq, caughtUpSeq)
	}
	if got := h.LagSeq(live); got == 0 {
		t.Fatalf("sequence lag with %d unprojected commands = 0", live-caughtUpSeq)
	} else if got != live-caughtUpSeq {
		t.Fatalf("sequence lag = %d, want %d", got, live-caughtUpSeq)
	}
	if h.At != caughtUpAt {
		t.Fatal("the durably projected timestamp moved without a pass")
	}

	// And it closes when the projector runs again.
	f.catchUp(t)
	live = journalSeq(f)()
	if got := f.proj.Health().LagSeq(live); got != 0 {
		t.Fatalf("sequence lag after catching up again = %d, want 0", got)
	}
}

// The incident, as an operator would have seen it on day one: the database dies, the projector
// keeps failing, and the two readings that matter grow without bound while the cell trades on.
func TestADeadProjectorShowsAsAGrowingAge(t *testing.T) {
	f := newFixture(t)
	f.proj.JournalSeq = journalSeq(f)
	key := f.bootstrap(t, "ten_dead")
	f.mustPost(t, "/v1/markets", key, "", rainMarket)
	alice := f.account(t, key, "alice")
	f.order(t, key, alice, "buy", "0.61", "10")

	t0 := time.Now()
	f.proj.Clock = func() time.Time { return t0 }
	f.catchUp(t)

	h := f.proj.Health()
	if got := h.HealthyAge(t0); got != 0 {
		t.Fatalf("healthy age right after a clean pass = %v, want 0", got)
	}
	if !h.DBWritable {
		t.Fatal("a clean pass left the database reported as unwritable")
	}
	frozenSeq := h.Seq

	// The database goes away. Note there is no new traffic: this is the quiet cell case, the
	// one a projector with no heartbeat would have reported as perfectly healthy forever.
	f.st.Close()

	forty := t0.Add(40 * time.Hour)
	f.proj.Clock = func() time.Time { return forty }
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := f.proj.CatchUp(ctx); err == nil {
		t.Fatal("a pass against a closed database reported success")
	}

	h = f.proj.Health()
	if h.Errors != 1 {
		t.Fatalf("errors after one failed pass = %d, want 1", h.Errors)
	}
	if h.DBWritable {
		t.Fatal("the database is closed and still reported writable")
	}
	if got := h.HealthyAge(forty); got != 40*3600 {
		t.Fatalf("healthy age forty hours after the last clean pass = %v, want %v",
			got, float64(40*3600))
	}
	if got := h.LagSeconds(forty); got < 40*3600 {
		t.Fatalf("time lag forty hours after the last projected command = %v, want at least %v",
			got, float64(40*3600))
	}
	if h.Seq != frozenSeq {
		t.Fatalf("the projection's position moved while the database was closed: %d, was %d",
			h.Seq, frozenSeq)
	}

	// Trading never noticed any of it, which is the design working, and is exactly why the
	// readings above have to exist.
	f.order(t, key, alice, "buy", "0.60", "5")
}

// The incident's opening move: a database that answers reads and refuses writes. It has to be
// visible as a refusal and not as one more retryable blip, because retrying is precisely what
// will not help.
//
// The refusal lands on the migration here and landed on a flush in the field; both go through
// the same accounting, and the flush wrap is covered as a unit in health_internal_test.go.
func TestAReadOnlyDatabaseIsVisibleAsARefusal(t *testing.T) {
	f := newFixture(t)
	key := f.bootstrap(t, "ten_ro")
	f.mustPost(t, "/v1/markets", key, "", rainMarket)
	alice := f.account(t, key, "alice")
	f.order(t, key, alice, "buy", "0.61", "10")
	f.catchUp(t)

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	admin, err := pgx.Connect(ctx, f.dsn)
	if err != nil {
		t.Fatalf("connecting to the scratch database: %v", err)
	}
	defer admin.Close(context.WithoutCancel(ctx))
	var dbName string
	if err := admin.QueryRow(ctx, "SELECT current_database()").Scan(&dbName); err != nil {
		t.Fatalf("reading the scratch database name: %v", err)
	}
	// Supabase flips exactly this when a project passes its disk ceiling. It applies to
	// sessions opened after it, which is why the projector below gets its own pool.
	if _, err := admin.Exec(ctx, "ALTER DATABASE "+dbName+" SET default_transaction_read_only = on"); err != nil {
		t.Fatalf("making the database read-only: %v", err)
	}
	t.Cleanup(func() {
		c, cerr := context.WithTimeout(context.Background(), 10*time.Second)
		defer cerr()
		conn, e := pgx.Connect(c, f.dsn)
		if e != nil {
			return
		}
		defer conn.Close(context.WithoutCancel(c))
		_, _ = conn.Exec(c, "ALTER DATABASE "+dbName+" RESET default_transaction_read_only")
	})

	frozen, err := store.Open(ctx, f.dsn)
	if err != nil {
		t.Fatalf("opening a second pool: %v", err)
	}
	defer frozen.Close()

	proj := store.NewProjector(frozen, f.dir, "cell_test")
	var buf bytes.Buffer
	proj.Log = clog.New(&buf, clog.Options{Level: clog.LevelInfo})

	if err := proj.CatchUp(ctx); err == nil {
		t.Fatal("a pass against a read-only database reported success")
	}

	h := proj.Health()
	if h.WriteRefusals != 1 {
		t.Fatalf("write refusals against a read-only database = %d, want 1 (last error: %s)",
			h.WriteRefusals, h.LastError)
	}
	if h.LastState != "25006" {
		t.Fatalf("sqlstate = %q, want 25006 (read_only_sql_transaction); last error: %s",
			h.LastState, h.LastError)
	}
	if h.DBWritable {
		t.Fatal("a read-only database is reported as writable")
	}
	lines := logLines(t, &buf)
	if len(lines) == 0 {
		t.Fatal("a read-only database produced no log line at all, which is the incident")
	}
	found := false
	for _, l := range lines {
		if l["level"] == "error" && l["sqlstate"] == "25006" {
			found = true
		}
	}
	if !found {
		t.Fatalf("nothing in the log names the refusal:\n%+v", lines)
	}

	// A second pass counts again and stays quiet: Run's own per-pass line carries the rest.
	before := len(lines)
	if err := proj.CatchUp(ctx); err == nil {
		t.Fatal("the second pass against a read-only database reported success")
	}
	if h := proj.Health(); h.WriteRefusals != 2 {
		t.Fatalf("write refusals after two passes = %d, want 2", h.WriteRefusals)
	}
	if lines = logLines(t, &buf); len(lines) != before {
		t.Fatalf("the refusal was announced twice: %+v", lines[before:])
	}
}

// The sweeper's own readings. It is where the incident actually landed, and before this it had
// exactly one log line and no series at all.
func TestRetentionSweepHealthIsRecorded(t *testing.T) {
	f := newFixture(t)
	key := f.bootstrap(t, "ten_ret")
	f.mustPost(t, "/v1/markets", key, "", rainMarket)
	alice := f.account(t, key, "alice")
	bob := f.account(t, key, "bob")
	f.order(t, key, alice, "buy", "0.61", "10")
	f.order(t, key, bob, "sell", "0.61", "10")
	f.catchUp(t)

	ret := store.NewRetention(f.st, time.Hour)
	t0 := time.Now()
	ret.Clock = func() time.Time { return t0 }

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	// A window that covers everything trims nothing, and still counts as a clean sweep: the
	// age gauge is about the sweeper running, not about it finding work.
	if n, err := ret.Sweep(ctx, t0); err != nil || n != 0 {
		t.Fatalf("sweep inside the window trimmed %d rows, err %v", n, err)
	}
	if h := ret.Health(); h.Sweeps != 1 || h.Errors != 0 || h.SweepAge(t0) != 0 {
		t.Fatalf("after a clean sweep: %+v", h)
	}

	// A window in the future trims the lot.
	if n, err := ret.Sweep(ctx, t0.Add(48*time.Hour)); err != nil || n == 0 {
		t.Fatalf("sweep past the window trimmed %d rows, err %v", n, err)
	}
	h := ret.Health()
	if h.Sweeps != 2 || h.Rows == 0 {
		t.Fatalf("after trimming: sweeps %d, rows %d", h.Sweeps, h.Rows)
	}

	// And the database dying mid-cleanup, which is the incident verbatim.
	f.st.Close()
	twoHours := t0.Add(2 * time.Hour)
	ret.Clock = func() time.Time { return twoHours }
	if _, err := ret.Sweep(ctx, twoHours); err == nil {
		t.Fatal("a sweep against a closed database reported success")
	}
	h = ret.Health()
	if h.Errors != 1 {
		t.Fatalf("retention errors after a failed sweep = %d, want 1", h.Errors)
	}
	if got := h.SweepAge(twoHours); got != 7200 {
		t.Fatalf("sweep age two hours after the last clean sweep = %v, want 7200", got)
	}
}

// The seam, end to end: the gauges registered from this package come out of the cell's own
// /metrics, next to clobber_journal_seq, and the subtraction an operator would do is zero on a
// caught-up projection. No sample carries a tenant label; these are cell-wide numbers.
func TestProjectionGaugesRenderOnTheCellScrape(t *testing.T) {
	f := newFixture(t)
	f.proj.JournalSeq = journalSeq(f)
	f.proj.RegisterMetrics(f.cell.Metrics())

	ret := store.NewRetention(f.st, time.Hour)
	ret.RegisterMetrics(f.cell.Metrics())

	key := f.bootstrap(t, "ten_scrape")
	f.mustPost(t, "/v1/markets", key, "", rainMarket)
	alice := f.account(t, key, "alice")
	f.order(t, key, alice, "buy", "0.61", "10")
	f.catchUp(t)

	body := scrape(t, f)
	for _, name := range []string{
		"clobber_projection_seq",
		"clobber_projection_lag_seq",
		"clobber_projection_lag_seconds",
		"clobber_projection_healthy_age_seconds",
		"clobber_projection_db_writable",
		"clobber_projection_errors",
		"clobber_projection_write_refusals",
		"clobber_retention_sweep_age_seconds",
		"clobber_retention_rows",
		"clobber_retention_errors",
	} {
		if _, ok := gaugeValue(body, name); !ok {
			t.Fatalf("%s is missing from the scrape:\n%s", name, body)
		}
	}

	journal, ok := gaugeValue(body, "clobber_journal_seq")
	if !ok {
		t.Fatal("clobber_journal_seq is missing, so nothing can be subtracted from it")
	}
	projection, _ := gaugeValue(body, "clobber_projection_seq")
	if journal != projection {
		t.Fatalf("journal at %v, projection at %v, want them equal after catching up",
			journal, projection)
	}
	if lag, _ := gaugeValue(body, "clobber_projection_lag_seq"); lag != 0 {
		t.Fatalf("clobber_projection_lag_seq = %v after catching up, want 0", lag)
	}
	if w, _ := gaugeValue(body, "clobber_projection_db_writable"); w != 1 {
		t.Fatalf("clobber_projection_db_writable = %v, want 1", w)
	}
	if e, _ := gaugeValue(body, "clobber_projection_errors"); e != 0 {
		t.Fatalf("clobber_projection_errors = %v on a clean run, want 0", e)
	}

	// Cardinality and isolation: not one projection series may carry a tenant label, because
	// none of them is a tenant's business and none of them may grow with the tenant count.
	for _, line := range strings.Split(body, "\n") {
		if strings.HasPrefix(line, "clobber_projection") || strings.HasPrefix(line, "clobber_retention") {
			if strings.Contains(line, "{") {
				t.Fatalf("a projection series carries a label: %q", line)
			}
		}
	}
}

// A projector with a live journal position skips the lag_seq gauge when composition did not
// wire one, rather than publishing a series that silently means something else.
func TestLagSeqGaugeIsAbsentWithoutAJournalPosition(t *testing.T) {
	f := newFixture(t)
	f.proj.RegisterMetrics(f.cell.Metrics())
	key := f.bootstrap(t, "ten_nolag")
	f.mustPost(t, "/v1/markets", key, "", rainMarket)
	f.catchUp(t)

	body := scrape(t, f)
	if _, ok := gaugeValue(body, "clobber_projection_seq"); !ok {
		t.Fatal("clobber_projection_seq is missing")
	}
	if _, ok := gaugeValue(body, "clobber_projection_lag_seq"); ok {
		t.Fatal("clobber_projection_lag_seq was published with no journal position wired")
	}
}

// The heartbeat on its own terms: a projector with nothing new to project still proves the
// database is writable, and reports it broken when it is not. Before it, a quiet cell reported
// a healthy projector against a database that had been gone for days.
func TestAQuietProjectorStillProbesTheDatabase(t *testing.T) {
	dsn := storetest.ScratchDB(t)
	st, err := store.Open(context.Background(), dsn)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()

	dir := t.TempDir()
	cell, err := gateway.Open(dir)
	if err != nil {
		t.Fatalf("new cell: %v", err)
	}
	defer cell.Close()

	proj := store.NewProjector(st, dir, "cell_quiet")
	t0 := time.Now()
	proj.Clock = func() time.Time { return t0 }

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if err := proj.CatchUp(ctx); err != nil {
		t.Fatalf("first pass over an empty journal: %v", err)
	}

	// Nothing is journaled, nothing is projected, and the pass is still clean: this is the
	// idle cell, and it must read as healthy.
	if h := proj.Health(); h.Errors != 0 || !h.DBWritable || h.HealthyAge(t0) != 0 {
		t.Fatalf("an idle projector against a live database reads unhealthy: %+v", h)
	}

	// Now the database goes away, still with nothing to project. Past the heartbeat interval
	// the pass has to fail.
	st.Close()
	later := t0.Add(time.Hour)
	proj.Clock = func() time.Time { return later }
	if err := proj.CatchUp(ctx); err == nil {
		t.Fatal("an idle pass against a closed database reported success, which is the hole")
	}
	h := proj.Health()
	if h.Errors != 1 || h.DBWritable {
		t.Fatalf("after the heartbeat failed: errors %d, writable %v", h.Errors, h.DBWritable)
	}
	if got := h.HealthyAge(later); got != 3600 {
		t.Fatalf("healthy age an hour after the last clean pass = %v, want 3600", got)
	}
}

// scrape renders the cell's /metrics the way Prometheus would read it.
func scrape(t *testing.T, f *fixture) string {
	t.Helper()
	w := httptest.NewRecorder()
	f.cell.MetricsHandler()(w, httptest.NewRequest("GET", "/metrics", nil))
	return w.Body.String()
}

// gaugeValue pulls one unlabelled sample out of an exposition body.
func gaugeValue(body, name string) (float64, bool) {
	for _, line := range strings.Split(body, "\n") {
		if strings.HasPrefix(line, "#") {
			continue
		}
		rest, ok := strings.CutPrefix(line, name+" ")
		if !ok {
			continue
		}
		v, err := strconv.ParseFloat(strings.TrimSpace(rest), 64)
		if err != nil {
			return 0, false
		}
		return v, true
	}
	return 0, false
}

// Retention is what keeps the projection from growing without bound, so how big it actually is
// belongs next to it: a sweep trimming ninety thousand rows an hour while the size climbs anyway
// is a window that stopped being enough. That is the 2026-08-18 incident, where the database hit
// its tier's ceiling and turned read-only in the middle of a cleanup, with no series that had
// been climbing towards it.
func TestRetentionMeasuresHowBigTheProjectionIs(t *testing.T) {
	f := newFixture(t)
	key := f.bootstrap(t, "ten_size")
	f.mustPost(t, "/v1/markets", key, "", rainMarket)
	alice := f.account(t, key, "alice")
	bob := f.account(t, key, "bob")
	f.order(t, key, alice, "buy", "0.61", "10")
	f.order(t, key, bob, "sell", "0.61", "10")
	f.catchUp(t)

	ret := store.NewRetention(f.st, time.Hour)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	// Nothing measured yet, and the gauges read that as "publish nothing" rather than zero.
	if h := ret.Health(); !h.SizedAt.IsZero() || h.DatabaseBytes != 0 || h.SchemaBytes != 0 {
		t.Fatalf("a sweeper that never swept reports a size: %+v", h)
	}

	if _, err := ret.Sweep(ctx, time.Now()); err != nil {
		t.Fatalf("sweep: %v", err)
	}
	h := ret.Health()
	if h.SizedAt.IsZero() {
		t.Fatal("a sweep left no measurement behind")
	}
	if h.DatabaseBytes <= 0 {
		t.Fatalf("the database measured %d bytes", h.DatabaseBytes)
	}
	if h.SchemaBytes <= 0 {
		t.Fatalf("the projection's schema measured %d bytes", h.SchemaBytes)
	}
	// The schema is part of the database, never more than it.
	if h.SchemaBytes > h.DatabaseBytes {
		t.Fatalf("the schema (%d) is bigger than its database (%d)",
			h.SchemaBytes, h.DatabaseBytes)
	}

	// A database that is gone cannot be measured, and the previous reading has to stand: an
	// outage is not the projection shrinking to nothing.
	before := ret.Health()
	f.st.Close()
	if _, err := ret.Sweep(ctx, time.Now()); err == nil {
		t.Fatal("a sweep against a closed database reported success")
	}
	after := ret.Health()
	if after.DatabaseBytes != before.DatabaseBytes || after.SchemaBytes != before.SchemaBytes {
		t.Fatalf("a failed measurement moved the reading: %+v then %+v", before, after)
	}
}
