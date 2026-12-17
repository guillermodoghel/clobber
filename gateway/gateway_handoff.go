package gateway

import (
	"bufio"
	"context"
	"encoding/json"
	stderrors "errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"time"

	"github.com/clobberhq/clobber/errors"
	"github.com/clobberhq/clobber/journal"
)

// The writer handoff between two gateway slots (CLO-157, slice B). A gateway deploy used to be
// the old process leaving and the new one arriving, and everything between the two (the
// drain, the shipper's last pass, systemd's gap, the boot) was time the door was closed: 328 ms
// worst of three behind systemd's sockets, 774 before them. With two slots the new process is
// up and accepting BEFORE the old one leaves, and what a client can notice shrinks to the
// moment the journal changes hands:
//
//  1. The idle slot boots as a standby (Standby): it dials its engine, builds its key view,
//     takes the four listening sockets (systemd holds them for both slots, listeners.go) and
//     accepts. Every write it accepts is held (Submit waits on writer), because it has no
//     journal yet; reads are answered, they only need the engine.
//  2. It dials the active slot's handoff socket (DialHandoff) and asks for the journal.
//  3. The active slot, on that request (HandoffServer.Requests), stops accepting, finishes what
//     is in flight, stops its projector, closes the journal (which writes the position hint),
//     and answers released with where the log ended. Then it stops its shipper, flushes its
//     traces and exits: none of that is on the client path any more.
//  4. The standby opens the journal at that position (Activate), checks the log agrees with
//     what it was told, starts its pump and sender, and lets the held writes through. It then
//     listens on the handoff socket itself: it is the active slot until the next deploy.
//
// One writer, always: the old slot closed the journal before the new one opened it, and the
// writer lock (lockWriter, an flock next to the journal) refuses a second appender on any path
// that reasons its way past the protocol. A standby that is not released inside the deadline
// stands down: its held writes answer cell_unavailable, it stops accepting, and it exits with
// the old slot still the writer.
//
// The listener descriptors do not travel over the handoff socket: systemd passes the same
// sockets to both slot units (Sockets= in clobber-gateway@.service), which is fd passing by the
// process that already holds them and does not depend on the old slot being alive to hand
// them over. The handoff socket carries the protocol only.
//
// The smoke (CLO-167) sits in front of step 1's own accept, not inside this file: with
// -smoke-listen set, a standby opens the four shared sockets (so it owns the fds the moment
// systemd hands them out, same as always) but does not call Accept on them, and does not reach
// this file's DialHandoff at all, until a file the deploy script touches appears. See
// cmd/clobberd/main.go's smoke gate for the wait and gateway/health.go's SmokeAddr for what a
// standby says about itself meanwhile; this file's protocol is unchanged and only starts once
// the smoke has passed.

// handoffSocketName is the handoff socket's default name under the journal directory.
const handoffSocketName = "gateway-handoff.sock"

// EngineHold is engineHold (link.go) for the composition: the bound a standby waits for the
// journal under, the same patience as a held submit waiting for an engine.
const EngineHold = engineHold

// HandoffSocketPath is where the active slot listens for a standby: the flag when set,
// gateway-handoff.sock under the journal directory otherwise.
func HandoffSocketPath(flag, dir string) string {
	if flag != "" {
		return flag
	}
	return filepath.Join(dir, handoffSocketName)
}

// handoffMsg is one line of the protocol, JSON, newline terminated. standby (with the slot)
// opens the conversation; request asks for the journal; released answers it with the
// position the log ended at; refused answers it with why not.
type handoffMsg struct {
	Type    string `json:"type"`
	Slot    string `json:"slot,omitempty"`
	Seq     uint64 `json:"seq,omitempty"`
	Segment string `json:"segment,omitempty"`
	Offset  int64  `json:"offset,omitempty"`
	Error   string `json:"error,omitempty"`
	// EngineSocket is the releasing slot's engine link, as it actually stands right now (the
	// same source /healthz's engine_socket reads, not the process's -engine-socket config),
	// carried across the handoff so the taking slot does not have to guess which of its own
	// configured sockets is the live one (CLO-176). Empty on an older build that never sent
	// it: the taking slot falls back to its own configured order, unchanged from before this
	// field existed.
	EngineSocket string `json:"engine_socket,omitempty"`
}

func writeMsg(conn net.Conn, m handoffMsg) error {
	b, err := json.Marshal(m)
	if err != nil {
		return err
	}
	_, err = conn.Write(append(b, '\n'))
	return err
}

func readMsg(r *bufio.Reader) (handoffMsg, error) {
	line, err := r.ReadBytes('\n')
	if err != nil {
		return handoffMsg{}, err
	}
	var m handoffMsg
	if err := json.Unmarshal(line, &m); err != nil {
		return handoffMsg{}, fmt.Errorf("gateway handoff: a line that is not a message: %w", err)
	}
	return m, nil
}

// Standby composes the gateway half with no journal: the engine link, the key view, the
// ingress scheduler, everything but the writer. Submit holds until Activate gives it a journal
// or StandDown gives up; reads work from the first moment. It is what the idle slot runs
// while the active slot still holds the journal.
func Standby(dir string, sockets []string, log func(string, ...any)) (*Gateway, error) {
	if len(sockets) == 0 {
		return nil, fmt.Errorf("gateway: Standby needs at least one engine socket")
	}
	m := newMetrics()
	registerProcessGauges(m)
	dial := func(ctx context.Context, socket string) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, "unix", socket)
	}
	return openStandby(dir, m, sockets, dial, log)
}

// Activate makes a standby the writer: it takes the writer lock, opens the journal (from the
// position hint the old slot's close left), checks the log ends where the old slot said it
// did, starts the pump and the sender, and releases every held write. want.Seq zero skips the
// check (a test, or an old slot that could not say).
func (g *Gateway) Activate(want journal.Position) error {
	g.mu.Lock()
	if g.closed {
		g.mu.Unlock()
		return errCellClosed()
	}
	if g.jr() != nil {
		g.mu.Unlock()
		return fmt.Errorf("gateway: this slot already holds the journal")
	}
	g.mu.Unlock()
	lock, err := lockWriter(g.dir)
	if err != nil {
		return err
	}
	j, err := openJournal(g.dir)
	if err != nil {
		lock.Close()
		return err
	}
	if want.Seq != 0 && j.LastSeq() != want.Seq {
		last := j.LastSeq()
		j.Close()
		lock.Close()
		return fmt.Errorf("gateway: the journal at %s ends at seq %d but the slot that released it said %d (%s at %d); refusing to write on top of a log that disagrees with its last writer",
			g.dir, last, want.Seq, want.Segment, want.Offset)
	}
	g.mu.Lock()
	g.journal.Store(j)
	g.writerLock = lock
	g.running = true
	g.mu.Unlock()
	go g.pump()
	go g.sender()
	close(g.writer)
	return nil
}

// StandDown is a standby giving up: every held write answers cell_unavailable from here on,
// and no journal is ever opened by this process. Safe to call twice.
func (g *Gateway) StandDown() {
	g.standDown.Do(func() { close(g.writerFail) })
}

// Writer says what this gateway is to the journal: active (it holds it), standby (it is
// waiting for it), or stood_down (it gave up waiting). An in-process cell is always active.
func (g *Gateway) Writer() string {
	select {
	case <-g.writer:
		return "active"
	default:
	}
	select {
	case <-g.writerFail:
		return "stood_down"
	default:
	}
	return "standby"
}

// awaitWriter is Submit's wait for a journal: immediate on an active slot, held on a standby
// until Activate or StandDown, and cell_unavailable at the deadline either way.
func (g *Gateway) awaitWriter(deadline time.Time) error {
	select {
	case <-g.writer:
		return nil
	default:
	}
	wait := time.Until(deadline)
	if wait <= 0 {
		return errWriterUnavailable()
	}
	g.heldWrites.Add(1)
	defer g.heldWrites.Add(-1)
	t := time.NewTimer(wait)
	defer t.Stop()
	select {
	case <-g.writer:
		return nil
	case <-g.writerFail:
		return errWriterUnavailable()
	case <-t.C:
		return errWriterUnavailable()
	}
}

func errWriterUnavailable() error {
	return errors.New(errors.CodeCellUnavailable,
		"this gateway slot is waiting for the journal (a deploy is handing it over); retry shortly")
}

// writerLockName is the flock next to the journal that says which process appends. Taken by
// the split cell's writer (Connect, Activate) and never by an in-process cell, whose tests
// open and abandon journals on purpose to stand in for crashes.
const writerLockName = "gateway.lock"

// lockWriter takes the writer lock under dir, or says who has it. The lock is the kernel's
// (flock), so a process that dies drops it and a process that lives keeps it however it got
// there: the one guarantee the handoff protocol cannot give by itself.
func lockWriter(dir string) (*os.File, error) {
	f, err := os.OpenFile(filepath.Join(dir, writerLockName), os.O_RDWR|os.O_CREATE, 0o644)
	if err != nil {
		return nil, fmt.Errorf("gateway: opening the writer lock: %w", err)
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		if stderrors.Is(err, syscall.EWOULDBLOCK) {
			return nil, fmt.Errorf("gateway: another process holds the journal at %s (the writer lock %s): one writer at a time, always",
				dir, writerLockName)
		}
		return nil, fmt.Errorf("gateway: taking the writer lock: %w", err)
	}
	return f, nil
}

// HandoffRequest is a standby asking the active slot for the journal. Release answers it once
// the journal is closed; Refuse answers it with why not. Either closes the conversation.
type HandoffRequest struct {
	Slot string
	conn net.Conn
	srv  *HandoffServer
}

// Release tells the standby the journal is its: where the log ended, so it can check the log
// it opens against what this process last wrote, and engineSocket, this process's own engine
// link as it actually stands (CLO-176), so the standby can switch to it instead of trusting
// its own configured socket order, which is exactly what stranded a fresh gateway slot on a
// retired engine slot on 2026-09-03.
func (r HandoffRequest) Release(pos journal.Position, engineSocket string) error {
	defer r.done()
	return writeMsg(r.conn, handoffMsg{Type: "released", Seq: pos.Seq, Segment: pos.Segment, Offset: pos.Offset, EngineSocket: engineSocket})
}

// Refuse tells the standby it does not get the journal, and why.
func (r HandoffRequest) Refuse(err error) {
	defer r.done()
	_ = writeMsg(r.conn, handoffMsg{Type: "refused", Error: err.Error()})
}

func (r HandoffRequest) done() {
	r.conn.Close()
	r.srv.mu.Lock()
	if r.srv.standby == r.conn {
		r.srv.standby, r.srv.standbySlot = nil, ""
	}
	r.srv.mu.Unlock()
}

// HandoffServer is the active slot's end of the protocol: it listens on the handoff socket,
// holds at most one attached standby, and hands its request to whoever owns the drain.
type HandoffServer struct {
	ln  net.Listener
	log func(string, ...any)

	mu          sync.Mutex
	standby     net.Conn
	standbySlot string
	closed      bool
	requests    chan HandoffRequest
}

// ListenHandoff opens the handoff socket at path, replacing a stale file (the previous active
// slot's, gone with it), and serves it until Close.
func ListenHandoff(path string, log func(string, ...any)) (*HandoffServer, error) {
	if log == nil {
		log = func(string, ...any) {}
	}
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		return nil, err
	}
	ln, err := net.Listen("unix", path)
	if err != nil {
		return nil, fmt.Errorf("gateway handoff: listening on %s: %w", path, err)
	}
	// Never unlink the path on Close. The slot that just took the journal listens on this
	// same path before the old slot has exited, and Go's default of unlinking on Close would
	// have the old slot's exit delete the NEW slot's socket file: the next standby then finds
	// nobody, decides it is the active slot, meets the writer lock, and crash loops (sandbox-1,
	// 2026-09-04 16:15, the first handoff on the box). The next ListenHandoff removes whatever
	// is at the path, which is the only cleanup a stale file needs.
	if ul, ok := ln.(*net.UnixListener); ok {
		ul.SetUnlinkOnClose(false)
	}
	s := &HandoffServer{ln: ln, log: log, requests: make(chan HandoffRequest, 1)}
	go s.serve()
	return s, nil
}

// Requests delivers a standby's request for the journal. At most one is ever pending: a
// second standby is refused while the first is attached.
func (s *HandoffServer) Requests() <-chan HandoffRequest { return s.requests }

// Standby names the attached standby's slot, or "" when none is attached.
func (s *HandoffServer) Standby() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.standbySlot
}

// Addr is the socket path.
func (s *HandoffServer) Addr() string { return s.ln.Addr().String() }

// Close stops listening and drops an attached standby that has not asked yet. A request
// already delivered stays answerable through Release or Refuse.
func (s *HandoffServer) Close() {
	s.mu.Lock()
	s.closed = true
	c := s.standby
	s.mu.Unlock()
	s.ln.Close()
	if c != nil {
		_ = writeMsg(c, handoffMsg{Type: "refused", Error: "the active slot is stopping"})
		c.Close()
	}
}

func (s *HandoffServer) serve() {
	for {
		conn, err := s.ln.Accept()
		if err != nil {
			return
		}
		go s.talk(conn)
	}
}

// talk is one standby's conversation: a hello, then a request; the request goes to the drain
// owner and the conversation ends with its Release or Refuse. Anything else ends it here.
func (s *HandoffServer) talk(conn net.Conn) {
	r := bufio.NewReader(conn)
	hello, err := readMsg(r)
	if err != nil || hello.Type != "standby" {
		conn.Close()
		return
	}
	s.mu.Lock()
	if s.closed || s.standby != nil {
		other := s.standbySlot
		s.mu.Unlock()
		_ = writeMsg(conn, handoffMsg{Type: "refused", Error: fmt.Sprintf("a standby (%s) is already attached to this slot", other)})
		conn.Close()
		return
	}
	s.standby, s.standbySlot = conn, hello.Slot
	s.mu.Unlock()
	s.log("gateway handoff: slot %s attached as standby", hello.Slot)
	req, err := readMsg(r)
	if err != nil || req.Type != "request" {
		s.mu.Lock()
		if s.standby == conn {
			s.standby, s.standbySlot = nil, ""
		}
		s.mu.Unlock()
		conn.Close()
		if err == nil {
			s.log("gateway handoff: slot %s sent %q instead of a request; detached", hello.Slot, req.Type)
		} else {
			s.log("gateway handoff: slot %s went away before asking: %v", hello.Slot, err)
		}
		return
	}
	select {
	case s.requests <- HandoffRequest{Slot: hello.Slot, conn: conn, srv: s}:
	default:
		_ = writeMsg(conn, handoffMsg{Type: "refused", Error: "a handoff is already in progress"})
		conn.Close()
	}
}

// HandoffClient is the standby's end: attached to the active slot, ready to ask.
type HandoffClient struct {
	conn net.Conn
	r    *bufio.Reader
	path string
}

// DialHandoff attaches to the active slot at path as slot. It answers (nil, nil) when nobody
// listens there (no file, or a file nobody accepts on): this process is then the active slot.
// Any other failure is an error, because a handoff socket that exists and misbehaves is not a
// reason to start writing.
func DialHandoff(path, slot string) (*HandoffClient, error) {
	conn, err := net.DialTimeout("unix", path, 2*time.Second)
	if err != nil {
		if stderrors.Is(err, os.ErrNotExist) || stderrors.Is(err, syscall.ENOENT) || stderrors.Is(err, syscall.ECONNREFUSED) {
			return nil, nil
		}
		return nil, fmt.Errorf("gateway handoff: dialing %s: %w", path, err)
	}
	if err := writeMsg(conn, handoffMsg{Type: "standby", Slot: slot}); err != nil {
		conn.Close()
		return nil, fmt.Errorf("gateway handoff: attaching to %s: %w", path, err)
	}
	return &HandoffClient{conn: conn, r: bufio.NewReader(conn), path: path}, nil
}

// Request asks the active slot for the journal and waits for its answer, at most deadline.
// The position it returns is where the old slot's log ended; Activate checks it. The second
// return is the engine socket the releasing slot was actually linked to (CLO-176); empty
// means an older peer that never named one, and the caller falls back to its own configured
// socket order, exactly as it did before this field existed.
func (c *HandoffClient) Request(deadline time.Duration) (journal.Position, string, error) {
	if err := writeMsg(c.conn, handoffMsg{Type: "request"}); err != nil {
		return journal.Position{}, "", fmt.Errorf("gateway handoff: asking %s for the journal: %w", c.path, err)
	}
	c.conn.SetReadDeadline(time.Now().Add(deadline))
	m, err := readMsg(c.r)
	if err != nil {
		if ne, ok := err.(net.Error); ok && ne.Timeout() {
			return journal.Position{}, "", fmt.Errorf("gateway handoff: the active slot did not release the journal inside %s", deadline)
		}
		return journal.Position{}, "", fmt.Errorf("gateway handoff: the active slot went away before releasing the journal: %w", err)
	}
	switch m.Type {
	case "released":
		return journal.Position{Segment: m.Segment, Offset: m.Offset, Seq: m.Seq}, m.EngineSocket, nil
	case "refused":
		return journal.Position{}, "", fmt.Errorf("gateway handoff: the active slot refused: %s", m.Error)
	}
	return journal.Position{}, "", fmt.Errorf("gateway handoff: the active slot answered %q", m.Type)
}

// Close detaches. A standby that closes before asking is simply gone; the active slot notices.
func (c *HandoffClient) Close() { c.conn.Close() }

// SetHandoffHeld records what the handoff that made this slot the writer cost its clients:
// how long the writes it accepted as a standby were held before Activate let them through.
// main.go measures it around Request and Activate, since the wait spans both.
func (g *Gateway) SetHandoffHeld(d time.Duration) { g.handoffHeld.Store(int64(d)) }

// registerHandoffGauges puts the last handoff's cost on /metrics (CLO-186): the number a
// dashboard reads after a gateway deploy instead of two log lines. Sampled only on a slot that
// took the journal from another; a slot active from the start publishes nothing.
func (g *Gateway) registerHandoffGauges() {
	g.metrics.AddGauge("clobber_gateway_handoff_held_seconds",
		"How long this gateway slot held writes while it waited for the journal in the writer handoff that made it the active slot: the client-visible cost of the last gateway deploy. Absent on a slot that was active from the start.",
		func() []Sample {
			d := g.handoffHeld.Load()
			if d == 0 {
				return nil
			}
			return []Sample{{Value: time.Duration(d).Seconds()}}
		})
}
