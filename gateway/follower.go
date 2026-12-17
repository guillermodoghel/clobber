package gateway

import (
	"fmt"
	"time"

	"github.com/clobberhq/clobber/engine"
	"github.com/clobberhq/clobber/journal"
)

// The follower: what makes a second engine slot warm (CLO-142).
//
// Recovery (NewCell) stands a fresh process on the newest snapshot and replays the journal
// once, to wherever the log ended at that moment. A slot that no gateway feeds would stop
// there, and the deploy would pay the whole gap at the switch. So a warm slot keeps reading:
// it opens the journal read-only (journal.OpenReadOnly, which touches nothing: recovery and
// truncation are the writer's alone) and tails it (journal.Tail, one record per Next, its
// own byte offset, a torn tail is "nothing more for now"), putting every command on the
// engine goroutine through the same seq-checked path the boundary uses. The state it builds
// is byte for byte the active slot's, because both apply the same log in the same order,
// which is the determinism property the whole product stands on.
//
// It stops when the slot is promoted (Promote, from the gateway's connect ritual, or the
// backstop in Submit: a gateway old enough not to know Promote and feeding this slot commands
// is, by that act, calling it active). From then on the stream is the only feed. A slot that
// is never promoted writes no snapshot, ever: the cadence starts at promotion and Close skips
// the shutdown snapshot, so two slots never both write into one directory, and what a warm
// slot knew is always in the journal anyway.
//
// The bytes a follower reads may be flushed and not yet fsynced by the gateway: the same
// exposure the projection accepts, and harmless here because both processes share one box
// and one disk (a crash that loses those bytes loses this process with them; the design is
// same-box by construction, DECISIONS 2026-09-02 "el standby entre cajas espera al hub").

// followPoll is how long the follower waits when the journal has nothing more: short,
// because during a handover the gateway is waiting on exactly this catch-up.
const followPoll = 10 * time.Millisecond

type follower struct {
	stop chan struct{}
	done chan struct{}
}

// Follow starts following the journal from the engine's current position. It refuses on an
// already promoted or already following cell. onErr hears a broken log, after which the slot
// stops following and says so on Following; it never hears a refusal, which is the engine's
// own answer to a command and part of the state like any other.
func (c *Cell) Follow(onErr func(error)) error {
	c.followMu.Lock()
	defer c.followMu.Unlock()
	if c.promoted {
		return fmt.Errorf("gateway: this slot is already active, there is nothing to follow")
	}
	if c.follower != nil {
		return fmt.Errorf("gateway: this slot is already following the journal")
	}
	j, err := journal.OpenReadOnly(c.dir)
	if err != nil {
		return err
	}
	from, err := c.Applied()
	if err != nil {
		j.Close()
		return err
	}
	f := &follower{stop: make(chan struct{}), done: make(chan struct{})}
	c.follower = f
	c.followed = true
	c.followOnErr = onErr
	c.warm.Store(true)
	go c.follow(f, j, j.Tail(from), onErr)
	return nil
}

func (c *Cell) follow(f *follower, j *journal.Journal, tail *journal.Tail, onErr func(error)) {
	defer close(f.done)
	defer j.Close()
	defer tail.Close()
	for {
		select {
		case <-f.stop:
			return
		default:
		}
		cmd, ok, err := tail.Next()
		if err != nil {
			c.followMu.Lock()
			c.followErr = err
			c.followMu.Unlock()
			if onErr != nil {
				onErr(err)
			}
			return
		}
		if !ok {
			select {
			case <-f.stop:
				return
			case <-time.After(followPoll):
			}
			continue
		}
		if err := c.applyFollowed(cmd); err != nil {
			// The cell is closing under the follower; there is nothing to report.
			return
		}
	}
}

// applyFollowed puts one journaled command on the engine goroutine, exactly as Submit does but
// without the promote backstop (the follower is what the backstop exists to stop). The engine's
// answer, refusal or not, is remembered in the ring and otherwise ignored: the follower moves
// the position, it does not judge the commands.
func (c *Cell) applyFollowed(cmd engine.Command) error {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return errCellClosed()
	}
	c.inflight.Add(1)
	c.mu.Unlock()
	defer c.inflight.Done()
	reply := make(chan Result, 1)
	c.work <- cellWork{cmd: cmd, reply: reply}
	<-reply
	return nil
}

// promote stops the follower, if one runs, and marks the slot active, running the promote hook
// (the snapshot cadence, on a split engine) exactly once. It reports what it did.
func (c *Cell) promote() (wasFollowing, promoted bool) {
	c.followMu.Lock()
	defer c.followMu.Unlock()
	if f := c.follower; f != nil {
		close(f.stop)
		<-f.done
		c.follower = nil
		wasFollowing = true
	}
	c.warm.Store(false)
	if !c.promoted {
		c.promoted = true
		c.everPromoted = true
		promoted = true
		if c.onPromote != nil {
			c.onPromote()
		}
	}
	return wasFollowing, promoted
}

// demote is Demote's engine-local half (handover_wire.go), the inverse of promote: it stops
// the snapshot cadence (the caller does that; demote only flips the flag under followMu so the
// two never race), and follows the journal again from the current applied position. Idempotent
// on a slot that is already warm (never promoted, or already demoted): wasActive is false and
// nothing else changes.
//
// The cadence stop happens outside followMu (stopSnapshotter takes snapMu), so this method
// only reports whether the slot WAS active; the caller (Demote) does the stopping and the
// re-Follow in that order.
func (c *Cell) demote() (wasActive bool, err error) {
	c.followMu.Lock()
	wasActive = c.promoted
	c.promoted = false
	already := c.follower != nil
	onErr := c.followOnErr
	c.followMu.Unlock()
	if wasActive {
		// Before the re-Follow, so nothing writes a snapshot while this slot catches back up
		// to the journal's tail it already sits on.
		c.stopSnapshotter()
	}
	if !already {
		// Follow refuses on an already-promoted or already-following cell; promoted is already
		// false here and already is false too, so neither refusal applies. A failure here (a
		// journal that will not open) is reported to the caller and also leaves the slot not
		// following, which Following() then says plainly.
		err = c.Follow(onErr)
	}
	return wasActive, err
}

// stopFollower ends the follower without promoting: Close's first act, so no goroutine is
// still putting work on the engine while Close waits for the in-flight count to drain.
func (c *Cell) stopFollower() {
	c.followMu.Lock()
	defer c.followMu.Unlock()
	if f := c.follower; f != nil {
		close(f.stop)
		<-f.done
		c.follower = nil
	}
	c.warm.Store(false)
}

// SetOnPromote installs what happens the moment this slot becomes active: the split engine
// starts its snapshot cadence there (cmd/clobberd/split.go). Set before Follow; on an already
// active slot it runs at once.
func (c *Cell) SetOnPromote(fn func()) {
	c.followMu.Lock()
	c.onPromote = fn
	promoted := c.promoted
	c.followMu.Unlock()
	if promoted && fn != nil {
		fn()
	}
}

// Following reports whether this slot is warm right now (following the journal), and the
// error that ended the follower, if one did: a warm slot with an error is a slot the handover
// will never reach.
func (c *Cell) Following() (following bool, err error) {
	c.followMu.Lock()
	defer c.followMu.Unlock()
	return c.follower != nil, c.followErr
}

// Promoted reports whether a gateway has made this slot the active engine.
func (c *Cell) Promoted() bool {
	c.followMu.Lock()
	defer c.followMu.Unlock()
	return c.promoted
}
