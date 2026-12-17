package controlplane

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/clobberhq/clobber/controlplane/routing"
	"github.com/clobberhq/clobber/internal/clog"
)

// scrapeInterval is how often the scraper polls every registered cell's /healthz (W6-B2).
const scrapeInterval = 5 * time.Second

// scrapeTimeout bounds one cell's /healthz round trip, so one wedged cell never delays the
// others in the same pass and never leaves a scrape goroutine running forever.
const scrapeTimeout = 3 * time.Second

// Capacity mirrors gateway/health.go's /healthz "capacity" object (W5-A4): ingress queue depth,
// fsync batch saturation, memory headroom, quiet-tenant p99 ack latency and the journal/shipped
// sequence pair. It is a pointer everywhere it is held in this package because the object is
// genuinely optional: a cell running before W5-A4 lands answers /healthz with no "capacity" key
// at all, and the scraper must store that as "no capacity yet", not fail the scrape.
type Capacity struct {
	IngressQueueDepthTotal int64   `json:"ingress_queue_depth_total"`
	FsyncBatchSaturation   float64 `json:"fsync_batch_saturation"`
	MemoryHeadroomBytes    int64   `json:"memory_headroom_bytes"`
	P99AckMsQuiet          float64 `json:"p99_ack_ms_quiet"`
	JournalSeq             uint64  `json:"journal_seq"`
	ShippedSeq             uint64  `json:"shipped_seq"`
}

// healthzBody is the subset of a cell's /healthz response the scraper reads. Everything else in
// the body (status, engine, journal, halted, uptime_s: gateway/health.go's Health.Handler) is not
// this card's concern.
type healthzBody struct {
	Capacity *Capacity `json:"capacity"`
}

// ScrapeResult is the scraper's latest knowledge of one cell, held in memory (W6-B2: "keep the
// latest capacity object ... plus reachable/unreachable and the last error in memory per cell").
type ScrapeResult struct {
	Reachable bool
	Capacity  *Capacity
	LastError string
	At        time.Time
}

// ResolveAdminToken turns a CellRecord.AdminTokenRef into the live admin bearer token: a ref
// starting with "/" or "./" is a file path (trimmed of surrounding whitespace), anything else is
// an environment variable name. The store never holds the token itself, only this name.
func ResolveAdminToken(ref string) (string, error) {
	if ref == "" {
		return "", fmt.Errorf("controlplane: empty admin_token_ref")
	}
	if strings.HasPrefix(ref, "/") || strings.HasPrefix(ref, "./") {
		b, err := os.ReadFile(ref)
		if err != nil {
			return "", fmt.Errorf("controlplane: reading admin token file %s: %w", ref, err)
		}
		return strings.TrimSpace(string(b)), nil
	}
	v, ok := os.LookupEnv(ref)
	if !ok {
		return "", fmt.Errorf("controlplane: admin token env var %s is not set", ref)
	}
	return v, nil
}

// Scraper polls every cell the Store lists, every scrapeInterval, on a GET AdminURL + "/healthz"
// authenticated with the cell's admin bearer (resolved from AdminTokenRef). It keeps the latest
// result per cell in memory for the fleet view, and writes one row per cell per minute into the
// store's cell_minutes history.
type Scraper struct {
	store        Store
	resolveToken func(ref string) (string, error)
	client       *http.Client
	interval     time.Duration
	now          func() time.Time

	mu            sync.Mutex
	results       map[routing.CellID]ScrapeResult
	writtenMinute map[routing.CellID]time.Time

	// Usage aggregation state (W6-B5, usage.go): usageWrittenMinute gates the /metrics scrape to
	// once per cell per wall-clock minute, same discipline as writtenMinute above; cellCounters
	// holds the last-seen counter totals per cell, so a delta can be computed; rolledHour gates
	// the once-per-hour usage_daily roll.
	usageWrittenMinute map[routing.CellID]time.Time
	cellCounters       map[routing.CellID]*cellCounterState
	rolledHour         time.Time

	// storeFails collapses a run of passes that could not even read the cell list.
	storeFails clog.Streak

	// reach holds one streak per cell: a cell that goes away is unreachable on every pass,
	// five seconds apart, and the news is that it went away and when it came back. Guarded by
	// mu because scrapeOne runs one goroutine per cell.
	reach map[routing.CellID]*clog.Streak
}

// scrapeSteps is what one pass over the fleet is made of.
//
//	1 cells  the registered cells, read from the store
//	2 poll   one GET /healthz per cell, in parallel, plus the per cell usage scrape
//	3 done   the pass, with how many cells answered
//
// The bracket is at debug: this loop runs every five seconds for the life of the control plane
// and a pass that found every cell healthy is not news. What reaches info is a cell that stopped
// answering, a cell that started again, and the daily usage roll.
const scrapeSteps = 3

func scrapeRoutine() *clog.Routine {
	return &clog.Routine{
		Name:   "scrape",
		Steps:  scrapeSteps,
		Mark:   "📡",
		Glyphs: map[string]string{"cells": "📇", "poll": "📡"},
		Log:    log(),
	}
}

// ScraperOption configures a Scraper at construction; tests use these to shrink the interval and
// swap the clock instead of waiting on a real 5s ticker.
type ScraperOption func(*Scraper)

func withScrapeInterval(d time.Duration) ScraperOption {
	return func(sc *Scraper) { sc.interval = d }
}

func withScrapeClock(now func() time.Time) ScraperOption {
	return func(sc *Scraper) { sc.now = now }
}

// NewScraper builds a Scraper against store, using resolveToken to turn an AdminTokenRef into a
// live bearer token (ResolveAdminToken in production; tests may substitute a stub).
func NewScraper(store Store, resolveToken func(ref string) (string, error), opts ...ScraperOption) *Scraper {
	sc := &Scraper{
		store:              store,
		resolveToken:       resolveToken,
		client:             &http.Client{Timeout: scrapeTimeout},
		interval:           scrapeInterval,
		now:                time.Now,
		results:            make(map[routing.CellID]ScrapeResult),
		writtenMinute:      make(map[routing.CellID]time.Time),
		usageWrittenMinute: make(map[routing.CellID]time.Time),
		cellCounters:       make(map[routing.CellID]*cellCounterState),
	}
	for _, o := range opts {
		o(sc)
	}
	return sc
}

// Run polls every registered cell every sc.interval until ctx is done. Meant to run in its own
// goroutine, started by Server.StartScraper.
func (sc *Scraper) Run(ctx context.Context) {
	ticker := time.NewTicker(sc.interval)
	defer ticker.Stop()
	sc.ScrapeOnce(ctx)
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			sc.ScrapeOnce(ctx)
		}
	}
}

// ScrapeOnce runs one pass over every registered cell, synchronously. Exported so tests can drive
// the scraper deterministically instead of racing a background goroutine.
func (sc *Scraper) ScrapeOnce(ctx context.Context) {
	run := scrapeRoutine().Start("cadence", clog.F("interval_ms", clog.MS(sc.interval)))
	run.AnnounceAt(clog.LevelDebug, "every %s, one /healthz per registered cell", sc.interval)
	cells, err := sc.store.Cells(ctx)
	if err != nil {
		// This used to return in silence, so a control plane that could not read its own
		// store scraped nothing and said nothing about it.
		if rep := sc.storeFails.Fail(err.Error()); rep.Say {
			run.Next("cells")
			run.FailAt(rep.Level, err, "scrape: the cell list could not be read",
				clog.F("failures", rep.N), clog.F("failing_for_ms", clog.MS(rep.Since)))
		}
		return
	}
	if n, since, ok := sc.storeFails.Recovered(); ok {
		run.Send(run.Info().Int("failed_passes", n).Float64("failing_for_ms", clog.MS(since)),
			"✅ scrape: the cell list reads again")
	}
	run.Next("cells")
	run.Send(run.Debug().Int("cells", len(cells)), "scrape: read the cell list")
	run.Next("poll")
	var wg sync.WaitGroup
	for _, cell := range cells {
		wg.Add(1)
		go func(cell CellRecord) {
			defer wg.Done()
			sc.scrapeOne(ctx, run, cell)
		}(cell)
	}
	wg.Wait()

	// usage.go: rolling completed days into usage_daily is cell-independent (it reads
	// usage_minutes back from the store), so it runs once per pass rather than once per cell.
	sc.maybeRollUsageDaily(ctx, sc.now(), run)

	reachable := 0
	sc.mu.Lock()
	for _, cell := range cells {
		if sc.results[cell.Cell.ID].Reachable {
			reachable++
		}
	}
	sc.mu.Unlock()
	run.Send(run.DoneAt(clog.LevelDebug).Int("cells", len(cells)).Int("reachable", reachable),
		"scrape: pass done")
}

func (sc *Scraper) scrapeOne(ctx context.Context, run *clog.Run, cell CellRecord) {
	result := sc.doScrape(ctx, cell)
	result.At = sc.now()

	sc.mu.Lock()
	sc.results[cell.Cell.ID] = result
	streak := sc.reach[cell.Cell.ID]
	if streak == nil {
		streak = &clog.Streak{Clock: sc.now}
		if sc.reach == nil {
			sc.reach = map[routing.CellID]*clog.Streak{}
		}
		sc.reach[cell.Cell.ID] = streak
	}
	sc.mu.Unlock()

	// A cell that stops answering is the one thing this loop knows and nothing else does: the
	// placement refuses to put anything on it, the dashboard shows it grey, and until now no
	// line anywhere said when it went away.
	if result.Reachable {
		if n, since, ok := streak.Recovered(); ok {
			run.Send(run.Info().Str("cell_id", string(cell.Cell.ID)).
				Int("failed_scrapes", n).Float64("unreachable_for_ms", clog.MS(since)),
				"✅ scrape: the cell is answering again")
		}
	} else if rep := streak.Fail(result.LastError); rep.Say {
		run.Send(run.Event(rep.Level).Str("cell_id", string(cell.Cell.ID)).
			Str("admin_url", cell.AdminURL).Str("detail", result.LastError).
			Int("failed_scrapes", rep.N).Float64("unreachable_for_ms", clog.MS(rep.Since)),
			"❌ scrape: the cell did not answer /healthz")
	}

	sc.maybeWriteMinute(ctx, cell.Cell.ID, result)

	// usage.go: the /metrics scrape that feeds usage_minutes, gated to once per cell per minute
	// independently of /healthz above.
	sc.maybeScrapeUsage(ctx, cell, result.At)
}

func (sc *Scraper) doScrape(ctx context.Context, cell CellRecord) ScrapeResult {
	token, err := sc.resolveToken(cell.AdminTokenRef)
	if err != nil {
		return ScrapeResult{Reachable: false, LastError: err.Error()}
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(cell.AdminURL, "/")+"/healthz", nil)
	if err != nil {
		return ScrapeResult{Reachable: false, LastError: err.Error()}
	}
	req.Header.Set("Authorization", "Bearer "+token)

	resp, err := sc.client.Do(req)
	if err != nil {
		return ScrapeResult{Reachable: false, LastError: err.Error()}
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return ScrapeResult{Reachable: false, LastError: fmt.Sprintf("reading body: %v", err)}
	}

	// /healthz answers 200 when everything holds and 503 for both "unavailable" and the sticky
	// halt (gateway/health.go): both are the cell answering, so both count as reachable. Anything
	// else (a 500, a proxy's error page) is not a healthz shape we trust.
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusServiceUnavailable {
		return ScrapeResult{Reachable: false, LastError: fmt.Sprintf("unexpected status %d", resp.StatusCode)}
	}

	var parsed healthzBody
	if err := json.Unmarshal(body, &parsed); err != nil {
		return ScrapeResult{Reachable: false, LastError: fmt.Sprintf("decoding healthz body: %v", err)}
	}

	return ScrapeResult{Reachable: true, Capacity: parsed.Capacity}
}

// maybeWriteMinute writes one cell_minutes row the first time this cell is scraped in a given
// minute (truncated to minute). A later scrape in the same minute updates the in-memory result
// but does not write again, matching the card's "one row per cell per minute".
func (sc *Scraper) maybeWriteMinute(ctx context.Context, id routing.CellID, result ScrapeResult) {
	minute := result.At.Truncate(time.Minute)

	sc.mu.Lock()
	last, wrote := sc.writtenMinute[id]
	shouldWrite := !wrote || !last.Equal(minute)
	if shouldWrite {
		sc.writtenMinute[id] = minute
	}
	sc.mu.Unlock()

	if !shouldWrite {
		return
	}

	var capacity []byte
	if result.Capacity != nil {
		b, err := json.Marshal(result.Capacity)
		if err == nil {
			capacity = b
		}
	}
	_ = sc.store.PutCellMinute(ctx, CellMinute{
		CellID:    id,
		Minute:    minute,
		Reachable: result.Reachable,
		Capacity:  capacity,
	})
}

// Latest returns the most recent scrape result for id, and false if the cell has never been
// scraped (just registered, or the scraper has not run yet).
func (sc *Scraper) Latest(id routing.CellID) (ScrapeResult, bool) {
	sc.mu.Lock()
	defer sc.mu.Unlock()
	r, ok := sc.results[id]
	return r, ok
}
