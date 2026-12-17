package gateway

import (
	"context"
	"encoding/json"
	stderrors "errors"
	"fmt"
	"hash/fnv"
	"io"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"github.com/clobberhq/clobber/engine"
	"github.com/clobberhq/clobber/errors"
	"github.com/clobberhq/clobber/internal/clog"
	"github.com/clobberhq/clobber/internal/otlp"
	"github.com/clobberhq/clobber/journal"
)

// A Cell is the engine side of a cell: the state, the one goroutine that touches it, the reads
// that run on that goroutine between commands, the snapshots, and the sticky halt. It owns no
// journal writer. Commands reach it already journaled, each carrying the seq the gateway's
// journal assigned, over internal/boundary (a socket to another process, or a socket pair
// inside this one); it applies them in exactly that order and answers each with its events.
// Recovery is its own: the newest snapshot, then the journal's tail read without touching it,
// then the socket, and the transition between the last two is a comparison of integers.
//
// It used to be the whole cell, journal and ingress included (DECISIONS, "El journal ya es el
// borde", 2026-09-02, and the CLO-133 entries of 2026-09-03). The writer half is Gateway, in
// gateway.go, and the two are composed either in one process (Open) or in two (cmd/clobberd,
// -mode engine and -mode gateway).
//
// The invariant this file exists to protect: the engine applies commands in exactly journal
// order, and never a command the journal does not durably hold. The first is the seq check in
// loop (a command out of order is refused, not applied); the second is the gateway's, which
// sends a command only after its fsync returned.
type Cell struct {
	// dir is the journal directory, which is the cell's whole data directory: snapshots live
	// in a subdirectory of it (journal.SnapshotDir) and sealed segments in another. The engine
	// writes the snapshots; the gateway writes the segments; same directory, different files.
	dir string

	// applied is the journal sequence of the last command the engine has applied, refusals
	// included: a refusal is part of the journal prefix a snapshot reflects. Written by the
	// engine goroutine, read only from read closures, which run on that same goroutine.
	applied uint64

	// recent is the ring of the last recentDepth answers, keyed by seq: what a command that
	// arrives a second time (a gateway resending what was on the wire when the connection
	// died, or what the previous engine process read and never acked) is answered with. Filled
	// by the startup replay and by every live apply, on the engine goroutine only.
	recent     map[uint64]Result
	recentRing []uint64
	recentNext int

	// snapMu guards the snapshot cadence bookkeeping, which the snapshotter goroutine, Close
	// and any manual Snapshot caller all touch.
	snapMu      sync.Mutex
	lastSnapSeq uint64
	lastSnapAt  time.Time
	// snapStop is the running snapshotter's own stop channel (CLO-163): non-nil while the
	// cadence is on, closed by stopSnapshotter (Demote's first act) and replaced by the next
	// StartSnapshotter, which a re-promotion runs again through onPromote. nil means the
	// cadence is off, which is what a fresh cell and a demoted one both read.
	snapStop chan struct{}

	// keepLocalSnapshots is the disk retention for a cell with no shipper: see
	// SetLocalSnapshotRetention. Zero means the shipper owns it, which is the production case.
	// Set once at composition, before the snapshotter starts, and never mutated after.
	keepLocalSnapshots int

	// work carries journaled commands and read closures to the engine goroutine. Commands
	// arrive from the boundary's per connection loop, one at a time in stream order; read
	// closures enter wherever they land, which is fine because reads consume no sequence and
	// write nothing.
	work    chan cellWork
	stopped chan struct{}

	// mu guards closed. inflight counts submissions and reads that may still touch work, so Close
	// can wait for them before closing the channel.
	mu       sync.Mutex
	closed   bool
	inflight sync.WaitGroup
	shut     sync.Once

	// metrics is this process's registry: the engine's own series (engine time per tenant and
	// kind, the invariant proofs) and whatever the composition adds to it.
	metrics *Metrics

	// engineSample counts commands on the engine goroutine for the 1-in-32 time sampling.
	engineSample int

	// haltedFlag, haltMu, haltSeq and haltReason are the sticky invariant halt (T20,
	// KNOWN-ISSUES 4): set either by NewCell finding a HALTED marker already on disk, or by this
	// process's own haltAndExit the moment its ledger proof fails. The gateway reads them
	// through the EngineStatus read at connect (and, in one process, through onHalt), because
	// the refusal of trading commands happens there, before anything is journaled.
	haltedFlag atomic.Bool
	haltMu     sync.Mutex
	haltSeq    uint64
	haltReason string
	// onHalt, when set, hears this process's own halt the moment it is recorded: Open wires it
	// to the in-process gateway, which would otherwise learn at its next connect, and there is
	// no next connect when the halt does not exit the process (tests).
	onHalt func(seq uint64, reason string)

	// The warm slot state (CLO-142, follower.go; CLO-163 adds Demote). follower is non-nil
	// while this slot follows the journal; followed says it ever did; promoted says a gateway
	// has this slot active RIGHT NOW (Demote clears it); everPromoted says one made it active
	// at some point, ever, and never clears, because it is what Close's shutdown-snapshot
	// decision reads: a slot that was active at least once always leaves a useful final
	// snapshot, demoted or not (only a slot that was NEVER promoted skips it). followErr is
	// what ended the follower early, if anything did; onPromote runs at every promotion,
	// including a re-promotion after Demote, which is what makes the snapshot cadence start
	// again on the box. followOnErr is the callback Follow was last given, kept so Demote can
	// hand it to the re-Follow without the caller repeating it. warm mirrors "follower != nil"
	// for Submit's backstop, which runs on every command and must not take a mutex for it.
	followMu     sync.Mutex
	follower     *follower
	followed     bool
	promoted     bool
	everPromoted bool
	followErr    error
	followOnErr  func(error)
	onPromote    func()
	warm         atomic.Bool
}

type cellWork struct {
	cmd   engine.Command
	reply chan<- Result
	read  func(*engine.State)
	done  chan<- struct{}
	// span is the submit span when the request was sampled, so the engine's turn can be timed
	// under it; nil otherwise, and every span method is a no-op on nil.
	span *otlp.Span
}

// Result (fairness.go) carries the engine's answer back to the submitter. Events ALIASES the
// slice the fanout delivered to every subscriber: one backing array, many readers. That is
// correct because events are read-only after Apply, and it is load-bearing: nothing, anywhere,
// may mutate an event after the engine emits it. TestEventBatchesAliasTheReply proves the
// aliasing on purpose so this comment cannot rot silently.

// workDepth is how many journaled-but-not-applied commands may queue for the engine. On the
// gateway side it is the sender's pending queue: when it is full the enqueue blocks under the
// append lock, which throttles every submitter: backpressure from the engine, applied at the
// only point where order is already fixed. On the engine side the work channel is the same
// depth, though the boundary's sequential loop keeps at most one command in it per connection.
const workDepth = 1024

// recentDepth is how many answers the engine keeps for a resend. It has to cover everything a
// gateway can have on the wire and unacked (workDepth) plus what the previous engine process
// may have applied from the journal tail without anyone hearing; four times the queue is that
// with margin, and it is a few megabytes of aliased event slices at most.
const recentDepth = 4 * workDepth

// haltMarkerName is the sticky invariant halt marker (T20, KNOWN-ISSUES 4): a plain file written
// next to the journal (in the cell's own directory, alongside the segments and the snapshot
// subdirectory) the moment this process's own ledger proof fails. Its presence, checked once by
// NewCell at startup, is what makes the halt survive systemd's Restart=always: the marker outlives
// the process that wrote it, and only an operator removes it. Nothing watches for its removal
// while the process runs; clearing a halt is the same operator motion as clearing any other
// restart, delete the marker, then restart the engine.
const haltMarkerName = "HALTED"

// haltMarker is the marker file's contents: the journal sequence the failing proof reflected and
// why, the same two facts LogAndHalt's log line carries, so an operator reading the file over SSH
// needs nothing else.
type haltMarker struct {
	Seq      uint64    `json:"seq"`
	Reason   string    `json:"reason"`
	HaltedAt time.Time `json:"halted_at"`
}

// writeHaltMarker records a sticky halt on disk. It runs on the way to a deliberate process exit
// (see Cell.haltAndExit), so it is best effort in the strict sense: a write failure is reported to
// the same writer the log line goes to and never retried, because the process is stopping either
// way and an operator still sees the non-zero exit status and the log line even without the file.
func writeHaltMarker(dir string, seq uint64, reason string) error {
	m := haltMarker{Seq: seq, Reason: reason, HaltedAt: time.Now().UTC()}
	body, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, haltMarkerName), body, 0o644)
}

// readHaltMarker reports whether a sticky halt marker sits next to the journal at dir. A marker
// that exists but fails to parse still halts the cell: seq and reason come back empty, but a cell
// that halts on a marker it cannot fully read is the safe reading, not one that ignores it.
func readHaltMarker(dir string) (present bool, m haltMarker) {
	data, err := os.ReadFile(filepath.Join(dir, haltMarkerName))
	if err != nil {
		return false, haltMarker{}
	}
	_ = json.Unmarshal(data, &m)
	return true, m
}

// setHalted records the sticky halt in memory: the status read carries it to the gateway, which
// refuses trading commands on it, and the engine's own healthz reports it. It never clears
// itself; the only way out is an operator deleting the marker and the process restarting into a
// NewCell that finds none.
func (c *Cell) setHalted(seq uint64, reason string) {
	c.haltMu.Lock()
	c.haltSeq = seq
	c.haltReason = reason
	onHalt := c.onHalt
	c.haltMu.Unlock()
	c.haltedFlag.Store(true)
	if onHalt != nil {
		onHalt(seq, reason)
	}
}

// Halted reports the sticky invariant halt state (T20, KNOWN-ISSUES 4): whether the cell is
// halted, and if so, the journal sequence and reason a HALTED marker recorded, this run's own or
// one found on disk at startup.
func (c *Cell) Halted() (halted bool, seq uint64, reason string) {
	if !c.haltedFlag.Load() {
		return false, 0, ""
	}
	c.haltMu.Lock()
	defer c.haltMu.Unlock()
	return true, c.haltSeq, c.haltReason
}

// isTradingCommand reports whether a command kind is one the gateway refuses while the cell is
// halted: exactly the three kinds gateway/endpoints.go gates behind RoleTrading (place_order,
// cancel_order, cancel_all). Everything else, admin commands, key management, tenant management
// and reads, keeps working on a halted cell: that is what lets an operator diagnose and fix the
// tenant behind the violation, and it is what keeps healthz's own read path alive to report the
// halt at all.
func isTradingCommand(k engine.CommandKind) bool {
	switch k {
	case engine.CmdPlaceOrder, engine.CmdCancelOrder, engine.CmdCancelAll:
		return true
	default:
		return false
	}
}

// NewCell brings the engine's state back and starts the engine goroutine, with a registry of
// its own. Recovery is: load the newest snapshot if one exists, then replay the journal's tail
// on top, read-only, because the journal is the gateway's to recover; with no snapshot the whole
// journal replays, which is the original path and still the crash path. Replayed rejections are
// rejections: they changed nothing then and change nothing now.
func NewCell(dir string) (*Cell, error) {
	return NewCellWithMetrics(dir, newMetrics())
}

// NewCellWithMetrics is NewCell on a registry the caller owns: the in-process composition
// (Open) shares one registry between the two halves so /metrics stays one exposition.
func NewCellWithMetrics(dir string, m *Metrics) (*Cell, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, fmt.Errorf("gateway: creating %s: %w", dir, err)
	}
	c := &Cell{
		dir:        dir,
		recent:     make(map[uint64]Result, recentDepth),
		recentRing: make([]uint64, recentDepth),
		work:       make(chan cellWork, workDepth),
		stopped:    make(chan struct{}),
		metrics:    m,
	}
	c.RegisterInvariantGauges()

	// T20, KNOWN-ISSUES 4: a HALTED marker from a previous run means that run's own ledger proof
	// failed. The journal still replays (an operator needs a working read path to diagnose the
	// tenant behind the violation, and healthz needs one to report the halt), but the gateway
	// refuses trading commands from here until the marker is gone and the engine restarts clean.
	if present, m := readHaltMarker(dir); present {
		c.setHalted(m.Seq, m.Reason)
	}

	st, from, applied, err := recoverState(dir, func(cmd engine.Command, events []engine.Event, err error) {
		c.remember(cmd.Seq, Result{Events: events, Err: err})
	})
	if err != nil {
		return nil, err
	}
	c.applied = applied
	c.lastSnapSeq = from
	c.lastSnapAt = time.Now()

	go c.loop(st)
	return c, nil
}

// recoverState is the recovery decision: which snapshot to stand on, and where replay begins.
// It reads the journal without opening it for writing (journal.OpenReadOnly): a torn tail is the
// writer's to truncate, and the engine may well be restarting under a live gateway. seen hears
// every replayed command with its answer, so the ring of recent answers covers the tail.
//
// The behaviour upgrade is shared with the gateway. A journal written by another engine
// behaviour version refuses to replay (see engine.BehaviourVersion); when the newest snapshot
// covers everything that journal holds, the engine stands on the snapshot and replays nothing,
// and the gateway seals the old segments when it opens the journal for writing (openJournal in
// gateway.go). When the snapshot does not cover the log, recovery refuses with the remedy in
// the message, because the alternative is silently rebuilding a state nobody was told about.
func recoverState(dir string, seen func(engine.Command, []engine.Event, error)) (st *engine.State, snapSeq, applied uint64, err error) {
	snapPath, _, haveSnap, err := journal.LatestSnapshot(dir)
	if err != nil {
		return nil, 0, 0, err
	}

	st = engine.NewState()
	if haveSnap {
		f, err := os.Open(snapPath)
		if err != nil {
			return nil, 0, 0, err
		}
		st, snapSeq, err = engine.RestoreState(f)
		f.Close()
		if err != nil {
			return nil, 0, 0, fmt.Errorf("gateway: restoring %s: %w", snapPath, err)
		}
	}

	// A directory with a snapshot and no segments is a complete restore point, not a fresh
	// cell: a bucket restore whose epoch's snapshot covered every shipped segment produces
	// exactly this shape, and so does a sealed behaviour boundary. A fresh directory, no
	// snapshot and no segments, still walks the (empty) replay below, so the boot log carries
	// the replay bracket on every start.
	if haveSnap {
		segs, err := journal.Segments(dir)
		if err != nil {
			return nil, 0, 0, err
		}
		if len(segs) == 0 {
			return st, snapSeq, snapSeq, nil
		}
	}

	j, err := journal.OpenReadOnly(dir)
	if stderrors.Is(err, journal.ErrBehaviourMismatch) && haveSnap {
		lastSeq, lerr := journal.LastSeqAnyBehaviour(dir)
		if lerr != nil {
			return nil, 0, 0, lerr
		}
		if snapSeq < lastSeq {
			return nil, 0, 0, fmt.Errorf(
				"gateway: %s holds commands past the newest snapshot (journal at %d, snapshot "+
					"at %d) and they were written by another engine behaviour version; run the "+
					"previous binary once so its shutdown snapshot covers them, then upgrade: %w",
				dir, lastSeq, snapSeq, err)
		}
		// The snapshot covers the whole log: nothing to replay, and the gateway seals the
		// segments when it opens for writing.
		return st, snapSeq, snapSeq, nil
	}
	if err != nil {
		return nil, 0, 0, err
	}
	defer j.Close()

	// LastSeq's tail scan is deferred to this call (CLO-172): it walks the tail segment once,
	// here, the first time either this or LastSeqErr is asked for. A torn tail (a live gateway
	// mid-append) is not corruption and reports no error; a decode failure past the checksum is,
	// and recovery must not build state on a journal that gave one, so it is checked before the
	// number below is trusted.
	if err := j.LastSeqErr(); err != nil {
		return nil, 0, 0, fmt.Errorf("gateway: recovering %s: %w", dir, err)
	}
	if last := j.LastSeq(); last < snapSeq {
		return nil, 0, 0, fmt.Errorf(
			"gateway: the journal at %s ends at %d but the snapshot was taken at %d, so "+
				"segments are missing and this state cannot be trusted", dir, last, snapSeq)
	}
	applied = snapSeq
	if err := j.Replay(snapSeq, func(cmd engine.Command) error {
		events, aerr := st.Apply(cmd)
		seen(cmd, events, aerr)
		applied = cmd.Seq
		return nil
	}); err != nil {
		return nil, 0, 0, err
	}
	return st, snapSeq, applied, nil
}

// sealedSubdir names where an upgrade parks the previous behaviour version's segments. The old
// version is in the name so successive upgrades never collide, and the segments keep their own
// names, which are globally unique by first sequence.
func sealedSubdir(dir string) string {
	j := journalDirProbe(dir)
	if len(j) > 0 {
		if bv, err := journal.SegmentBehaviourVersion(j[0]); err == nil {
			return fmt.Sprintf("sealed-bv%d", bv)
		}
	}
	return "sealed"
}

// journalDirProbe lists the segment files under dir, oldest first, without opening a journal.
func journalDirProbe(dir string) []string {
	segs, err := journal.Segments(dir)
	if err != nil {
		return nil
	}
	return segs
}

// RecentResults answers the pre-handover differential check (CLO-164): for every seq in
// [req.From, req.To] this slot's ring still holds, its refusal code (empty when the command
// applied clean) and a hash of its events. It runs through the same read closure every typed
// read uses, serialized with the engine's own applies, and touches nothing but the ring.
//
// A wide [From, To] is capped to the ring's own depth rather than walked in full: the ring holds
// at most recentDepth answers, so nothing wider than that can ever be present, and the cap is
// what keeps this read's allocation bounded regardless of what a caller asks for. Missing seqs
// (evicted, or never applied by this slot) are skipped, not errors: the two slots do not evict
// in lockstep, and a ring miss on either side is expected.
func (c *Cell) RecentResults(req RecentResultsReq) (RecentResultsResp, error) {
	var resp RecentResultsResp
	err := c.Read(func(*engine.State) {
		from, to := req.From, req.To
		if to < from {
			return
		}
		if to-from+1 > uint64(recentDepth) {
			from = to - uint64(recentDepth) + 1
		}
		var buf []byte
		for seq := from; seq <= to; seq++ {
			r, ok := c.recent[seq]
			if !ok {
				continue
			}
			h := fnv.New64a()
			for _, ev := range r.Events {
				b, eerr := engine.EncodeEvent(buf[:0], ev)
				if eerr != nil {
					// An event this slot itself produced but cannot re-encode is this binary's
					// bug, not the peer's: it never reaches the wire either way, so leave it out
					// of the hash rather than fail the whole read.
					continue
				}
				buf = b
				h.Write(b)
			}
			resp.Entries = append(resp.Entries, RecentResult{
				Seq:        seq,
				Refusal:    string(errors.CodeOf(r.Err)),
				EventsHash: h.Sum64(),
			})
		}
	})
	return resp, err
}

// remember puts one command's answer in the ring, evicting the oldest. Engine goroutine only
// (and the startup replay, before it starts).
func (c *Cell) remember(seq uint64, r Result) {
	if old := c.recentRing[c.recentNext]; old != 0 {
		delete(c.recent, old)
	}
	c.recentRing[c.recentNext] = seq
	c.recentNext = (c.recentNext + 1) % len(c.recentRing)
	c.recent[seq] = r
}

// loop is the engine goroutine: the only goroutine that ever touches the state. Commands arrive
// carrying the seq the journal assigned and apply in exactly that order; read closures run
// between commands, serialized with them, seeing consistent state without consuming a sequence.
//
// The seq decides everything. The next one applies. One already applied is answered again from
// the ring, or with an honest error when the ring no longer holds it: the command IS applied and
// durable, only its events are gone. One past the next is a gap, which the protocol cannot
// produce (the gateway sends every durable seq in order) and which is therefore refused rather
// than applied, because applying it would build a state the journal never described.
func (c *Cell) loop(st *engine.State) {
	defer close(c.stopped)
	for w := range c.work {
		if w.read != nil {
			w.read(st)
			close(w.done)
			continue
		}
		applied := c.applied
		switch {
		case w.cmd.Seq <= applied:
			if r, ok := c.recent[w.cmd.Seq]; ok {
				w.reply <- r
			} else {
				w.reply <- Result{Err: errors.New(errors.CodeInternal,
					"the engine had already applied seq %d (it is at %d) and no longer holds its events; "+
						"the command is durable and applied, read it back", w.cmd.Seq, applied)}
			}
			continue
		case w.cmd.Seq > applied+1:
			w.reply <- Result{Err: errors.New(errors.CodeInternal,
				"the engine is at seq %d and was handed seq %d: a gap in the stream, refused", applied, w.cmd.Seq)}
			continue
		}
		var sampled time.Time
		c.engineSample++
		if c.engineSample%engineTimeSampleEvery == 0 {
			sampled = time.Now()
		}
		// The engine's turn as a span, only for a traced command: two clock reads around
		// Apply, on this goroutine, and the engine itself reads no clock and sees no span.
		apply := w.span.Child("engine.apply", otlp.KindInternal)
		apply.Set(otlp.String("resource.name", w.cmd.Kind().String()))
		events, err := st.Apply(w.cmd)
		if apply != nil {
			apply.Set(otlp.Int("events", int64(len(events))))
			if err != nil {
				apply.Error(err.Error())
			}
			apply.End()
		}
		if !sampled.IsZero() {
			// One sample stands for the whole stride: a placement signal, never an invoice.
			c.metrics.observeEngineTime(w.cmd.Tenant, w.cmd.Kind(), commandMarket(w.cmd.Body), time.Since(sampled)*engineTimeSampleEvery)
		}
		r := Result{Events: events, Err: err}
		c.remember(w.cmd.Seq, r)
		c.applied = w.cmd.Seq
		w.reply <- r
	}
}

// Submit applies one journaled command and returns its events, or its refusal. It is the engine
// side of boundary.Engine: the command carries the seq the gateway's journal assigned, and the
// engine assigns nothing. A command without a seq was never journaled and is refused before it
// reaches the engine goroutine. The context is not consulted past admission: once the command
// is in the work queue it applies, because refusing to apply a durable command is the one
// thing the engine may never do.
func (c *Cell) Submit(ctx context.Context, cmd engine.Command) ([]engine.Event, error) {
	if cmd.Seq == 0 {
		return nil, errors.New(errors.CodeInternal, "a command reaches the engine with its journal seq, and this one has none")
	}
	// The promote backstop: a gateway feeding this slot commands is treating it as the active
	// engine, whether or not it knows Promote (a gateway older than CLO-142 does not). Stop
	// following before the command applies, so the stream is the only feed from here on.
	if c.warm.Load() {
		c.promote()
	}
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return nil, errCellClosed()
	}
	c.inflight.Add(1)
	c.mu.Unlock()
	defer c.inflight.Done()

	reply := make(chan Result, 1)
	c.work <- cellWork{cmd: cmd, reply: reply, span: SpanOf(ctx)}
	r := <-reply
	return r.Events, r.Err
}

// Applied reports the journal sequence of the last command the engine has applied. It rides a
// read closure, so the answer is exact as of its turn on the engine goroutine.
func (c *Cell) Applied() (uint64, error) {
	var v uint64
	err := c.Read(func(*engine.State) { v = c.applied })
	return v, err
}

// Read runs fn on the engine goroutine, between commands: serialized with writes, consistent, no
// sequence consumed, nothing journaled. Nothing fn is given may be retained past its return.
func (c *Cell) Read(fn func(*engine.State)) error {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return errCellClosed()
	}
	c.inflight.Add(1)
	c.mu.Unlock()
	defer c.inflight.Done()

	done := make(chan struct{})
	c.work <- cellWork{read: fn, done: done}
	<-done
	return nil
}

// Health answers whether the engine goroutine is responsive: a real round-trip, an empty read
// closure through the work channel, bounded by timeout so a wedged engine turns into a false
// instead of a hung health check.
func (c *Cell) Health(timeout time.Duration) bool {
	done := make(chan error, 1)
	go func() { done <- c.Read(func(*engine.State) {}) }()
	select {
	case err := <-done:
		return err == nil
	case <-time.After(timeout):
		return false
	}
}

// Dir is the cell's data directory.
func (c *Cell) Dir() string { return c.dir }

// Snapshot cadence, from DECISIONS 2026-08-04: every 10M commands or every hour, whichever
// comes first, and only when commands arrived since the last snapshot, so idle cells write
// nothing. 10M replays in about 26 seconds on 2 vCPU, which is what the restore time budget
// stands on.
const (
	snapshotEveryCommands = 10_000_000
	snapshotEveryInterval = time.Hour
)

// snapPipe carries snapshot chunks from the engine goroutine to the file writer with a bounded
// queue, which is the point: the engine used to serialise the whole state into one buffer (three
// copies of it by the time the file saw bytes), and on a small box that was an OOM, KNOWN-ISSUES
// 15. Now the engine holds one chunk, the queue holds at most snapPipeSlack more, and the file
// side drains concurrently. The slack is what keeps a brief disk stall from pausing the engine;
// a dead file side closes the pipe so the engine never blocks on it forever.
const snapPipeSlack = 64

type snapPipe struct {
	ch       chan []byte
	dead     chan struct{} // closed by the drain side on write failure
	deadOnce sync.Once
	werr     error // the encode side's error, set before ch closes, read after
}

func newSnapPipe() *snapPipe {
	return &snapPipe{ch: make(chan []byte, snapPipeSlack), dead: make(chan struct{})}
}

// Write runs on the engine goroutine. The encoder reuses its buffer, so the chunk is copied
// before it crosses goroutines.
func (p *snapPipe) Write(b []byte) (int, error) {
	chunk := append([]byte(nil), b...)
	select {
	case p.ch <- chunk:
		return len(b), nil
	case <-p.dead:
		return 0, fmt.Errorf("gateway: the snapshot writer went away")
	}
}

// closeWrite ends the stream, recording how the encode side finished.
func (p *snapPipe) closeWrite(err error) {
	p.werr = err
	close(p.ch)
}

// abort marks the file side gone, so a blocked encode side fails its next Write instead of
// waiting forever. It covers the path where the file could not even be created and drainTo
// therefore never ran: without it, a full disk would wedge the engine goroutine.
func (p *snapPipe) abort() {
	p.deadOnce.Do(func() { close(p.dead) })
}

// drainTo runs on the file goroutine. On a write error it marks the pipe dead, keeps draining
// so the encode side unblocks, and reports the first failure from either side.
func (p *snapPipe) drainTo(w io.Writer) error {
	var werr error
	for chunk := range p.ch {
		if werr != nil {
			continue
		}
		if _, err := w.Write(chunk); err != nil {
			werr = err
			p.abort()
		}
	}
	if werr != nil {
		return werr
	}
	return p.werr
}

// snapProof carries the invariant check's verdict out of the engine goroutine. Buffered by one
// at every use, so the engine never blocks handing it over.
type snapProof struct {
	at   time.Time
	took time.Duration
	err  error
}

// Snapshot writes the state as of every applied command to the journal's snapshot directory
// and reports the sequence it reflects. The engine goroutine streams chunks into a bounded
// pipe; the file write, the slow part on a loaded cell, happens on the caller's goroutine,
// concurrently, so neither side ever holds the whole snapshot.
//
// It is also where production proves its ledger. The read closure runs on the engine goroutine
// with no command able to apply underneath it, so it is the one place outside a command handler
// that sees a consistent whole state, and it already pays for a full pass to encode one. The
// proof runs BEFORE the encode so that a state which failed it never reaches the disk: recovery
// stands on the newest snapshot, and publishing a corrupt one would make the corruption
// permanent instead of leaving the standby a journal it can replay. See gateway/invariant.go.
//
// It reports itself as the four step routine journal.SnapshotRoutine describes, on the "direct"
// trigger: this entry point is the one nothing scheduled, so the only honest thing it can say
// about why it is running is that somebody called it. MaybeSnapshot and finalSnapshot, which do
// know why, open the run themselves and hand it in.
func (c *Cell) Snapshot() (uint64, error) {
	return c.snapshot(journal.SnapshotRun("direct"))
}

// snapshot is Snapshot with the run already open, so the caller that knows what triggered this
// one gets to say so on every line it writes.
func (c *Cell) snapshot(run *clog.Run) (uint64, error) {
	p := newSnapPipe()
	seqCh := make(chan uint64, 1)
	proofCh := make(chan snapProof, 1)
	go func() {
		err := c.Read(func(st *engine.State) {
			seq := c.applied
			seqCh <- seq
			took, verr := checkInvariants(st)
			proofCh <- snapProof{at: time.Now(), took: took, err: verr}
			if verr != nil {
				// Nothing is encoded: closing the pipe with the violation makes
				// journal.WriteSnapshot delete its temporary file, so the last
				// provably good snapshot stays the newest one on disk.
				p.closeWrite(verr)
				return
			}
			p.closeWrite(st.Snapshot(p, seq))
		})
		if err != nil {
			p.closeWrite(err)
			close(seqCh)
			close(proofCh)
		}
	}()
	seq, ok := <-seqCh
	if !ok {
		return 0, p.werr
	}
	// The proof is sent unconditionally, on a channel buffered by one, before the encode
	// touches the pipe, so receiving it here cannot deadlock and only waits out the pass the
	// engine goroutine is already making. Taking it before the write, rather than after, is
	// what lets step 1 of the run be logged in the order it happened.
	proof := <-proofCh
	if proof.err == nil {
		run.At(journal.SnapshotStepProve, "prove")
		run.Send(run.Info().Uint64("seq", seq).Float64("duration_ms", clog.MS(proof.took)),
			"ledger proved, nothing encodes until it is")
	}
	_, werr := journal.WriteSnapshot(run, c.dir, seq, p.drainTo)
	if werr != nil {
		p.abort()
	}
	if proof.err != nil {
		// failed does not return under the default handler: the cell stops here.
		c.invariants().failed(proof.at, InvariantViolation{Seq: seq, Took: proof.took, Err: proof.err})
		return 0, proof.err
	}
	c.invariants().passed(proof.at, proof.took)
	if werr != nil {
		return 0, werr
	}
	c.noteSnapshot(seq)
	// After the new one is on disk and counted, never before: the retention is what keeps a
	// bucketless cell's volume bounded, and it may only ever delete older snapshots than this.
	c.pruneLocalSnapshots(run)
	run.At(journal.SnapshotStepDone, "done")
	run.Send(run.Info().Uint64("seq", seq),
		"snapshot done, the shipper puts it in the bucket on its next pass")
	return seq, nil
}

// SetLocalSnapshotRetention bounds how many snapshots stay on this cell's disk, and is only for
// a cell that ships nowhere. Call it before StartSnapshotter; zero, the default, leaves retention
// to the shipper.
//
// The shipper is the only component that knows what the bucket already holds, so on a shipping
// cell it owns the deleting and this must stay off: pruning here could drop a snapshot that never
// made it to S3. With no bucket there is nothing to ask and nothing deletes anything, which is
// the hole this closes. Measured on the CLO-66 measurement box, 2026-09-02: 21 snapshots and
// 28.6 GB on a 30 GB volume after 28 hours, at which point the snapshotter failed for the rest of
// the run and the restart that followed had to replay 3.5 hours of journal.
func (c *Cell) SetLocalSnapshotRetention(keep int) { c.keepLocalSnapshots = keep }

// pruneLocalSnapshots keeps the newest keepLocalSnapshots on disk. Best effort by construction:
// a snapshot that was just written and proved is worth more than an old one that would not
// delete, so a failure here warns and leaves the disk as it found it.
func (c *Cell) pruneLocalSnapshots(run *clog.Run) {
	if c.keepLocalSnapshots <= 0 {
		return
	}
	snaps, err := journal.Snapshots(c.dir)
	if err != nil {
		run.Send(run.Warn().Err(err), "listing snapshots to prune failed, the disk keeps every one")
		return
	}
	pruned, perr := journal.PruneSnapshots(snaps, c.keepLocalSnapshots)
	for _, ps := range pruned {
		run.Send(run.Info().Str("snapshot", filepath.Base(ps.Path)).Int64("bytes", ps.Bytes).
			Uint64("seq", ps.Seq), "local snapshot pruned, this cell ships nowhere and keeps %d: %s",
			c.keepLocalSnapshots, filepath.Base(ps.Path))
	}
	if perr != nil {
		run.Send(run.Warn().Err(perr), "pruning old snapshots failed, the disk keeps them")
	}
}

func (c *Cell) noteSnapshot(seq uint64) {
	c.snapMu.Lock()
	if seq > c.lastSnapSeq {
		c.lastSnapSeq = seq
	}
	c.lastSnapAt = time.Now()
	c.snapMu.Unlock()
}

// MaybeSnapshot applies the cadence: it snapshots when either trigger is due and reports
// whether it did. The command count trigger reads the engine's applied position (one read
// closure a minute); the snapshot itself stamps the applied sequence it captured.
func (c *Cell) MaybeSnapshot() (uint64, bool, error) {
	last, err := c.Applied()
	if err != nil {
		return 0, false, err
	}
	c.snapMu.Lock()
	from, since := c.lastSnapSeq, time.Since(c.lastSnapAt)
	due := last > from &&
		(last-from >= snapshotEveryCommands || since >= snapshotEveryInterval)
	c.snapMu.Unlock()
	if !due {
		return 0, false, nil
	}
	// Which of the two cadences fired, in the words the log should use. Whichever it is, the
	// announce spells out both, because the question a repeating line has to answer on its own
	// is "what would have made this happen", not just "what did".
	behind := last - from
	trigger, why := "interval", fmt.Sprintf("%s since seq %d", since.Round(time.Second), from)
	if behind >= snapshotEveryCommands {
		trigger, why = "commands", fmt.Sprintf("%d commands since seq %d", behind, from)
	}
	run := journal.SnapshotRoutine().Start(trigger,
		clog.F("seq_from", from), clog.F("commands", behind))
	run.Announce("%s (a minute ticker checks; due every %s or every %d commands, whichever comes first)",
		why, snapshotEveryInterval, snapshotEveryCommands)
	seq, err := c.snapshot(run)
	return seq, err == nil, err
}

// StartSnapshotter runs the cadence in the background until the cell stops. onErr may be nil;
// it exists so the operator's log hears about a failing disk before the restore drill does.
//
// tracer is a nil-safe *otlp.Tracer (DECISIONS "Traces go to Datadog's direct OTLP intake"): a
// tick where nothing was due starts no span at all, and a tick that actually writes a snapshot
// gets one root span, its own service (clobber-snapshot), so APM can tell how often and how
// long the shutdown-costing write really takes without any of this ever touching the engine.
func (c *Cell) StartSnapshotter(tracer *otlp.Tracer, onErr func(error)) {
	c.snapMu.Lock()
	stop := make(chan struct{})
	c.snapStop = stop
	c.snapMu.Unlock()
	go func() {
		t := time.NewTicker(time.Minute)
		defer t.Stop()
		for {
			select {
			case <-c.stopped:
				return
			case <-stop:
				return
			case <-t.C:
				seq, ok, err := c.MaybeSnapshot()
				if !ok && err == nil {
					continue // nothing was due this tick, nothing to trace
				}
				// Always sampled: hourly, and its absence is the alert (see Tracer.StartAlways).
				span := tracer.StartAlways("snapshot.write", otlp.KindInternal).SetService("clobber-snapshot")
				span.Set(otlp.Int("seq", int64(seq)))
				if err != nil {
					span.Error(err.Error())
					if onErr != nil {
						onErr(err)
					}
				} else if info, infoOK, ierr := journal.LatestSnapshotInfo(c.dir); ierr == nil && infoOK {
					span.Set(otlp.Int("bytes", info.Bytes))
				}
				span.End()
			}
		}
	}()
}

// stopSnapshotter ends the running cadence, if one runs: Demote's first act (CLO-163), so a
// slot that stops being active stops writing snapshots at once, before it starts following the
// journal again. Idempotent: a slot with no cadence running (never promoted, or already
// demoted) does nothing.
func (c *Cell) stopSnapshotter() {
	c.snapMu.Lock()
	stop := c.snapStop
	c.snapStop = nil
	c.snapMu.Unlock()
	if stop != nil {
		close(stop)
	}
}

// Snapshotting reports whether the snapshot cadence is running right now: true from
// StartSnapshotter (promotion) until stopSnapshotter (Demote or Close) ends it.
func (c *Cell) Snapshotting() bool {
	c.snapMu.Lock()
	defer c.snapMu.Unlock()
	return c.snapStop != nil
}

// finalSnapshot runs during Close, after in-flight work drained and before the engine stops:
// the shutdown snapshot is what makes a behaviour version upgrade a restart instead of a
// procedure, because it always covers everything this engine applied. Best effort: on any
// failure the journal still holds everything.
//
// It proves the ledger first, exactly as Snapshot does, and for a sharper reason: this is the
// snapshot an upgrade stands on, the one whose contents become the new build's starting state
// with none of the journal replayed on top. A corrupt state published here is a corruption a
// restart cannot walk back.
func (c *Cell) finalSnapshot() {
	// The engine's position, read on its goroutine: this runs inside Close, after Read would
	// already refuse, so the closure goes straight onto the work channel, which the engine
	// goroutine is still draining.
	var last uint64
	pos := make(chan struct{})
	c.work <- cellWork{read: func(*engine.State) { last = c.applied }, done: pos}
	<-pos
	c.snapMu.Lock()
	from := c.lastSnapSeq
	stale := last > from
	c.snapMu.Unlock()
	if !stale {
		return
	}
	// The shutdown trigger is the one KNOWN-ISSUES 16 is about: this is the write that runs
	// between "draining" and systemd's patience running out, so it says up front how much
	// journal it has to cover before anybody has to guess whether it is stuck.
	run := journal.SnapshotRoutine().Start("shutdown",
		clog.F("seq_from", from), clog.F("commands", last-from))
	run.Announce("the engine is at seq %d and the newest snapshot is seq %d, so shutdown takes one more (%d commands)",
		last, from, last-from)
	// The same streamed shape as Snapshot, submitted straight onto the work channel because
	// this runs inside Close, after Read would already refuse. The engine goroutine is still
	// draining work here, which is what makes the send safe.
	p := newSnapPipe()
	seqCh := make(chan uint64, 1)
	proofCh := make(chan snapProof, 1)
	done := make(chan struct{})
	go func() {
		c.work <- cellWork{read: func(st *engine.State) {
			seq := c.applied
			seqCh <- seq
			took, verr := checkInvariants(st)
			proofCh <- snapProof{at: time.Now(), took: took, err: verr}
			if verr != nil {
				p.closeWrite(verr)
				return
			}
			p.closeWrite(st.Snapshot(p, seq))
		}, done: done}
	}()
	seq := <-seqCh
	proof := <-proofCh
	if proof.err == nil {
		run.At(journal.SnapshotStepProve, "prove")
		run.Send(run.Info().Uint64("seq", seq).Float64("duration_ms", clog.MS(proof.took)),
			"ledger proved, nothing encodes until it is")
	}
	_, werr := journal.WriteSnapshot(run, c.dir, seq, p.drainTo)
	if werr != nil {
		p.abort()
	}
	if proof.err != nil {
		// failed does not return under the default handler: the cell stops here rather than
		// leaving a shutdown snapshot the next build would trust.
		c.invariants().failed(proof.at, InvariantViolation{Seq: seq, Took: proof.took, Err: proof.err})
	} else {
		c.invariants().passed(proof.at, proof.took)
		if werr == nil {
			c.noteSnapshot(seq)
			run.At(journal.SnapshotStepDone, "done")
			run.Send(run.Info().Uint64("seq", seq),
				"snapshot done, everything applied is covered and the process can stop")
		}
	}
	<-done
}

// Close refuses new work, waits for in-flight commands and reads to finish, writes the
// shutdown snapshot and stops the engine goroutine. Safe to call twice. The boundary server in
// front of this cell is stopped by its owner first (boundary.Server.Shutdown), between records,
// so nothing is mid-answer when the work channel closes.
func (c *Cell) Close() error {
	c.mu.Lock()
	c.closed = true
	c.mu.Unlock()
	c.shut.Do(func() {
		// The follower first, so no goroutine is still putting work on the engine while the
		// in-flight count drains. Stopping it is not promoting it: a slot that was never
		// promoted writes no shutdown snapshot (below).
		c.stopFollower()
		c.stopSnapshotter()
		c.inflight.Wait()
		c.followMu.Lock()
		warmOnly := c.followed && !c.everPromoted
		c.followMu.Unlock()
		if !warmOnly {
			c.finalSnapshot()
		}
		close(c.work)
		<-c.stopped
	})
	return nil
}

func errCellClosed() error {
	return errors.New(errors.CodeInternal, "this cell is shutting down")
}

// setOnHalt wires who hears this engine's own halt the moment it is recorded.
func (c *Cell) setOnHalt(fn func(seq uint64, reason string)) {
	c.haltMu.Lock()
	c.onHalt = fn
	c.haltMu.Unlock()
}
