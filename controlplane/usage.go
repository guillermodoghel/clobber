// Usage aggregation (W6-B5, docs/BACKLOG.md): every minute, on top of the /healthz scrape
// scrape.go already runs, the same Scraper also GETs each cell's admin /metrics, parses it with
// promtext.go and turns the per tenant series into one usage_minutes row per tenant per minute.
// A once-per-hour pass in the same loop rolls completed days into usage_daily.
//
// P1 (docs/BACKLOG.md) and ROADMAP.md's "the three per tenant numbers" govern every choice here:
// usage is aggregated, priced by nobody. Commands, refusals and engine time are stored side by
// side but never combined into one number, because CLAUDE.md and ROADMAP.md say they answer
// different questions (an auditable meter, a cap input, a placement signal) and T40 (which one,
// if any, the invoice reads) is still open. See docs/DECISIONS.md, "Usage is aggregated by
// scraping, priced by nobody yet, 2026-08-28".
package controlplane

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/clobberhq/clobber/controlplane/routing"
	"github.com/clobberhq/clobber/engine"
	"github.com/clobberhq/clobber/errors"

	"github.com/clobberhq/clobber/internal/clog"
)

// usageMinuteWindow and usageDayWindow bound GET .../usage's ?from&to range, per the card: 24h
// for granularity=minute (1440 rows per tenant, plenty for the overview screen) and 400 days for
// granularity=day (a little over a year, so a customer's first full year never needs a second
// call).
const (
	usageMinuteWindow = 24 * time.Hour
	usageDayWindow    = 400 * 24 * time.Hour
)

// UsageMinute is one tenant's usage for one wall-clock minute, written by the scraper from one
// cell's /metrics. Commands, CommandsByKind, Trades, Refusals and EngineNanos are DELTAS since
// the previous scrape of that cell (or, when Reset is true, the cell's raw total, because a lower
// total than last seen means the cell restarted and its counters started over, so there is no
// previous value to subtract: see docs/DECISIONS.md). PriceLevels and RestingOrders are gauges,
// so they carry the latest value, never a delta.
type UsageMinute struct {
	Tenant         engine.TenantID
	Minute         time.Time
	CellID         routing.CellID
	Commands       int64
	CommandsByKind map[string]int64
	// Trades is the meter the invoice reads: matches, both legs counted once. It is stored beside
	// the other three and never combined with them, same rule as always (P1): the roles stay
	// separate, and this is the only one money is a function of.
	Trades        int64
	Refusals      int64
	EngineNanos   int64
	PriceLevels   int
	RestingOrders int
	// Reset is true when this row's deltas are actually raw totals, because the cell's counters
	// were lower than the last scrape saw: the only explanation CLAUDE.md's engine model allows
	// for a monotonic counter going backwards is that the process restarted.
	Reset bool
}

// UsageDaily is one tenant's usage for one UTC day, rolled up from its usage_minutes rows.
// Commands, Trades, Refusals and EngineNanos are sums (deltas of deltas, so summing is exact even across
// a reset row, since a reset row's delta is still the right amount of usage that minute).
// MaxRestingOrders and MaxPriceLevels are the day's peak gauge reading, not a sum: summing a
// gauge across a day would not mean anything.
type UsageDaily struct {
	Tenant           engine.TenantID
	Day              time.Time
	Commands         int64
	Trades           int64
	Refusals         int64
	EngineNanos      int64
	MaxRestingOrders int
	MaxPriceLevels   int
}

// fetchMetrics GETs cell's admin /metrics with its resolved admin bearer, the same auth and
// timeout discipline as doScrape's /healthz call. A non-2xx status or a transport error both
// come back as an error: usage for a minute the cell did not answer is left unwritten rather
// than recorded as zero, so a cell outage never reads as "this tenant did nothing."
func (sc *Scraper) fetchMetrics(ctx context.Context, cell CellRecord) ([]byte, error) {
	token, err := sc.resolveToken(cell.AdminTokenRef)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet,
		strings.TrimRight(cell.AdminURL, "/")+"/metrics", nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+token)

	resp, err := sc.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("reading /metrics body: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("unexpected /metrics status %d", resp.StatusCode)
	}
	return body, nil
}

// cellCounterState is one cell's last-seen totals for every counter series the scraper tracks,
// so the next scrape can compute a delta. Keyed by a composite string rather than a struct so a
// series that stops appearing (a tenant migrates off the cell) just stops being read, never
// errors.
type cellCounterState struct {
	commands map[string]float64 // "tenant\x00kind" -> clobber_commands_total
	trades   map[string]float64 // "tenant\x00" -> clobber_trades_total (no second label)
	refusals map[string]float64 // "tenant\x00code" -> clobber_refusals_total
	engine   map[string]float64 // "tenant\x00kind" -> clobber_engine_seconds_total, in seconds
}

func newCellCounterState() *cellCounterState {
	return &cellCounterState{
		commands: make(map[string]float64),
		trades:   make(map[string]float64),
		refusals: make(map[string]float64),
		engine:   make(map[string]float64),
	}
}

func counterKey(tenant, second string) string { return tenant + "\x00" + second }

// maybeScrapeUsage GETs cell's /metrics at most once per wall-clock minute (the same one-write
// gate maybeWriteMinute uses for cell_minutes) and turns it into one UsageMinute row per tenant.
func (sc *Scraper) maybeScrapeUsage(ctx context.Context, cell CellRecord, now time.Time) {
	minute := now.Truncate(time.Minute)

	sc.mu.Lock()
	last, wrote := sc.usageWrittenMinute[cell.Cell.ID]
	should := !wrote || !last.Equal(minute)
	if should {
		sc.usageWrittenMinute[cell.Cell.ID] = minute
	}
	sc.mu.Unlock()
	if !should {
		return
	}

	body, err := sc.fetchMetrics(ctx, cell)
	if err != nil {
		// The cell did not answer /metrics this minute: nothing to aggregate, and nothing to
		// zero out either (see UsageMinute's doc comment). Leave the previous minute's write, if
		// any, as the last thing recorded; the next successful scrape resumes deltas from
		// whatever state was last seen.
		return
	}
	families, err := ParsePromText(body)
	if err != nil {
		return
	}

	rows := sc.usageRowsFromFamilies(cell.Cell.ID, families, minute)
	for _, row := range rows {
		_ = sc.store.PutUsageMinute(ctx, row)
	}
}

// usageRowsFromFamilies turns one cell's parsed /metrics into this minute's UsageMinute rows,
// updating the cell's counter state (and detecting a reset) as it goes.
func (sc *Scraper) usageRowsFromFamilies(cellID routing.CellID, families map[string]*PromFamily, minute time.Time) []UsageMinute {
	sc.mu.Lock()
	state := sc.cellCounters[cellID]
	if state == nil {
		state = newCellCounterState()
		sc.cellCounters[cellID] = state
	}

	tenants := make(map[engine.TenantID]struct{})

	// A single reset flag for the whole cell: CLAUDE.md's engine model has no notion of one
	// series resetting independently of the others, since every counter in gateway/metrics.go
	// lives in the same process and the same in-memory Metrics struct. One counter going
	// backwards means that process restarted, so every counter on this cell is treated as having
	// restarted with it.
	reset := false
	checkReset := func(m map[string]float64, key string, newVal float64) {
		if old, ok := m[key]; ok && newVal < old {
			reset = true
		}
	}

	commandsFamily := families["clobber_commands_total"]
	for _, m := range commandsFamily.metricsOrNil() {
		tenant, kind := m.Labels["tenant"], m.Labels["kind"]
		if tenant == "" {
			continue
		}
		tenants[engine.TenantID(tenant)] = struct{}{}
		checkReset(state.commands, counterKey(tenant, kind), m.Value)
	}
	tradesFamily := families["clobber_trades_total"]
	for _, m := range tradesFamily.metricsOrNil() {
		tenant := m.Labels["tenant"]
		if tenant == "" {
			continue
		}
		tenants[engine.TenantID(tenant)] = struct{}{}
		checkReset(state.trades, counterKey(tenant, ""), m.Value)
	}
	refusalsFamily := families["clobber_refusals_total"]
	for _, m := range refusalsFamily.metricsOrNil() {
		tenant, code := m.Labels["tenant"], m.Labels["code"]
		if tenant == "" {
			continue
		}
		tenants[engine.TenantID(tenant)] = struct{}{}
		checkReset(state.refusals, counterKey(tenant, code), m.Value)
	}
	engineFamily := families["clobber_engine_seconds_total"]
	for _, m := range engineFamily.metricsOrNil() {
		tenant, kind := m.Labels["tenant"], m.Labels["kind"]
		if tenant == "" {
			continue
		}
		tenants[engine.TenantID(tenant)] = struct{}{}
		checkReset(state.engine, counterKey(tenant, kind), m.Value)
	}

	// delta computes this sample's contribution: the plain difference from what was last seen,
	// or the raw new total when this cell just reset (there is nothing valid to subtract from).
	delta := func(m map[string]float64, key string, newVal float64) float64 {
		if reset {
			m[key] = newVal
			return newVal
		}
		d := newVal - m[key]
		m[key] = newVal
		if d < 0 {
			d = 0
		}
		return d
	}

	commandsByTenant := make(map[engine.TenantID]int64)
	commandsByTenantKind := make(map[engine.TenantID]map[string]int64)
	for _, m := range commandsFamily.metricsOrNil() {
		tenant, kind := m.Labels["tenant"], m.Labels["kind"]
		if tenant == "" {
			continue
		}
		d := int64(delta(state.commands, counterKey(tenant, kind), m.Value))
		t := engine.TenantID(tenant)
		commandsByTenant[t] += d
		if commandsByTenantKind[t] == nil {
			commandsByTenantKind[t] = make(map[string]int64)
		}
		commandsByTenantKind[t][kind] += d
	}
	tradesByTenant := make(map[engine.TenantID]int64)
	for _, m := range tradesFamily.metricsOrNil() {
		tenant := m.Labels["tenant"]
		if tenant == "" {
			continue
		}
		d := int64(delta(state.trades, counterKey(tenant, ""), m.Value))
		tradesByTenant[engine.TenantID(tenant)] += d
	}
	refusalsByTenant := make(map[engine.TenantID]int64)
	for _, m := range refusalsFamily.metricsOrNil() {
		tenant, code := m.Labels["tenant"], m.Labels["code"]
		if tenant == "" {
			continue
		}
		d := int64(delta(state.refusals, counterKey(tenant, code), m.Value))
		refusalsByTenant[engine.TenantID(tenant)] += d
	}
	engineNanosByTenant := make(map[engine.TenantID]int64)
	for _, m := range engineFamily.metricsOrNil() {
		tenant, kind := m.Labels["tenant"], m.Labels["kind"]
		if tenant == "" {
			continue
		}
		d := delta(state.engine, counterKey(tenant, kind), m.Value)
		engineNanosByTenant[engine.TenantID(tenant)] += int64(d * 1e9)
	}
	sc.mu.Unlock()

	priceLevels := gaugeByTenant(families["clobber_price_levels"])
	restingOrders := gaugeByTenant(families["clobber_resting_orders"])
	for t := range priceLevels {
		tenants[t] = struct{}{}
	}
	for t := range restingOrders {
		tenants[t] = struct{}{}
	}

	rows := make([]UsageMinute, 0, len(tenants))
	for t := range tenants {
		rows = append(rows, UsageMinute{
			Tenant:         t,
			Minute:         minute,
			CellID:         cellID,
			Commands:       commandsByTenant[t],
			CommandsByKind: commandsByTenantKind[t],
			Trades:         tradesByTenant[t],
			Refusals:       refusalsByTenant[t],
			EngineNanos:    engineNanosByTenant[t],
			PriceLevels:    int(priceLevels[t]),
			RestingOrders:  int(restingOrders[t]),
			Reset:          reset,
		})
	}
	return rows
}

// metricsOrNil lets the loops above range over a family that was never present in the scraped
// body (an old cell binary, or a tenant with nothing to report) without a nil check at every call
// site.
func (f *PromFamily) metricsOrNil() []PromMetric {
	if f == nil {
		return nil
	}
	return f.Metrics
}

// gaugeByTenant reads a family of tenant-labelled gauge samples (clobber_price_levels,
// clobber_resting_orders) into a plain tenant -> value map. clobber_ws_connections is
// deliberately not read here: it carries no tenant label (it is cell-wide, per the card), so it
// belongs in cell_minutes next to capacity, not in a per tenant usage row; scrape.go already
// reads /healthz for that history and this card does not touch it.
func gaugeByTenant(f *PromFamily) map[engine.TenantID]float64 {
	out := make(map[engine.TenantID]float64)
	for _, m := range f.metricsOrNil() {
		tenant := m.Labels["tenant"]
		if tenant == "" {
			continue
		}
		out[engine.TenantID(tenant)] = m.Value
	}
	return out
}

// maybeRollUsageDaily rolls yesterday's (the most recently completed UTC day's) usage_minutes
// into usage_daily at most once per wall-clock hour, the same one-write-per-tick gate the minute
// scrape uses. Idempotent: PutUsageDaily upserts, so recomputing the same day twice is harmless,
// and this recomputes it every hour on purpose, in case a late-arriving minute row (a cell that
// was unreachable and caught up) changed the total.
func (sc *Scraper) maybeRollUsageDaily(ctx context.Context, now time.Time, run *clog.Run) {
	hour := now.Truncate(time.Hour)
	sc.mu.Lock()
	should := sc.rolledHour.IsZero() || !sc.rolledHour.Equal(hour)
	if should {
		sc.rolledHour = hour
	}
	sc.mu.Unlock()
	if !should {
		return
	}
	day := now.UTC().Truncate(24 * time.Hour).Add(-24 * time.Hour)
	RollUsageDaily(ctx, sc.store, day)
	// Once an hour, and it is what every invoice is built from, so it says so.
	run.Send(run.Info().Str("day", day.Format("2006-01-02")),
		"scrape: yesterday's usage minutes rolled into usage_daily")
}

// RollUsageDaily rolls every known tenant's usage_minutes for day (truncated to the UTC day) into
// one usage_daily row each, upserting. Exported so tests can drive one roll deterministically
// without waiting on the scraper's hourly gate.
func RollUsageDaily(ctx context.Context, store Store, day time.Time) {
	day = day.UTC().Truncate(24 * time.Hour)
	tenants, err := store.Tenants(ctx)
	if err != nil {
		return
	}
	for _, t := range tenants {
		rows, err := store.UsageMinutes(ctx, t.ID, day, day.Add(24*time.Hour))
		if err != nil || len(rows) == 0 {
			continue
		}
		var daily UsageDaily
		daily.Tenant = t.ID
		daily.Day = day
		for _, r := range rows {
			daily.Commands += r.Commands
			daily.Trades += r.Trades
			daily.Refusals += r.Refusals
			daily.EngineNanos += r.EngineNanos
			if r.RestingOrders > daily.MaxRestingOrders {
				daily.MaxRestingOrders = r.RestingOrders
			}
			if r.PriceLevels > daily.MaxPriceLevels {
				daily.MaxPriceLevels = r.PriceLevels
			}
		}
		_ = store.PutUsageDaily(ctx, daily)
	}
}

// --- GET /cp/v1/environments/{env}/usage ---

// usageMinuteDTO is the wire shape of one minute row.
type usageMinuteDTO struct {
	Minute         string           `json:"minute"`
	CellID         string           `json:"cell_id"`
	Commands       int64            `json:"commands"`
	CommandsByKind map[string]int64 `json:"commands_by_kind"`
	Trades         int64            `json:"trades"`
	Refusals       int64            `json:"refusals"`
	EngineNanos    int64            `json:"engine_nanos"`
	PriceLevels    int              `json:"price_levels"`
	RestingOrders  int              `json:"resting_orders"`
	Reset          bool             `json:"reset"`
}

// usageDailyDTO is the wire shape of one day row.
type usageDailyDTO struct {
	Day              string `json:"day"`
	Commands         int64  `json:"commands"`
	Trades           int64  `json:"trades"`
	Refusals         int64  `json:"refusals"`
	EngineNanos      int64  `json:"engine_nanos"`
	MaxRestingOrders int    `json:"max_resting_orders"`
	MaxPriceLevels   int    `json:"max_price_levels"`
}

type usageResponse struct {
	EnvID       string           `json:"env_id"`
	Granularity string           `json:"granularity"`
	Minutes     []usageMinuteDTO `json:"minutes,omitempty"`
	Days        []usageDailyDTO  `json:"days,omitempty"`
}

// getUsage implements GET /cp/v1/environments/{env}/usage?from=RFC3339&to=RFC3339
// &granularity=minute|day (W6-B5). granularity defaults to minute; the range is capped at 24h
// for minute and 400 days for day, per the card. No pricing anywhere in this handler: P1.
func (s *Server) getUsage(w http.ResponseWriter, r *http.Request) {
	env := chi.URLParam(r, "env")
	ctx := r.Context()

	if _, err := s.findTenant(ctx, env); err == ErrNotFound {
		writeError(w, r, errors.New(errors.CodeNotFound, "no such environment"))
		return
	} else if err != nil {
		writeError(w, r, errors.New(errors.CodeInternal, "listing tenants: %v", err))
		return
	}

	granularity := r.URL.Query().Get("granularity")
	if granularity == "" {
		granularity = "minute"
	}
	if granularity != "minute" && granularity != "day" {
		writeError(w, r, errors.New(errors.CodeInvalidRequest,
			"granularity must be \"minute\" or \"day\"").WithParam("granularity"))
		return
	}

	from, ferr := parseUsageTime(r.URL.Query().Get("from"))
	if ferr != nil {
		writeError(w, r, errors.New(errors.CodeInvalidRequest, "from must be RFC3339").WithParam("from"))
		return
	}
	to, terr := parseUsageTime(r.URL.Query().Get("to"))
	if terr != nil {
		writeError(w, r, errors.New(errors.CodeInvalidRequest, "to must be RFC3339").WithParam("to"))
		return
	}
	if !to.After(from) {
		writeError(w, r, errors.New(errors.CodeInvalidRequest, "to must be after from").WithParam("to"))
		return
	}

	maxWindow := usageMinuteWindow
	if granularity == "day" {
		maxWindow = usageDayWindow
	}
	if to.Sub(from) > maxWindow {
		writeError(w, r, errors.New(errors.CodeInvalidRequest,
			"the range from..to is capped at %s for granularity=%s", maxWindow, granularity).WithParam("to"))
		return
	}

	resp := usageResponse{EnvID: env, Granularity: granularity}
	tenant := engine.TenantID(env)
	if granularity == "minute" {
		rows, err := s.store.UsageMinutes(ctx, tenant, from, to)
		if err != nil {
			writeError(w, r, errors.New(errors.CodeInternal, "reading usage: %v", err))
			return
		}
		resp.Minutes = make([]usageMinuteDTO, 0, len(rows))
		for _, row := range rows {
			resp.Minutes = append(resp.Minutes, usageMinuteDTO{
				Minute:         row.Minute.UTC().Format(time.RFC3339),
				CellID:         string(row.CellID),
				Commands:       row.Commands,
				CommandsByKind: row.CommandsByKind,
				Trades:         row.Trades,
				Refusals:       row.Refusals,
				EngineNanos:    row.EngineNanos,
				PriceLevels:    row.PriceLevels,
				RestingOrders:  row.RestingOrders,
				Reset:          row.Reset,
			})
		}
	} else {
		rows, err := s.store.UsageDailies(ctx, tenant, from, to)
		if err != nil {
			writeError(w, r, errors.New(errors.CodeInternal, "reading usage: %v", err))
			return
		}
		resp.Days = make([]usageDailyDTO, 0, len(rows))
		for _, row := range rows {
			resp.Days = append(resp.Days, usageDailyDTO{
				Day:              row.Day.UTC().Format(time.RFC3339),
				Commands:         row.Commands,
				Trades:           row.Trades,
				Refusals:         row.Refusals,
				EngineNanos:      row.EngineNanos,
				MaxRestingOrders: row.MaxRestingOrders,
				MaxPriceLevels:   row.MaxPriceLevels,
			})
		}
	}
	writeJSON(w, http.StatusOK, resp)
}

func parseUsageTime(s string) (time.Time, error) {
	if s == "" {
		return time.Time{}, fmt.Errorf("empty")
	}
	return time.Parse(time.RFC3339, s)
}
