package store

import (
	"context"
	stderrors "errors"
	"fmt"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/clobberhq/clobber/engine"
	"github.com/clobberhq/clobber/gateway"
	"github.com/clobberhq/clobber/internal/clog"
)

// The breaker on a customer endpoint.
//
// The queue is at-least-once with a 24 hour ladder, which is the right promise for an endpoint
// that blinks and the wrong one for an endpoint that is gone: a tenant producing 15 events a
// second against a dead URL queued 49,212 rows in 100 minutes on sandbox-1 (2026-09-14), and the
// cost was never the 33 MB. It was 32 UPDATEs a second, forever, to keep writing down that a
// server nobody is running still is not answering, and a drain that could not get ahead of the
// arrival rate afterwards.
//
// So an endpoint that has not answered for a while stops being queued for. The breaker owns that
// decision:
//
//   - live: everything is queued, the ladder is exactly as documented.
//   - suspended: entered after MinFailures attempts and SuspendAfter with no 2xx. The pending
//     queue is cancelled in one statement, and the projector stops enqueueing, except for one
//     delivery per ProbeEvery which rides the normal ladder and is the probe.
//   - back to live: any 2xx, from the probe or from anything else, or POST /v1/webhooks/{id}/resume.
//
// What that costs a dead endpoint is about 20 rows and 250 attempts a day instead of a million,
// and what it costs the customer is stated rather than hidden: the dropped events are counted per
// registration, published on the registration, and the deliveries that were queued when the
// breaker tripped read cancelled in the listing, which is the same word the contract already
// uses for a delivery that will never be sent.
//
// The state lives in the projection, not in engine state, for three reasons: the evidence
// (delivery outcomes) is the query side's, the regional database means a tenant that migrates to
// another cell carries its suspension, and nothing here may enter the log, because a customer's
// server being down is not a fact about the ledger. A projection rebuilt from the journal loses
// it and every endpoint starts live, which is the safe direction: we resume delivering rather
// than silently keep dropping.

// Breaker knob defaults. Fifteen minutes is long enough that a deploy on the customer's side,
// or a restart, or a minute of 502s from their own edge, never trips it: the ladder alone rides
// those out. MinFailures keeps a registration that sees one event a week from being suspended by
// one bad afternoon.
const (
	defaultSuspendAfter = 15 * time.Minute
	defaultMinFailures  = 20
	defaultProbeEvery   = time.Hour
)

type endpointKey struct {
	tenant  engine.TenantID
	webhook engine.WebhookID
}

// endpointRecord is one registration's live state. Counters are in memory on purpose: persisting
// them would double the writes per attempt, which is the cost this whole file exists to remove.
// Only the transitions are durable, so a restart during an outage costs one more SuspendAfter
// window before the endpoint is suspended again, and never a wrong answer.
type endpointRecord struct {
	suspended bool
	since     int64 // unix nanos the current state began
	reason    string

	firstFailure int64 // first failure since the last success, wall clock
	lastSuccess  int64 // the last 2xx, wall clock: what earns an endpoint its in flight slots
	failures     int
	lastProbe    int64 // journal clock: the projector's, because the projector paces the probe
}

// WebhookBreaker is the cell's view of which customer endpoints are answering. One per store,
// shared by the dispatcher (which observes every attempt) and the projector (which decides
// whether to queue anything at all), because those two halves are the same loop seen from
// opposite ends.
type WebhookBreaker struct {
	// SuspendAfter is how long an endpoint may go without a 2xx before it is suspended, and
	// MinFailures how many attempts must have failed in that window. Both must be met.
	// ProbeEvery is how often a suspended endpoint is queued one real delivery to find out
	// whether it came back. Set before the cell serves; they are read under the lock but not
	// meant to be retuned live.
	SuspendAfter time.Duration
	MinFailures  int
	ProbeEvery   time.Duration

	Log clog.Logger

	st *Store

	mu sync.Mutex
	// recs is per registration and is forgotten when the registration is deleted, so the cell's
	// dropped count cannot live in it: a delete would walk the counter backwards, and a gauge
	// that says "monotone" has to be. droppedTotal is the process's, like the dispatcher's own
	// delivered count.
	recs         map[endpointKey]*endpointRecord
	droppedTotal uint64
}

func newWebhookBreaker(st *Store) *WebhookBreaker {
	return &WebhookBreaker{
		SuspendAfter: defaultSuspendAfter,
		MinFailures:  defaultMinFailures,
		ProbeEvery:   defaultProbeEvery,
		st:           st,
		recs:         make(map[endpointKey]*endpointRecord),
	}
}

// Breaker is the store's endpoint breaker. Never nil.
func (s *Store) Breaker() *WebhookBreaker { return s.breaker }

func (b *WebhookBreaker) rec(k endpointKey) *endpointRecord {
	r := b.recs[k]
	if r == nil {
		r = &endpointRecord{}
		b.recs[k] = r
	}
	return r
}

// Load reads the suspensions back after a restart, so a cell that comes up in the middle of a
// customer outage does not spend a fresh window re-queueing a firehose it had already stopped.
// Called once, before the dispatcher and the projector run.
func (b *WebhookBreaker) Load(ctx context.Context) error {
	rows, err := b.st.pool.Query(ctx, `
		SELECT tenant_id, webhook_id, since, reason
		FROM webhook_endpoints WHERE suspended`)
	if err != nil {
		return fmt.Errorf("store: reading suspended endpoints: %w", err)
	}
	defer rows.Close()
	b.mu.Lock()
	defer b.mu.Unlock()
	for rows.Next() {
		var k endpointKey
		var since int64
		var reason string
		if err := rows.Scan(&k.tenant, &k.webhook, &since, &reason); err != nil {
			return fmt.Errorf("store: scanning a suspended endpoint: %w", err)
		}
		r := b.rec(k)
		r.suspended, r.since, r.reason = true, since, reason
	}
	return rows.Err()
}

// Suspended answers whether this endpoint is currently suspended.
func (b *WebhookBreaker) Suspended(tenant engine.TenantID, webhook engine.WebhookID) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	r := b.recs[endpointKey{tenant, webhook}]
	return r != nil && r.suspended
}

// Delivering answers whether this endpoint has accepted a delivery and is not currently failing
// or suspended, which is what earns it more than the conservative two attempts in flight
// (store/webhooks.go, endpointSlots). An endpoint that has proved nothing yet is not delivering:
// a URL that hangs on every request has no failures recorded until the first timeout returns, so
// crediting it for silence would hand the cell's workers to exactly the endpoint that cannot use
// them.
func (b *WebhookBreaker) Delivering(tenant engine.TenantID, webhook engine.WebhookID) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	r := b.recs[endpointKey{tenant, webhook}]
	return r != nil && !r.suspended && r.failures == 0 && r.lastSuccess != 0
}

// SuspendedCount is how many endpoints on this cell are suspended right now, for the reading the
// status page and the alert want.
func (b *WebhookBreaker) SuspendedCount() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	n := 0
	for _, r := range b.recs {
		if r.suspended {
			n++
		}
	}
	return n
}

// Dropped is how many events this process has declined to queue because their endpoint was
// suspended. A monotone count for the cell's own reading; the durable per registration number
// lives in webhook_endpoints.dropped, written by the projector inside its flush.
func (b *WebhookBreaker) Dropped() uint64 {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.droppedTotal
}

// MayQueue is the projector's question, asked once per candidate delivery with the journal's
// clock: may this event be queued for this endpoint. A live endpoint always answers yes. A
// suspended one answers yes at most once every ProbeEvery, and that delivery is the probe: it
// rides the ordinary ladder, and its first 2xx resumes the endpoint.
//
// Answering no is a dropped event, which the caller counts and persists, because an event we
// decided not to attempt is the one thing about this mechanism a customer must be able to see.
func (b *WebhookBreaker) MayQueue(tenant engine.TenantID, webhook engine.WebhookID, at int64) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	r := b.recs[endpointKey{tenant, webhook}]
	if r == nil || !r.suspended {
		return true
	}
	if at-r.lastProbe < int64(b.ProbeEvery) {
		b.droppedTotal++
		return false
	}
	r.lastProbe = at
	return true
}

// Delivered records a 2xx. It is the only way back from suspended other than the API, and it is
// deliberately any success, not only the probe's: a delivery that was already in flight when the
// endpoint recovered proves the same thing.
func (b *WebhookBreaker) Delivered(ctx context.Context, tenant engine.TenantID, webhook engine.WebhookID, now time.Time) {
	k := endpointKey{tenant, webhook}
	b.mu.Lock()
	r := b.rec(k)
	r.failures, r.firstFailure = 0, 0
	r.lastSuccess = now.UnixNano()
	wasSuspended := r.suspended
	if wasSuspended {
		r.suspended, r.since, r.reason = false, now.UnixNano(), ""
	}
	b.mu.Unlock()
	if !wasSuspended {
		return
	}
	if err := b.persist(ctx, k, false, now.UnixNano(), ""); err != nil {
		b.say(clog.LevelError, "webhooks: the endpoint answered but its state could not be written", k, err)
		return
	}
	b.say(clog.LevelInfo, "webhooks: the endpoint answered again, deliveries resume", k, nil)
}

// Failed records a non 2xx and suspends the endpoint when both thresholds are met. It answers
// whether the endpoint is suspended now, either because this attempt tripped it or because it
// already was, which is what tells the caller to cancel the row instead of rescheduling it: a
// suspended endpoint gets one attempt per ProbeEvery and not a ladder per row.
func (b *WebhookBreaker) Failed(ctx context.Context, tenant engine.TenantID, webhook engine.WebhookID, now time.Time) bool {
	k := endpointKey{tenant, webhook}
	b.mu.Lock()
	r := b.rec(k)
	if r.suspended {
		// The probe failed, or a straggler from the batch that was in flight when the breaker
		// tripped. Nothing changes: the next probe is one interval away.
		b.mu.Unlock()
		return true
	}
	if r.firstFailure == 0 {
		r.firstFailure = now.UnixNano()
	}
	r.failures++
	failing := time.Duration(now.UnixNano() - r.firstFailure)
	if r.failures < b.MinFailures || failing < b.SuspendAfter {
		b.mu.Unlock()
		return false
	}
	reason := fmt.Sprintf("no 2xx for %s over %d attempts", failing.Round(time.Second), r.failures)
	r.suspended, r.since, r.reason = true, now.UnixNano(), reason
	// The probe clock starts now, so the first probe is one ProbeEvery after the suspension
	// rather than immediately: the endpoint has just proved it is not answering.
	r.lastProbe = now.UnixNano()
	failures := r.failures
	b.mu.Unlock()

	if err := b.persist(ctx, k, true, now.UnixNano(), reason); err != nil {
		b.say(clog.LevelError, "webhooks: the endpoint was suspended but its state could not be written", k, err)
	}
	cancelled, err := b.cancelQueue(ctx, k)
	if err != nil {
		b.say(clog.LevelError, "webhooks: the suspended endpoint's queue could not be cancelled", k, err)
	}
	// The zero Logger is a working no-op, so this line needs no guard.
	b.Log.Error().Str("tenant", string(k.tenant)).Str("endpoint_id", string(k.webhook)).
		Int("attempts", failures).Str("reason", reason).Int64("cancelled", cancelled).
		Msg("webhooks: endpoint suspended, its queue was cancelled and new events are dropped until it answers")
	return true
}

// Resume is the way back by hand: POST /v1/webhooks/{id}/resume, and the dashboard's button. It
// is idempotent, because the postcondition a caller wants is "this endpoint is live", and it
// reports whether anything was actually suspended.
func (b *WebhookBreaker) Resume(ctx context.Context, tenant engine.TenantID, webhook engine.WebhookID, now time.Time) (bool, error) {
	k := endpointKey{tenant, webhook}
	b.mu.Lock()
	r := b.rec(k)
	was := r.suspended
	r.suspended, r.failures, r.firstFailure = false, 0, 0
	if was {
		r.since, r.reason = now.UnixNano(), ""
	}
	// Whatever the state was, a hand resume is a fresh chance: the next event queues rather
	// than waiting out the probe interval.
	r.lastProbe = 0
	b.mu.Unlock()
	if !was {
		return false, nil
	}
	if err := b.persist(ctx, k, false, now.UnixNano(), ""); err != nil {
		return false, err
	}
	b.say(clog.LevelInfo, "webhooks: endpoint resumed by hand, deliveries are queued again", k, nil)
	return true, nil
}

// forget drops a registration from the breaker's memory. The row goes with the projector's own
// flush (it is the half that sees the delete event), so this side takes no context and does no
// IO: it runs inside the projector's event walk.
func (b *WebhookBreaker) forget(k endpointKey) {
	b.mu.Lock()
	delete(b.recs, k)
	b.mu.Unlock()
}

func (b *WebhookBreaker) persist(ctx context.Context, k endpointKey, suspended bool, since int64, reason string) error {
	_, err := b.st.pool.Exec(ctx, `
		INSERT INTO webhook_endpoints (tenant_id, webhook_id, suspended, since, reason)
		VALUES ($1, $2, $3, $4, $5)
		ON CONFLICT (tenant_id, webhook_id) DO UPDATE
		SET suspended = EXCLUDED.suspended, since = EXCLUDED.since, reason = EXCLUDED.reason`,
		k.tenant, k.webhook, suspended, since, reason)
	if err != nil {
		return fmt.Errorf("store: writing endpoint state: %w", err)
	}
	return nil
}

// cancelQueue empties the suspended endpoint's backlog in one statement. Cancelled, not failed:
// failed means the 24 hour window closed with the endpoint refusing us, and these were never
// attempted again. The listing already publishes cancelled as "this will never be sent".
func (b *WebhookBreaker) cancelQueue(ctx context.Context, k endpointKey) (int64, error) {
	tag, err := b.st.pool.Exec(ctx, `
		UPDATE webhook_deliveries SET status = 'cancelled'
		WHERE tenant_id = $1 AND webhook_id = $2 AND status = 'pending'`, k.tenant, k.webhook)
	if err != nil {
		return 0, fmt.Errorf("store: cancelling a suspended endpoint's queue: %w", err)
	}
	return tag.RowsAffected(), nil
}

func (b *WebhookBreaker) say(level clog.Level, msg string, k endpointKey, err error) {
	e := b.Log.At(level).Str("tenant", string(k.tenant)).Str("endpoint_id", string(k.webhook))
	if err != nil {
		e = e.Err(err)
	}
	e.Msg(msg)
}

// WebhookEndpoints is the state of one tenant's registrations, for the registration listing and
// the dashboard: which are suspended, since when, why, and how many events were dropped while
// they were. A registration with no row has never been suspended, which the caller renders as
// the ordinary enabled endpoint it is.
func (s *Store) WebhookEndpoints(ctx context.Context, tenant engine.TenantID) ([]gateway.WebhookEndpointState, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT webhook_id, suspended, since, reason, dropped
		FROM webhook_endpoints WHERE tenant_id = $1`, tenant)
	if err != nil {
		return nil, fmt.Errorf("store: reading endpoint states: %w", err)
	}
	defer rows.Close()
	out := []gateway.WebhookEndpointState{}
	for rows.Next() {
		var st gateway.WebhookEndpointState
		if err := rows.Scan(&st.Webhook, &st.Suspended, &st.Since, &st.Reason, &st.Dropped); err != nil {
			return nil, fmt.Errorf("store: scanning an endpoint state: %w", err)
		}
		out = append(out, st)
	}
	return out, rows.Err()
}

// ResumeWebhookEndpoint puts a suspended endpoint back in service and answers with its state.
// Idempotent: resuming a live endpoint is a no op that leaves it live.
func (s *Store) ResumeWebhookEndpoint(ctx context.Context, tenant engine.TenantID,
	webhook engine.WebhookID, now int64) (gateway.WebhookEndpointState, error) {
	if _, err := s.breaker.Resume(ctx, tenant, webhook, time.Unix(0, now)); err != nil {
		return gateway.WebhookEndpointState{}, err
	}
	st := gateway.WebhookEndpointState{Webhook: webhook, Since: now}
	err := s.pool.QueryRow(ctx, `
		SELECT since, dropped FROM webhook_endpoints WHERE tenant_id = $1 AND webhook_id = $2`,
		tenant, webhook).Scan(&st.Since, &st.Dropped)
	if stderrors.Is(err, pgx.ErrNoRows) {
		// Never suspended, so there is nothing to read back and nothing to report.
		return st, nil
	}
	if err != nil {
		return gateway.WebhookEndpointState{}, fmt.Errorf("store: reading endpoint state back: %w", err)
	}
	return st, nil
}
