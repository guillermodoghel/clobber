package feed

// One WebSocket connection. Four goroutines, each with one job:
//
//   reader    (run, the HTTP handler goroutine): parses client ops, enforces the identify-first
//             rule, and is what processes incoming pongs (see websocket_semantics_test.go).
//   renderer  (render.go): owns every piece of subscription state, turns engine events into
//             frames. Nothing else touches that state, so it needs no lock.
//   writer:   the only goroutine that writes data frames. Applies the per-frame deadline.
//   heartbeat: pings on the contract's cadence, closes 4008 after three misses.
//
// The slow-consumer invariant the three write-side pieces enforce together: a connection's
// stream is contiguous or the connection is closed, never a silent gap. The outbound queue
// refuses to grow past the frame and byte thresholds (4009), a write past its deadline is 4009,
// and the fanout dropping the subscription (its own buffer full) is 4009. There is no path that
// skips a frame and keeps going.

import (
	"context"
	"encoding/json"
	stderrors "errors"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"

	"github.com/clobberhq/clobber/gateway"
)

type conn struct {
	s      *Server
	ws     *websocket.Conn
	origin string
	host   string

	ctx    context.Context
	cancel context.CancelFunc

	grant      grant
	cred       [32]byte
	counted    bool
	authed     bool          // an auth frame was accepted (hostname identification leaves this false)
	identified chan struct{} // closed when the connection identifies its environment

	subOps chan clientOp

	out      chan []byte
	outBytes atomic.Int64

	started   bool
	closeOnce sync.Once
}

// run is the reader loop and the connection's lifecycle owner.
func (c *conn) run(parent context.Context) {
	if c.ctx == nil {
		c.ctx, c.cancel = context.WithCancel(parent)
	}
	c.subOps = make(chan clientOp, 8)
	c.out = make(chan []byte, c.s.maxQueued)
	defer c.cancel()
	defer c.ws.CloseNow()
	defer func() {
		if c.counted {
			c.s.release(c.cred)
		}
	}()

	// Per-environment hostname: identified before any frame, no auth required. The credential
	// charged for connection accounting is the hostname itself.
	c.identified = make(chan struct{})
	if c.s.hostTenant != nil {
		if t, ok := c.s.hostTenant(c.host); ok {
			cred := gateway.HashKey("host\x00" + c.host)
			if !c.s.admit(cred, t) {
				c.close(closeTooManyConns, "too many connections")
				return
			}
			c.grant, c.cred, c.counted = grant{tenant: t}, cred, true
			close(c.identified)
			c.start()
		}
	}

	// The identification deadline runs on its own timer rather than as a read deadline: coder/
	// websocket treats a cancelled Read as fatal to the whole connection, and the 4001 close
	// frame still has to make it out.
	if !c.grant.identified() {
		go func() {
			select {
			case <-c.ctx.Done():
			case <-c.identified:
			case <-time.After(c.s.authTimeout):
				c.close(closeAuthFailed, "identify your environment first")
			}
		}()
	}

	for {
		_, data, err := c.ws.Read(c.ctx)
		if err != nil {
			return
		}

		var op clientOp
		if err := json.Unmarshal(data, &op); err != nil || op.Op == "" {
			if !c.grant.identified() {
				c.close(closeAuthFailed, "identify your environment first")
			} else {
				c.close(websocket.StatusPolicyViolation, "malformed frame")
			}
			return
		}

		switch op.Op {
		case "auth":
			if !c.auth(op) {
				return
			}
		case "subscribe":
			if !c.grant.identified() {
				c.close(closeAuthFailed, "identify your environment first")
				return
			}
			select {
			case c.subOps <- op:
			case <-c.ctx.Done():
				return
			}
		default:
			if !c.grant.identified() {
				c.close(closeAuthFailed, "identify your environment first")
				return
			}
			c.close(websocket.StatusPolicyViolation, "unknown op")
			return
		}
	}
}

// auth handles one auth frame. False means the connection is finished.
func (c *conn) auth(op clientOp) bool {
	if c.authed {
		c.close(closeAuthFailed, "already authenticated")
		return false
	}
	g, cred, err := c.s.resolveAuth(op, c.origin)
	if err != nil {
		c.close(closeAuthFailed, "authentication failed")
		return false
	}
	// A hostname-identified connection may authenticate to add an account, but not to hop
	// environments: the hostname IS an identity claim and the credential must agree with it.
	if c.grant.identified() && g.tenant != c.grant.tenant {
		c.close(closeAuthFailed, "credential does not match this host")
		return false
	}
	if !c.s.admit(cred, g.tenant) {
		c.close(closeTooManyConns, "too many connections for this credential")
		return false
	}
	if c.counted {
		c.s.release(c.cred)
	}
	alreadyIdentified := c.grant.identified()
	c.grant, c.cred, c.counted, c.authed = g, cred, true, true
	if !alreadyIdentified {
		close(c.identified)
	}
	c.start()
	c.enqueue(authenticatedFrame{Type: "authenticated", Account: string(g.account)})
	return true
}

// start launches the writer, heartbeat and renderer, once, at identification.
func (c *conn) start() {
	if c.started {
		return
	}
	c.started = true
	go c.write()
	go c.beat()
	go c.render()
}

// close ends the connection with a code, once. The websocket close both tells the peer and
// unblocks the reader; the context cancel stops everybody else. It waits for the peer's
// answer to the close frame, up to the library's 5 s, which is fine on a connection's own
// goroutine and is exactly what CloseMigrating must not do 504 times in a row (CLO-186): that
// path runs these concurrently and cuts whoever has not answered inside its budget.
func (c *conn) close(code websocket.StatusCode, reason string) {
	c.closeOnce.Do(func() {
		c.ws.Close(code, reason)
		c.cancel()
	})
}

// cut ends the connection without waiting for the peer: cancelling the reader's context is
// fatal to the connection in coder/websocket (its timeout loop closes the socket under
// whatever is pending, the close handshake included), and it is what unblocks a close whose
// peer will never answer. The close frame, if one was written, is already on its way.
func (c *conn) cut() {
	if c.cancel != nil {
		c.cancel()
	}
}

// enqueue renders a frame to JSON and queues it for the writer, enforcing the two queue
// thresholds. Called by the renderer and by auth; never blocks.
func (c *conn) enqueue(frame any) {
	data, err := json.Marshal(frame)
	if err != nil {
		c.close(websocket.StatusInternalError, "internal error")
		return
	}
	if c.outBytes.Load()+int64(len(data)) > c.s.maxQueuedB {
		c.close(closeSlowConsumer, "client too slow")
		return
	}
	select {
	case c.out <- data:
		c.outBytes.Add(int64(len(data)))
	default:
		c.close(closeSlowConsumer, "client too slow")
	}
}

// write drains the outbound queue. A write that cannot complete within the deadline is the
// third face of the slow consumer.
func (c *conn) write() {
	for {
		select {
		case <-c.ctx.Done():
			return
		case data := <-c.out:
			c.outBytes.Add(int64(-len(data)))
			wctx, cancel := context.WithTimeout(c.ctx, c.s.writeTimeout)
			err := c.ws.Write(wctx, websocket.MessageText, data)
			cancel()
			if err != nil {
				if c.ctx.Err() == nil && stderrors.Is(err, context.DeadlineExceeded) {
					c.close(closeSlowConsumer, "client too slow")
				} else {
					c.cancel()
				}
				return
			}
		}
	}
}

// beat pings on the heartbeat cadence. Each ping waits up to one interval for its pong (the
// pong is processed by the reader's Read); three consecutive misses close 4008.
func (c *conn) beat() {
	t := time.NewTicker(c.s.heartbeat)
	defer t.Stop()
	misses := 0
	for {
		select {
		case <-c.ctx.Done():
			return
		case <-t.C:
			pctx, cancel := context.WithTimeout(c.ctx, c.s.heartbeat)
			err := c.ws.Ping(pctx)
			cancel()
			if err != nil {
				if c.ctx.Err() != nil {
					return
				}
				misses++
				if misses >= heartbeatMisses {
					c.close(closeHeartbeat, "heartbeat timeout")
					return
				}
				continue
			}
			misses = 0
		}
	}
}
