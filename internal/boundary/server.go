package boundary

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"sync"
	"time"

	"github.com/clobberhq/clobber/engine"
	"github.com/clobberhq/clobber/journal"
)

// ListenUnix listens on a Unix domain socket path, replacing a socket file a previous
// incarnation left behind: a bound path outlives its process and the kernel does not clean it.
// Two engine slots (CLO-142) listen on two paths, so replacing the file at this path never
// takes a live listener's address.
//
// TLS is not built. When it is, it is net.Listen("tcp", ...) wrapped with tls.NewListener and
// the server config cmd/clobberd/certs.go's routerListenerTLS builds, with
// RequireAndVerifyClientCert, so a gateway without a leaf the cell CA signed never completes
// the TLS handshake and never reaches the one below. Same Serve, same records.
func ListenUnix(path string) (net.Listener, error) {
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		return nil, err
	}
	return net.Listen("unix", path)
}

// Serve answers gateways on ln until ln is closed, one goroutine per connection. It returns nil
// when the listener closes and the accept error otherwise. Connections outlive the listener:
// closing ln stops new gateways, it does not cut the ones talking. NewServer is the shape that
// can also stop the ones talking, between records.
func Serve(ln net.Listener, eng Engine) error {
	return NewServer(eng).Serve(ln)
}

// ServeConn runs the engine side of one connection to completion and closes it. See
// Server.ServeConn for the ordering argument.
func ServeConn(conn net.Conn, eng Engine) error {
	return NewServer(eng).ServeConn(conn)
}

// Server is the engine side of the boundary with a stop that respects records. Every
// connection it serves is registered, and Shutdown ends each one between two records rather
// than in the middle of one: a command the loop has read is applied, its events and its ack
// are written, and only then does the loop notice it was asked to stop. That is what makes a
// planned engine restart lose no ack: the gateway resends what was on the wire and unread, and
// nothing it sent was half answered.
type Server struct {
	eng Engine

	mu     sync.Mutex
	conns  map[net.Conn]struct{}
	lns    map[net.Listener]struct{}
	closed bool
	wg     sync.WaitGroup
}

// NewServer wraps an engine as a boundary server.
func NewServer(eng Engine) *Server {
	return &Server{eng: eng, conns: map[net.Conn]struct{}{}, lns: map[net.Listener]struct{}{}}
}

// Serve accepts on ln until ln is closed or Shutdown runs. It returns nil when the listener
// closes and the accept error otherwise.
func (s *Server) Serve(ln net.Listener) error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		ln.Close()
		return nil
	}
	s.lns[ln] = struct{}{}
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		delete(s.lns, ln)
		s.mu.Unlock()
	}()
	for {
		conn, err := ln.Accept()
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				return nil
			}
			return err
		}
		go func() { _ = s.ServeConn(conn) }()
	}
}

// Shutdown stops accepting, asks every live connection's loop to stop at its next record
// boundary, and waits up to wait for the loops to finish. A loop that is mid record (applying a
// command, writing its events) finishes that record first; a loop blocked reading is released
// by a read deadline and returns without reading anything more. Connections still open after
// the wait are closed regardless.
func (s *Server) Shutdown(wait time.Duration) {
	s.mu.Lock()
	s.closed = true
	for ln := range s.lns {
		ln.Close()
	}
	for conn := range s.conns {
		_ = conn.SetReadDeadline(time.Now())
	}
	s.mu.Unlock()

	done := make(chan struct{})
	go func() { s.wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(wait):
	}
	s.mu.Lock()
	for conn := range s.conns {
		conn.Close()
	}
	s.mu.Unlock()
}

// ServeConn runs the engine side of one connection to completion and closes it. It is one
// sequential loop: a record in, its answer out in full, then the next record. That is the whole
// ordering argument: a command's events go out, then its ack, before anything that arrived
// after the command is even read, and a query that followed a command is answered after that
// command's ack. Nothing here reorders, because nothing here is concurrent.
//
// The writes are synchronous, and that is the right shape for the no-drop rule rather than a
// gap in it. The goroutine that blocks on a full socket is this one, never the engine's: the
// engine goroutine hands each command's answer to a buffered reply channel and moves on, so a
// gateway that stops reading stalls this loop, which stalls the gateway's own sender, which
// fills the gateway's bounded pending queue, which stops the journal from admitting more. That
// is backpressure all the way to the HTTP caller and it drops nothing; the engine keeps
// answering the snapshotter and every other connection meanwhile. What the rule forbids, an
// engine goroutine waiting on a subscriber's buffer, cannot happen here by construction.
func (s *Server) ServeConn(conn net.Conn) error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		conn.Close()
		return nil
	}
	s.conns[conn] = struct{}{}
	s.wg.Add(1)
	s.mu.Unlock()
	defer func() {
		conn.Close()
		s.mu.Lock()
		delete(s.conns, conn)
		s.mu.Unlock()
		s.wg.Done()
	}()

	body, err := readFrame(conn)
	if err != nil {
		return fmt.Errorf("boundary: reading the gateway's hello: %w", err)
	}
	rec, err := decodeRecord(body)
	if err != nil {
		return err
	}
	if rec.tag != tagHello {
		return fmt.Errorf("%w: the gateway's first record is %d, not a hello", ErrProtocol, rec.tag)
	}
	reason := accept(rec.hello)
	reply := Hello{
		Protocol:  ProtocolVersion,
		Behaviour: engine.BehaviourVersion,
		Role:      roleEngine,
		Accepted:  reason == "",
		Reason:    reason,
	}
	if _, err := conn.Write(helloFrame(reply)); err != nil {
		return fmt.Errorf("boundary: sending hello: %w", err)
	}
	if reason != "" {
		return &HandshakeError{Ours: ProtocolVersion, Theirs: rec.hello.Protocol, Reason: reason}
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	for {
		body, err := readFrame(conn)
		if err != nil {
			if errors.Is(err, io.EOF) || errors.Is(err, net.ErrClosed) || errors.Is(err, os.ErrDeadlineExceeded) {
				return nil
			}
			return err
		}
		rec, err := decodeRecord(body)
		if err != nil {
			return err
		}
		switch rec.tag {
		case tagCommand:
			cmd, err := journal.DecodeCommand(rec.payload)
			if err != nil {
				return fmt.Errorf("%w: command at seq %d: %v", ErrProtocol, rec.seq, err)
			}
			if cmd.Seq != rec.seq {
				return fmt.Errorf("%w: the envelope says seq %d and the command says %d", ErrProtocol, rec.seq, cmd.Seq)
			}
			events, refusal := s.eng.Submit(ctx, cmd)
			for _, ev := range events {
				payload, err := engine.EncodeEvent(nil, ev)
				if err != nil {
					return err
				}
				if _, err := conn.Write(eventFrame(rec.seq, payload)); err != nil {
					return err
				}
			}
			if _, err := conn.Write(ackFrame(rec.seq, uint64(len(events)), refusal)); err != nil {
				return err
			}
		case tagQuery:
			out, failure := answerQuery(ctx, s.eng.Query, rec.kind, rec.payload)
			if _, err := conn.Write(responseFrame(rec.id, out, failure)); err != nil {
				return err
			}
		default:
			return fmt.Errorf("%w: record %d has no business on the upstream", ErrProtocol, rec.tag)
		}
	}
}
