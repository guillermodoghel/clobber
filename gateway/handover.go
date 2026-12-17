package gateway

import (
	"context"
	"net/http"
	"time"

	"github.com/clobberhq/clobber/errors"
	"github.com/clobberhq/clobber/internal/boundary"
)

// The warm handover (CLO-142): the gateway moves its stream from the active engine slot to a
// warm one on the same box, and the deploy of an engine costs the last few commands plus one
// socket switch instead of the restore floor (1.4 s measured, docs/measurements/
// 2026-09-04-split-cell-on-the-box.md). The gateway directs it, because the gateway is the
// only writer and the only process that knows what is on the wire:
//
//  1. pause the sender (sendMu), so nothing new goes to the active slot;
//  2. wait for the active slot's acks on everything in flight, so both sides agree on the
//     position and nothing is ever sent to two engines;
//  3. dial the new slot and ask its position until it has reached that one (it follows the
//     journal, so it gets there; a slot that dies or does not arrive inside the deadline fails
//     the handover, and the gateway stays where it was);
//  4. run the connect ritual on the new slot (which promotes it: it stops following, starts
//     its snapshot cadence), retire the old connection as planned, install the new one;
//  5. resume the sender: what was journaled during the pause goes to the new slot, in order,
//     and the seqs it already applied from the journal are answered from its ring.
//
// The feed's subscribers ride through: the old connection's retirement is planned (no
// closeAll), and the new slot continues the stream at the next seq with the same events. The
// cost that a client sees is the pause, which does not grow with the state: the new slot
// built its state while warm, not during the window.

// HandoverResult is what a handover reports: where the stream moved from and to, the position
// both slots stood at when it moved, and what each phase cost.
type HandoverResult struct {
	From         string `json:"from"`
	To           string `json:"to"`
	Applied      uint64 `json:"applied"`
	AppliedTo    uint64 `json:"applied_to"`
	WasFollowing bool   `json:"was_following"`
	// Compared is how many seqs the pre-handover differential check (CLO-164) actually
	// compared between the two slots before promoting the new one: at most
	// recentResultsCompareK, less at the start of a cell's life, zero when either side does
	// not know the read (an old binary) and the check was skipped rather than failed.
	Compared  int     `json:"compared"`
	HeldMs    float64 `json:"held_ms"`
	DrainMs   float64 `json:"drain_ms"`
	CatchUpMs float64 `json:"catchup_ms"`
	// CatchUpMs's own breakdown (CLO-172): catchUpStart runs before switchTo dials the new
	// slot, so catchup_ms alone conflates several different costs. The six phases below
	// should sum to roughly catchup_ms; what is left over is the old connection's planned
	// close, joining its reader goroutine, and installing the new one, all of which run
	// inside switchTo, after the last named phase, with no RPC of their own.
	//
	// ConnectMs is the switchTo dial and handshake (l.open: the Unix socket connect plus the
	// boundary hello exchange), measured as the time from catchUpStart to the first line of
	// the ready callback below, since switchTo calls ready synchronously right after open
	// succeeds.
	ConnectMs float64 `json:"connect_ms"`
	// WaitMs is the poll loop that asks the new slot's position every handoverPoll until it
	// reaches target.
	WaitMs float64 `json:"wait_ms"`
	// CompareMs is the pre-handover differential check (CLO-164), compareRecentResults.
	CompareMs float64 `json:"compare_ms"`
	// PromoteMs is the explicit Promote call once the new slot has caught up.
	PromoteMs float64 `json:"promote_ms"`
	// RitualMs is switchTo's own connect ritual on the new connection (Gateway.connected: a
	// second Promote, EngineStatus, KeyView), which runs after the four phases
	// above and before the old connection is retired. It scales with how much a tenant's key
	// list costs to read and encode, not with the number of commands caught up on,
	// which is why it does not belong under wait or promote.
	RitualMs float64 `json:"ritual_ms"`
	// DemoteMs is what onRetire spends on the old slot, right before that connection closes:
	// at most demoteWait, by construction (CLO-172). It used to be the Demote call itself, run
	// to completion, and on a busy cell that measured ~185 ms (docs/measurements/
	// 2026-09-04-handover-phase-split.md): the retiring slot's own cost of reopening its
	// journal reader, not anything the gateway did. Whatever of catchup_ms is left after
	// connect, wait, compare, promote, ritual and demote is the old connection's planned
	// close, joining its reader goroutine, and installing the new one: no RPC, so it should be
	// small, and is not named here.
	DemoteMs float64 `json:"demote_ms"`
	// Demoted says the old slot took the Demote call and reported, inside demoteWait, that it
	// was active (CLO-163, CLO-172): a rollback within its grace period is another handover,
	// back to From. False means one of three things: the demote call failed outright (logged,
	// never fails the handover it rode along with), old was somehow not the active slot, or
	// (new since CLO-172) the old slot did not answer inside demoteWait, in which case it may
	// still have demoted itself moments later, this field simply stopped waiting to find out,
	// exactly as the design comment on onRetire below says it must. In-process cells (no
	// second slot) always answer false.
	Demoted bool `json:"demoted"`
}

// handoverPoll is how often the handover asks the new slot for its position while it catches
// up: the follower polls the journal every followPoll, so asking more often would only read
// the same answer twice.
const handoverPoll = 5 * time.Millisecond

// demoteWait bounds how long onRetire waits on the OLD slot's Demote call before giving up on
// it (CLO-172). The call is sent and, if it is slow, still lands: only the gateway's patience
// for the reply is capped. The measured cost of connect, wait, compare, promote and ritual
// combined is 3.25 ms (docs/measurements/2026-09-04-handover-phase-split.md); demoteWait is
// roughly 8x that, generous enough that a Demote answering quickly (every test in this
// package, a lightly loaded cell, or a cell running the fix for the 185 ms root cause this
// card also reports on) still gets to report Demoted truthfully, while a demote that is slow
// for the reason CLO-172 found (the retiring slot's synchronous journal reopen) no longer
// costs the held window anywhere near what it used to: worst case the window grows by this
// bound, not by whatever the retiring slot's disk happens to be doing.
const demoteWait = 25 * time.Millisecond

// Handover moves the engine link to the slot at socket, within deadline (zero means
// engineHold). It fails, leaving the gateway on its current slot, when the engine runs in this
// process, when the socket is the current one, when the active slot is not connected or dies
// under the drain, and when the new slot cannot be reached, dies, or does not reach the
// active slot's position inside the deadline.
func (g *Gateway) Handover(ctx context.Context, socket string, deadline time.Duration) (HandoverResult, error) {
	if g.local != nil {
		return HandoverResult{}, errors.New(errors.CodeInvalidRequest,
			"this cell runs its engine in process; there is no second slot to hand over to")
	}
	if socket == "" {
		return HandoverResult{}, errors.New(errors.CodeInvalidRequest, "socket is required").WithParam("socket")
	}
	if socket == g.link.Socket() {
		return HandoverResult{}, errors.New(errors.CodeInvalidRequest,
			"socket %s is the slot this gateway already feeds", socket).WithParam("socket")
	}
	if deadline <= 0 {
		deadline = engineHold
	}
	if !g.Connected() {
		return HandoverResult{}, errors.New(errors.CodeCellUnavailable,
			"the active engine is not connected; a handover starts from a connected slot")
	}
	from := g.link.Socket()
	start := time.Now()
	until := start.Add(deadline)

	// 1. Pause the sender. Bounded: a sender stuck on a dead connection would hold this lock
	// in awaitForever, and the check above makes that unlikely rather than impossible.
	if !lockWithin(&g.sendMu, time.Until(until)) {
		return HandoverResult{}, errors.New(errors.CodeCellUnavailable,
			"the sender did not pause inside %s; the gateway stays on %s", deadline, from)
	}
	defer g.sendMu.Unlock()

	// 2. Drain: every command on the active slot's wire is acked, and nothing waits to be
	// resent (a resend list means the connection died under the drain).
	drainStart := time.Now()
	for {
		g.inflightMu.Lock()
		inflight, resend := len(g.inflight), len(g.resend)
		g.inflightMu.Unlock()
		if inflight == 0 && resend == 0 {
			break
		}
		if resend > 0 || !g.Connected() {
			return HandoverResult{}, errors.New(errors.CodeCellUnavailable,
				"the active engine's connection ended during the drain; the gateway stays on %s and resends there", from)
		}
		if time.Now().After(until) {
			return HandoverResult{}, errors.New(errors.CodeCellUnavailable,
				"the active engine did not ack %d in-flight commands inside %s; the gateway stays on %s", inflight, deadline, from)
		}
		time.Sleep(handoverPoll)
	}
	active, _ := g.link.current()
	if active == nil {
		return HandoverResult{}, errors.New(errors.CodeCellUnavailable,
			"the active engine's connection ended during the drain; the gateway stays on %s", from)
	}
	status, err := NewRemoteReads(active).EngineStatus(EngineStatusReq{})
	if err != nil {
		return HandoverResult{}, errors.New(errors.CodeCellUnavailable,
			"the active engine did not answer its position: %v; the gateway stays on %s", err, from)
	}
	target := status.Applied
	if acked := g.acked.Load(); acked > target {
		target = acked
	}
	drainMs := ms(time.Since(drainStart))

	// 3 and 4. The new slot: reached, caught up, promoted, installed.
	var res HandoverResult
	// readyDone marks when the ready callback below returns successfully: the time from there
	// to onRetire running, below, is switchTo's own connect ritual on the new connection
	// (Gateway.connected: a second Promote, EngineStatus, KeyView), which is not
	// one of the four named phases but still runs inside the held window.
	var readyDone time.Time
	catchUpStart := time.Now()
	err = g.link.switchTo(ctx, socket, func(c *boundary.Client) error {
		// ready runs synchronously right after switchTo's dial and handshake succeed
		// (l.open), so the time since catchUpStart, right here, is exactly that connect cost.
		res.ConnectMs = ms(time.Since(catchUpStart))
		waitStart := time.Now()
		reads := NewRemoteReads(c)
		for {
			st, err := reads.EngineStatus(EngineStatusReq{})
			if err != nil {
				return errors.New(errors.CodeCellUnavailable,
					"the new engine at %s stopped answering while catching up: %v; the gateway stays on %s", socket, err, from)
			}
			if st.Applied >= target {
				res.WaitMs = ms(time.Since(waitStart))
				// The differential check, before anything is promoted: the two slots' answers
				// over the same tail of seqs, compared while the new slot is still only warm.
				compareStart := time.Now()
				compared, derr := compareRecentResults(g, NewRemoteReads(active), reads, target, from, socket)
				res.CompareMs = ms(time.Since(compareStart))
				if derr != nil {
					return derr
				}
				res.Compared = compared
				// Caught up. Promote it here, explicitly, so the answer says whether the slot
				// was warm and exactly where it stood as it became active; the ritual that
				// follows promotes again and finds it done.
				promoteStart := time.Now()
				p, err := reads.Promote(PromoteReq{})
				res.PromoteMs = ms(time.Since(promoteStart))
				if err != nil {
					return errors.New(errors.CodeCellUnavailable,
						"the new engine at %s did not take the promotion: %v; the gateway stays on %s", socket, err, from)
				}
				res.AppliedTo, res.WasFollowing = p.Applied, p.WasFollowing
				readyDone = time.Now()
				return nil
			}
			if time.Now().After(until) {
				return errors.New(errors.CodeCellUnavailable,
					"the new engine at %s is at seq %d and the active one at %d after %s; the gateway stays on %s",
					socket, st.Applied, target, deadline, from)
			}
			select {
			case <-ctx.Done():
				return errors.New(errors.CodeCellUnavailable,
					"the handover was abandoned while the new engine caught up; the gateway stays on %s", from)
			case <-time.After(handoverPoll):
			}
		}
	}, func(c *boundary.Client) {
		// onRetire runs after switchTo's own connect ritual on the new connection
		// (Gateway.connected), so the gap since readyDone is that ritual's cost: a second
		// Promote (a no-op, the explicit one above already did it), EngineStatus and KeyView,
		// all synchronous round trips still inside the held window.
		retireStart := time.Now()
		if !readyDone.IsZero() {
			res.RitualMs = ms(time.Since(readyDone))
		}
		// The old slot, right before its connection is closed as planned: demote it so a
		// rollback inside the grace period is another handover instead of a cold start. Best
		// effort by design: the old slot's fate must never decide the new one's, which has
		// already caught up and taken the ritual by the time this runs. That intent used to
		// disagree with the code: this ran to completion, unbounded, and Demote's own cost
		// (CLO-172: the retiring slot reopening its journal reader synchronously) sat in the
		// middle of the held window it was never supposed to touch. demoteRetiring is sent on
		// the connection switchTo is about to close, but its patience for the reply is capped
		// at demoteWait: switchTo still closes the connection right after this callback
		// returns, so the wait has to happen here, before that close, not after it.
		defer func() { res.DemoteMs = ms(time.Since(retireStart)) }()
		res.Demoted = demoteRetiring(c, from, g.log)
	})
	if err != nil {
		if errors.CodeOf(err) == "" {
			err = errors.New(errors.CodeCellUnavailable,
				"the new engine at %s could not be reached: %v; the gateway stays on %s", socket, err, from)
		}
		return HandoverResult{}, err
	}
	res.From, res.To = from, socket
	res.Applied = target
	res.CatchUpMs = ms(time.Since(catchUpStart))
	res.DrainMs = drainMs
	res.HeldMs = ms(time.Since(start))
	g.log("engine link: handover from %s to %s at seq %d (drain %.1f ms, connect %.1f ms, wait %.1f ms, "+
		"compare %.1f ms, promote %.1f ms, ritual %.1f ms, demote %.1f ms, catch-up %.1f ms, held %.1f ms)",
		from, socket, target, res.DrainMs, res.ConnectMs, res.WaitMs, res.CompareMs, res.PromoteMs,
		res.RitualMs, res.DemoteMs, res.CatchUpMs, res.HeldMs)
	return res, nil
}

// demoteRetiring sends Demote to the old slot over c (the connection switchTo is about to
// close) and waits at most demoteWait for the answer (CLO-172): see demoteWait's own comment
// for where the bound comes from. It never fails the handover it rides along with: a demote
// that errors, or one that simply does not answer inside the bound, is logged through log and
// reported false, exactly as a demote that found the slot already warm would be. The call
// itself is still sent and still running on its own goroutine when this returns after a
// timeout; the connection dies out from under it a moment later (switchTo's next line), which
// resolves it there, and its result is read by nobody.
func demoteRetiring(c *boundary.Client, from string, log func(format string, args ...any)) (demoted bool) {
	type outcome struct {
		resp DemoteResp
		err  error
	}
	done := make(chan outcome, 1)
	go func() {
		dres, derr := NewRemoteReads(c).Demote(DemoteReq{})
		done <- outcome{dres, derr}
	}()
	select {
	case o := <-done:
		if o.err != nil {
			log("engine link: demoting the retired slot at %s failed (logged, not fatal to the handover): %v", from, o.err)
			return false
		}
		return o.resp.WasActive
	case <-time.After(demoteWait):
		// Not a failure: the retiring slot may well still be working on it (see demoteWait's
		// own comment). The connection closes out from under this call in a moment, which
		// will fail it there instead of here.
		log("engine link: demoting the retired slot at %s did not answer inside %s (logged, not fatal to the handover, and the demote may still land)", from, demoteWait)
		return false
	}
}

// recentResultsCompareK is how many of the ring's tail seqs the pre-handover differential check
// asks both slots for: well inside the ring (recentDepth is 4096), enough to catch a divergence
// on a busy cell in the moment between the drain and the promote, and cheap, two reads of at
// most this many small entries each.
const recentResultsCompareK = 256

// compareRecentResults is the pre-handover differential check (CLO-164): the last
// recentResultsCompareK seqs of both slots' rings, compared entry by entry, before the new slot
// is promoted. The active slot's own entries drive the comparison; a seq it no longer holds is
// skipped rather than compared, and so is one the new slot's ring does not have, since the two
// rings do not evict in lockstep. An engine on either side that does not know the read (an old
// binary) is not a divergence: the check is skipped and logged, never failed. Any other read
// failure, or an actual mismatch, refuses the handover and leaves the new slot warm.
func compareRecentResults(g *Gateway, activeReads, newReads *RemoteReads, target uint64, from, socket string) (int, error) {
	lo := uint64(1)
	if target > recentResultsCompareK {
		lo = target - recentResultsCompareK + 1
	}
	req := RecentResultsReq{From: lo, To: target}

	a, aerr := activeReads.RecentResults(req)
	if aerr != nil {
		if isUnknownQuery(aerr) {
			g.log("engine link: the differential check is skipped, the active engine at %s does not know RecentResults", from)
			return 0, nil
		}
		return 0, errors.New(errors.CodeCellUnavailable,
			"the active engine at %s did not answer the differential check: %v; the gateway stays on %s", from, aerr, from)
	}
	b, berr := newReads.RecentResults(req)
	if berr != nil {
		if isUnknownQuery(berr) {
			g.log("engine link: the differential check is skipped, the new engine at %s does not know RecentResults", socket)
			return 0, nil
		}
		return 0, errors.New(errors.CodeCellUnavailable,
			"the new engine at %s did not answer the differential check: %v; the gateway stays on %s", socket, berr, from)
	}

	byNew := make(map[uint64]RecentResult, len(b.Entries))
	for _, e := range b.Entries {
		byNew[e.Seq] = e
	}
	compared := 0
	for _, activeEntry := range a.Entries {
		newEntry, ok := byNew[activeEntry.Seq]
		if !ok {
			continue
		}
		compared++
		if newEntry.Refusal != activeEntry.Refusal || newEntry.EventsHash != activeEntry.EventsHash {
			return compared, errors.New(errors.CodeCellUnavailable,
				"the new engine at %s diverged from the active one at seq %d (refusal %s vs %s, events hash %d vs %d); the gateway stays on %s",
				socket, activeEntry.Seq, newEntry.Refusal, activeEntry.Refusal, newEntry.EventsHash, activeEntry.EventsHash, from)
		}
	}
	return compared, nil
}

// lockWithin takes mu or gives up after d. A lock that arrives late is released at once, so
// the caller that gave up never leaves it held.
func lockWithin(mu interface {
	Lock()
	Unlock()
}, d time.Duration) bool {
	got := make(chan struct{})
	go func() { mu.Lock(); close(got) }()
	select {
	case <-got:
		return true
	case <-time.After(d):
		go func() { <-got; mu.Unlock() }()
		return false
	}
}

func ms(d time.Duration) float64 { return float64(d.Microseconds()) / 1000 }

// POST /admin/v1/engine/handover: {"socket": "/data/clobber/journal/engine-b.sock",
// "deadline_ms": 20000}. Answers 200 with the HandoverResult once the stream has moved, 400
// for a request that cannot be a handover on this cell, and 503 when the new slot did not make
// it, in which case the gateway is exactly where it was.
func (a *AdminServer) handoverEngine(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Socket     string `json:"socket"`
		DeadlineMs int64  `json:"deadline_ms"`
	}
	if _, ok := decode(w, r, &req); !ok {
		return
	}
	if req.DeadlineMs < 0 || req.DeadlineMs > 60_000 {
		WriteError(w, r, errors.New(errors.CodeInvalidRequest,
			"deadline_ms must be between 0 (the default, %d) and 60000", engineHold.Milliseconds()).WithParam("deadline_ms"))
		return
	}
	res, err := a.cell.Handover(r.Context(), req.Socket, time.Duration(req.DeadlineMs)*time.Millisecond)
	if err != nil {
		WriteError(w, r, err)
		return
	}
	WriteJSON(w, http.StatusOK, res)
}
