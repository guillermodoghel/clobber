package gateway

// The idempotency window's cold half. The engine keeps every key of the window for the
// contract's 24 hours (that is the arbitration: same key, same request hash, this already
// happened) but lets go of the stored EVENTS after a short hot window (engine.idemHotNanos,
// five minutes), because they are what a busy tenant's state is made of and the projection
// holds every event under its seq anyway. A replay that arrives inside the hot window is
// answered from the engine, as it always was; one that arrives later is answered from here:
// the projection's idem_replays table on a deployed cell, an in-process map on a cell that
// runs without a projection. See docs/DECISIONS.md, "La ventana guarda sus claves en el engine
// y sus respuestas en la proyeccion".

import (
	"context"
	"net/http"
	"sync"
	"time"

	"github.com/clobberhq/clobber/engine"
	"github.com/clobberhq/clobber/errors"
)

// ReplayReader answers a cold replay: the events the original command produced, when they are
// held. The engine has already decided the request IS a replay before this is consulted.
type ReplayReader interface {
	IdemReplay(ctx context.Context, tenant engine.TenantID, key [32]byte) ([]engine.Event, bool, error)
}

// WithReplayReader names the projection as the reader of cold replays. Without it the cell
// keeps the responses in process (memReplays), fed on the ack path: the dev and test topology.
func WithReplayReader(r ReplayReader) V1Option {
	return func(e *endpoints) { e.replays = r }
}

// coldReplayWait bounds how long a cold replay waits for the projection to hold the response.
// The projector lags the journal by design and by milliseconds; a record is only cold five
// minutes after its command, so the wait is for the rare pass that is running behind, not the
// ordinary lag. Past it the caller gets the catalog's internal error, whose documented remedy
// (retry with the same idempotency key) is exactly right: the next attempt finds the row.
const (
	coldReplayWait = 500 * time.Millisecond
	coldReplayPoll = 25 * time.Millisecond
)

// coldReplay answers a replay whose events the engine no longer holds. The replay header is
// set only once there is a response to replay.
func (e *endpoints) coldReplay(w http.ResponseWriter, r *http.Request, cmd engine.Command) ([]engine.Event, error) {
	ctx := r.Context()
	key := engine.IdemKeyHash(cmd.IdemKey)
	deadline := time.Now().Add(coldReplayWait)
	for {
		events, ok, err := e.replays.IdemReplay(ctx, cmd.Tenant, key)
		if err != nil {
			return nil, errors.New(errors.CodeInternal,
				"this request already happened and its stored response could not be read: %v; "+
					"retry with the same idempotency key", err)
		}
		if ok {
			replayHeader(w)
			return events, nil
		}
		if time.Now().After(deadline) {
			return nil, errors.New(errors.CodeInternal,
				"this request already happened and its stored response is not projected yet; "+
					"retry with the same idempotency key")
		}
		select {
		case <-ctx.Done():
			return nil, errors.New(errors.CodeInternal, "the request was cancelled while waiting for its stored response")
		case <-time.After(coldReplayPoll):
		}
	}
}

// memReplays is the reader a cell without a projection gets: the responses of keyed commands,
// kept in process for the contract's window plus an hour of grace, fed by the ack path. It is
// the dev and test topology's answer, never a deployed cell's: a deployed cell has a
// projection, and this map would be the very state the engine just stopped holding.
type memReplays struct {
	mu    sync.Mutex
	recs  map[memReplayKey][]engine.Event
	queue []memReplayEntry
}

type memReplayKey struct {
	tenant engine.TenantID
	key    [32]byte
}

type memReplayEntry struct {
	k  memReplayKey
	at time.Time
}

const memReplayKeep = 25 * time.Hour

func newMemReplays() *memReplays {
	return &memReplays{recs: make(map[memReplayKey][]engine.Event)}
}

func (m *memReplays) put(tenant engine.TenantID, key [32]byte, events []engine.Event) {
	now := time.Now()
	m.mu.Lock()
	defer m.mu.Unlock()
	for len(m.queue) > 0 && now.Sub(m.queue[0].at) > memReplayKeep {
		delete(m.recs, m.queue[0].k)
		m.queue = m.queue[1:]
	}
	k := memReplayKey{tenant, key}
	if _, dup := m.recs[k]; dup {
		return
	}
	m.recs[k] = append([]engine.Event(nil), events...)
	m.queue = append(m.queue, memReplayEntry{k: k, at: now})
}

func (m *memReplays) IdemReplay(_ context.Context, tenant engine.TenantID, key [32]byte) ([]engine.Event, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	events, ok := m.recs[memReplayKey{tenant, key}]
	if !ok {
		return nil, false, nil
	}
	return append([]engine.Event(nil), events...), true, nil
}
