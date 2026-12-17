package boundary

import (
	"context"
	"fmt"
	"net"
	"sort"
	"sync"
	"time"

	"github.com/clobberhq/clobber/engine"
	"github.com/clobberhq/clobber/journal"
)

// Client is the gateway's end of the boundary: an Engine whose engine is on the other side of a
// connection. Many goroutines may Submit and Query at once; each record goes on the wire whole,
// in the order the writers took their turn, and one reader goroutine hands every event, ack and
// response back to the caller waiting for it.
//
// A dead connection fails every call in flight and every call after it with the reason it died;
// the client does not reconnect. Reconnecting is a policy (what to do with the commands that
// were in flight, whether to hold or refuse writes meanwhile) and it belongs to the process
// that owns the client: gateway.Gateway, through its engine link.
//
// The reader goroutine is the one place the downstream is seen in order, and two hooks let the
// owner stand on that order. OnAck runs there for every ack, with the command's events, before
// the waiter is released; the gateway feeds its fanout from it, so every subscriber sees a
// command's events in stream order and before the submitter's ack. QueryThen runs its callback
// there when the response arrives, before the caller is released; the gateway registers a feed
// subscriber from it, at the exact position the anchor snapshot was taken, so the subscriber
// misses nothing after the snapshot and repeats nothing inside it. Both hooks must return
// promptly and must never call back into the client: they hold the stream.
type Client struct {
	conn net.Conn
	peer Hello

	wmu sync.Mutex // one record on the wire at a time

	mu      sync.Mutex
	cmds    map[uint64]*pendingCmd
	queries map[uint64]*pendingQuery
	nextQ   uint64
	dead    error // why the connection ended; nil while it lives
	done    chan struct{}

	// OnAck, when set, runs on the reader goroutine for every ack, before the ack reaches the
	// command's waiter: the seq, the events (the same slice the waiter gets, never to be
	// mutated) and the refusal. Set before the first Send.
	OnAck func(seq uint64, events []engine.Event, refusal error)
	// OnClose, when set, runs once on the reader goroutine as its last act, after every waiter
	// has been failed and before Done closes, with the seqs of the commands that were on the
	// wire and never acked, in order. Nothing else runs on that goroutine after it, so the owner
	// may treat it as the moment the stream ended and act on the whole of it: the gateway
	// resends exactly those seqs on the next connection.
	OnClose func(err error, unanswered []uint64)
}

// Hooks are what a caller hands Dial to stand on the reader goroutine's order. Set at dial,
// never after: the reader is running from the moment Dial returns.
type Hooks struct {
	OnAck   func(seq uint64, events []engine.Event, refusal error)
	OnClose func(err error, unanswered []uint64)
}

type pendingCmd struct {
	seq    uint64
	events []engine.Event // appended by the reader goroutine only, read by Submit after done
	done   chan Ack
}

// Ack is a command's answer: its events and, when it was refused, the refusal. A connection
// that died under the command answers with ErrDisconnected (or ErrClosed) in Err and no events.
type Ack struct {
	Events []engine.Event
	Err    error
}

type pendingQuery struct {
	then func(payload []byte, err error) // runs on the reader goroutine, nil when not asked for
	done chan queryResult
}

type queryResult struct {
	payload []byte
	err     error
}

// Dial performs the handshake over an already open connection and returns the client. The
// context bounds the handshake only. It exists on its own so the transport is the caller's
// choice: a Unix socket today, a TLS connection to another box later, a net.Pipe in a test.
func Dial(ctx context.Context, conn net.Conn) (*Client, error) {
	return DialWith(ctx, conn, Hooks{})
}

// DialWith is Dial with the reader goroutine's hooks installed before the reader starts.
func DialWith(ctx context.Context, conn net.Conn, hooks Hooks) (*Client, error) {
	return dialAs(ctx, conn, Hello{
		Protocol:  ProtocolVersion,
		Behaviour: engine.BehaviourVersion,
		Role:      roleGateway,
		Accepted:  true,
	}, hooks)
}

// DialUnix connects to an engine listening on a Unix domain socket path.
//
// TLS is not built. When two boxes need it, this gets a sibling that dials with
// tls.Dial and the gateway's client leaf, against an engine whose listener wraps TCP with the
// server config cmd/clobberd/certs.go's routerListenerTLS builds (RequireAndVerifyClientCert:
// the handshake is the gate, there is no request-level auth). Same Dial, same records.
func DialUnix(ctx context.Context, path string) (*Client, error) {
	var d net.Dialer
	conn, err := d.DialContext(ctx, "unix", path)
	if err != nil {
		return nil, err
	}
	c, err := Dial(ctx, conn)
	if err != nil {
		conn.Close()
		return nil, err
	}
	return c, nil
}

func dialAs(ctx context.Context, conn net.Conn, ours Hello, hooks Hooks) (*Client, error) {
	if deadline, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(deadline)
	}
	if _, err := conn.Write(helloFrame(ours)); err != nil {
		return nil, fmt.Errorf("boundary: sending hello: %w", err)
	}
	body, err := readFrame(conn)
	if err != nil {
		return nil, fmt.Errorf("boundary: reading the engine's hello: %w", err)
	}
	rec, err := decodeRecord(body)
	if err != nil {
		return nil, err
	}
	if rec.tag != tagHello {
		return nil, fmt.Errorf("%w: the engine's first record is %d, not a hello", ErrProtocol, rec.tag)
	}
	if rec.hello.Role != roleEngine {
		return nil, fmt.Errorf("%w: the peer says it is %q, not an engine", ErrProtocol, rec.hello.Role)
	}
	if !rec.hello.Accepted {
		return nil, &HandshakeError{Ours: ours.Protocol, Theirs: rec.hello.Protocol, Reason: rec.hello.Reason}
	}
	_ = conn.SetDeadline(time.Time{})
	c := &Client{
		conn:    conn,
		peer:    rec.hello,
		cmds:    map[uint64]*pendingCmd{},
		queries: map[uint64]*pendingQuery{},
		done:    make(chan struct{}),
		OnAck:   hooks.OnAck,
		OnClose: hooks.OnClose,
	}
	go c.read()
	return c, nil
}

// Peer is what the engine said at connect.
func (c *Client) Peer() Hello { return c.peer }

// Done is closed once the connection has ended and the reader goroutine has finished with it:
// every waiter failed, OnClose run. Err says why.
func (c *Client) Done() <-chan struct{} { return c.done }

// Err is why the connection ended, or nil while it lives.
func (c *Client) Err() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.dead
}

// Close ends the connection. Every call in flight returns ErrClosed.
func (c *Client) Close() error {
	c.fail(ErrClosed)
	return nil
}

// Submit sends one journaled command and waits for its ack. The seq is the command's identity
// on the wire, so it must be set (a command without one was never journaled and has no
// business here) and it must not already be in flight. The context gates sending only: once
// the command is on the wire the engine will apply it whatever the caller does, so Submit waits
// for the ack regardless, exactly as gateway.Gateway.Submit waits once the scheduler has the
// request.
func (c *Client) Submit(ctx context.Context, cmd engine.Command) ([]engine.Event, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	ack, err := c.Send(cmd)
	if err != nil {
		return nil, err
	}
	r := <-ack
	return r.Events, r.Err
}

// Send puts one journaled command on the wire and returns without waiting: the channel yields
// the ack when it arrives, or the reason the connection died. It is what lets one sender
// pipeline the journal's order onto the stream (the next command goes out before this one's
// ack is back) while the engine side, which answers records one at a time in arrival order,
// still applies them in exactly that order. The rules on the seq are Submit's.
func (c *Client) Send(cmd engine.Command) (<-chan Ack, error) {
	if cmd.Seq == 0 {
		return nil, fmt.Errorf("boundary: a command crosses with its journal seq, and this one has none")
	}
	payload, err := journal.EncodeCommand(nil, cmd)
	if err != nil {
		return nil, err
	}
	p := &pendingCmd{seq: cmd.Seq, done: make(chan Ack, 1)}
	c.mu.Lock()
	if c.dead != nil {
		c.mu.Unlock()
		return nil, c.dead
	}
	if _, dup := c.cmds[cmd.Seq]; dup {
		c.mu.Unlock()
		return nil, fmt.Errorf("boundary: seq %d is already in flight", cmd.Seq)
	}
	c.cmds[cmd.Seq] = p
	c.mu.Unlock()

	if err := c.write(commandFrame(cmd.Seq, payload)); err != nil {
		// Half a record may be on the wire: nothing after it can be trusted, so the connection
		// is over and every waiter, this one included, hears why.
		c.fail(fmt.Errorf("%w: %v", ErrDisconnected, err))
		return nil, c.Err()
	}
	return p.done, nil
}

// Query sends one typed read and waits for its response, in line with the acks around it.
func (c *Client) Query(ctx context.Context, kind QueryKind, payload []byte) ([]byte, error) {
	return c.QueryThen(ctx, kind, payload, nil)
}

// QueryThen is Query with a callback that runs on the reader goroutine when the response
// arrives, before the caller is released: at that moment every ack that preceded the response
// on the stream has been handed to OnAck and none that follows it has. It is the hook a
// subscriber registers itself from, so that "everything after the snapshot, nothing inside it"
// holds by position rather than by timing. then may be nil.
func (c *Client) QueryThen(ctx context.Context, kind QueryKind, payload []byte,
	then func(payload []byte, err error)) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	q := &pendingQuery{then: then, done: make(chan queryResult, 1)}
	c.mu.Lock()
	if c.dead != nil {
		c.mu.Unlock()
		return nil, c.dead
	}
	c.nextQ++
	id := c.nextQ
	c.queries[id] = q
	c.mu.Unlock()

	if err := c.write(queryFrame(id, kind, payload)); err != nil {
		c.fail(fmt.Errorf("%w: %v", ErrDisconnected, err))
		return nil, c.Err()
	}
	r := <-q.done
	return r.payload, r.err
}

func (c *Client) write(f []byte) error {
	c.wmu.Lock()
	defer c.wmu.Unlock()
	_, err := c.conn.Write(f)
	return err
}

// read is the one reader of the downstream. Every record is for exactly one waiter, found by
// the command's seq or the query's id; a record for nobody is a protocol violation, because it
// means the two sides disagree about what is in flight, and the only safe answer is to stop.
// Whatever ends it, the exit is the same: the waiters are failed, OnClose runs, Done closes.
func (c *Client) read() {
	err := c.readLoop()
	unanswered := c.fail(err)
	if c.OnClose != nil {
		c.OnClose(c.Err(), unanswered)
	}
	close(c.done)
}

func (c *Client) readLoop() error {
	for {
		body, err := readFrame(c.conn)
		if err != nil {
			return fmt.Errorf("%w: %v", ErrDisconnected, err)
		}
		rec, err := decodeRecord(body)
		if err != nil {
			return err
		}
		switch rec.tag {
		case tagEvent:
			ev, err := engine.DecodeEvent(rec.payload)
			if err != nil {
				return fmt.Errorf("%w: event for seq %d: %v", ErrProtocol, rec.seq, err)
			}
			c.mu.Lock()
			p := c.cmds[rec.seq]
			c.mu.Unlock()
			if p == nil {
				return fmt.Errorf("%w: an event for seq %d, which is not in flight", ErrProtocol, rec.seq)
			}
			p.events = append(p.events, ev)
		case tagAck:
			c.mu.Lock()
			p := c.cmds[rec.seq]
			delete(c.cmds, rec.seq)
			c.mu.Unlock()
			if p == nil {
				return fmt.Errorf("%w: an ack for seq %d, which is not in flight", ErrProtocol, rec.seq)
			}
			if uint64(len(p.events)) != rec.count {
				return fmt.Errorf("%w: the ack for seq %d counts %d events and %d arrived",
					ErrProtocol, rec.seq, rec.count, len(p.events))
			}
			if c.OnAck != nil {
				c.OnAck(rec.seq, p.events, rec.err)
			}
			p.done <- Ack{Events: p.events, Err: rec.err}
		case tagResponse:
			c.mu.Lock()
			q := c.queries[rec.id]
			delete(c.queries, rec.id)
			c.mu.Unlock()
			if q == nil {
				return fmt.Errorf("%w: a response for query %d, which is not in flight", ErrProtocol, rec.id)
			}
			if q.then != nil {
				q.then(rec.payload, rec.err)
			}
			q.done <- queryResult{payload: rec.payload, err: rec.err}
		default:
			return fmt.Errorf("%w: record %d has no business on the downstream", ErrProtocol, rec.tag)
		}
	}
}

// fail ends the connection once, with a reason, and tells every waiter. Later calls see the
// reason in c.dead and return it without touching the wire. It reports the seqs of the
// commands it failed, in order, the first time only; a Send that raced it either registered
// before the take (and is in the list) or saw dead (and was refused), never neither. Done is
// not closed here: the reader goroutine closes it on its way out, after OnClose, so that "Done
// is closed" means the stream has no goroutine left on it.
func (c *Client) fail(err error) []uint64 {
	c.mu.Lock()
	if c.dead != nil {
		c.mu.Unlock()
		return nil
	}
	c.dead = err
	cmds, queries := c.cmds, c.queries
	c.cmds, c.queries = map[uint64]*pendingCmd{}, map[uint64]*pendingQuery{}
	c.mu.Unlock()
	_ = c.conn.Close()
	unanswered := make([]uint64, 0, len(cmds))
	for seq, p := range cmds {
		unanswered = append(unanswered, seq)
		p.done <- Ack{Err: err}
	}
	sort.Slice(unanswered, func(i, j int) bool { return unanswered[i] < unanswered[j] })
	for _, q := range queries {
		q.done <- queryResult{err: err}
	}
	return unanswered
}
