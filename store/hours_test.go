package store_test

// The hourly rollup (docs/BACKLOG.md W6-E1, M5.4's 13 month billing window): market_hours is
// built by the retention sweep from market_minutes, one row per complete hour, and the sweep's
// two new windows (market_minutes trimmed only once its hour is rolled, market_hours trimmed on
// its own longer window). Rows are planted directly with pgx, the way TestRetentionSweep in
// ledger_test.go plants aged history, so every test controls its own clock through the explicit
// `now` argument Retention.Sweep takes rather than racing the wall clock.

import (
	"context"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/clobberhq/clobber/store"
	"github.com/clobberhq/clobber/store/storetest"
)

// hoursFixture is a bare, migrated projection database: no journal, no cell, just the schema
// this file's tests plant rows into directly.
type hoursFixture struct {
	st  *store.Store
	dsn string
}

func newHoursFixture(t *testing.T) *hoursFixture {
	t.Helper()
	dsn := storetest.ScratchDB(t)
	st, err := store.Open(context.Background(), dsn)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(st.Close)
	if err := st.Migrate(context.Background()); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	return &hoursFixture{st: st, dsn: dsn}
}

func (f *hoursFixture) conn(t *testing.T) *pgx.Conn {
	t.Helper()
	conn, err := pgx.Connect(context.Background(), f.dsn)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(func() { conn.Close(context.Background()) })
	return conn
}

// insertMinute plants one market_minutes row directly, bypassing the projector entirely: this
// file tests the retention sweep's own rollup, not how a minute's row gets filled.
func (f *hoursFixture) insertMinute(t *testing.T, tenant, market string, minute time.Time,
	orders, cancels, trades, volumeLots, notionalMinor int64, bookLevelsEnd, wsSubsEnd *int32) {
	t.Helper()
	conn := f.conn(t)
	_, err := conn.Exec(context.Background(), `
		INSERT INTO market_minutes (tenant_id, market_id, minute, orders, cancels, trades,
			volume_lots, notional_minor, book_levels_end, ws_subs_end, last_seq)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,1)`,
		tenant, market, minute, orders, cancels, trades, volumeLots, notionalMinor,
		bookLevelsEnd, wsSubsEnd)
	if err != nil {
		t.Fatalf("planting minute: %v", err)
	}
}

func (f *hoursFixture) insertHour(t *testing.T, tenant, market string, hour time.Time) {
	t.Helper()
	conn := f.conn(t)
	_, err := conn.Exec(context.Background(), `
		INSERT INTO market_hours (tenant_id, market_id, hour, orders, cancels, trades,
			volume_lots, notional_minor, minutes_rolled)
		VALUES ($1,$2,$3,1,1,1,1,1,1)`, tenant, market, hour)
	if err != nil {
		t.Fatalf("planting hour: %v", err)
	}
}

type hourRow struct {
	orders, cancels, trades int64
	volumeLots              int64
	notionalMinor           int64
	bookLevelsEnd           *int32
	wsSubsEnd               *int32
	minutesRolled           int32
}

// equal compares by value: bookLevelsEnd and wsSubsEnd are pointers into two separate scans, so
// a plain == would always fail on the pointers even when the numbers underneath match.
func (r hourRow) equal(o hourRow) bool {
	deref := func(p *int32) (int32, bool) {
		if p == nil {
			return 0, false
		}
		return *p, true
	}
	rb, rbOK := deref(r.bookLevelsEnd)
	ob, obOK := deref(o.bookLevelsEnd)
	rw, rwOK := deref(r.wsSubsEnd)
	ow, owOK := deref(o.wsSubsEnd)
	return r.orders == o.orders && r.cancels == o.cancels && r.trades == o.trades &&
		r.volumeLots == o.volumeLots && r.notionalMinor == o.notionalMinor &&
		r.minutesRolled == o.minutesRolled &&
		rbOK == obOK && rb == ob && rwOK == owOK && rw == ow
}

func (f *hoursFixture) queryHour(t *testing.T, tenant, market string, hour time.Time) (hourRow, bool) {
	t.Helper()
	conn := f.conn(t)
	var r hourRow
	err := conn.QueryRow(context.Background(), `
		SELECT orders, cancels, trades, volume_lots, notional_minor, book_levels_end,
			ws_subs_end, minutes_rolled
		  FROM market_hours WHERE tenant_id = $1 AND market_id = $2 AND hour = $3`,
		tenant, market, hour).Scan(&r.orders, &r.cancels, &r.trades, &r.volumeLots,
		&r.notionalMinor, &r.bookLevelsEnd, &r.wsSubsEnd, &r.minutesRolled)
	if err == pgx.ErrNoRows {
		return hourRow{}, false
	}
	if err != nil {
		t.Fatalf("querying hour: %v", err)
	}
	return r, true
}

func (f *hoursFixture) countMinutes(t *testing.T, tenant, market string) int {
	t.Helper()
	conn := f.conn(t)
	var n int
	if err := conn.QueryRow(context.Background(),
		`SELECT count(*) FROM market_minutes WHERE tenant_id = $1 AND market_id = $2`,
		tenant, market).Scan(&n); err != nil {
		t.Fatalf("counting minutes: %v", err)
	}
	return n
}

func (f *hoursFixture) countHours(t *testing.T, tenant, market string) int {
	t.Helper()
	conn := f.conn(t)
	var n int
	if err := conn.QueryRow(context.Background(),
		`SELECT count(*) FROM market_hours WHERE tenant_id = $1 AND market_id = $2`,
		tenant, market).Scan(&n); err != nil {
		t.Fatalf("counting hours: %v", err)
	}
	return n
}

func i32(v int32) *int32 { return &v }

// TestHourlyRollupSumsACompleteHour: a complete hour's minutes fold into one market_hours row,
// summed, with book_levels_end and ws_subs_end carrying the latest non-null minute's value even
// when a later minute in the hour left them null.
func TestHourlyRollupSumsACompleteHour(t *testing.T) {
	f := newHoursFixture(t)
	hourStart := time.Now().UTC().Add(-3 * time.Hour).Truncate(time.Hour)
	f.insertMinute(t, "t_hr_a", "mkt_a", hourStart, 2, 1, 1, 10, 610, i32(3), i32(7))
	f.insertMinute(t, "t_hr_a", "mkt_a", hourStart.Add(time.Minute), 1, 0, 0, 0, 0, nil, nil)
	f.insertMinute(t, "t_hr_a", "mkt_a", hourStart.Add(2*time.Minute), 3, 0, 2, 5, 300, i32(9), i32(4))

	ret := store.NewRetention(f.st, 24*time.Hour)
	if _, err := ret.Sweep(context.Background(), time.Now()); err != nil {
		t.Fatalf("sweep: %v", err)
	}

	row, ok := f.queryHour(t, "t_hr_a", "mkt_a", hourStart)
	if !ok {
		t.Fatal("no hour row after sweeping a complete hour")
	}
	if row.orders != 6 || row.cancels != 1 || row.trades != 3 {
		t.Fatalf("counts: %+v", row)
	}
	if row.volumeLots != 15 || row.notionalMinor != 910 {
		t.Fatalf("sums: %+v", row)
	}
	if row.bookLevelsEnd == nil || *row.bookLevelsEnd != 9 {
		t.Fatalf("book_levels_end = %v, want the latest non-null minute's value (9)", row.bookLevelsEnd)
	}
	if row.wsSubsEnd == nil || *row.wsSubsEnd != 4 {
		t.Fatalf("ws_subs_end = %v, want the latest non-null minute's value (4)", row.wsSubsEnd)
	}
	if row.minutesRolled != 3 {
		t.Fatalf("minutes_rolled = %d, want 3", row.minutesRolled)
	}
}

// TestHourlyRollupSkipsThePartialCurrentHour: a minute in the hour that is still running never
// rolls, so no market_hours row appears for it.
func TestHourlyRollupSkipsThePartialCurrentHour(t *testing.T) {
	f := newHoursFixture(t)
	minute := time.Now().UTC().Truncate(time.Minute)
	f.insertMinute(t, "t_hr_b", "mkt_b", minute, 1, 0, 0, 0, 0, nil, nil)

	ret := store.NewRetention(f.st, 24*time.Hour)
	if _, err := ret.Sweep(context.Background(), time.Now()); err != nil {
		t.Fatalf("sweep: %v", err)
	}

	if n := f.countHours(t, "t_hr_b", "mkt_b"); n != 0 {
		t.Fatalf("hours rolled for the running hour: %d, want 0", n)
	}
	if n := f.countMinutes(t, "t_hr_b", "mkt_b"); n != 1 {
		t.Fatalf("the partial hour's minute was trimmed: %d rows left, want 1", n)
	}
}

// TestHourlyRollupIsIdempotent: re-running the roll over the same, still-present minutes
// produces the identical row, not a doubled one, because the roll recomputes full sums from
// market_minutes rather than adding to what is stored.
func TestHourlyRollupIsIdempotent(t *testing.T) {
	f := newHoursFixture(t)
	hourStart := time.Now().UTC().Add(-3 * time.Hour).Truncate(time.Hour)
	f.insertMinute(t, "t_hr_c", "mkt_c", hourStart, 4, 2, 1, 8, 480, i32(5), nil)

	ret := store.NewRetention(f.st, 24*time.Hour)
	if _, err := ret.Sweep(context.Background(), time.Now()); err != nil {
		t.Fatalf("first sweep: %v", err)
	}
	before, ok := f.queryHour(t, "t_hr_c", "mkt_c", hourStart)
	if !ok {
		t.Fatal("no hour row after the first sweep")
	}

	if _, err := ret.Sweep(context.Background(), time.Now()); err != nil {
		t.Fatalf("second sweep: %v", err)
	}
	after, ok := f.queryHour(t, "t_hr_c", "mkt_c", hourStart)
	if !ok {
		t.Fatal("no hour row after the second sweep")
	}
	if !before.equal(after) {
		t.Fatalf("rerunning the roll changed the row:\n before %+v\n after %+v", before, after)
	}
}

// TestMinutesTrimmedOnlyAfterTheirHourIsRolled: a minute past the minutes window is left alone
// while its hour is still running (age alone is not enough to trim it), and gets trimmed, with
// its hour rolled first, once the hour completes.
func TestMinutesTrimmedOnlyAfterTheirHourIsRolled(t *testing.T) {
	f := newHoursFixture(t)
	hourStart := time.Now().UTC().Truncate(time.Hour)
	minute := hourStart.Add(50 * time.Minute)
	f.insertMinute(t, "t_hr_d", "mkt_d", minute, 1, 0, 1, 3, 150, i32(2), nil)

	ret := store.NewRetention(f.st, 24*time.Hour)
	ret.MinutesAge = 5 * time.Minute

	// now1: the minute is already 6 minutes old (past the 5 minute window), but its hour (ending
	// at hourStart+60m) is not complete relative to now1 (hour end must be before now1 - 1m).
	now1 := minute.Add(6 * time.Minute)
	if _, err := ret.Sweep(context.Background(), now1); err != nil {
		t.Fatalf("first sweep: %v", err)
	}
	if n := f.countHours(t, "t_hr_d", "mkt_d"); n != 0 {
		t.Fatalf("the running hour rolled early: %d rows", n)
	}
	if n := f.countMinutes(t, "t_hr_d", "mkt_d"); n != 1 {
		t.Fatalf("an unrolled minute was trimmed by age alone: %d rows left, want 1", n)
	}

	// now2: past the hour's end, so this sweep rolls it, and the now-rolled minute (still past
	// the 5 minute window) is trimmed in the same pass.
	now2 := hourStart.Add(62 * time.Minute)
	if _, err := ret.Sweep(context.Background(), now2); err != nil {
		t.Fatalf("second sweep: %v", err)
	}
	row, ok := f.queryHour(t, "t_hr_d", "mkt_d", hourStart)
	if !ok {
		t.Fatal("no hour row after the hour completed")
	}
	if row.orders != 1 || row.volumeLots != 3 {
		t.Fatalf("rolled hour: %+v", row)
	}
	if n := f.countMinutes(t, "t_hr_d", "mkt_d"); n != 0 {
		t.Fatalf("the rolled, aged minute survived: %d rows left, want 0", n)
	}
}

// TestHoursTrimmedPastTheirOwnWindow: a market_hours row older than HoursAge is deleted outright.
func TestHoursTrimmedPastTheirOwnWindow(t *testing.T) {
	f := newHoursFixture(t)
	hour := time.Now().UTC().Add(-400 * 24 * time.Hour).Truncate(time.Hour)
	f.insertHour(t, "t_hr_e", "mkt_e", hour)

	ret := store.NewRetention(f.st, 24*time.Hour)
	ret.HoursAge = 395 * 24 * time.Hour

	if _, err := ret.Sweep(context.Background(), time.Now()); err != nil {
		t.Fatalf("sweep: %v", err)
	}
	if n := f.countHours(t, "t_hr_e", "mkt_e"); n != 0 {
		t.Fatalf("the aged hour survived: %d rows left, want 0", n)
	}
}

// CLO-214: the hourly rollup used to live inside the deletion gate, so a cell configured to keep
// its history (retention zero, the commented-out default in clobberd.env.example) built no
// market_hours at all. That is the only series with the 13 month window billing reads, and the
// failure was invisible: the raw tables just kept growing and nobody noticed the rollup missing
// until a month older than market_minutes was needed.
func TestHourlyRollupRunsWithRetentionDisabled(t *testing.T) {
	f := newHoursFixture(t)
	hourStart := time.Now().UTC().Add(-3 * time.Hour).Truncate(time.Hour)
	f.insertMinute(t, "t_hr_keep", "mkt_keep", hourStart, 2, 1, 1, 10, 610, i32(3), i32(7))
	f.insertMinute(t, "t_hr_keep", "mkt_keep", hourStart.Add(time.Minute), 1, 0, 2, 5, 300, nil, nil)

	// Zero history: keep everything. Minutes and hours windows are left at their defaults,
	// which are what a cell would carry, so this proves the deletions are declined by the
	// setting and not by the windows happening to be long.
	ret := store.NewRetention(f.st, 0)
	if _, err := ret.Sweep(context.Background(), time.Now()); err != nil {
		t.Fatalf("sweep: %v", err)
	}

	row, ok := f.queryHour(t, "t_hr_keep", "mkt_keep", hourStart)
	if !ok {
		t.Fatal("a cell that keeps everything built no hour row, which is the bug this test exists for")
	}
	if row.trades != 3 || row.minutesRolled != 2 {
		t.Fatalf("the rolled hour is wrong: %+v", row)
	}
	// And it deleted nothing: the minutes it just rolled are still there.
	if n := f.countMinutes(t, "t_hr_keep", "mkt_keep"); n != 2 {
		t.Fatalf("minutes left after a keep-everything sweep: %d, want 2", n)
	}
}

// The rollup has to preserve the total it is summing, or the invoice's long window says something
// different from the short one. This is the market_hours half of the meter's reconciliation
// (difftest's TestTradesMeterReconciliation holds the other three sources).
func TestHourlyRollupPreservesTheTradeTotal(t *testing.T) {
	f := newHoursFixture(t)
	hourStart := time.Now().UTC().Add(-4 * time.Hour).Truncate(time.Hour)
	// Two complete hours, several minutes each, two markets, so the sum is over something.
	var want int64
	for h := 0; h < 2; h++ {
		for m := 0; m < 5; m++ {
			trades := int64(h*10 + m + 1)
			f.insertMinute(t, "t_hr_sum", "mkt_x",
				hourStart.Add(time.Duration(h)*time.Hour+time.Duration(m)*time.Minute),
				1, 0, trades, trades, trades*61, nil, nil)
			want += trades
		}
	}
	f.insertMinute(t, "t_hr_sum", "mkt_y", hourStart.Add(2*time.Minute), 1, 0, 7, 7, 427, nil, nil)
	want += 7

	ret := store.NewRetention(f.st, 0) // keep everything: the minutes stay, so both sides exist
	if _, err := ret.Sweep(context.Background(), time.Now()); err != nil {
		t.Fatalf("sweep: %v", err)
	}

	conn := f.conn(t)
	var minutes, hours int64
	if err := conn.QueryRow(context.Background(), `SELECT
		(SELECT COALESCE(sum(trades), 0) FROM market_minutes WHERE tenant_id = $1),
		(SELECT COALESCE(sum(trades), 0) FROM market_hours WHERE tenant_id = $1)`,
		"t_hr_sum").Scan(&minutes, &hours); err != nil {
		t.Fatalf("summing: %v", err)
	}
	if minutes != want {
		t.Fatalf("the minutes hold %d trades, the test inserted %d", minutes, want)
	}
	if hours != minutes {
		t.Fatalf("the hourly rollup holds %d trades and the minutes hold %d", hours, minutes)
	}
}
