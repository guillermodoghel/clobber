package gateway

import (
	"context"
	"crypto/rand"
	stderrors "errors"
	"fmt"
	"net"
	"os"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"github.com/clobberhq/clobber/engine"
	"github.com/clobberhq/clobber/errors"
	"github.com/clobberhq/clobber/internal/boundary"
	"github.com/clobberhq/clobber/internal/otlp"
	"github.com/clobberhq/clobber/journal"
)

// A Gateway is the writer side of a cell: the journal, the ingress scheduler that decides
// whose command is journaled next, the sender that puts journal order onto the engine's
// stream, the authentication view, the event fanout the WS feed subscribes to, and the
// process's health and capacity readings. It holds no engine state. Every read a handler makes
// goes over the boundary to the engine (RemoteReads, embedded, so the handlers' accessors see
// the same methods they always did), and every command goes: scheduler, journal, fsync, wire,
// ack.
//
// The invariants this file exists to protect, in order of weight:
//
//   - The engine applies commands in exactly journal order. The enqueue onto the sender's
//     queue happens under the same lock that assigns the journal position (journal.AppendFunc's
//     hook), and one goroutine, the sender, drains that queue onto one ordered stream. Two
//     concurrent submitters cannot journal in one order and reach the engine in another.
//   - The engine never holds a command the journal does not durably hold. The sender waits for
//     each entry's fsync to have returned before it sends it (DECISIONS, "Las lecturas cruzan
//     el borde, y el comando cruza despues del fsync", 2026-09-03): with the two halves able to
//     die separately, an engine ahead of the durable journal is the one state the determinism
//     story cannot survive.
//   - The ack returns only after the engine has applied the command, so the response already
//     reflects entry fills, exactly as the contract promises; and every subscriber of the fanout
//     sees a command's events before its submitter sees the ack, because the fanout is fed on
//     the boundary's reader goroutine, in stream order, before the ack is released.
type Gateway struct {
	*RemoteReads

	// journal is the log this gateway appends to. Atomic because a standby slot has none
	// until Activate installs one (gateway_handoff.go), and the gauges and the healthz read
	// it from their own goroutines meanwhile: jr answers nil then, and every reader of nil
	// samples nothing rather than a number it does not have.
	journal atomic.Pointer[journal.Journal]
	// clock stamps IssuedAt on a submitted command; nil means the wall clock. Tests set it to
	// move the engine's only notion of time (the idempotency window and its hot half sweep on
	// command time) without waiting for it.
	clock func() time.Time
	// dir is the journal directory, which is the cell's whole data directory.
	dir string

	link *engineLink

	// scheduler decides which tenant's command is journaled next: one queue per tenant, drained
	// in weighted round robin (see fairness.go). It sits upstream of the journal on purpose, so
	// its decisions never become part of deterministic state; pump is the goroutine that drains
	// it, in the order it decides, handing each request to its own goroutine so the journal still
	// sees the concurrent callers group commit needs (see ingressInFlight). pumpStopped closes
	// once pump has returned, which happens once the scheduler is closed and drained; appenders
	// is every goroutine pump has released that has not yet finished journalling its request, and
	// Close waits for it before the sender stops, so nothing is still trying to send on
	// pending after it closes.
	scheduler   *Scheduler
	pumpStopped chan struct{}
	appendSem   chan struct{}
	appenders   sync.WaitGroup

	// pending is the sender's queue: journaled entries in journal order, each sent once its
	// fsync has returned. inflight is what is on the wire and unacked, by seq; resend is what a
	// dead connection left unanswered, sent first on the next one. acked is the last seq the
	// engine has answered, refusals included: the gateway's own reading of the engine's
	// position, updated on every ack and at every connect.
	pending       chan *pendingEntry
	senderStopped chan struct{}
	// sendMu is held by the sender around every dispatch, and by a handover for the length of
	// the switch: with it held the sender is paused between entries, which is what lets the
	// handover drain the active slot's acks and move the stream without a command going to
	// two engines (handover.go).
	sendMu     sync.Mutex
	inflightMu sync.Mutex
	inflight   map[uint64]*pendingEntry
	resend     []*pendingEntry
	acked      atomic.Uint64

	// testCallbackDelay is a test-only seam (nil, i.e. zero, in production): when set, the
	// AppendFunc callback in journalAndEnqueue sleeps this long right after queueing the stamped
	// command for the sender but before returning, standing in for a slow fsync without needing
	// one. It exists so TestCellAckAfterDurability can prove Submit still cannot observe the
	// engine's answer before the append that produced it has fully returned.
	testCallbackDelay time.Duration

	// mu guards closed. submissions counts submissions that may still touch the scheduler, so
	// Close can wait for them.
	mu          sync.Mutex
	closed      bool
	submissions sync.WaitGroup
	shut        sync.Once
	closeErr    error
	// inflightSubmits is how many Submit calls stand between admission and their engine's
	// answer right now: the count behind the submissions WaitGroup, which a WaitGroup cannot
	// report. Close reads it first (CloseReport.InflightSubmits) and the drain logs it, so a
	// release that waited on in-flight work says how much there was (CLO-186).
	inflightSubmits atomic.Int64
	// closeReport is what Close cost, phase by phase, filled once Close has run.
	closeReport CloseReport
	// heldWrites is how many Submit calls a standby is holding right now, waiting for the
	// journal (awaitWriter): what a deploy's wait costs, counted while it costs it.
	heldWrites atomic.Int64
	// handoffHeld is what the writer handoff that made this slot the active one cost its
	// clients: how long Submit held writes between the standby's request and Activate, in
	// nanoseconds. Zero on a slot that was active from the start; published as
	// clobber_gateway_handoff_held_seconds (gateway_handoff.go).
	handoffHeld atomic.Int64

	// writer closes once this gateway holds the journal: at open for a cell and a connected
	// gateway, at Activate for a standby (gateway_handoff.go). writerFail closes when a standby
	// gives up (StandDown). running says the pump and the sender were started, which Close
	// needs to know before it waits for them; writerLock is the flock a split cell's writer
	// holds next to the journal.
	writer     chan struct{}
	writerFail chan struct{}
	standDown  sync.Once
	running    bool
	writerLock *os.File

	// keys is the gateway's authentication read model, rebuilt from the engine (KeyView) at
	// every connect and fed by CreateAPIKey and RevokeAPIKey commands as they are acked. The
	// command is watched rather than the event because the event deliberately omits the hash.
	// keyIDs maps the public key id back to its hash so a revoke can find the entry to mark.
	keymu  sync.RWMutex
	keys   map[[32]byte]Key
	keyIDs map[keyHandle][32]byte

	// tenantMu serialises CreateTenant's exists-check against its mint, so two concurrent
	// creates cannot both mint a "first" key. Admin-path only, never on the hot path.
	tenantMu sync.Mutex

	// fan is the event seam: the broadcast the feed subscribes to. Owned by the boundary
	// client's reader goroutine; see fanout.go for the rules it lives by.
	fan *fanout

	// metrics are this process's counters. Always on: the cost is one mutex and two clock
	// reads per submission, and a cell without observability is a cell whose operator finds
	// out from customers.
	metrics *Metrics

	// breaker is the M5.3 circuit breaker; breakerLog hears a halt that failed to journal.
	breaker    *breaker
	breakerLog func(error)

	// haltedFlag, haltMu, haltSeq and haltReason mirror the engine's sticky invariant halt
	// (T20, KNOWN-ISSUES 4): read from the engine at every connect, and told directly by an
	// in-process engine (Cell.onHalt). haltedFlag is read on every Submit, so it is an atomic.
	haltedFlag atomic.Bool
	haltMu     sync.Mutex
	haltSeq    uint64
	haltReason string

	// shippedSeq reads the S3 shipper's last shipped sequence (W5-A4 capacity, journal_seq's
	// companion). nil when shipping is not configured for this process. The bool distinguishes
	// "not wired" from "wired but the shipper has not shipped anything yet".
	shippedSeq func() (uint64, bool)

	// fsyncWinMu guards fsyncWin, the rolling one-minute window fsyncBatchSaturation reads to
	// turn the journal's lifetime FsyncStats counters into a rate. See journalgauges.go.
	fsyncWinMu sync.Mutex
	fsyncWin   []fsyncWinSample

	// local and localSrv are the engine this gateway started in its own process (Open), closed
	// after the gateway has drained; both nil when the engine is another process (Connect).
	local    *Cell
	localSrv *boundary.Server

	log func(format string, args ...any)
}

// keyHandle scopes a key id to its tenant, the same way every engine lookup is scoped.
type keyHandle struct {
	tenant engine.TenantID
	id     engine.KeyID
}

// pendingEntry is one journaled command on its way to the engine.
type pendingEntry struct {
	cmd engine.Command
	// ready hears the append's outcome once AppendFunc has returned: nil for durable, the
	// error otherwise. The sender waits on it before sending, which is the "after the fsync"
	// rule in one line.
	ready chan error
	// reply hears the engine's answer, from the reader goroutine's ack hook.
	reply chan Result
	span  *otlp.Span
}

// ingressInFlight bounds how many requests pump has released to their own goroutine to be
// journaled concurrently. It exists so pump can still decide ORDER (which tenant's turn it is)
// without also becoming the thing that serializes every append: journal.AppendFunc already lets
// concurrent callers batch into one fsync (group commit, DECISIONS 2026-08-03), and pump handing
// requests out one at a time, waiting for each to finish before releasing the next, would put the
// scheduler directly in front of that batching and turn every fsync back into a single-command
// write. A full semaphore blocks pump, which is exactly the point: fairness bites hardest right
// where the journal is the bottleneck, because that is the only place a flooding tenant can make
// everyone else wait.
const ingressInFlight = 64

// connectTimeout bounds how long Open and Connect wait for the first engine connection. The
// engine is deployed first (docs/deploying.md), so a gateway that cannot reach one at start is
// misconfigured or early, and says so rather than serving 503s with no engine behind them.
const connectTimeout = 30 * time.Second

// Open composes a whole cell in this process: the engine (NewCell) and the gateway, linked by
// a socket pair that speaks the boundary protocol exactly as two processes would. It is what
// tests and -mode cell run; -mode gateway uses Connect instead and finds its engine at a
// socket path.
func Open(dir string) (*Gateway, error) {
	m := newMetrics()
	registerProcessGauges(m)
	cell, err := NewCellWithMetrics(dir, m)
	if err != nil {
		return nil, err
	}
	srv := boundary.NewServer(cell)
	dial := func(context.Context, string) (net.Conn, error) {
		engineEnd, gatewayEnd, err := socketPair()
		if err != nil {
			return nil, err
		}
		go func() { _ = srv.ServeConn(engineEnd) }()
		return gatewayEnd, nil
	}
	g, err := open(dir, m, nil, dial, nil)
	if err != nil {
		srv.Shutdown(time.Second)
		cell.Close()
		return nil, err
	}
	g.local, g.localSrv = cell, srv
	cell.setOnHalt(g.setHalted)
	return g, nil
}

// Connect is the gateway half alone: the journal at dir, and the engine at one of the Unix
// socket paths. The engine writes its snapshots into dir and reads dir's segments at its own
// start; this process writes the segments. log hears the link's reconnects; nil is silent.
// sockets are the engine slots of the box (CLO-142): the link dials the first, rotates to the
// next when one does not answer, and Handover moves it to a named one. Which slot is active
// is never written down: it is the one the gateway holds open.
func Connect(dir string, sockets []string, log func(string, ...any)) (*Gateway, error) {
	if len(sockets) == 0 {
		return nil, fmt.Errorf("gateway: Connect needs at least one engine socket")
	}
	m := newMetrics()
	registerProcessGauges(m)
	dial := func(ctx context.Context, socket string) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, "unix", socket)
	}
	return open(dir, m, sockets, dial, log)
}

func open(dir string, m *Metrics, sockets []string, dial func(context.Context, string) (net.Conn, error), log func(string, ...any)) (*Gateway, error) {
	return openWriter(dir, m, sockets, dial, log, false)
}

// openStandby is open with no journal: the idle slot of a two slot gateway (gateway_handoff.go).
func openStandby(dir string, m *Metrics, sockets []string, dial func(context.Context, string) (net.Conn, error), log func(string, ...any)) (*Gateway, error) {
	return openWriter(dir, m, sockets, dial, log, true)
}

func openWriter(dir string, m *Metrics, sockets []string, dial func(context.Context, string) (net.Conn, error), log func(string, ...any), standby bool) (*Gateway, error) {
	if log == nil {
		log = func(string, ...any) {}
	}
	var j *journal.Journal
	var lock *os.File
	if !standby {
		// The split cell's writer takes the writer lock; an in-process cell (no sockets) does
		// not, its tests open and abandon journals to stand in for crashes.
		if len(sockets) > 0 {
			var err error
			if lock, err = lockWriter(dir); err != nil {
				return nil, err
			}
		}
		var err error
		if j, err = openJournal(dir); err != nil {
			if lock != nil {
				lock.Close()
			}
			return nil, err
		}
	}
	g := &Gateway{
		writerLock:    lock,
		writer:        make(chan struct{}),
		writerFail:    make(chan struct{}),
		dir:           dir,
		scheduler:     NewScheduler(0),
		pumpStopped:   make(chan struct{}),
		appendSem:     make(chan struct{}, ingressInFlight),
		pending:       make(chan *pendingEntry, workDepth),
		senderStopped: make(chan struct{}),
		inflight:      make(map[uint64]*pendingEntry),
		keys:          make(map[[32]byte]Key),
		keyIDs:        make(map[keyHandle][32]byte),
		fan:           newFanout(),
		metrics:       m,
		breaker:       newBreaker(),
		log:           log,
	}
	if j != nil {
		g.journal.Store(j)
	}
	g.link = newEngineLink(sockets, dial, g.hooks, g.connected, log)
	g.RemoteReads = NewRemoteReads(g.link)
	g.registerEngineGauges()
	g.registerIngressGauges()
	g.registerCapacityGauges()
	g.registerHandoffGauges()

	go g.link.run()
	if _, _, ok := g.link.await(time.Now().Add(connectTimeout)); !ok {
		g.link.close()
		if j != nil {
			j.Close()
		}
		if lock != nil {
			lock.Close()
		}
		return nil, fmt.Errorf("gateway: no engine answered within %s: start the engine first (the door is never newer than what is behind it)", connectTimeout)
	}
	if standby {
		return g, nil
	}
	g.running = true
	go g.pump()
	go g.sender()
	close(g.writer)
	return g, nil
}

// openJournal opens the journal for writing, standing on the newest snapshot's position when
// the directory holds no segments, and sealing another behaviour version's segments when the
// snapshot covers them. It is the writer's half of what used to be recoverState: the engine
// does the same reading in its own process and stands on the same snapshot, and this is where
// the directory actually changes.
func openJournal(dir string) (*journal.Journal, error) {
	_, snapSeq, haveSnap, err := journal.LatestSnapshot(dir)
	if err != nil {
		return nil, err
	}
	// A directory with a snapshot and no segments is a complete restore point, not a fresh
	// cell: a bucket restore whose epoch's snapshot covered every shipped segment produces
	// exactly this shape. The journal continues from the snapshot's position, because a log
	// restarted at 1 underneath a state at N would have its new records skipped by replay.
	if haveSnap {
		if segs, serr := journal.Segments(dir); serr == nil && len(segs) == 0 {
			return journal.OpenAt(dir, snapSeq)
		}
	}
	j, err := journal.Open(dir)
	if stderrors.Is(err, journal.ErrBehaviourMismatch) && haveSnap {
		lastSeq, lerr := journal.LastSeqAnyBehaviour(dir)
		if lerr != nil {
			return nil, lerr
		}
		if snapSeq < lastSeq {
			return nil, fmt.Errorf(
				"gateway: %s holds commands past the newest snapshot (journal at %d, snapshot "+
					"at %d) and they were written by another engine behaviour version; run the "+
					"previous binary once so its shutdown snapshot covers them, then upgrade: %w",
				dir, lastSeq, snapSeq, err)
		}
		if serr := journal.SealSegments(dir, sealedSubdir(dir)); serr != nil {
			return nil, serr
		}
		j, err = journal.OpenAt(dir, snapSeq)
	}
	if err != nil {
		return nil, err
	}
	if last := j.LastSeq(); last < snapSeq {
		j.Close()
		return nil, fmt.Errorf(
			"gateway: the journal at %s ends at %d but the snapshot was taken at %d, so "+
				"segments are missing and this state cannot be trusted", dir, last, snapSeq)
	}
	return j, nil
}

// LocalCell is the engine this gateway runs in its own process, or nil when the engine is
// another process. Composition and tests reach the snapshotter, the invariant seam and the
// state through it; handlers never do.
func (g *Gateway) LocalCell() *Cell { return g.local }

// Dir is the cell's data directory.
func (g *Gateway) Dir() string { return g.dir }

// hooks are what the link installs on each new connection: the fanout and the ack bookkeeping
// on the reader goroutine. conn is the link's record of the connection, read at OnClose to
// tell a death from a planned retirement (a handover) and a connection that carried the
// stream from one that never did.
func (g *Gateway) hooks(conn *linkConn) boundary.Hooks {
	return boundary.Hooks{
		OnAck:   g.onAck,
		OnClose: func(err error, unanswered []uint64) { g.onClose(conn, err, unanswered) },
	}
}

// onAck runs on the reader goroutine for every ack, in stream order: the events go to the
// fanout first (never blocking, never panicking: fanout.go's rule), then the entry's waiter is
// released. A seq nobody is waiting for is a resend that raced its own ack and is ignored.
func (g *Gateway) onAck(seq uint64, events []engine.Event, refusal error) {
	if refusal == nil {
		g.fan.publish(events)
	}
	for {
		cur := g.acked.Load()
		if seq <= cur || g.acked.CompareAndSwap(cur, seq) {
			break
		}
	}
	g.inflightMu.Lock()
	e := g.inflight[seq]
	delete(g.inflight, seq)
	g.inflightMu.Unlock()
	if e != nil {
		e.reply <- Result{Events: events, Err: refusal}
	}
}

// onClose runs on the reader goroutine as its last act. What was on the wire and unanswered
// goes to the resend list, in order; every feed subscriber is closed, because the stream they
// were anchored on has ended and the WS resync path is how they come back; then the sender is
// told, so the resend happens even with nothing new to send.
//
// Two connections keep their subscribers: one retired by a handover (the link marks it
// planned before closing it; nothing was on its wire, its reader is joined before the new
// connection is installed, and the new slot continues the stream at the next seq with the
// same events, so a subscriber sees no gap and no repeat), and one that was never installed
// (it carried no stream, so it has no subscribers to close and must not close anybody else's).
func (g *Gateway) onClose(conn *linkConn, _ error, unanswered []uint64) {
	g.inflightMu.Lock()
	for _, seq := range unanswered {
		if e := g.inflight[seq]; e != nil {
			delete(g.inflight, seq)
			g.resend = append(g.resend, e)
		}
	}
	g.inflightMu.Unlock()
	if conn.planned.Load() || !conn.installed.Load() {
		return
	}
	g.fan.closeAll()
}

// connected is the link's ritual on a new connection, before anybody may use it: the engine's
// status (its position, its halt), the authentication view, and the fairness settings every
// tenant's caps imply. A failure drops the connection and the link dials again.
func (g *Gateway) connected(c *boundary.Client) error {
	reads := NewRemoteReads(c)
	// First, so that everything read below is read from an active slot with no follower
	// racing the reads: this connection's engine is the active one from here on (CLO-142). An
	// engine older than the read is active by construction (nothing else could have fed it)
	// and is let through.
	if _, err := reads.Promote(PromoteReq{}); err != nil && !isUnknownQuery(err) {
		return err
	}
	status, err := reads.EngineStatus(EngineStatusReq{})
	if err != nil {
		return err
	}
	if status.Halted {
		g.setHalted(status.HaltSeq, status.HaltReason)
	}
	for {
		cur := g.acked.Load()
		if status.Applied <= cur || g.acked.CompareAndSwap(cur, status.Applied) {
			break
		}
	}
	view, err := reads.KeyView(KeyViewReq{})
	if err != nil {
		return err
	}
	g.replaceKeys("", view.Keys)
	// Nothing about the ingress scheduler is restored here. Its per tenant budget is the plan
	// the router carries on every request (fairness.go PlanHeader, Request.Plan), so a restarted
	// gateway is right from the first request it proxies and has nothing to recover from the
	// caps (CLO-103 solved by construction, CLO-182).
	return nil
}

// pump is where fairness meets the journal, and it decides ORDER only: it pulls the scheduler's
// choice of what runs next and releases it to journalAndEnqueue on its own goroutine, bounded by
// appendSem. It does not wait for that goroutine to finish before pulling the next request:
// journal.AppendFunc already lets concurrent callers land in one fsync (group commit), and a pump
// that journalled one request at a time, waiting for each to durably land before releasing the
// next, would serialize every append behind the scheduler and turn every fsync back into a
// single-command write (gp3's 2 to 5ms fsync makes that the difference between thousands of
// commands a second and a few hundred). appendSem is what keeps this from being unbounded
// concurrency instead of just wide enough to batch: when it is full, pump itself blocks, so a
// tenant that has been given the next turn but is stuck behind a slow disk still cannot let an
// unbounded pile of everyone else's requests in behind it, and fairness bites exactly where the
// journal is the bottleneck.
//
// journalAndEnqueue enqueues onto pending from inside the journal append lock, so queue order is
// journal order by construction, and the sender drains the queue in that order onto the stream.
func (g *Gateway) pump() {
	defer close(g.pumpStopped)
	for {
		req, ok := g.scheduler.Next()
		if !ok {
			return
		}
		g.appendSem <- struct{}{}
		g.appenders.Add(1)
		go func(req *Request) {
			defer g.appenders.Done()
			defer func() { <-g.appendSem }()
			defer g.scheduler.Release(req.Command.Tenant)
			g.journalAndEnqueue(req)
		}(req)
	}
}

// journalAndEnqueue appends one request's command to the journal and, from inside the append
// callback, queues the stamped command for the sender. The sender waits for ready, which this
// goroutine signals only after AppendFunc has returned, so the command crosses to the engine
// after its fsync and never before. Then it waits for the engine's answer, feeds the
// authentication view and the breaker from it, and hands it to the caller.
func (g *Gateway) journalAndEnqueue(req *Request) {
	cmd := req.Command
	kind := cmd.Kind().String()
	span := req.Span
	appendSpan := span.Child("journal.append", otlp.KindInternal).Set(otlp.String("resource.name", kind))

	e := &pendingEntry{ready: make(chan error, 1), reply: make(chan Result, 1), span: span}
	enqueued := false
	seq, err := g.jr().AppendFunc(cmd, func(stamped engine.Command) {
		e.cmd = stamped
		enqueued = true
		g.pending <- e
		if g.testCallbackDelay > 0 {
			time.Sleep(g.testCallbackDelay) // see testCallbackDelay: test-only, zero in production
		}
	})
	appendSpan.Set(otlp.Int("seq", int64(seq)))
	if err != nil {
		appendSpan.Error(err.Error())
	}
	appendSpan.End()
	if err == nil {
		e.ready <- nil
		// The engine's turn as a span, seen from the door: from durable to acked, which is the
		// queue wait, the wire and the apply. The engine itself reads no clock and sees no
		// span; what it did is on the ack, and the ack is what this span describes.
		apply := span.Child("engine.apply", otlp.KindInternal)
		apply.Set(otlp.String("resource.name", kind))
		r := <-e.reply
		if apply != nil {
			apply.Set(otlp.Int("events", int64(len(r.Events))))
			if r.Err != nil {
				apply.Error(r.Err.Error())
			}
			apply.End()
		}
		if r.Err == nil {
			g.watchKeys(e.cmd)
			g.watchMerge(r.Events)
		} else {
			g.noteRefusal(e.cmd, r.Err)
		}
		req.Result <- r
		return
	}
	if !enqueued {
		span.Error(err.Error())
		req.Result <- Result{Err: err}
		return
	}
	// The command is queued but the fsync failed, so its durability is unknown and the ack
	// promise cannot be honoured. The sender hears the error on ready and never sends it;
	// refuse further submissions and tell the caller the truth: this cell can no longer promise
	// that an ack is durable.
	e.ready <- err
	<-e.reply
	g.fail()
	span.Error("the journal could not confirm durability")
	req.Result <- Result{Err: errors.New(errors.CodeInternal,
		"the journal could not confirm durability, so this command cannot be acknowledged")}
}

// sender is the one goroutine that writes commands to the engine, in journal order, each once
// its fsync has returned, and each again on the next connection when a connection died with it
// unanswered. Its two inputs are the pending queue and the link's reconnect token; the token
// is what makes a resend happen when nothing new arrives.
func (g *Gateway) sender() {
	defer close(g.senderStopped)
	var gen uint64
	for {
		select {
		case e, ok := <-g.pending:
			if !ok {
				return
			}
			if err := <-e.ready; err != nil {
				e.reply <- Result{Err: errors.New(errors.CodeInternal,
					"the journal could not confirm durability, so this command cannot be acknowledged")}
				continue
			}
			g.sendMu.Lock()
			g.dispatch(e, &gen)
			g.sendMu.Unlock()
		case <-g.link.reconnected:
			g.sendMu.Lock()
			g.dispatch(nil, &gen)
			g.sendMu.Unlock()
		}
	}
}

// dispatch sends e on the live connection, after whatever an earlier connection left
// unanswered. e may be nil (a reconnect with nothing new). A send that fails failed because the
// connection died under it: the entry goes back to the resend list and the next connection
// carries it, so nothing is lost and nothing goes out of order, and the loop simply waits for
// that connection.
func (g *Gateway) dispatch(e *pendingEntry, gen *uint64) {
	for {
		c, cgen, ok := g.link.awaitForever()
		if !ok {
			if e != nil {
				e.reply <- Result{Err: errCellClosed()}
			}
			g.inflightMu.Lock()
			resend := g.resend
			g.resend = nil
			g.inflightMu.Unlock()
			for _, r := range resend {
				r.reply <- Result{Err: errCellClosed()}
			}
			return
		}
		*gen = cgen
		if !g.flushResend(c) {
			continue
		}
		if e == nil {
			return
		}
		if g.put(c, e) {
			return
		}
	}
}

// flushResend sends what an earlier connection left unanswered, in seq order. False means the
// connection died mid-way and the rest is back on the list.
func (g *Gateway) flushResend(c *boundary.Client) bool {
	g.inflightMu.Lock()
	resend := g.resend
	g.resend = nil
	g.inflightMu.Unlock()
	if len(resend) == 0 {
		return true
	}
	sort.Slice(resend, func(i, j int) bool { return resend[i].cmd.Seq < resend[j].cmd.Seq })
	for i, r := range resend {
		if !g.put(c, r) {
			g.inflightMu.Lock()
			g.resend = append(g.resend, resend[i+1:]...)
			g.inflightMu.Unlock()
			return false
		}
	}
	return true
}

// put registers e as in flight and writes it. A failed write is a dead connection: the entry was
// never registered on it, so it goes to the resend list here rather than through onClose.
func (g *Gateway) put(c *boundary.Client, e *pendingEntry) bool {
	g.inflightMu.Lock()
	g.inflight[e.cmd.Seq] = e
	g.inflightMu.Unlock()
	if _, err := c.Send(e.cmd); err != nil {
		g.inflightMu.Lock()
		if g.inflight[e.cmd.Seq] == e {
			delete(g.inflight, e.cmd.Seq)
			g.resend = append(g.resend, e)
		}
		g.inflightMu.Unlock()
		return false
	}
	return true
}

// Submit puts a command in its tenant's ingress queue (gateway.Scheduler, fairness.go), waits for
// the engine to apply it, and returns the events it produced. The error is the engine's own when
// the command was refused; a refused command is still journaled, because replay must reproduce
// the refusal. A full queue is refused here, before anything is journaled, with CodeRateLimited:
// this tenant is asking faster than its plan allows, and every other tenant is unaffected.
//
// Before any of that it waits for an engine: a gateway whose engine is restarting holds the
// request rather than journaling a command nobody could have been asked about, up to
// engineHold, and answers cell_unavailable past it. Then the sticky halt, which only the
// engine can know and the gateway learns at connect.
//
// The context gates admission only. Once the scheduler has accepted the request it will be
// journaled and applied whatever the caller does, so from that point Submit waits regardless: the
// scheduler is where fairness happens, and a caller that gives up mid-queue would still have
// consumed its turn.
func (g *Gateway) Submit(ctx context.Context, cmd engine.Command) ([]engine.Event, error) {
	if err := ctx.Err(); err != nil {
		return nil, errors.New(errors.CodeInternal, "request abandoned before it was journaled")
	}
	deadline := time.Now().Add(engineHold)
	if _, _, ok := g.link.await(deadline); !ok {
		if g.isClosed() {
			return nil, errCellClosed()
		}
		return nil, errEngineUnavailable()
	}
	// A standby slot holds every write until the journal is handed to it (gateway_handoff.go),
	// bounded by the same patience as the engine's restart: a deploy costs latency, never an
	// error, and past the bound it is cell_unavailable rather than a write nobody can journal.
	if err := g.awaitWriter(deadline); err != nil {
		return nil, err
	}
	// T20, KNOWN-ISSUES 4: the sticky invariant halt. A halted cell still journals and applies
	// admin commands (key and market management, tenant provisioning) because an operator needs
	// them to work in order to diagnose and fix the tenant behind the violation; only the three
	// trading kinds are refused here, before anything is journaled.
	if halted, seq, reason := g.Halted(); halted && isTradingCommand(cmd.Kind()) {
		return nil, errors.New(errors.CodeCellHalted,
			"this cell halted at journal seq %d after an invariant violation (%s); it refuses "+
				"trading commands until an operator clears the HALTED marker next to the journal "+
				"and restarts (see docs/runbook.md)", seq, reason)
	}
	if cmd.ID == "" {
		cmd.ID = engine.CommandID(newID("cmd"))
	}
	if cmd.IssuedAt == 0 {
		cmd.IssuedAt = g.now().UnixNano()
	}

	g.mu.Lock()
	if g.closed {
		g.mu.Unlock()
		return nil, errCellClosed()
	}
	g.submissions.Add(1)
	g.inflightSubmits.Add(1)
	g.mu.Unlock()
	defer g.submissions.Done()
	defer g.inflightSubmits.Add(-1)

	start := time.Now()
	// Tracing, when the request was sampled at the edge: the whole submit, and under it the
	// append (which includes waiting for the group commit's fsync), both on the pump goroutine
	// (see journalAndEnqueue) rather than here. The engine's own turn is timed in its process.
	kind := cmd.Kind().String()
	span := SpanOf(ctx).Child("cell.submit", otlp.KindInternal).
		Set(otlp.String("resource.name", kind), otlp.String("tenant", string(cmd.Tenant)), otlp.String("kind", kind))

	reply := make(chan Result, 1)
	if err := g.scheduler.Submit(&Request{Command: cmd, Result: reply, Span: span, Plan: routedPlan(ctx)}); err != nil {
		span.Error(err.Error())
		span.End()
		return nil, err
	}
	r := <-reply
	g.metrics.observeAck(cmd.Tenant, cmd.Kind(), time.Since(start), r.Err, r.Events)
	if r.Err != nil {
		span.Set(otlp.String("refusal", string(errors.CodeOf(r.Err))))
	}
	span.End()
	return r.Events, r.Err
}

// jr is the journal this gateway appends to, or nil on a standby that has not been handed one.
func (g *Gateway) jr() *journal.Journal { return g.journal.Load() }

// fsyncStats is the journal's fsync histogram, or an empty one with no journal to ask.
func (g *Gateway) fsyncStats() journal.FsyncStats {
	if j := g.jr(); j != nil {
		return j.FsyncStats()
	}
	return journal.FsyncStats{}
}

func (g *Gateway) isClosed() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.closed
}

// now is the clock a submitted command is stamped with: the wall clock unless a test set one.
func (g *Gateway) now() time.Time {
	if g.clock != nil {
		return g.clock()
	}
	return time.Now()
}

// Applied reports the journal sequence of the last command the engine has acknowledged to this
// gateway, refusals included. It is the gateway's own reading, no round trip: exact as of the
// last ack, and as of the engine's status at connect before any.
func (g *Gateway) Applied() (uint64, error) {
	return g.acked.Load(), nil
}

// Connected reports whether the gateway has a live engine connection right now.
func (g *Gateway) Connected() bool {
	c, _ := g.link.current()
	return c != nil
}

// EngineSocket is the socket path the engine link dials: the active slot's. Empty when the
// engine runs in this process.
func (g *Gateway) EngineSocket() string { return g.link.Socket() }

// setHalted mirrors the engine's sticky halt: Submit reads it to refuse trading commands, and
// Health reads it for /healthz.
func (g *Gateway) setHalted(seq uint64, reason string) {
	g.haltMu.Lock()
	g.haltSeq = seq
	g.haltReason = reason
	g.haltMu.Unlock()
	g.haltedFlag.Store(true)
}

// Halted reports the sticky invariant halt state (T20, KNOWN-ISSUES 4) as the engine last
// reported it: whether the cell is halted, and if so, the journal sequence and reason.
func (g *Gateway) Halted() (halted bool, seq uint64, reason string) {
	if !g.haltedFlag.Load() {
		return false, 0, ""
	}
	g.haltMu.Lock()
	defer g.haltMu.Unlock()
	return true, g.haltSeq, g.haltReason
}

// KeyMaterial is what minting a key hands back, and the only moment the secret exists in the
// clear: the caller shows it once and the journal carries only the hash.
type KeyMaterial struct {
	ID     engine.KeyID
	Secret string
	Role   Role
	Live   bool
}

// MintKey mints one API key through the normal command path: journaled, replayed on restart,
// migrated with the tenant, like every other key. Every caller that creates keys (the bootstrap
// flag, the admin surface, one day the control plane) funnels through here, so there is exactly
// one path from "we need a credential" to "the journal holds its hash".
func (g *Gateway) MintKey(ctx context.Context, tenant engine.TenantID, role Role, live bool) (KeyMaterial, error) {
	k := KeyMaterial{
		ID:     engine.KeyID(newID("key")),
		Secret: NewKeyString(live),
		Role:   role,
		Live:   live,
	}
	_, err := g.Submit(ctx, engine.Command{
		Tenant: tenant,
		Body: engine.CreateAPIKey{
			Key:  k.ID,
			Hash: HashKey(k.Secret),
			Role: keyRoleOfRole(role),
			Live: live,
		},
	})
	if err != nil {
		return KeyMaterial{}, err
	}
	return k, nil
}

// CreateTenant provisions a tenant by minting its first admin key, a test key like every first
// key. A tenant exists exactly when it holds any keys, revoked ones included, so a second create
// answers already_exists instead of quietly minting a second "first" key. tenantMu serialises the
// exists-check against the mint: two concurrent creates for the same id must not both pass the
// check, and the admin path is nowhere near hot enough for one mutex to matter. The check reads
// the authentication view, which is the engine's key set as of the last ack, and the mint's own
// ack is what would change it.
func (g *Gateway) CreateTenant(ctx context.Context, tenant engine.TenantID) (KeyMaterial, error) {
	g.tenantMu.Lock()
	defer g.tenantMu.Unlock()

	if len(g.ListKeys(tenant)) > 0 {
		return KeyMaterial{}, errors.New(errors.CodeAlreadyExists,
			"tenant %s already exists", tenant).WithParam("id")
	}
	return g.MintKey(ctx, tenant, RoleAdmin, false)
}

// RevokeKey retires a key through the journaled command path. The read model marks it revoked as
// the command is acked, so the public listener refuses it from the next request on.
func (g *Gateway) RevokeKey(ctx context.Context, tenant engine.TenantID, id engine.KeyID) error {
	_, err := g.Submit(ctx, engine.Command{
		Tenant: tenant,
		Body:   engine.RevokeAPIKey{Key: id},
	})
	return err
}

// Bootstrap is the startup flag's entry point: create the tenant with its first admin key. It is
// CreateTenant under an older name, kept so the flag's story reads at the call site.
func (g *Gateway) Bootstrap(tenant engine.TenantID) (string, error) {
	k, err := g.CreateTenant(context.Background(), tenant)
	if err != nil {
		return "", err
	}
	return k.Secret, nil
}

// Health answers the two booleans /healthz publishes. Engine responsiveness is a real round-trip:
// the boundary's ping through the live connection, bounded by timeout so a wedged or absent
// engine turns into a false instead of a hung health check. Journal writability is the cell's
// own error state: fail() marks the cell closed the moment an fsync cannot confirm durability,
// and a draining cell reports unhealthy too, which is exactly what a load balancer should see
// during shutdown.
func (g *Gateway) Health(timeout time.Duration) (engineOK, journalOK bool) {
	done := make(chan error, 1)
	go func() {
		c, _ := g.link.current()
		if c == nil {
			done <- errEngineUnavailable()
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), timeout)
		defer cancel()
		_, err := c.Query(ctx, boundary.QueryPing, nil)
		done <- err
	}()
	select {
	case err := <-done:
		engineOK = err == nil
	case <-time.After(timeout):
		engineOK = false
	}
	g.mu.Lock()
	journalOK = !g.closed && g.jr() != nil
	g.mu.Unlock()
	return engineOK, journalOK
}

// KeyRecord is one row of ListKeys: everything the key view holds about a key, minus its
// plaintext, which exists nowhere on a running cell to leak. W9-C5's GET
// /admin/v1/tenants/{tenant}/keys is the one caller: the backfill source for a control plane
// whose key index predates it.
type KeyRecord struct {
	ID      engine.KeyID
	Hash    [32]byte
	Role    Role
	Live    bool
	Revoked bool
}

// ListKeys returns every key this cell's key view holds for tenant, in no particular order,
// revoked ones included: a revoke marks g.keys, it never removes the keyIDs entry (watchKeys),
// so the same read that authenticates requests also has the full history to hand back here.
func (g *Gateway) ListKeys(tenant engine.TenantID) []KeyRecord {
	g.keymu.RLock()
	defer g.keymu.RUnlock()
	var out []KeyRecord
	for h, hash := range g.keyIDs {
		if h.tenant != tenant {
			continue
		}
		k := g.keys[hash]
		out = append(out, KeyRecord{ID: h.id, Hash: hash, Role: k.Role, Live: k.Live, Revoked: k.Revoked})
	}
	return out
}

// Lookup implements KeyView: the per-request authentication read. Revoked keys are returned with
// Revoked set so the auth middleware can refuse them without learning anything else.
func (g *Gateway) Lookup(hash [32]byte) (Key, bool) {
	g.keymu.RLock()
	defer g.keymu.RUnlock()
	k, ok := g.keys[hash]
	return k, ok
}

// tenants is every tenant the authentication view knows, sorted: a tenant exists exactly when
// it holds keys, so this is the engine's tenant list as of the last ack, with no round trip.
func (g *Gateway) tenants() []engine.TenantID {
	g.keymu.RLock()
	seen := map[engine.TenantID]bool{}
	for h := range g.keyIDs {
		seen[h.tenant] = true
	}
	g.keymu.RUnlock()
	out := make([]engine.TenantID, 0, len(seen))
	for t := range seen {
		out = append(out, t)
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out
}

// replaceKeys installs the engine's key set: for one tenant (after a merge) or for every
// tenant (at connect, when tenant is empty).
func (g *Gateway) replaceKeys(tenant engine.TenantID, keys []KeyEntry) {
	g.keymu.Lock()
	defer g.keymu.Unlock()
	if tenant == "" {
		g.keys = make(map[[32]byte]Key, len(keys))
		g.keyIDs = make(map[keyHandle][32]byte, len(keys))
	} else {
		for h, hash := range g.keyIDs {
			if h.tenant == tenant {
				delete(g.keys, hash)
				delete(g.keyIDs, h)
			}
		}
	}
	for _, k := range keys {
		g.keys[k.Hash] = Key{
			TenantID: string(k.Tenant),
			Role:     roleOfKeyRole(k.Role),
			Live:     k.Live,
			Revoked:  k.Revoked,
		}
		g.keyIDs[keyHandle{k.Tenant, k.ID}] = k.Hash
	}
}

// watchKeys feeds the key view from a successfully acked command. Called on the appender
// goroutine before the caller hears the ack, so a minted key authenticates the very next
// request. A tenant migration moves credentials in bulk, which is why the merge (watchMerge)
// and the eviction refresh the view from the engine rather than from fields on the command.
func (g *Gateway) watchKeys(cmd engine.Command) {
	switch body := cmd.Body.(type) {
	case engine.CreateAPIKey:
		g.keymu.Lock()
		g.keys[body.Hash] = Key{
			TenantID: string(cmd.Tenant),
			Role:     roleOfKeyRole(body.Role),
			Live:     body.Live,
		}
		g.keyIDs[keyHandle{cmd.Tenant, body.Key}] = body.Hash
		g.keymu.Unlock()
	case engine.RevokeAPIKey:
		g.keymu.Lock()
		if hash, ok := g.keyIDs[keyHandle{cmd.Tenant, body.Key}]; ok {
			k := g.keys[hash]
			k.Revoked = true
			g.keys[hash] = k
		}
		g.keymu.Unlock()
	case engine.EvictTenant:
		// The tenant left this cell; a credential that authenticates against a tenant the
		// engine no longer holds would 500 on every request instead of failing auth.
		g.keymu.Lock()
		for h, hash := range g.keyIDs {
			if h.tenant == body.Tenant {
				delete(g.keys, hash)
				delete(g.keyIDs, h)
			}
		}
		g.keymu.Unlock()
	}
}

// watchMerge refreshes the key view for a tenant that just merged in: the credentials arrived
// inside the snapshot bytes, so the engine is asked for them. The merged tenant's id is on the
// emitted event; the command only carries bytes. The read follows the ack on the same stream,
// so it sees the merge.
func (g *Gateway) watchMerge(events []engine.Event) {
	for _, ev := range events {
		body, ok := ev.Body.(engine.TenantMerged)
		if !ok {
			continue
		}
		view, err := g.KeyView(KeyViewReq{Tenant: body.Tenant})
		if err != nil {
			g.log("the key view for merged tenant %s could not be read: %v (its keys authenticate after the next reconnect)", body.Tenant, err)
			continue
		}
		g.replaceKeys(body.Tenant, view.Keys)
	}
}

// StartTicker drives the engine's clock. Every interval it asks which tenants have a deadline
// due (a closes_at reached, an expires_at arrived) and journals a Tick for each, so time enters
// the engine as an ordered, replayable input and an idle cell journals nothing. onErr may be
// nil.
func (g *Gateway) StartTicker(interval time.Duration, onErr func(error)) {
	go func() {
		t := time.NewTicker(interval)
		defer t.Stop()
		for {
			select {
			case <-g.senderStopped:
				return
			case <-t.C:
				if g.isClosed() {
					return
				}
				due, err := g.DueTenants(DueTenantsReq{Now: time.Now().UnixNano()})
				if err != nil {
					continue // no engine right now; the next tick asks again
				}
				for _, tn := range due.Tenants {
					if _, err := g.Submit(context.Background(), engine.Command{
						Tenant: tn, Body: engine.Tick{},
					}); err != nil && onErr != nil {
						onErr(err)
					}
				}
			}
		}
	}()
}

// CloseReport is what Close cost, phase by phase, in milliseconds, in the order Close waits
// for them. It exists because of CLO-186: a retiring gateway slot released the journal after
// 16.9 s on sandbox-1 and the only record of where the time went was two log lines with one
// number between them. The drain logs every field on its way out, so a slow release names the
// wait that made it slow. InflightSubmits is how many Submit calls stood between admission and
// their engine's answer when Close began, which is what the submissions phase waited for.
type CloseReport struct {
	InflightSubmits int64   `json:"inflight_submits"`
	SubmissionsMs   float64 `json:"submissions_ms"`
	PumpMs          float64 `json:"pump_ms"`
	AppendersMs     float64 `json:"appenders_ms"`
	SenderMs        float64 `json:"sender_ms"`
	LinkMs          float64 `json:"link_ms"`
	LocalMs         float64 `json:"local_ms"`
	JournalMs       float64 `json:"journal_ms"`
	TotalMs         float64 `json:"total_ms"`
}

// CloseReport is what the last Close cost, zero before Close has run.
func (g *Gateway) CloseReport() CloseReport {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.closeReport
}

// InflightSubmits is how many Submit calls are between admission and their engine's answer
// right now: what a drain is about to wait for.
func (g *Gateway) InflightSubmits() int64 { return g.inflightSubmits.Load() }

// HeldWrites is how many writes a standby slot is holding right now for the journal it has
// not been handed yet. Zero on an active slot.
func (g *Gateway) HeldWrites() int64 { return g.heldWrites.Load() }

// closeWatchdogEvery is how often a Close that is still waiting says so. A healthy close is
// over in tens of milliseconds and never reaches the first tick.
const closeWatchdogEvery = 500 * time.Millisecond

// closeWatchdog is Close's narrator (CLO-186): while Close waits, every closeWatchdogEvery it
// logs which wait it is in and how much is still outstanding, so a release that takes seconds
// says what it is waiting on while it waits, instead of one number afterwards. The counts are
// the submits between admission and their answer, the commands on the wire the engine has not
// acked, the ones a dead connection left for a reconnect, the ones queued for the sender, and
// the ones queued in the ingress scheduler.
func (g *Gateway) closeWatchdog(start time.Time, phase *atomic.Value, done <-chan struct{}) {
	t := time.NewTicker(closeWatchdogEvery)
	defer t.Stop()
	for {
		select {
		case <-done:
			return
		case <-t.C:
			g.inflightMu.Lock()
			onWire, resend := len(g.inflight), len(g.resend)
			g.inflightMu.Unlock()
			g.log("close: still waiting in phase %s after %.0f ms: %d submits in flight, %d commands on the wire unacked, %d waiting for a reconnect, %d queued for the sender, %d queued in the ingress",
				phase.Load().(string), ms(time.Since(start)), g.inflightSubmits.Load(), onWire, resend, len(g.pending), g.ingressQueueDepthTotal())
		}
	}
}

// Close refuses new work, waits for in-flight submissions to be applied and acknowledged,
// stops the sender and the link, closes the engine it started itself (which writes the
// shutdown snapshot) and closes the journal. Safe to call twice. What each wait cost is kept
// in CloseReport.
func (g *Gateway) Close() error {
	g.mu.Lock()
	g.closed = true
	g.mu.Unlock()
	g.shut.Do(func() {
		start := time.Now()
		rep := CloseReport{InflightSubmits: g.inflightSubmits.Load()}
		var phaseName atomic.Value
		phaseName.Store("scheduler")
		watchdogDone := make(chan struct{})
		defer close(watchdogDone)
		go g.closeWatchdog(start, &phaseName, watchdogDone)
		phase := func(name string, dst *float64, wait func()) {
			phaseName.Store(name)
			at := time.Now()
			wait()
			*dst = ms(time.Since(at))
		}
		// Stop accepting new work into the ingress queues; whatever is already queued still
		// drains, so pump keeps journaling until Next reports the scheduler empty and closed.
		g.scheduler.Close()
		// A standby that never got the journal has held writes waiting in Submit and no pump
		// or sender to stop: release the waiters with cell_unavailable and skip what never
		// ran (gateway_handoff.go).
		g.mu.Lock()
		running := g.running
		g.mu.Unlock()
		if !running {
			g.StandDown()
		}
		phase("submissions", &rep.SubmissionsMs, g.submissions.Wait)
		if running {
			// pump stops pulling once the scheduler is closed and drained; wait for that
			// before waiting for the appenders it released, since pump can still be releasing
			// new ones right up to that point.
			phase("pump", &rep.PumpMs, func() { <-g.pumpStopped })
			// Every appender it released must finish its own journalAndEnqueue, which includes
			// hearing the engine's ack, before pending is safe to close.
			phase("appenders", &rep.AppendersMs, g.appenders.Wait)
			close(g.pending)
			phase("sender", &rep.SenderMs, func() { <-g.senderStopped })
		}
		phase("link", &rep.LinkMs, g.link.close)
		phase("local", &rep.LocalMs, func() {
			if g.localSrv != nil {
				g.localSrv.Shutdown(5 * time.Second)
			}
			if g.local != nil {
				g.local.Close()
			}
		})
		phase("journal", &rep.JournalMs, func() {
			if j := g.jr(); j != nil {
				g.closeErr = j.Close()
			}
		})
		if g.writerLock != nil {
			g.writerLock.Close()
		}
		rep.TotalMs = ms(time.Since(start))
		g.mu.Lock()
		g.closeReport = rep
		g.mu.Unlock()
	})
	return g.closeErr
}

// fail stops admitting work without tearing anything down: the journal is sick, and the honest
// state for a cell that cannot promise durability is "refusing requests until an operator looks".
func (g *Gateway) fail() {
	g.mu.Lock()
	g.closed = true
	g.mu.Unlock()
}

// registerIngressGauges puts the scheduler's per tenant queue depth on /metrics, the way
// registerEngineGauges (metrics.go) puts clobber_price_levels there: one sample per tenant the
// authentication view knows, asking the scheduler how deep each one's queue is. A tenant with
// nothing queued (the overwhelming common case) samples zero rather than being omitted, which is
// what makes a dashboard panel that only ever shows the busy tenants wrong: the point of the
// gauge is to catch a queue filling before a client sees a rate_limited.
func (g *Gateway) registerIngressGauges() {
	g.metrics.AddGauge("clobber_ingress_queue_depth",
		"Commands waiting in a tenant's ingress queue (gateway.Scheduler) to be journaled.",
		func() []Sample {
			var out []Sample
			for _, t := range g.tenants() {
				out = append(out, Sample{Tenant: string(t), Value: float64(g.scheduler.Depth(t))})
			}
			return out
		})
}

// ingressQueueDepthTotal sums the scheduler's per tenant queue depth (registerIngressGauges'
// clobber_ingress_queue_depth, merged rather than labelled) into the one number the capacity
// reading needs: a cell-wide count with no tenant on it, same cardinality rule every other
// clobber_capacity_* series holds to.
func (g *Gateway) ingressQueueDepthTotal() int {
	var total int
	for _, t := range g.tenants() {
		total += g.scheduler.Depth(t)
	}
	return total
}

// SetShippedSeq wires the S3 shipper's last shipped sequence into the capacity reading
// (journal_seq's companion: how far replication trails the journal). Optional: cmd/clobberd
// calls it once, only when shipping is configured, the same branch that already registers
// clobber_shipped_seq; a cell built without it (every difftest cell, an -all-in-one without a
// bucket) reports shipped_seq as null rather than a lie.
func (g *Gateway) SetShippedSeq(fn func() (uint64, bool)) {
	g.shippedSeq = fn
}

// Capacity is the M5.5 trigger's four readings (ROADMAP Phase 4 "Correct the M5.5 trigger before
// building it"; DECISIONS.md "Capacity is four readings, none of them engine time"), plus the two
// sequence positions that give them context. Engine time has two orders of magnitude of headroom
// over the journal on catalog hardware (PERFORMANCE.md section 4) and would sit green while a
// cell filled up against its disk, so it is not one of the four: it stays attribution, read from
// clobber_engine_seconds_total per tenant, never the trigger.
type Capacity struct {
	IngressQueueDepthTotal int
	FsyncBatchSaturation   float64
	// MemoryHeadroomBytes is nil on a platform procstats cannot read /proc on (a laptop running
	// tests): absent reads as "not measured here", the same rule procstats.go already keeps for
	// every host gauge, and a capacity reading that fell back to zero would read as "no room
	// left" instead.
	MemoryHeadroomBytes *uint64
	P99AckMs            float64
	JournalSeq          uint64
	// ShippedSeq is nil when no shipper is wired (SetShippedSeq never called): an ordinary,
	// unconfigured deployment, not a fault.
	ShippedSeq *uint64
}

// Capacity reads the M5.5 trigger's inputs at this moment. Called from both /healthz (health.go)
// and the clobber_capacity_* scrape (registerCapacityGauges below), so the two surfaces can never
// disagree: one method, two renderings.
func (g *Gateway) Capacity() Capacity {
	applied, _ := g.Applied()
	out := Capacity{
		IngressQueueDepthTotal: g.ingressQueueDepthTotal(),
		FsyncBatchSaturation:   g.fsyncBatchSaturation(),
		P99AckMs:               g.metrics.ackP99Ms(),
		JournalSeq:             applied,
	}
	if v, ok := hostMemoryHeadroomBytes(); ok {
		out.MemoryHeadroomBytes = &v
	}
	if g.shippedSeq != nil {
		if v, ok := g.shippedSeq(); ok {
			out.ShippedSeq = &v
		}
	}
	return out
}

// registerCapacityGauges puts the Capacity reading on /metrics as clobber_capacity_*, cell-wide,
// no tenant or market label, the same shape the rest of this file's gauges keep. A gauge that has
// nothing to report (memory_headroom on a non-Linux box, shipped_seq with no shipper wired)
// samples nothing rather than zero, matching procstats.go's own rule.
func (g *Gateway) registerCapacityGauges() {
	g.metrics.AddGauge("clobber_capacity_ingress_queue_depth_total",
		"Sum, over every tenant, of commands waiting in the ingress scheduler to be journaled. Part of the M5.5 trigger (ROADMAP Phase 4).",
		func() []Sample {
			return []Sample{{Value: float64(g.ingressQueueDepthTotal())}}
		})
	g.metrics.AddGauge("clobber_capacity_fsync_batch_saturation",
		"Commands per fsync over the last minute, divided by fsyncBatchSaturationCeiling, a rough normaliser measured in PERFORMANCE.md section 4. Values above 1 are fine: EBS batches harder than the ceiling under real load. Part of the M5.5 trigger.",
		func() []Sample {
			return []Sample{{Value: g.fsyncBatchSaturation()}}
		})
	g.metrics.AddGauge("clobber_capacity_memory_headroom_bytes",
		"Host memory available minus this process's own resident floor. Absent (not zero) on a platform procstats cannot read /proc on. Part of the M5.5 trigger.",
		func() []Sample {
			v, ok := hostMemoryHeadroomBytes()
			if !ok {
				return nil
			}
			return []Sample{{Value: float64(v)}}
		})
	g.metrics.AddGauge("clobber_capacity_p99_ack_ms",
		"p99 of clobber_ack_seconds in milliseconds, over every tenant (the per tenant split the M5.5 trigger wants, p99_ack_ms_quiet, waits on a per tenant ack histogram). Part of the M5.5 trigger.",
		func() []Sample {
			return []Sample{{Value: g.metrics.ackP99Ms()}}
		})
}

// roleOfKeyRole maps the engine's key role to the gateway's. The two ladders are the same shape
// on purpose; the mapping is explicit so a reordering on either side fails a test instead of
// silently promoting keys.
func roleOfKeyRole(r engine.KeyRole) Role {
	switch r {
	case engine.KeyRoleAdmin:
		return RoleAdmin
	case engine.KeyRoleTrading:
		return RoleTrading
	default:
		return RoleReadOnly
	}
}

// keyRoleOfRole is the inverse mapping, for the admin path that mints keys. Explicit like its
// twin, so a reordering on either side fails a test instead of silently promoting keys.
func keyRoleOfRole(r Role) engine.KeyRole {
	switch r {
	case RoleAdmin:
		return engine.KeyRoleAdmin
	case RoleTrading:
		return engine.KeyRoleTrading
	default:
		return engine.KeyRoleReadOnly
	}
}

// newID mints a public object id: prefix, underscore, 12 characters of entropy, the shape the
// contract's examples show (mkt_8Kd2nQr5vXw9). Randomness is fine here: ids are minted at the
// edge before journaling, so replay reads them from the log like everything else.
func newID(prefix string) string {
	const alphabet = "0123456789abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ"
	var raw [12]byte
	if _, err := rand.Read(raw[:]); err != nil {
		panic("gateway: entropy unavailable: " + err.Error())
	}
	for i, b := range raw {
		raw[i] = alphabet[int(b)%len(alphabet)]
	}
	return prefix + "_" + string(raw[:])
}
