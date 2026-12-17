// Tenant migration as a recorded state machine (W7-B6, docs/BACKLOG.md). POST /cp/v1/migrations
// runs the runbook's choreography end to end against a source and a target cell's admin surface
// (gateway/admin.go): halt -> quiesce -> snapshot -> merge -> hash-verify -> flip -> resume ->
// webhooks -> evict -> done. Every step lands as its own row in migration_steps, timestamped, so the halt
// duration (halt started to resume finished) is a query rather than something computed on the
// fly. Any cell error mid-way resumes the tenant on the source and marks the migration row
// failed with the step's detail: a tenant is never left halted on both cells. See
// docs/DECISIONS.md, "A migration is nine recorded steps and two table versions, 2026-08-28";
// the tenth step, the webhook queue changing hands, is 2026-09-02 (CLO-38).
//
// Since 2026-09-01 (CLO-71) the routers hear about the move before the source is halted and
// after the target has resumed, so the table goes through three versions rather than two: the
// halt step first publishes Migrating{From, To: ""} (the "no target yet" shape a router holds
// on), the flip step publishes Migrating{From, To}, and the resume step, once the target is
// serving again, publishes the settled table with Migrating cleared. Every abort before the flip
// retracts the announcement in the same publish shape the abort rule already had (Migrating
// cleared, Tenants unchanged). The point is that a request arriving at a router during the move
// waits for the settling publish instead of meeting a halted cell.
package controlplane

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/clobberhq/clobber/controlplane/routing"
	"github.com/clobberhq/clobber/engine"
	"github.com/clobberhq/clobber/errors"
	"github.com/clobberhq/clobber/internal/clog"
)

// defaultMigrationQuiesceCap is the runbook's quiesce step cap (the card: "30 s cap, else abort
// and resume on source"). defaultMigrationQuiescePoll is how often it is rechecked while waiting;
// tests shrink both with withMigrationTiming rather than waiting on a real 30s.
const (
	defaultMigrationQuiesceCap  = 30 * time.Second
	defaultMigrationQuiescePoll = 500 * time.Millisecond
	// defaultMigrationAnnounceGrace is the pause between telling the routers to hold and halting
	// the source: a router's long poll wakes on the publish in about a round trip, and a request
	// it let through just before that needs its own flight to reach the source while the source
	// still answers. It is a courtesy, not a fence: a request that loses the race meets the halt
	// and gets today's retryable error, nothing worse. Measured against by the in-process
	// TestMigrationCostsLatencyNotErrors, where the whole race is microseconds.
	defaultMigrationAnnounceGrace = 25 * time.Millisecond
	migrationQuiesceSLOSeconds    = 2.0
)

// Migration is one row of the migration table this card adds: an environment moving from one
// cell to another, run as the ten-step choreography DECISIONS.md records. State is one of
// "scheduled" (when: window, waiting for the maintenance window), "running", "succeeded" or
// "failed". HaltDurationMS is halt-started to resume-finished, in milliseconds, filled in once
// the resume step completes (successfully or not).
type Migration struct {
	ID             string
	Env            engine.TenantID
	SourceCell     routing.CellID
	TargetCell     routing.CellID
	When           string
	State          string
	HaltDurationMS int64
	// HoldDeadlineMS is how long the routers hold this tenant's REST during the move, in
	// milliseconds, published on the table's Migrating entry (routing.Migration.HoldDeadlineMs).
	// Zero means the router's default. Kept on the row so a scheduled (when: window) migration
	// runs with the bound it was created with.
	HoldDeadlineMS int
	// Detail carries the failing step's message when State is "failed", or a soft warning (an
	// evict-on-source failure that did not fail the whole migration) when State is "succeeded".
	Detail    string
	CreatedAt time.Time
}

// MigrationStep is one row of migration_steps: one step of one migration's run, in the runbook's
// order, keyed by (MigrationID, Step).
type MigrationStep struct {
	MigrationID string
	Step        string
	StartedAt   time.Time
	FinishedAt  time.Time
	OK          bool
	Detail      string
}

// newMigrationID mints a "mig_" prefixed random id, same shape as server.go's newRequestID.
func newMigrationID() (string, error) {
	var b [9]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return "mig_" + hex.EncodeToString(b[:]), nil
}

// withMigrationTiming overrides the quiesce cap and poll interval; tests use this to see a
// timeout without waiting on the real 30s cap.
func withMigrationTiming(cap, poll time.Duration) ServerOption {
	return func(s *Server) {
		s.migrationQuiesceCap = cap
		s.migrationQuiescePoll = poll
	}
}

// withMigrationAnnounceGrace overrides the pause between the routers' hold announcement and the
// halt (defaultMigrationAnnounceGrace); tests with fake cells that never see a router set it to
// zero so the choreography stays as fast as it was.
func withMigrationAnnounceGrace(grace time.Duration) ServerOption {
	return func(s *Server) { s.migrationAnnounceGrace = grace }
}

// withMigrationClock overrides the clock the scheduler loop reads "now" from, so window
// scheduling tests can drive it with a fake clock instead of the wall clock.
func withMigrationClock(now func() time.Time) ServerOption {
	return func(s *Server) { s.migrationClock = now }
}

// --- HTTP wire shapes ---

// maxHoldDeadlineMS caps hold_deadline_ms at ten minutes: the same order as stateMoveTimeout,
// past which a held request is a hung client, not a patient one.
const maxHoldDeadlineMS = 600000

type postMigrationRequest struct {
	Env        string `json:"env"`
	TargetCell string `json:"target_cell"`
	When       string `json:"when"`
	// HoldDeadlineMs is optional: how long the routers hold the tenant's REST for this move,
	// 0 (or absent) for the router's default.
	HoldDeadlineMs int `json:"hold_deadline_ms,omitempty"`
}

func validatePostMigrationRequest(req postMigrationRequest) *errors.Error {
	switch {
	case req.Env == "":
		return errors.New(errors.CodeInvalidRequest, "env is required").WithParam("env")
	case req.TargetCell == "":
		return errors.New(errors.CodeInvalidRequest, "target_cell is required").WithParam("target_cell")
	case req.When != "" && req.When != "now" && req.When != "window":
		return errors.New(errors.CodeInvalidRequest, `when must be "now" or "window"`).WithParam("when")
	case req.HoldDeadlineMs < 0 || req.HoldDeadlineMs > maxHoldDeadlineMS:
		return errors.New(errors.CodeInvalidRequest, "hold_deadline_ms must be between 0 and %d", maxHoldDeadlineMS).WithParam("hold_deadline_ms")
	}
	return nil
}

type migrationStepDTO struct {
	Step       string `json:"step"`
	StartedAt  string `json:"started_at,omitempty"`
	FinishedAt string `json:"finished_at,omitempty"`
	OK         bool   `json:"ok"`
	Detail     string `json:"detail,omitempty"`
}

type migrationDTO struct {
	ID             string             `json:"id"`
	Env            string             `json:"env"`
	SourceCell     string             `json:"source_cell"`
	TargetCell     string             `json:"target_cell"`
	When           string             `json:"when"`
	State          string             `json:"state"`
	HaltDurationMS int64              `json:"halt_duration_ms,omitempty"`
	HoldDeadlineMS int                `json:"hold_deadline_ms,omitempty"`
	Detail         string             `json:"detail,omitempty"`
	CreatedAt      string             `json:"created_at"`
	Steps          []migrationStepDTO `json:"steps,omitempty"`
}

func migrationToDTO(m Migration, steps []MigrationStep) migrationDTO {
	dto := migrationDTO{
		ID:             m.ID,
		Env:            string(m.Env),
		SourceCell:     string(m.SourceCell),
		TargetCell:     string(m.TargetCell),
		When:           m.When,
		State:          m.State,
		HaltDurationMS: m.HaltDurationMS,
		HoldDeadlineMS: m.HoldDeadlineMS,
		Detail:         m.Detail,
		CreatedAt:      m.CreatedAt.UTC().Format(time.RFC3339Nano),
	}
	for _, st := range steps {
		sd := migrationStepDTO{Step: st.Step, OK: st.OK, Detail: st.Detail}
		if !st.StartedAt.IsZero() {
			sd.StartedAt = st.StartedAt.UTC().Format(time.RFC3339Nano)
		}
		if !st.FinishedAt.IsZero() {
			sd.FinishedAt = st.FinishedAt.UTC().Format(time.RFC3339Nano)
		}
		dto.Steps = append(dto.Steps, sd)
	}
	return dto
}

// CreateMigration validates env, targetCell and when ("now" or "window", empty defaulting to
// "now"), pins the source cell from the tenant's current placement, and creates the migration
// row in state "scheduled". It never runs the migration: the caller decides that (postMigrations
// runs it inline for when=="now"; rebalance.go's execute mode leaves when=="window" migrations for
// StartMigrationScheduler to pick up once the tenant's maintenance window opens, same as a
// dashboard-issued "window" migration). This is the one place both entry points build a migration
// row, so the two can never drift (W8-B7's "the merged migrate entry point"). The routers' hold
// is the default one; an operator's POST goes through createMigration to set it per move.
func (s *Server) CreateMigration(ctx context.Context, env string, targetCell routing.CellID, when string) (Migration, *errors.Error) {
	return s.createMigration(ctx, env, targetCell, when, 0)
}

// createMigration is CreateMigration with the routers' hold deadline for this move, in
// milliseconds, 0 for the router's default; already validated by the caller.
func (s *Server) createMigration(ctx context.Context, env string, targetCell routing.CellID, when string, holdDeadlineMS int) (Migration, *errors.Error) {
	if when == "" {
		when = "now"
	}

	t, err := s.findTenant(ctx, env)
	if err == ErrNotFound {
		return Migration{}, errors.New(errors.CodeNotFound, "no such environment").WithParam("env")
	}
	if err != nil {
		return Migration{}, errors.New(errors.CodeInternal, "listing tenants: %v", err)
	}

	if _, err := s.store.Cell(ctx, targetCell); err == ErrNotFound {
		return Migration{}, errors.New(errors.CodeNotFound, "no such cell").WithParam("target_cell")
	} else if err != nil {
		return Migration{}, errors.New(errors.CodeInternal, "reading target cell: %v", err)
	}
	if t.Cell == targetCell {
		return Migration{}, errors.New(errors.CodeInvalidRequest,
			"environment %s is already on cell %s", env, targetCell).WithParam("target_cell")
	}

	id, err := newMigrationID()
	if err != nil {
		return Migration{}, errors.New(errors.CodeInternal, "generating migration id: %v", err)
	}
	mig := Migration{
		ID:         id,
		Env:        engine.TenantID(env),
		SourceCell: t.Cell,
		TargetCell: targetCell,
		When:       when,
		State:      "scheduled",
		CreatedAt:  time.Now().UTC(),

		HoldDeadlineMS: holdDeadlineMS,
	}
	if err := s.store.PutMigration(ctx, mig); err != nil {
		return Migration{}, errors.New(errors.CodeInternal, "storing migration: %v", err)
	}
	return mig, nil
}

// postMigrations implements POST /cp/v1/migrations: validate, create the row via CreateMigration,
// and either run it now (synchronously, answering the finished row) or leave it "scheduled" for
// the loop to pick up inside the tenant's maintenance window.
func (s *Server) postMigrations(w http.ResponseWriter, r *http.Request) {
	var req postMigrationRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, r, errors.New(errors.CodeInvalidRequest, "malformed JSON body"))
		return
	}
	if verr := validatePostMigrationRequest(req); verr != nil {
		writeError(w, r, verr)
		return
	}
	ctx := r.Context()

	mig, cerr := s.createMigration(ctx, req.Env, routing.CellID(req.TargetCell), req.When, req.HoldDeadlineMs)
	if cerr != nil {
		writeError(w, r, cerr)
		return
	}

	if mig.When == "now" {
		s.runMigration(ctx, mig.ID)
		var err error
		mig, err = s.store.Migration(ctx, mig.ID)
		if err != nil {
			writeError(w, r, errors.New(errors.CodeInternal, "reading migration: %v", err))
			return
		}
		steps, err := s.store.MigrationSteps(ctx, mig.ID)
		if err != nil {
			writeError(w, r, errors.New(errors.CodeInternal, "reading migration steps: %v", err))
			return
		}
		writeJSON(w, http.StatusCreated, migrationToDTO(mig, steps))
		return
	}
	writeJSON(w, http.StatusAccepted, migrationToDTO(mig, nil))
}

// getMigration implements GET /cp/v1/migrations/{id}.
func (s *Server) getMigration(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	ctx := r.Context()
	mig, err := s.store.Migration(ctx, id)
	if err == ErrNotFound {
		writeError(w, r, errors.New(errors.CodeNotFound, "no such migration"))
		return
	}
	if err != nil {
		writeError(w, r, errors.New(errors.CodeInternal, "reading migration: %v", err))
		return
	}
	steps, err := s.store.MigrationSteps(ctx, id)
	if err != nil {
		writeError(w, r, errors.New(errors.CodeInternal, "reading migration steps: %v", err))
		return
	}
	writeJSON(w, http.StatusOK, migrationToDTO(mig, steps))
}

// getMigrations implements GET /cp/v1/migrations?env=, env optional.
func (s *Server) getMigrations(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	migs, err := s.store.Migrations(ctx, r.URL.Query().Get("env"))
	if err != nil {
		writeError(w, r, errors.New(errors.CodeInternal, "listing migrations: %v", err))
		return
	}
	out := make([]migrationDTO, 0, len(migs))
	for _, m := range migs {
		steps, err := s.store.MigrationSteps(ctx, m.ID)
		if err != nil {
			writeError(w, r, errors.New(errors.CodeInternal, "reading migration steps: %v", err))
			return
		}
		out = append(out, migrationToDTO(m, steps))
	}
	writeJSON(w, http.StatusOK, struct {
		Migrations []migrationDTO `json:"migrations"`
	}{out})
}

// --- the choreography ---

// recordStep upserts one migration_steps row, best effort: a store failure here must never abort
// the migration itself, since the row is bookkeeping, not the state that matters.
func (s *Server) recordStep(ctx context.Context, migrationID, step string, started time.Time, ok bool, detail string) {
	_ = s.store.PutMigrationStep(ctx, MigrationStep{
		MigrationID: migrationID,
		Step:        step,
		StartedAt:   started,
		FinishedAt:  time.Now(),
		OK:          ok,
		Detail:      detail,
	})
}

// failMigration marks the row failed at step with detail, and persists it. Called only once the
// tenant has already been made safe (resumed on the source, or, past the point of no return,
// left correctly routed): see runMigration for exactly when each call site reaches here.
func (s *Server) failMigration(ctx context.Context, mig Migration, step, detail string) {
	mig.State = "failed"
	mig.Detail = fmt.Sprintf("%s: %s", step, detail)
	_ = s.store.PutMigration(ctx, mig)
	// Every failure path funnels here, so this is the one line that has to say where the tenant
	// ended up: before the flip it is back on the source, after it the target is already
	// correct. The caller made that true before calling; this only reports which case it was.
	where := "the tenant is serving on the source again"
	if step == "resume" || step == "evict" {
		where = "past the flip, so the tenant is routed to the target and stays there"
	}
	log().Error().Str("migration", mig.ID).Str("env", string(mig.Env)).
		Str("source", string(mig.SourceCell)).Str("target", string(mig.TargetCell)).
		Str("step", step).Str("detail", detail).
		Msgf("❌ migration failed at %s: %s", step, where)
}

// migrationTrigger names what set a migration off, from the row itself: "now" is an operator
// asking for one, "window" is the scheduler running one that had to wait for a maintenance
// window to open (the rebalancer's executions are created that way).
func migrationTrigger(mig Migration) string {
	if mig.When == "" {
		return "now"
	}
	return mig.When
}

func detailOf(err *errors.Error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

// migrationSteps is how long the choreography is, so every line can say where in it we are.
// "4/10" is the difference between a log you can follow while it happens and one you can only
// reconstruct afterwards, and a migration is watched live: it is somebody's maintenance window.
// Ten since 2026-09-02 (CLO-38): the webhook queue changes hands between resume and evict.
const migrationSteps = 10

// migrationRoutine is the shape a migration reports itself in. This choreography is where the
// counter was invented (somebody watches "4/10" go past during their maintenance window) and it
// kept its own copy of the machinery until every other process grew one too; it is
// internal/clog/routine.go's now, so a query can facet routine=migration exactly as it facets
// routine=snapshot.
func migrationRoutine() *clog.Routine {
	return &clog.Routine{
		Name:  "migration",
		Steps: migrationSteps,
		Mark:  "🚚",
		Glyphs: map[string]string{
			"halt":     "🛑",
			"quiesce":  "🧊",
			"snapshot": "📸",
			"merge":    "📦",
			"hash":     "🔍",
			"flip":     "🔀",
			"resume":   "▶️",
			"webhooks": "🪝",
			"evict":    "🧹",
			"done":     "✅",
		},
		Log: log(),
	}
}

// progress carries what every line of one migration repeats, so a search on a migration id
// returns the whole choreography and nothing else, plus the step counter.
type progress struct {
	mig     Migration
	source  cellBuild
	target  cellBuild
	run     *clog.Run
	n       int
	started time.Time
}

// f is one extra key on a step line: the count, the size or the hash that makes that particular
// step worth reading.
func f(k string, v any) clog.Field { return clog.F(k, v) }

// step records one step in the store, as before, and now says so out loud. Recording is the
// authority and logging is the narration: if the store write fails the step still happened, and
// the log is the only place anybody watching would have seen it.
func (s *Server) step(ctx context.Context, p *progress, name string, started time.Time, ok bool, detail string, extra ...clog.Field) {
	p.n++
	s.recordStep(ctx, p.mig.ID, name, started, ok, detail)

	extra = append(extra, f("duration_ms", clog.MS(time.Since(started))))
	if detail != "" {
		extra = append(extra, f("detail", detail))
	}
	if !ok {
		p.run.At(p.n, name).FailAt(clog.LevelError, nil, name, extra...)
		return
	}
	ev := p.run.At(p.n, name).Info()
	for _, x := range extra {
		ev = ev.Interface(x.K, x.V)
	}
	p.run.Send(ev, "%s", name)
}

// cellBuild is what a cell says it is running, read from its /healthz. It answers the question
// a migration log has to answer before anything else: is this a deploy (the two cells run
// different builds) or a rebalance (they run the same one), and does it cross an engine
// behaviour version, which is the one difference a journal cannot replay across.
type cellBuild struct {
	SHA              string `json:"sha"`
	BuiltAt          string `json:"built_at"`
	Dirty            bool   `json:"dirty"`
	BehaviourVersion uint32 `json:"behaviour_version"`
}

func (b cellBuild) short() string {
	if len(b.SHA) >= 12 {
		return b.SHA[:12]
	}
	return b.SHA
}

// readCellBuild asks a cell what it is running. Best effort on purpose: a migration must never
// fail because a log line could not be decorated, so anything that goes wrong here reports
// "unknown" and the choreography carries on. A 503 body still carries the build, so the status
// is not checked: an unhealthy cell is exactly when knowing its build matters most.
func (s *Server) readCellBuild(ctx context.Context, cell CellRecord) cellBuild {
	unknown := cellBuild{SHA: "unknown", BuiltAt: "unknown"}
	_, body, cerr := s.cellRequest(ctx, cell, http.MethodGet, "/healthz", nil)
	if cerr != nil {
		return unknown
	}
	var parsed struct {
		Build cellBuild `json:"build"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil || parsed.Build.SHA == "" {
		return unknown
	}
	return parsed.Build
}

// announce is the line before step 1: what is about to happen, between which cells, on which
// builds. A migration that crosses an engine behaviour version gets a warning of its own,
// because the snapshot is the only thing that crosses that boundary (docs/deploying.md, "the
// constraint nobody had written down") and an operator reading the log later should not have to
// infer it from two version numbers in a field list.
func (p *progress) announce() {
	kind := "rebalance"
	if p.source.SHA != p.target.SHA {
		kind = "deploy"
	}
	p.run.Send(p.run.Info().
		Str("kind", kind).
		Str("source_build", p.source.short()).Str("target_build", p.target.short()).
		Str("source_built_at", p.source.BuiltAt).Str("target_built_at", p.target.BuiltAt).
		Bool("source_dirty", p.source.Dirty).Bool("target_dirty", p.target.Dirty).
		Uint("source_behaviour", uint(p.source.BehaviourVersion)).
		Uint("target_behaviour", uint(p.target.BehaviourVersion)),
		"starting (%s): %s %s to %s %s", kind,
		p.mig.SourceCell, p.source.short(), p.mig.TargetCell, p.target.short())

	if p.source.BehaviourVersion != 0 && p.target.BehaviourVersion != 0 &&
		p.source.BehaviourVersion != p.target.BehaviourVersion {
		p.run.Send(p.run.Warn().
			Uint("source_behaviour", uint(p.source.BehaviourVersion)).
			Uint("target_behaviour", uint(p.target.BehaviourVersion)),
			"⚠️ the two cells run different engine behaviour versions: the snapshot carries the "+
				"tenant across, the journal cannot, so this move is a version boundary")
	}
	if p.target.Dirty {
		p.run.Send(p.run.Warn().Str("target_build", p.target.short()),
			"⚠️ the target cell is running a build from a dirty tree: no commit describes what a tenant is landing on")
	}
}

// runMigration runs the ten-step choreography for an existing migration row, synchronously.
// Called either straight from postMigrations (when: now) or from the scheduler loop once a
// window opens (when: window). See the package doc comment for the step order and the recovery
// rule: any cell error before the flip resumes the tenant on the source; a hash mismatch, caught
// after the merge has landed on the target, evicts it there first. Once the flip has happened the
// tenant is correctly routed to the target regardless of what happens next, so later failures
// (resume, evict) are recorded but do not attempt to undo the flip.
func (s *Server) runMigration(ctx context.Context, id string) {
	mig, err := s.store.Migration(ctx, id)
	if err != nil {
		return
	}
	mig.State = "running"
	_ = s.store.PutMigration(ctx, mig)

	env := string(mig.Env)

	sourceRec, err := s.store.Cell(ctx, mig.SourceCell)
	if err != nil {
		s.failMigration(ctx, mig, "halt", fmt.Sprintf("reading source cell: %v", err))
		return
	}
	targetRec, err := s.store.Cell(ctx, mig.TargetCell)
	if err != nil {
		s.failMigration(ctx, mig, "halt", fmt.Sprintf("reading target cell: %v", err))
		return
	}

	// What the two cells are running, read before anything is halted: it is the difference
	// between a deploy and a rebalance, and it is the only chance to notice a behaviour version
	// boundary before a tenant is standing on it.
	p := &progress{
		mig:     mig,
		source:  s.readCellBuild(ctx, sourceRec),
		target:  s.readCellBuild(ctx, targetRec),
		started: time.Now(),
	}
	// The trigger is what created this migration: an operator's "now", a maintenance window the
	// scheduler waited for, or the rebalancer acting on its own proposal.
	p.run = migrationRoutine().Start(migrationTrigger(mig),
		clog.F("migration", mig.ID), clog.F("env", string(mig.Env)),
		clog.F("source", string(mig.SourceCell)), clog.F("target", string(mig.TargetCell)))
	p.announce()

	// The routers hear first (CLO-71): a Migrating entry with no target yet, which a router
	// reads as "hold this tenant's REST" (router/flip.go MigrationHold) and, on a router without
	// the hold, as cell_unavailable. It lands before the halt so that a request the router let
	// through a moment earlier still meets a serving source; the grace after it is the router's
	// long poll wake plus that request's flight.
	haltStart := time.Now()
	if aerr := s.announceMigration(ctx, mig.Env, mig.SourceCell, mig.HoldDeadlineMS); aerr != nil {
		detail := "announcing the hold to the routers: " + aerr.Error()
		s.step(ctx, p, "halt", haltStart, false, detail)
		s.failMigration(ctx, mig, "halt", detail)
		return
	}
	select {
	case <-ctx.Done():
	case <-time.After(s.migrationAnnounceGrace):
	}
	haltedAt := time.Now()
	halted, herr := s.cellHalt(ctx, sourceRec, env, "migrating")
	s.step(ctx, p, "halt", haltStart, herr == nil, detailOf(herr), f("markets", len(halted)),
		f("announce_grace_ms", s.migrationAnnounceGrace.Milliseconds()))
	if herr != nil {
		s.retractMigration(ctx, mig.Env)
		s.failMigration(ctx, mig, "halt", herr.Error())
		return
	}

	quiesceStart := time.Now()
	qok, qdetail := s.waitForQuiesce(ctx, sourceRec, env)
	s.step(ctx, p, "quiesce", quiesceStart, qok, qdetail)
	if !qok {
		s.cellResume(ctx, sourceRec, env, halted)
		s.retractMigration(ctx, mig.Env)
		s.failMigration(ctx, mig, "quiesce", qdetail)
		return
	}

	// The state move is one pipe, the source's response body flowing into the target's request
	// body without a copy in between, so one deadline bounds both calls: stateMoveTimeout,
	// sized for a tenant, not the 5 s the other admin verbs get.
	moveCtx, cancelMove := context.WithTimeout(ctx, stateMoveTimeout)
	defer cancelMove()

	snapStart := time.Now()
	snap, serr := s.cellSnapshot(moveCtx, sourceRec, env)
	var sourceHash string
	var declared int64 = -1
	if serr == nil {
		sourceHash, declared = snap.Hash, snap.ContentLength
	}
	// content_length is what the source declared, -1 when it did not: the body has not been
	// read yet, so the size that actually went through is the merge line's "bytes".
	s.step(ctx, p, "snapshot", snapStart, serr == nil, detailOf(serr),
		f("content_length", declared), f("hash", sourceHash))
	if serr != nil {
		s.cellResume(ctx, sourceRec, env, halted)
		s.retractMigration(ctx, mig.Env)
		s.failMigration(ctx, mig, "snapshot", serr.Error())
		return
	}

	mergeStart := time.Now()
	merged, merr := s.cellMerge(moveCtx, targetRec, env, snap)
	cancelMove()
	s.step(ctx, p, "merge", mergeStart, merr == nil, detailOf(merr), f("bytes", merged))
	if merr != nil {
		s.cellResume(ctx, sourceRec, env, halted)
		s.retractMigration(ctx, mig.Env)
		s.failMigration(ctx, mig, "merge", merr.Error())
		return
	}

	hashStart := time.Now()
	targetHash, herr2 := s.cellHash(ctx, targetRec, env)
	hashDetail := detailOf(herr2)
	hashOK := herr2 == nil && targetHash == sourceHash
	if herr2 == nil && targetHash != sourceHash {
		hashDetail = fmt.Sprintf("hash mismatch across the move: source %s target %s", sourceHash, targetHash)
	}
	s.step(ctx, p, "hash", hashStart, hashOK, hashDetail,
		f("source_hash", sourceHash), f("target_hash", targetHash))
	if !hashOK {
		// The merge already landed on the target: undo it there before resuming the source, so
		// the tenant is never left serving on both cells.
		s.cellEvictTenant(ctx, targetRec, env)
		s.cellResume(ctx, sourceRec, env, halted)
		s.retractMigration(ctx, mig.Env)
		s.failMigration(ctx, mig, "hash", hashDetail)
		return
	}

	flipStart := time.Now()
	ferr := s.flipTenant(ctx, mig.Env, mig.SourceCell, mig.TargetCell)
	s.step(ctx, p, "flip", flipStart, ferr == nil, errString(ferr))
	if ferr != nil {
		s.cellEvictTenant(ctx, targetRec, env)
		s.cellResume(ctx, sourceRec, env, halted)
		s.retractMigration(ctx, mig.Env)
		s.failMigration(ctx, mig, "flip", ferr.Error())
		return
	}

	resumeStart := time.Now()
	resumed, rerr := s.cellResume(ctx, targetRec, env, halted)
	resumeFinished := time.Now()
	mig.HaltDurationMS = resumeFinished.Sub(haltedAt).Milliseconds()
	// The table settles only now, with the target serving again: the publish that clears
	// Migrating is what releases the requests the routers are holding, so it must not land
	// before the target can answer them. It lands whether or not the resume succeeded: past the
	// flip the tenant's cell is the target either way, and a table left saying Migrating would
	// cost every request its full hold deadline until an operator noticed.
	settleErr := s.settleMigration(ctx, mig.Env)
	resumeDetail := detailOf(rerr)
	if settleErr != nil {
		resumeDetail = strings.TrimSpace(resumeDetail + " settling the routing table: " + settleErr.Error())
	}
	// The halt total rides the resume line because resume is the instant it ends: this is the
	// number the M5 gate measures and the one a maintenance window is judged by.
	s.step(ctx, p, "resume", resumeStart, rerr == nil && settleErr == nil, resumeDetail,
		f("markets", len(resumed)), f("halt_ms", mig.HaltDurationMS))
	if rerr != nil {
		// Past the flip: the tenant is already routed to the target, so there is nothing left to
		// resume on the source. A stuck halt on the target is the operator's to clear by hand.
		s.failMigration(ctx, mig, "resume", rerr.Error())
		return
	}
	if settleErr != nil {
		s.failMigration(ctx, mig, "resume", "settling the routing table: "+settleErr.Error())
		return
	}

	// The webhook queue changes hands before the evict, because the evict is what cancels it:
	// the source's dispatcher rechecks every pending row against engine state the evict has
	// just removed. It runs here, past the flip, and not right after the merge, so that no
	// abort path ever leaves rows on a cell the tenant does not live on: every abort before
	// this point resumes the source, and the queue is already where it belongs.
	hookStart := time.Now()
	handed, werr := s.cellHandOverWebhooks(ctx, sourceRec, env, string(mig.TargetCell))
	// A source that does not serve the route is a cell on a build older than this step, which
	// is the ordinary state of the first leg of a rolling deploy. It is worth the step's detail
	// and not a warning on the migration: nothing went wrong that this migration could do
	// anything about.
	noRoute := werr != nil && werr.Code == errors.CodeNotFound
	s.step(ctx, p, "webhooks", hookStart, werr == nil || noRoute, detailOf(werr),
		f("handed_over", handed))

	evictStart := time.Now()
	eerr := s.cellEvictTenant(ctx, sourceRec, env)
	s.step(ctx, p, "evict", evictStart, eerr == nil, detailOf(eerr))

	doneStart := time.Now()
	mig.State = "succeeded"
	// Both of these are soft: past the flip the tenant is routed to the target and serving, so
	// neither failure makes the migration a failure. They are recorded on the row because they
	// are the two ways a succeeded migration still leaves something for an operator.
	var warnings []string
	if werr != nil && !noRoute {
		warnings = append(warnings, fmt.Sprintf(
			"the webhook queue did not change hands, so the source cancels this tenant's pending deliveries: %v", werr))
	}
	if eerr != nil {
		warnings = append(warnings, fmt.Sprintf(
			"evict on source failed, the tenant still serves correctly on the target: %v", eerr))
	}
	mig.Detail = strings.Join(warnings, "; ")
	_ = s.store.PutMigration(ctx, mig)
	s.step(ctx, p, "done", doneStart, true, mig.Detail, f("halt_ms", mig.HaltDurationMS))
}

func errString(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

// waitForQuiesce polls GET .../quiesce until queued is 0 and the projection has caught up,
// capped at s.migrationQuiesceCap; the card's "poll W5-A2 quiesce until queued 0 and projection
// lag under the SLO, 30 s cap, else abort and resume on source".
//
// Caught up is judged by sequence when the cell reports one: projection_lag_seq 0 means the
// projector has applied everything the journal holds, whatever the clock says. The seconds
// reading is now minus the IssuedAt of the last projected command, so on an idle cell it grows
// without bound while nothing is behind, and a tenant whose halt journals nothing (no live
// markets) never refreshes it: the third real run of the round trip (2026-09-02) sat 30 s on a
// slot cell reporting lag_seq 0 and lag_seconds 190 and aborted. Seconds are the fallback for a
// cell that does not report a sequence.
func (s *Server) waitForQuiesce(ctx context.Context, cell CellRecord, tenant string) (bool, string) {
	deadline := time.Now().Add(s.migrationQuiesceCap)
	var lastDetail string
	for {
		queued, lagSeq, lagSeconds, err := s.cellQuiesce(ctx, cell, tenant)
		caughtUp := false
		switch {
		case lagSeq != nil:
			caughtUp = *lagSeq == 0
		default:
			caughtUp = lagSeconds == nil || *lagSeconds < migrationQuiesceSLOSeconds
		}
		if err != nil {
			lastDetail = err.Error()
		} else if queued == 0 && caughtUp {
			return true, ""
		} else {
			lastDetail = fmt.Sprintf("queued=%d", queued)
			if lagSeq != nil {
				lastDetail += fmt.Sprintf(" projection_lag_seq=%d", *lagSeq)
			}
			if lagSeconds != nil {
				lastDetail += fmt.Sprintf(" projection_lag_seconds=%.3f", *lagSeconds)
			}
		}
		if !time.Now().Before(deadline) {
			return false, fmt.Sprintf("quiesce timed out after %s: %s", s.migrationQuiesceCap, lastDetail)
		}
		select {
		case <-ctx.Done():
			return false, "context done while waiting to quiesce"
		case <-time.After(s.migrationQuiescePoll):
		}
	}
}

// announceMigration is the first of a migration's three table versions (CLO-71): Migrating{From,
// To: ""} for the tenant, Tenants untouched. A router reads a Migrating entry with no target as
// "hold this tenant's REST" (router/flip.go MigrationHold), and a router without the hold as
// cell_unavailable, the shape Holder.CellForTenant already gave that entry. Published before the
// source is halted so nothing the router lets through after it meets the halt. holdDeadlineMS
// is the bound the routers put on that hold for this move (0 for their default); it rides the
// entry from here through the flip, so it is in force for as long as the tenant is held.
func (s *Server) announceMigration(ctx context.Context, tenant engine.TenantID, from routing.CellID, holdDeadlineMS int) error {
	_, _, err := s.announceHold(ctx, from, holdDeadlineMS, func(routing.Table) []engine.TenantID {
		return []engine.TenantID{tenant}
	})
	return err
}

// retractMigration is the abort rule's publish: Migrating cleared for the tenant, Tenants left
// as they were, so a router sees the tenant back where it started and releases what it held. It
// is best effort, called after the source has already been resumed; a failure here leaves a
// stale Migrating entry that costs each request its hold deadline until the next publish, which
// the migration row's own failure already tells the operator to look at.
func (s *Server) retractMigration(ctx context.Context, tenant engine.TenantID) {
	_, _, _ = s.retractHold(ctx, func(routing.Table) []engine.TenantID {
		return []engine.TenantID{tenant}
	})
}

// announceHold is the publish behind a migration's announce and behind a cell-wide hold
// (hold.go): for every tenant pick returns, given the table as it stands, Migrating{From: from,
// To: "", StartedAt: now, HoldDeadlineMs: holdDeadlineMS}, Tenants untouched, in ONE table
// version, so every router holds the whole set on one publish and releases it on one. It
// answers the version published and the tenants written; when pick returns nothing against
// the current table, the current version and no publish (pick runs again inside the publish,
// against the table the store holds under its lock, and that answer is the one written).
func (s *Server) announceHold(ctx context.Context, from routing.CellID, holdDeadlineMS int,
	pick func(prev routing.Table) []engine.TenantID) (uint64, []engine.TenantID, error) {
	if cur, err := s.currentTable(ctx); err != nil {
		return 0, nil, err
	} else if len(pick(cur)) == 0 {
		return cur.Version, nil, nil
	}
	var written []engine.TenantID
	signed, err := s.Publish(ctx, func(prev routing.Table) routing.Table {
		written = pick(prev)
		next := prev
		next.Migrating = cloneMigrating(prev.Migrating)
		startedAt := time.Now().UTC().Format(time.RFC3339)
		for _, tenant := range written {
			next.Migrating[tenant] = routing.Migration{From: from, StartedAt: startedAt, HoldDeadlineMs: holdDeadlineMS}
		}
		return next
	})
	if err != nil {
		return 0, nil, err
	}
	return versionOf(signed, written)
}

// retractHold is announceHold's opposite and retractMigration's body: the entries for the
// tenants pick returns leave Migrating, Tenants untouched, one publish. Tenants pick names
// that carry no entry are not counted; when none carries one against the current table, the
// current version and no publish.
func (s *Server) retractHold(ctx context.Context,
	pick func(prev routing.Table) []engine.TenantID) (uint64, []engine.TenantID, error) {
	carrying := func(t routing.Table) []engine.TenantID {
		var out []engine.TenantID
		for _, tenant := range pick(t) {
			if _, present := t.Migrating[tenant]; present {
				out = append(out, tenant)
			}
		}
		return out
	}
	if cur, err := s.currentTable(ctx); err != nil {
		return 0, nil, err
	} else if len(carrying(cur)) == 0 {
		return cur.Version, nil, nil
	}
	var removed []engine.TenantID
	signed, err := s.Publish(ctx, func(prev routing.Table) routing.Table {
		removed = carrying(prev)
		next := prev
		next.Migrating = cloneMigrating(prev.Migrating)
		for _, tenant := range removed {
			delete(next.Migrating, tenant)
		}
		return next
	})
	if err != nil {
		return 0, nil, err
	}
	return versionOf(signed, removed)
}

// currentTable is the published table as the store holds it now, or the zero Table before the
// first publish.
func (s *Server) currentTable(ctx context.Context) (routing.Table, error) {
	signed, ok, err := s.store.Current(ctx)
	if err != nil || !ok {
		return routing.Table{}, err
	}
	return routing.Decode(signed.Bytes)
}

// versionOf reads the version a publish produced, alongside the tenants it touched.
func versionOf(signed routing.Signed, touched []engine.TenantID) (uint64, []engine.TenantID, error) {
	t, err := routing.Decode(signed.Bytes)
	if err != nil {
		return 0, nil, err
	}
	return t.Version, touched, nil
}

// flipTenant is the card's "table flip", the second of the three versions: Migrating{From, To}
// with the Tenants map still pointing at the source, so a router sees the drain phase per M5.2
// (new REST is held, WebSockets close 4040, in-flight requests to the source are counted down),
// and then the tenant row's cell moves to the target in the store. The settling publish that
// rebuilds Tenants from the store and clears Migrating is settleMigration, called by the resume
// step once the target is serving, because that publish is what releases the held requests.
func (s *Server) flipTenant(ctx context.Context, tenant engine.TenantID, from, to routing.CellID) error {
	if _, err := s.Publish(ctx, func(prev routing.Table) routing.Table {
		next := prev
		next.Migrating = cloneMigrating(prev.Migrating)
		announced := prev.Migrating[tenant]
		startedAt := announced.StartedAt
		if startedAt == "" {
			startedAt = time.Now().UTC().Format(time.RFC3339)
		}
		// The hold deadline carries over from the announce: the routers are still holding, and
		// the bound they hold under must not change under them mid-move.
		next.Migrating[tenant] = routing.Migration{
			From: from, To: to, StartedAt: startedAt, HoldDeadlineMs: announced.HoldDeadlineMs,
		}
		return next
	}); err != nil {
		return err
	}

	t, err := s.findTenant(ctx, string(tenant))
	if err != nil {
		return err
	}
	t.Cell = to
	return s.store.PutTenant(ctx, t)
}

// settleMigration is the third and last table version: Tenants rebuilt from the store (the
// tenant now on the target) and Migrating cleared for it, in one publish.
func (s *Server) settleMigration(ctx context.Context, tenant engine.TenantID) error {
	tenants, err := s.store.Tenants(ctx)
	if err != nil {
		return err
	}
	tm := make(map[engine.TenantID]routing.CellID, len(tenants))
	for _, tt := range tenants {
		tm[tt.ID] = tt.Cell
	}
	_, err = s.Publish(ctx, func(prev routing.Table) routing.Table {
		next := prev
		next.Tenants = tm
		next.Migrating = cloneMigrating(prev.Migrating)
		delete(next.Migrating, tenant)
		return next
	})
	return err
}

func cloneMigrating(m map[engine.TenantID]routing.Migration) map[engine.TenantID]routing.Migration {
	out := make(map[engine.TenantID]routing.Migration, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

// --- calls to a cell's admin API, the runbook order gateway/admin.go answers ---

func (s *Server) cellHalt(ctx context.Context, cell CellRecord, tenant, reason string) ([]string, *errors.Error) {
	body, err := json.Marshal(struct {
		Reason string `json:"reason"`
	}{reason})
	if err != nil {
		return nil, errors.New(errors.CodeInternal, "encoding halt request: %v", err)
	}
	status, respBody, cerr := s.cellRequest(ctx, cell, http.MethodPost,
		"/admin/v1/tenants/"+url.PathEscape(tenant)+"/halt", body)
	if cerr != nil {
		return nil, cerr
	}
	if status != http.StatusOK {
		return nil, errors.New(errors.CodeInternal, "cell %s refused halt: status %d: %s", cell.Cell.ID, status, string(respBody))
	}
	var parsed struct {
		Halted []string `json:"halted"`
	}
	if err := json.Unmarshal(respBody, &parsed); err != nil {
		return nil, errors.New(errors.CodeInternal, "decoding halt response: %v", err)
	}
	return parsed.Halted, nil
}

func (s *Server) cellResume(ctx context.Context, cell CellRecord, tenant string, markets []string) ([]string, *errors.Error) {
	body, err := json.Marshal(struct {
		Markets []string `json:"markets"`
	}{markets})
	if err != nil {
		return nil, errors.New(errors.CodeInternal, "encoding resume request: %v", err)
	}
	status, respBody, cerr := s.cellRequest(ctx, cell, http.MethodPost,
		"/admin/v1/tenants/"+url.PathEscape(tenant)+"/resume", body)
	if cerr != nil {
		return nil, cerr
	}
	if status != http.StatusOK {
		return nil, errors.New(errors.CodeInternal, "cell %s refused resume: status %d: %s", cell.Cell.ID, status, string(respBody))
	}
	var parsed struct {
		Resumed []string `json:"resumed"`
	}
	if err := json.Unmarshal(respBody, &parsed); err != nil {
		return nil, errors.New(errors.CodeInternal, "decoding resume response: %v", err)
	}
	return parsed.Resumed, nil
}

func (s *Server) cellQuiesce(ctx context.Context, cell CellRecord, tenant string) (int, *uint64, *float64, *errors.Error) {
	status, respBody, cerr := s.cellRequest(ctx, cell, http.MethodGet,
		"/admin/v1/tenants/"+url.PathEscape(tenant)+"/quiesce", nil)
	if cerr != nil {
		return 0, nil, nil, cerr
	}
	if status != http.StatusOK {
		return 0, nil, nil, errors.New(errors.CodeInternal, "cell %s refused quiesce: status %d: %s", cell.Cell.ID, status, string(respBody))
	}
	var parsed struct {
		Queued               int      `json:"queued"`
		ProjectionLagSeq     *uint64  `json:"projection_lag_seq"`
		ProjectionLagSeconds *float64 `json:"projection_lag_seconds"`
	}
	if err := json.Unmarshal(respBody, &parsed); err != nil {
		return 0, nil, nil, errors.New(errors.CodeInternal, "decoding quiesce response: %v", err)
	}
	return parsed.Queued, parsed.ProjectionLagSeq, parsed.ProjectionLagSeconds, nil
}

// snapshotHashHeader is the response header gateway/admin.go's snapshotTenant stamps the
// source's tenant hash on, so the verify step needs no second call to the source.
const snapshotHashHeader = "Clobber-Tenant-Hash"

// cellErrorBodyMax is how much of a cell's refusal this package quotes into a step detail. A
// refusal is a short JSON error; the cap is there so a wrong status on a body-sized answer never
// becomes a body-sized read.
const cellErrorBodyMax = 64 << 10

// tenantSnapshot is a snapshot in flight from the source: the body still on the wire, the hash
// the source stamped on it, and the length the source declared (-1 when it did not). cellMerge
// consumes and closes it. Nothing between the two calls holds the bytes: that is the point of
// the type, since the first real run put twice a 242 MB snapshot in the control plane's heap,
// inside a 180 MiB GOMEMLIMIT, and the cgroup throttling that followed ate the timeout.
type tenantSnapshot struct {
	Body          io.ReadCloser
	Hash          string
	ContentLength int64
}

// countingReader counts the bytes that pass through it, for the merge step's "bytes" now that
// nothing holds the snapshot to measure it. Atomic because the transport writes a request body
// from its own goroutine, which may still be running when Do returns an early answer.
type countingReader struct {
	r io.Reader
	n atomic.Int64
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n.Add(int64(n))
	return n, err
}

// cellSnapshot opens GET .../snapshot on the source and returns the body unread, with the hash
// from the response header. Bespoke, not s.cellRequest, for two reasons: it needs that header,
// which cellRequest does not surface, and it must not read the body, which cellRequest does.
// The step succeeds when the source answered 200 with the hash header; whether the body then
// arrives whole is the merge step's to report. ctx should carry the stateMoveTimeout deadline,
// since it governs the body read that follows as well as this call.
func (s *Server) cellSnapshot(ctx context.Context, cell CellRecord, tenant string) (*tenantSnapshot, *errors.Error) {
	token, err := s.resolveToken(cell.AdminTokenRef)
	if err != nil {
		return nil, errors.New(errors.CodeInternal, "resolving admin token for cell %s: %v", cell.Cell.ID, err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet,
		strings.TrimRight(cell.AdminURL, "/")+"/admin/v1/tenants/"+url.PathEscape(tenant)+"/snapshot", nil)
	if err != nil {
		return nil, errors.New(errors.CodeInternal, "building snapshot request: %v", err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := stateMoveHTTPClient.Do(req)
	if err != nil {
		return nil, errors.New(errors.CodeInternal, "calling cell %s for snapshot: %v", cell.Cell.ID, err)
	}
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, cellErrorBodyMax))
		resp.Body.Close()
		return nil, errors.New(errors.CodeInternal, "cell %s refused snapshot: status %d: %s", cell.Cell.ID, resp.StatusCode, string(body))
	}
	hash := resp.Header.Get(snapshotHashHeader)
	if hash == "" {
		resp.Body.Close()
		return nil, errors.New(errors.CodeInternal, "cell %s answered the snapshot without a %s header", cell.Cell.ID, snapshotHashHeader)
	}
	return &tenantSnapshot{Body: resp.Body, Hash: hash, ContentLength: resp.ContentLength}, nil
}

// cellMerge streams snap into POST .../merge on the target and returns how many bytes went
// through. The snapshot body is the request body: the control plane relays the tenant's state
// and never holds it, so its memory does not grow with the tenant. The source's Content-Length
// travels when the source declared one, otherwise the body goes chunked. snap is closed either
// way. The step succeeds on any 2xx.
func (s *Server) cellMerge(ctx context.Context, cell CellRecord, tenant string, snap *tenantSnapshot) (int64, *errors.Error) {
	defer snap.Body.Close()
	token, err := s.resolveToken(cell.AdminTokenRef)
	if err != nil {
		return 0, errors.New(errors.CodeInternal, "resolving admin token for cell %s: %v", cell.Cell.ID, err)
	}
	counted := &countingReader{r: snap.Body}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		strings.TrimRight(cell.AdminURL, "/")+"/admin/v1/tenants/"+url.PathEscape(tenant)+"/merge", counted)
	if err != nil {
		return 0, errors.New(errors.CodeInternal, "building merge request: %v", err)
	}
	if snap.ContentLength > 0 {
		req.ContentLength = snap.ContentLength
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/octet-stream")
	resp, err := stateMoveHTTPClient.Do(req)
	if err != nil {
		return counted.n.Load(), errors.New(errors.CodeInternal, "calling cell %s to merge: %v", cell.Cell.ID, err)
	}
	defer resp.Body.Close()
	respBody, _ := io.ReadAll(io.LimitReader(resp.Body, cellErrorBodyMax))
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return counted.n.Load(), errors.New(errors.CodeInternal, "cell %s refused merge: status %d: %s", cell.Cell.ID, resp.StatusCode, string(respBody))
	}
	return counted.n.Load(), nil
}

func (s *Server) cellHash(ctx context.Context, cell CellRecord, tenant string) (string, *errors.Error) {
	status, respBody, cerr := s.cellRequest(ctx, cell, http.MethodGet,
		"/admin/v1/tenants/"+url.PathEscape(tenant)+"/hash", nil)
	if cerr != nil {
		return "", cerr
	}
	if status != http.StatusOK {
		return "", errors.New(errors.CodeInternal, "cell %s refused hash: status %d: %s", cell.Cell.ID, status, string(respBody))
	}
	var parsed struct {
		Hash string `json:"hash"`
	}
	if err := json.Unmarshal(respBody, &parsed); err != nil {
		return "", errors.New(errors.CodeInternal, "decoding hash response: %v", err)
	}
	return parsed.Hash, nil
}

// cellHandOverWebhooks asks a cell to reassign one tenant's pending webhook deliveries to
// another cell, and reports how many rows changed hands. See store.Store.HandOverDeliveries for
// why the rows can be honoured on the other side at all, and gateway/admin.go's handOverWebhooks
// for why a cell with no projection answers zero rather than refusing.
func (s *Server) cellHandOverWebhooks(ctx context.Context, cell CellRecord, tenant, toCell string) (int64, *errors.Error) {
	body, err := json.Marshal(struct {
		ToCell string `json:"to_cell"`
	}{toCell})
	if err != nil {
		return 0, errors.New(errors.CodeInternal, "encoding webhook handover request: %v", err)
	}
	status, respBody, cerr := s.cellRequest(ctx, cell, http.MethodPost,
		"/admin/v1/tenants/"+url.PathEscape(tenant)+"/webhooks/handover", body)
	if cerr != nil {
		return 0, cerr
	}
	if status == http.StatusNotFound {
		return 0, errors.New(errors.CodeNotFound,
			"cell %s does not serve the webhook handover route, so it is running a build older than this step", cell.Cell.ID)
	}
	if status != http.StatusOK {
		return 0, errors.New(errors.CodeInternal,
			"cell %s refused the webhook handover: status %d: %s", cell.Cell.ID, status, string(respBody))
	}
	var parsed struct {
		HandedOver int64 `json:"handed_over"`
	}
	if err := json.Unmarshal(respBody, &parsed); err != nil {
		return 0, errors.New(errors.CodeInternal, "decoding webhook handover response: %v", err)
	}
	return parsed.HandedOver, nil
}

// --- window scheduling ---

// windowContains reports whether now's UTC time of day falls inside window ("HH:MM-HH:MM" UTC).
// An empty window (nil on the tenant row) means "no restriction", per the card, so it is always
// due; a window that cannot be parsed is treated the same way rather than silently never firing.
func windowContains(window string, now time.Time) bool {
	if window == "" {
		return true
	}
	parts := strings.SplitN(window, "-", 2)
	if len(parts) != 2 {
		return true
	}
	start, ok1 := parseHHMM(parts[0])
	end, ok2 := parseHHMM(parts[1])
	if !ok1 || !ok2 {
		return true
	}
	cur := now.UTC().Hour()*60 + now.UTC().Minute()
	if start <= end {
		return cur >= start && cur < end
	}
	// Wraps midnight, e.g. "22:00-02:00".
	return cur >= start || cur < end
}

func parseHHMM(s string) (int, bool) {
	parts := strings.SplitN(strings.TrimSpace(s), ":", 2)
	if len(parts) != 2 {
		return 0, false
	}
	h, err1 := strconv.Atoi(parts[0])
	m, err2 := strconv.Atoi(parts[1])
	if err1 != nil || err2 != nil || h < 0 || h > 23 || m < 0 || m > 59 {
		return 0, false
	}
	return h*60 + m, true
}

// RunScheduledMigrationsOnce runs one pass over every migration row in state "scheduled",
// starting the ones whose tenant's maintenance window (or lack of one) is open now. Exported so
// tests can drive it deterministically; StartMigrationScheduler is the production loop.
func (s *Server) RunScheduledMigrationsOnce(ctx context.Context) {
	// A cell hold nobody released expires here (hold.go): the same tick, so a script that
	// died between its POST and its DELETE parks a cell for twice the deadline at most.
	s.expireHolds(ctx)
	migs, err := s.store.Migrations(ctx, "")
	if err != nil {
		return
	}
	now := s.migrationClock()
	for _, mig := range migs {
		if mig.State != "scheduled" {
			continue
		}
		t, err := s.findTenant(ctx, string(mig.Env))
		if err != nil {
			continue
		}
		if !windowContains(t.MaintenanceWindow, now) {
			continue
		}
		s.runMigration(ctx, mig.ID)
	}
}

// StartMigrationScheduler launches the scheduled-migration loop in the background; it returns
// immediately and runs until ctx is done, same pattern as Server.StartScraper.
func (s *Server) StartMigrationScheduler(ctx context.Context, interval time.Duration) {
	go func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				s.RunScheduledMigrationsOnce(ctx)
			}
		}
	}()
}
