package gateway

import (
	"context"
	stderrors "errors"
	"fmt"
	"net"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/clobberhq/clobber/engine"
	"github.com/clobberhq/clobber/errors"
	"github.com/clobberhq/clobber/internal/boundary"
)

// engineLink is the gateway's connection to its engine, with the one policy the boundary
// client leaves to its owner: what happens when the connection dies. The answer is that the
// link dials again, forever, with a short backoff, and everything that needs an engine waits
// for the next one, bounded by engineHold: a submit holds before it journals anything, a read
// holds before it asks, and past the bound both answer cell_unavailable rather than pretend.
// An engine restart is the deploy path, so this is the path that runs on every release.
//
// A new connection is not handed out until the gateway's connect ritual has run on it (the
// promote, the status, the key view, the fairness settings, see Gateway.connected): a client
// the gateway has not caught up with is not a client anybody may use.
//
// The link dials one socket, the active slot's, and switchTo moves it to another (CLO-142):
// the handover dials the new slot, waits until it has caught up, runs the ritual on it,
// retires the current connection as planned, and installs the new one, after which every
// reconnect goes to the new socket.
type engineLink struct {
	dial      func(ctx context.Context, socket string) (net.Conn, error)
	hooks     func(conn *linkConn) boundary.Hooks
	onConnect func(*boundary.Client) error
	log       func(format string, args ...any)

	mu     sync.Mutex
	socket string // where the next dial goes: the active slot's socket ("" in process)
	// sockets are the candidates the dial loop rotates through when socket does not answer:
	// the two slots of a box. Which one is active is not persisted anywhere; after a gateway
	// restart the active slot is the one that answers, and after a handover it is the one the
	// handover moved to, until it stops answering.
	sockets []string
	client  *linkConn
	gen     uint64        // bumps on every install; the sender uses it to notice a new connection
	changed chan struct{} // closed and replaced whenever client changes
	closed  bool
	closeCh chan struct{} // closed by close, cuts the dial loop's sleep short
	stopped chan struct{}
	// reconnected carries one token per install, for the sender: what was on the wire when
	// the previous connection died goes out first on this one.
	reconnected chan struct{}

	// switchMu serialises a switch against the dial loop, so the loop cannot dial the old
	// socket and install that connection while a switch installs the new one.
	switchMu sync.Mutex
}

// linkConn is one connection as the link and the owner's hooks see it: the client, plus the
// two facts OnClose needs that only the link knows. installed is set once the connection
// carries the stream; planned is set right before a switch closes it, so the owner treats
// that close as a handover and not as a death.
type linkConn struct {
	*boundary.Client
	installed atomic.Bool
	planned   atomic.Bool
}

// engineHold is how long a submit or a read waits for an engine before it answers
// cell_unavailable. The restart floor is under two seconds (CLO-101) and the router's own hold
// during a migration is fifteen; this sits above both so a deploy costs latency and never an
// error, and below the patience of the HTTP clients behind it.
const engineHold = 20 * time.Second

// connectBackoff is the pause between failed dials. Short, because the engine comes back in
// seconds and every second of waiting is a second of held requests.
const connectBackoff = 200 * time.Millisecond

func newEngineLink(sockets []string, dial func(context.Context, string) (net.Conn, error),
	hooks func(*linkConn) boundary.Hooks, onConnect func(*boundary.Client) error,
	log func(string, ...any)) *engineLink {
	if log == nil {
		log = func(string, ...any) {}
	}
	var socket string
	if len(sockets) > 0 {
		socket = sockets[0]
	}
	return &engineLink{
		dial:        dial,
		hooks:       hooks,
		onConnect:   onConnect,
		log:         log,
		socket:      socket,
		sockets:     sockets,
		changed:     make(chan struct{}),
		closeCh:     make(chan struct{}),
		stopped:     make(chan struct{}),
		reconnected: make(chan struct{}, 1),
	}
}

// run dials, installs, waits for the death, and dials again, until close. A connection a
// switch installed meanwhile is waited on like any other: the loop re-reads the current
// client after every death rather than assuming the one it installed is the one that died.
func (l *engineLink) run() {
	defer close(l.stopped)
	// failures counts dials that did not answer since the last one that did: a round is one
	// try per candidate, and the backoff waits only between rounds, so a gateway restarting
	// under two slots finds the live one in one pass rather than one backoff per dead socket.
	failures := 0
	round := len(l.sockets)
	if round < 1 {
		round = 1
	}
	for {
		l.mu.Lock()
		closed, cur := l.closed, l.client
		l.mu.Unlock()
		if closed {
			return
		}
		if cur != nil && cur.Err() == nil {
			select {
			case <-cur.Done():
			case <-l.closeCh:
				return
			}
			if !l.isClosed() && !cur.planned.Load() {
				l.log("engine link: the connection ended: %v", cur.Err())
			}
			continue
		}
		l.switchMu.Lock()
		if c, _ := l.current(); c != nil {
			// A switch installed a live connection while this loop was waiting for the lock.
			l.switchMu.Unlock()
			continue
		}
		socket := l.Socket()
		c, err := l.connect(socket)
		if err != nil {
			l.switchMu.Unlock()
			failures++
			if next := l.rotate(socket); next != socket && failures%round != 0 {
				l.log("engine link: %s: %v (trying %s)", socket, err, next)
				continue
			}
			l.log("engine link: %v (retrying in %s)", err, connectBackoff)
			select {
			case <-time.After(connectBackoff):
			case <-l.closeCh:
				return
			}
			continue
		}
		failures = 0
		l.install(c)
		l.switchMu.Unlock()
	}
}

func (l *engineLink) isClosed() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.closed
}

// Socket is where the link dials: the active slot's socket.
func (l *engineLink) Socket() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.socket
}

// rotate moves the dial target to the candidate after failed, and reports the new target.
// With one candidate, or none, it is the same socket again.
func (l *engineLink) rotate(failed string) string {
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.sockets) < 2 || l.socket != failed {
		return l.socket
	}
	for i, s := range l.sockets {
		if s == failed {
			l.socket = l.sockets[(i+1)%len(l.sockets)]
			return l.socket
		}
	}
	return l.socket
}

// connect is one attempt: dial, handshake, the owner's ritual.
func (l *engineLink) connect(socket string) (*linkConn, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	lc, err := l.open(ctx, socket)
	if err != nil {
		return nil, err
	}
	if l.onConnect != nil {
		if err := l.onConnect(lc.Client); err != nil {
			lc.Close()
			return nil, fmt.Errorf("catching up with the engine: %w", err)
		}
	}
	return lc, nil
}

// open dials and handshakes, with the owner's hooks on the reader, and nothing else.
func (l *engineLink) open(ctx context.Context, socket string) (*linkConn, error) {
	conn, err := l.dial(ctx, socket)
	if err != nil {
		return nil, err
	}
	lc := &linkConn{}
	c, err := boundary.DialWith(ctx, conn, l.hooks(lc))
	if err != nil {
		conn.Close()
		return nil, err
	}
	lc.Client = c
	return lc, nil
}

func (l *engineLink) install(c *linkConn) {
	l.mu.Lock()
	if l.closed {
		l.mu.Unlock()
		c.Close()
		return
	}
	l.client = c
	c.installed.Store(true)
	l.gen++
	close(l.changed)
	l.changed = make(chan struct{})
	l.mu.Unlock()
	select {
	case l.reconnected <- struct{}{}:
	default:
	}
}

// switchTo moves the link to another socket (the handover, CLO-142): dial it, let ready
// inspect the new connection (the caller's wait for the new slot to catch up), run the connect
// ritual on it, and only then retire the current connection as planned and install the new
// one. The dial loop is held off for the duration. On any failure before the retirement the
// current connection is untouched and the link keeps dialing where it did. The caller has
// drained the current connection (nothing on its wire): its reader is joined before the new
// one is installed, so the two never touch the owner's stream state at once.
//
// onRetire, when set, runs on the OLD connection right before it is closed as planned
// (CLO-163: the demote that makes a rollback another handover). It is best effort: an error or
// panic-free failure there is the caller's business, never switchTo's, because by this point
// the new slot has already caught up and taken the ritual, and the old slot's fate must not
// decide whether the switch that already happened gets undone. That includes how long onRetire
// takes: switchTo calls it synchronously and closes the connection the moment it returns
// (CLO-172), so an onRetire that talks to the old slot over that connection and does not want
// a slow answer to extend the held window has to bound its own wait for it, before returning,
// rather than fire it off unjoined and let switchTo's close race it.
func (l *engineLink) switchTo(ctx context.Context, socket string, ready func(*boundary.Client) error,
	onRetire func(*boundary.Client)) error {
	l.switchMu.Lock()
	defer l.switchMu.Unlock()
	l.mu.Lock()
	old, closed := l.client, l.closed
	l.mu.Unlock()
	if closed {
		return errCellClosed()
	}
	if old == nil || old.Err() != nil {
		return errEngineUnavailable()
	}
	lc, err := l.open(ctx, socket)
	if err != nil {
		return err
	}
	if err := ready(lc.Client); err != nil {
		lc.Close()
		return err
	}
	if l.onConnect != nil {
		if err := l.onConnect(lc.Client); err != nil {
			lc.Close()
			return fmt.Errorf("catching up with the new engine: %w", err)
		}
	}
	if lc.Err() != nil {
		return fmt.Errorf("the new engine's connection ended during the ritual: %w", lc.Err())
	}
	if onRetire != nil {
		onRetire(old.Client)
	}
	old.planned.Store(true)
	old.Close()
	<-old.Done()
	l.mu.Lock()
	l.socket = socket
	l.mu.Unlock()
	l.install(lc)
	return nil
}

// current is the live client and its generation, or nil when there is none right now.
func (l *engineLink) current() (*boundary.Client, uint64) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.client == nil || l.client.Err() != nil {
		return nil, l.gen
	}
	return l.client.Client, l.gen
}

// await is current with patience: it waits until a live client exists, the deadline passes, or
// the link closes. ok is false for the last two.
func (l *engineLink) await(deadline time.Time) (c *boundary.Client, gen uint64, ok bool) {
	for {
		l.mu.Lock()
		if l.closed {
			l.mu.Unlock()
			return nil, 0, false
		}
		if l.client != nil && l.client.Err() == nil {
			c, gen := l.client.Client, l.gen
			l.mu.Unlock()
			return c, gen, true
		}
		changed := l.changed
		l.mu.Unlock()
		wait := time.Until(deadline)
		if wait <= 0 {
			return nil, 0, false
		}
		t := time.NewTimer(wait)
		select {
		case <-changed:
			t.Stop()
		case <-t.C:
			return nil, 0, false
		}
	}
}

// awaitForever is await for the sender, which has no deadline: a durable command is sent when
// an engine exists, however long that takes, or never, when the gateway closes first.
func (l *engineLink) awaitForever() (*boundary.Client, uint64, bool) {
	for {
		c, gen, ok := l.await(time.Now().Add(time.Hour))
		if ok {
			return c, gen, true
		}
		if l.isClosed() {
			return nil, 0, false
		}
	}
}

// close ends the link: the live client, the dial loop, every waiter.
func (l *engineLink) close() {
	l.mu.Lock()
	if l.closed {
		l.mu.Unlock()
		return
	}
	l.closed = true
	c := l.client
	close(l.closeCh)
	close(l.changed)
	l.changed = make(chan struct{})
	l.mu.Unlock()
	if c != nil {
		c.Close()
	}
	<-l.stopped
}

// Query is boundary.Engine's read half over the link: wait for an engine, ask, and if the
// connection dies under the question ask the next connection, because a read is idempotent
// and the caller only wants an answer. Past engineHold it is cell_unavailable.
func (l *engineLink) Query(ctx context.Context, kind boundary.QueryKind, payload []byte) ([]byte, error) {
	return l.queryThen(ctx, kind, payload, nil)
}

func (l *engineLink) queryThen(ctx context.Context, kind boundary.QueryKind, payload []byte,
	then func([]byte, error)) ([]byte, error) {
	deadline := time.Now().Add(engineHold)
	for {
		c, _, ok := l.await(deadline)
		if !ok {
			return nil, errEngineUnavailable()
		}
		out, err := c.QueryThen(ctx, kind, payload, then)
		if err != nil && (stderrors.Is(err, boundary.ErrDisconnected) || stderrors.Is(err, boundary.ErrClosed)) {
			if l.isClosed() {
				return nil, errCellClosed()
			}
			continue
		}
		return out, err
	}
}

// Submit is boundary.Engine's write half, and the link does not carry it: commands go through
// Gateway.Submit, which journals first and sends in journal order through the sender.
func (l *engineLink) Submit(context.Context, engine.Command) ([]engine.Event, error) {
	return nil, fmt.Errorf("gateway: commands reach the engine through Gateway.Submit, never the link directly")
}

var _ boundary.Engine = (*engineLink)(nil)

func errEngineUnavailable() error {
	return errors.New(errors.CodeCellUnavailable,
		"this cell's engine is not answering (restarting, or not started); retry shortly")
}

// isUnknownQuery recognises an engine that predates a read: the boundary answers a kind it
// never registered with UnknownQueryError, which crosses the wire as its message. Matched on
// the text because the failure loses its type at the frame, on purpose (an old engine is not
// a protocol violation, it is the compatibility contract working).
func isUnknownQuery(err error) bool {
	return err != nil && strings.Contains(err.Error(), "unknown query kind")
}

// socketPair is the in-process transport: a connected pair of Unix stream sockets with no path
// on the filesystem, so the composition that runs both halves in one process (Open) speaks
// exactly the protocol the two process one does, through the kernel's buffers, without a socket
// file and without macOS's 104 byte cap on socket paths getting in the way of a test's temp dir.
func socketPair() (net.Conn, net.Conn, error) {
	fds, err := syscall.Socketpair(syscall.AF_UNIX, syscall.SOCK_STREAM, 0)
	if err != nil {
		return nil, nil, fmt.Errorf("gateway: socketpair: %w", err)
	}
	syscall.CloseOnExec(fds[0])
	syscall.CloseOnExec(fds[1])
	fa := os.NewFile(uintptr(fds[0]), "engine-a")
	fb := os.NewFile(uintptr(fds[1]), "engine-b")
	defer fa.Close()
	defer fb.Close()
	a, err := net.FileConn(fa)
	if err != nil {
		return nil, nil, err
	}
	b, err := net.FileConn(fb)
	if err != nil {
		a.Close()
		return nil, nil, err
	}
	return a, b, nil
}
