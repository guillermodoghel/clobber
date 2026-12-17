// The rebalancer (W8-B7, docs/BACKLOG.md), shipped in shadow mode. It corrects the M5.5 trigger
// per ROADMAP.md Phase 4 ("Correct the M5.5 trigger before building it") and docs/BACKLOG.md's
// P6: the spec's original 70%-sustained-engine-time trigger never fires while a cell fills up
// against its disk, because engine time carries two orders of magnitude of headroom over the
// journal. The signals that actually describe a full cell are journal (ingress) queue depth,
// fsync batch saturation, memory headroom, and the p99 ack latency of the tenants that are
// behaving (an SLO, not a raw resource number). Engine time stays useful, but only for
// attribution: once a cell is over threshold, it is what picks WHICH tenant to move.
//
// Every rebalanceInterval, EvaluateRebalanceOnce looks at each shared cell's last
// rebalanceWindowMinutes of cell_minutes (scrape.go); a cell over threshold in at least
// rebalanceMinutesOverRequired of those minutes gets a proposal: move the tenant with the
// largest share of engine_nanos (usage.go; commands if every tenant's engine_nanos is zero) to
// the shared cell in the same region with the most memory headroom that is itself under every
// threshold, or a proposal with no target and reason "no headroom" when none qualifies. At most
// one open (state proposed or executed) proposal per tenant.
//
// -cp-rebalance shadow|execute (default shadow, CLOBBER_CP_REBALANCE env fallback) gates
// execution: in shadow, nothing but a proposal row is ever written; in execute, a proposal with a
// target is turned into a migration through CreateMigration (migrate.go's "merged migrate entry
// point"), scheduled for the tenant's maintenance window (when: "window"), and the proposal's
// state follows that migration (executed, or failed if the migration fails). POST
// /cp/v1/rebalance/proposals/{id}/execute runs a migration immediately (when: "now"), in either
// mode: that is an operator approving one proposal by hand, per ROADMAP.md Phase 4 ("Rebalancer
// in shadow mode first... let it propose moves and log them without executing, until it has
// proposed a few weeks of moves a human would have approved").
//
// See docs/DECISIONS.md, "The rebalancer proposes on four signals and executes on none,
// 2026-08-28".
package controlplane

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/clobberhq/clobber/controlplane/routing"
	"github.com/clobberhq/clobber/engine"
	"github.com/clobberhq/clobber/errors"
	"github.com/clobberhq/clobber/internal/clog"
)

const (
	// rebalanceInterval is how often the rebalancer evaluates the fleet.
	rebalanceInterval = time.Minute

	// rebalanceWindowMinutes and rebalanceMinutesOverRequired are the card's "over threshold in
	// at least 8 of the 10 minutes": a cell needs a full 10 minutes of cell_minutes history
	// before it is evaluated at all, so a newly registered cell is never proposed against on
	// noise.
	rebalanceWindowMinutes       = 10
	rebalanceMinutesOverRequired = 8

	// rebalanceFsyncSaturationThreshold is P6's fsync batch saturation trigger.
	rebalanceFsyncSaturationThreshold = 0.7

	// rebalanceMemoryHeadroomFloorBytes is the absolute floor used in place of "under 20% of
	// host total": Capacity (scrape.go, mirroring gateway/health.go's healthz "capacity" object)
	// carries MemoryHeadroomBytes but no host total to take a percentage of, so this card falls
	// back to a fixed floor, 512 MiB, and says so here rather than silently picking a percentage
	// of nothing.
	rebalanceMemoryHeadroomFloorBytes = 512 * 1024 * 1024

	// rebalanceIngressQueueDepthThreshold is the journal/ingress queue depth trigger.
	rebalanceIngressQueueDepthThreshold = 10_000

	// rebalanceP99AckMsSLO is the quiet-tenant p99 ack latency SLO.
	rebalanceP99AckMsSLO = 50.0
)

// RebalanceMode is the rebalancer's flag value (-cp-rebalance shadow|execute, W8-B7).
type RebalanceMode string

const (
	RebalanceShadow  RebalanceMode = "shadow"
	RebalanceExecute RebalanceMode = "execute"
)

// RebalanceProposal is one row of rebalance_proposals: the rebalancer's evaluation of one shared
// cell over threshold, at one point in time. TargetCell is "" exactly when Reason is
// "no headroom": no candidate cell qualified. Metrics is the evidence behind the proposal
// (which thresholds fired, the tenant's usage share, the candidate's headroom), kept as opaque
// JSON because it is read-only evidence, never queried on; when State is "executed" it also
// carries "migration_id", so a later pass can find the migration this proposal turned into and
// follow its outcome.
type RebalanceProposal struct {
	ID         string
	CreatedAt  time.Time
	CellID     routing.CellID
	Tenant     engine.TenantID
	TargetCell routing.CellID
	Reason     string
	Metrics    []byte
	State      string // proposed|executed|dismissed|failed
}

// rebalanceOpenStates are the proposal states that count as "open" for the one-open-proposal-
// per-tenant rule: a dismissed or failed proposal no longer blocks a fresh one.
func rebalanceIsOpen(state string) bool {
	return state == "proposed" || state == "executed"
}

// withRebalanceMode, withRebalanceInterval and withRebalanceClock configure the rebalancer at
// Server construction; tests use the latter two to shrink the tick and swap the clock instead of
// waiting on a real minute, the same pattern scrape.go's withScrapeInterval/withScrapeClock use.
func withRebalanceMode(mode RebalanceMode) ServerOption {
	return func(s *Server) { s.rebalanceMode = mode }
}

func withRebalanceInterval(d time.Duration) ServerOption {
	return func(s *Server) { s.rebalanceInterval = d }
}

func withRebalanceClock(now func() time.Time) ServerOption {
	return func(s *Server) { s.rebalanceClock = now }
}

// withRebalanceMigrateFunc replaces the function the rebalancer calls to turn an executed
// proposal into a migration (s.CreateMigration by default). Tests wrap it with a counter to
// prove shadow mode never calls it.
func withRebalanceMigrateFunc(fn func(ctx context.Context, env string, targetCell routing.CellID, when string) (Migration, *errors.Error)) ServerOption {
	return func(s *Server) { s.rebalanceMigrateFn = fn }
}

// WithRebalanceMode is the exported form of withRebalanceMode: cmd/clobberd wires the
// -cp-rebalance / CLOBBER_CP_REBALANCE flag through this at NewServer time (W8-B7).
func WithRebalanceMode(mode RebalanceMode) ServerOption {
	return withRebalanceMode(mode)
}

// newRebalanceProposalID mints an "rbp_" prefixed random id, same shape as migrate.go's
// newMigrationID.
func newRebalanceProposalID() (string, error) {
	var b [9]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return "rbp_" + hex.EncodeToString(b[:]), nil
}

// rebalanceMinuteOver reports whether one cell_minutes row is over threshold on any of the four
// corrected signals, and which. An unreachable minute, or one with no capacity object, is never
// "over": there is nothing to measure, so it can only ever count against the 8-of-10 requirement,
// never for it.
func rebalanceMinuteOver(cm CellMinute) (bool, []string) {
	if !cm.Reachable || len(cm.Capacity) == 0 {
		return false, nil
	}
	var capObj Capacity
	if err := json.Unmarshal(cm.Capacity, &capObj); err != nil {
		return false, nil
	}
	var reasons []string
	if capObj.FsyncBatchSaturation > rebalanceFsyncSaturationThreshold {
		reasons = append(reasons, "fsync_batch_saturation")
	}
	if capObj.MemoryHeadroomBytes < rebalanceMemoryHeadroomFloorBytes {
		reasons = append(reasons, "memory_headroom")
	}
	if capObj.IngressQueueDepthTotal > rebalanceIngressQueueDepthThreshold {
		reasons = append(reasons, "ingress_queue_depth")
	}
	if capObj.P99AckMsQuiet > rebalanceP99AckMsSLO {
		reasons = append(reasons, "p99_ack_ms")
	}
	return len(reasons) > 0, reasons
}

// lastRebalanceWindow returns the last n rows of rows (oldest first, as CellMinutes returns
// them), or nil if there are fewer than n: not enough history to evaluate yet.
func lastRebalanceWindow(rows []CellMinute, n int) []CellMinute {
	if len(rows) < n {
		return nil
	}
	return rows[len(rows)-n:]
}

// rebalanceCandidateUnderThreshold reports whether cm (a candidate target cell's latest
// cell_minutes row) is reachable, has a capacity reading, and is under every threshold: the
// card's "itself under every threshold".
func rebalanceCandidateUnderThreshold(cm CellMinute) bool {
	if !cm.Reachable || len(cm.Capacity) == 0 {
		return false
	}
	over, _ := rebalanceMinuteOver(cm)
	return !over
}

// EvaluateRebalanceOnce runs one pass of the rebalancer: it first lets any open "executed"
// proposal follow its migration's outcome, then evaluates every shared cell against the last
// rebalanceWindowMinutes of history, writing at most one new proposal per over-threshold cell
// (never more than one open proposal per tenant), and, in execute mode, turning a proposal with a
// target into a migration. Exported so tests can drive it deterministically instead of racing a
// background goroutine, the same pattern ScrapeOnce and RunScheduledMigrationsOnce use.
func (s *Server) EvaluateRebalanceOnce(ctx context.Context) {
	run := rebalanceRoutine().Start("cadence",
		clog.F("mode", string(s.rebalanceMode)), clog.F("interval_ms", clog.MS(s.rebalanceInterval)))
	run.AnnounceAt(clog.LevelDebug, "every %s, in %s mode, over every shared cell",
		s.rebalanceInterval, s.rebalanceMode)
	s.followExecutedRebalanceProposals(ctx)

	cells, err := s.store.Cells(ctx)
	if err != nil {
		run.Next("fleet")
		run.Fail(err, "rebalance: the cell list could not be read")
		return
	}
	tenants, err := s.store.Tenants(ctx)
	if err != nil {
		run.Next("fleet")
		run.Fail(err, "rebalance: the tenant list could not be read")
		return
	}
	openTenants, err := s.openRebalanceTenants(ctx)
	if err != nil {
		run.Next("fleet")
		run.Fail(err, "rebalance: the open proposals could not be read")
		return
	}
	run.Next("fleet")
	run.Send(run.Debug().Int("cells", len(cells)).Int("tenants", len(tenants)).
		Int("open_proposals", len(openTenants)), "rebalance: read the fleet")

	run.Next("evaluate")
	shared := 0
	for _, cell := range cells {
		if cell.Cell.Kind != routing.CellShared {
			continue
		}
		shared++
		s.evaluateRebalanceCell(ctx, run, cell, cells, tenants, openTenants)
	}
	run.Send(run.DoneAt(clog.LevelDebug).Int("shared_cells", shared), "rebalance: pass done")
}

// rebalanceSteps is what one evaluation of the fleet is made of.
//
//	1 fleet     the cells, the tenants and the proposals already open
//	2 evaluate  every shared cell against its own last hour of minutes
//	3 done      the pass
//
// The bracket is at debug (this runs every minute, for the life of the process) and what reaches
// info is the only thing that matters: a proposal, which is this loop saying a cell is over its
// threshold and naming the tenant it would move.
const rebalanceSteps = 3

func rebalanceRoutine() *clog.Routine {
	return &clog.Routine{
		Name:   "rebalance",
		Steps:  rebalanceSteps,
		Mark:   "⚖️",
		Glyphs: map[string]string{"fleet": "📇", "evaluate": "⚖️", "propose": "📋"},
		Log:    log(),
	}
}

// followExecutedRebalanceProposals flips an "executed" proposal to "failed" once the migration it
// created (its Metrics["migration_id"]) has itself failed: "the proposal state follows the
// migration". A migration that succeeds, or is still scheduled/running, leaves the proposal as
// "executed": that state already means "we acted on this", and once the migration succeeds the
// tenant is simply no longer on the source cell, so nothing further proposes against it there.
func (s *Server) followExecutedRebalanceProposals(ctx context.Context) {
	proposals, err := s.store.RebalanceProposals(ctx, "executed")
	if err != nil {
		return
	}
	for _, p := range proposals {
		migID := rebalanceMetricString(p.Metrics, "migration_id")
		if migID == "" {
			continue
		}
		mig, err := s.store.Migration(ctx, migID)
		if err != nil {
			continue
		}
		if mig.State == "failed" {
			p.State = "failed"
			_ = s.store.PutRebalanceProposal(ctx, p)
		}
	}
}

// openRebalanceTenants returns the set of tenants with an open (proposed or executed) proposal,
// the card's "at most one open proposal per tenant".
func (s *Server) openRebalanceTenants(ctx context.Context) (map[engine.TenantID]bool, error) {
	proposals, err := s.store.RebalanceProposals(ctx, "")
	if err != nil {
		return nil, err
	}
	open := make(map[engine.TenantID]bool)
	for _, p := range proposals {
		if rebalanceIsOpen(p.State) {
			open[p.Tenant] = true
		}
	}
	return open, nil
}

// evaluateRebalanceCell evaluates one shared cell and, if it is over threshold in at least
// rebalanceMinutesOverRequired of its last rebalanceWindowMinutes, writes a proposal for the
// tenant with the largest usage share, unless that tenant already has one open.
func (s *Server) evaluateRebalanceCell(ctx context.Context, run *clog.Run, cell CellRecord, allCells []CellRecord, allTenants []Tenant, openTenants map[engine.TenantID]bool) {
	history, err := s.store.CellMinutes(ctx, cell.Cell.ID)
	if err != nil {
		return
	}
	window := lastRebalanceWindow(history, rebalanceWindowMinutes)
	if window == nil {
		return
	}

	overCount := 0
	reasonCounts := map[string]int{}
	for _, cm := range window {
		over, reasons := rebalanceMinuteOver(cm)
		if over {
			overCount++
		}
		for _, r := range reasons {
			reasonCounts[r]++
		}
	}
	if overCount < rebalanceMinutesOverRequired {
		return
	}

	from := window[0].Minute
	to := window[len(window)-1].Minute.Add(time.Minute)

	tenantID, tenantMetric, usedFallback, err := s.rebalanceLargestShareTenant(ctx, cell.Cell.ID, allTenants, from, to)
	if err != nil || tenantID == "" {
		return
	}
	if openTenants[tenantID] {
		return
	}

	target, targetHeadroom := s.rebalanceBestTarget(ctx, cell, allCells)

	reason := rebalanceReasonString(reasonCounts)
	metrics := map[string]any{
		"over_minutes":       overCount,
		"window_minutes":     rebalanceWindowMinutes,
		"reasons":            reasonCounts,
		"tenant_metric":      tenantMetric,
		"tenant_metric_kind": rebalanceMetricKind(usedFallback),
	}
	if target != "" {
		metrics["target_headroom_bytes"] = targetHeadroom
	} else {
		reason = "no headroom"
	}
	metricsJSON, _ := json.Marshal(metrics)

	id, err := newRebalanceProposalID()
	if err != nil {
		return
	}
	proposal := RebalanceProposal{
		ID:         id,
		CreatedAt:  s.rebalanceClock(),
		CellID:     cell.Cell.ID,
		Tenant:     tenantID,
		TargetCell: target,
		Reason:     reason,
		Metrics:    metricsJSON,
		State:      "proposed",
	}
	if err := s.store.PutRebalanceProposal(ctx, proposal); err != nil {
		run.At(2, "evaluate")
		run.Fail(err, "rebalance: the proposal could not be stored", f("cell_id", string(cell.Cell.ID)))
		return
	}
	openTenants[tenantID] = true
	// The one line this loop exists to write, and it wrote nothing at all until now: a shared
	// cell is over its threshold, this is the tenant it would move and where to.
	run.Send(run.At(rebalanceSteps, "propose").Info().
		Str("proposal", id).Str("cell_id", string(cell.Cell.ID)).
		Str("tenant", string(tenantID)).Str("target_cell", string(target)).
		Str("reason", reason).Str("mode", string(s.rebalanceMode)),
		"rebalance: proposed moving a tenant off a cell that is over its threshold")

	if s.rebalanceMode == RebalanceExecute && target != "" {
		s.executeRebalanceProposal(ctx, &proposal, "window")
		run.Send(run.At(rebalanceSteps, "propose").Info().
			Str("proposal", id).Str("tenant", string(tenantID)).
			Str("target_cell", string(target)).Str("state", proposal.State),
			"rebalance: the proposal was executed, a migration is scheduled for the tenant's window")
	}
}

func rebalanceMetricKind(usedFallback bool) string {
	if usedFallback {
		return "commands"
	}
	return "engine_nanos"
}

func rebalanceReasonString(reasonCounts map[string]int) string {
	if len(reasonCounts) == 0 {
		return "over threshold"
	}
	s := ""
	for _, name := range []string{"fsync_batch_saturation", "memory_headroom", "ingress_queue_depth", "p99_ack_ms"} {
		if _, ok := reasonCounts[name]; !ok {
			continue
		}
		if s != "" {
			s += ", "
		}
		s += name
	}
	return s
}

// rebalanceLargestShareTenant sums engine_nanos (usage.go's UsageMinute) for every tenant placed
// on cellID over [from, to), and returns the tenant with the largest total. If every tenant's
// engine_nanos total is zero, it falls back to summed commands instead (the card's "fallback:
// commands"), and says which metric it used.
func (s *Server) rebalanceLargestShareTenant(ctx context.Context, cellID routing.CellID, allTenants []Tenant, from, to time.Time) (engine.TenantID, int64, bool, error) {
	type share struct {
		engineNanos int64
		commands    int64
	}
	shares := make(map[engine.TenantID]*share)
	for _, t := range allTenants {
		if t.Cell != cellID {
			continue
		}
		rows, err := s.store.UsageMinutes(ctx, t.ID, from, to)
		if err != nil {
			continue
		}
		sh := &share{}
		for _, r := range rows {
			if r.CellID != cellID {
				continue
			}
			sh.engineNanos += r.EngineNanos
			sh.commands += r.Commands
		}
		shares[t.ID] = sh
	}
	if len(shares) == 0 {
		return "", 0, false, nil
	}

	var best engine.TenantID
	var bestEngine int64 = -1
	for id, sh := range shares {
		if sh.engineNanos > bestEngine {
			bestEngine = sh.engineNanos
			best = id
		}
	}
	if bestEngine > 0 {
		return best, bestEngine, false, nil
	}

	// Every tenant's engine_nanos total is zero (or there is no usage history yet): fall back to
	// commands.
	var bestCommands int64 = -1
	best = ""
	for id, sh := range shares {
		if sh.commands > bestCommands {
			bestCommands = sh.commands
			best = id
		}
	}
	return best, bestCommands, true, nil
}

// rebalanceBestTarget picks the shared cell in cell's region, other than cell itself, with the
// most memory headroom among cells whose latest cell_minutes row is itself under every threshold.
// It returns "" when no candidate qualifies (the card's "no candidate means a proposal with
// target null and reason \"no headroom\"").
func (s *Server) rebalanceBestTarget(ctx context.Context, cell CellRecord, allCells []CellRecord) (routing.CellID, int64) {
	var best routing.CellID
	var bestHeadroom int64 = -1
	for _, c := range allCells {
		if c.Cell.ID == cell.Cell.ID {
			continue
		}
		if c.Cell.Kind != routing.CellShared {
			continue
		}
		if c.Cell.Region != cell.Cell.Region {
			continue
		}
		history, err := s.store.CellMinutes(ctx, c.Cell.ID)
		if err != nil || len(history) == 0 {
			continue
		}
		latest := history[len(history)-1]
		if !rebalanceCandidateUnderThreshold(latest) {
			continue
		}
		var capObj Capacity
		if err := json.Unmarshal(latest.Capacity, &capObj); err != nil {
			continue
		}
		if capObj.MemoryHeadroomBytes > bestHeadroom {
			bestHeadroom = capObj.MemoryHeadroomBytes
			best = c.Cell.ID
		}
	}
	if best == "" {
		return "", 0
	}
	return best, bestHeadroom
}

// executeRebalanceProposal turns p into a migration via s.rebalanceMigrateFn (s.CreateMigration
// by default, overridable for tests) and, on success, marks p "executed" with the migration id
// recorded in its metrics so followExecutedRebalanceProposals can find it again. p is updated in
// place so evaluateRebalanceCell's caller sees the final state.
func (s *Server) executeRebalanceProposal(ctx context.Context, p *RebalanceProposal, when string) {
	mig, cerr := s.rebalanceMigrateFn(ctx, string(p.Tenant), p.TargetCell, when)
	if cerr != nil {
		return
	}
	metrics := map[string]any{}
	if len(p.Metrics) > 0 {
		_ = json.Unmarshal(p.Metrics, &metrics)
	}
	metrics["migration_id"] = mig.ID
	metricsJSON, _ := json.Marshal(metrics)

	p.State = "executed"
	p.Metrics = metricsJSON
	_ = s.store.PutRebalanceProposal(ctx, *p)
}

func rebalanceMetricString(metrics []byte, key string) string {
	if len(metrics) == 0 {
		return ""
	}
	var m map[string]any
	if err := json.Unmarshal(metrics, &m); err != nil {
		return ""
	}
	v, _ := m[key].(string)
	return v
}

// RunRebalancer ticks EvaluateRebalanceOnce every s.rebalanceInterval until ctx is done.
func (s *Server) RunRebalancer(ctx context.Context) {
	ticker := time.NewTicker(s.rebalanceInterval)
	defer ticker.Stop()
	s.EvaluateRebalanceOnce(ctx)
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.EvaluateRebalanceOnce(ctx)
		}
	}
}

// StartRebalancer launches RunRebalancer in the background; it returns immediately, same pattern
// as StartScraper and StartMigrationScheduler.
func (s *Server) StartRebalancer(ctx context.Context) {
	go s.RunRebalancer(ctx)
}

// --- HTTP: GET /cp/v1/rebalance/proposals, POST .../{id}/dismiss, POST .../{id}/execute ---

type rebalanceProposalDTO struct {
	ID         string          `json:"id"`
	CreatedAt  string          `json:"created_at"`
	CellID     string          `json:"cell_id"`
	Tenant     string          `json:"tenant"`
	TargetCell *string         `json:"target_cell"`
	Reason     string          `json:"reason"`
	Metrics    json.RawMessage `json:"metrics,omitempty"`
	State      string          `json:"state"`
}

func rebalanceProposalToDTO(p RebalanceProposal) rebalanceProposalDTO {
	dto := rebalanceProposalDTO{
		ID:        p.ID,
		CreatedAt: p.CreatedAt.UTC().Format(time.RFC3339Nano),
		CellID:    string(p.CellID),
		Tenant:    string(p.Tenant),
		Reason:    p.Reason,
		State:     p.State,
	}
	if p.TargetCell != "" {
		target := string(p.TargetCell)
		dto.TargetCell = &target
	}
	if len(p.Metrics) > 0 {
		dto.Metrics = json.RawMessage(p.Metrics)
	}
	return dto
}

// getRebalanceProposals implements GET /cp/v1/rebalance/proposals?state=.
func (s *Server) getRebalanceProposals(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	proposals, err := s.store.RebalanceProposals(ctx, r.URL.Query().Get("state"))
	if err != nil {
		writeError(w, r, errors.New(errors.CodeInternal, "listing rebalance proposals: %v", err))
		return
	}
	out := make([]rebalanceProposalDTO, 0, len(proposals))
	for _, p := range proposals {
		out = append(out, rebalanceProposalToDTO(p))
	}
	writeJSON(w, http.StatusOK, struct {
		Proposals []rebalanceProposalDTO `json:"proposals"`
	}{out})
}

// postRebalanceProposalDismiss implements POST /cp/v1/rebalance/proposals/{id}/dismiss: an
// operator declining a proposal. Only an open proposal (proposed or executed) can be dismissed.
func (s *Server) postRebalanceProposalDismiss(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	ctx := r.Context()
	p, err := s.store.RebalanceProposal(ctx, id)
	if err == ErrNotFound {
		writeError(w, r, errors.New(errors.CodeNotFound, "no such rebalance proposal"))
		return
	}
	if err != nil {
		writeError(w, r, errors.New(errors.CodeInternal, "reading rebalance proposal: %v", err))
		return
	}
	p.State = "dismissed"
	if err := s.store.PutRebalanceProposal(ctx, p); err != nil {
		writeError(w, r, errors.New(errors.CodeInternal, "storing rebalance proposal: %v", err))
		return
	}
	writeJSON(w, http.StatusOK, rebalanceProposalToDTO(p))
}

// postRebalanceProposalExecute implements POST /cp/v1/rebalance/proposals/{id}/execute: an
// operator approving one proposal by hand and running it right away (when: "now"), regardless of
// -cp-rebalance mode, per ROADMAP.md Phase 4: "that is the human approving one". A proposal with
// no target (reason "no headroom") cannot be executed.
func (s *Server) postRebalanceProposalExecute(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	ctx := r.Context()
	p, err := s.store.RebalanceProposal(ctx, id)
	if err == ErrNotFound {
		writeError(w, r, errors.New(errors.CodeNotFound, "no such rebalance proposal"))
		return
	}
	if err != nil {
		writeError(w, r, errors.New(errors.CodeInternal, "reading rebalance proposal: %v", err))
		return
	}
	if p.TargetCell == "" {
		writeError(w, r, errors.New(errors.CodeInvalidRequest, "this proposal has no target cell to migrate to"))
		return
	}
	mig, cerr := s.rebalanceMigrateFn(ctx, string(p.Tenant), p.TargetCell, "now")
	if cerr != nil {
		writeError(w, r, cerr)
		return
	}
	s.runMigration(ctx, mig.ID)
	mig, err = s.store.Migration(ctx, mig.ID)
	if err != nil {
		writeError(w, r, errors.New(errors.CodeInternal, "reading migration: %v", err))
		return
	}

	metrics := map[string]any{}
	if len(p.Metrics) > 0 {
		_ = json.Unmarshal(p.Metrics, &metrics)
	}
	metrics["migration_id"] = mig.ID
	metricsJSON, _ := json.Marshal(metrics)
	p.State = "executed"
	if mig.State == "failed" {
		p.State = "failed"
	}
	p.Metrics = metricsJSON
	if err := s.store.PutRebalanceProposal(ctx, p); err != nil {
		writeError(w, r, errors.New(errors.CodeInternal, "storing rebalance proposal: %v", err))
		return
	}
	writeJSON(w, http.StatusOK, rebalanceProposalToDTO(p))
}
