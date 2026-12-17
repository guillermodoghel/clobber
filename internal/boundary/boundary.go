// Package boundary is the wire between the gateway and the engine: what the gateway asks, what
// the engine answers, and the order both are promised in.
//
// It exists because the journal is already the boundary (DECISIONS, "El journal ya es el borde",
// 2026-09-02): the gateway stamps a command, journals it and only then hands it to the engine,
// and the engine is a pure consumer of that log. This package makes the hand-off a connection
// instead of a channel, so the engine can live in its own process (CLO-98). The design of record
// is docs/gateway-engine-split.md, "The return path, sketched".
//
// Two ordered streams over one net.Conn:
//
//	gateway ---> engine   commands, each with the journal seq the gateway assigned, and queries
//	gateway <--- engine   per command, its events and then its ack; and, in line, each query's
//	                      response
//
// The ack is a record IN the event stream, not a separate reply, so "the feed sees a command's
// events before the submitter sees its ack" holds by construction, exactly as gateway.Cell.loop
// holds it today with a fixed order on one goroutine. The engine side answers one record at a
// time, in the order they arrive, so a query that follows a command answers after that
// command's ack: a gateway reads its own writes.
//
// The transport is a net.Conn and nothing narrower: a Unix domain socket on one box today, TCP
// with mTLS between boxes when the hub exists, with no change to a record. Every record is a
// length prefixed frame whose body is written and read with internal/wire, the same primitives
// and the same rules as the journal and the snapshot: fields are appended and never reordered,
// tags keep their numbers forever, and a decoder that meets a tag it does not know refuses.
// Commands cross as journal.EncodeCommand bytes and events as engine.EncodeEvent bytes,
// untouched, so the wire format IS the journal format.
//
// The one thing built here that the stream decoder in internal/wire does not give is the frame.
// That decoder refills in bounded windows and asks for ten bytes before it will decode a varint,
// which is right for a file and blocks forever on a socket whose peer has sent a short record
// and is waiting for the answer. So a record is framed by a fixed four byte length, read with
// io.ReadFull, and its body is decoded in slice mode, where every guard the format has (counts
// against bytes remaining, trailing bytes refused) applies to each record on its own.
//
// Version surface. During a deploy an old gateway talks to a new engine (the door is never
// newer than what is behind it), so this protocol is a compatibility contract, and the handshake
// at connect is where a mismatch is caught: one Hello each way before any record, refused with a
// reason a person can act on rather than discovered mid-stream.
package boundary

import (
	"context"
	"errors"
	"fmt"

	"github.com/clobberhq/clobber/engine"
)

const (
	// ProtocolVersion is what this build speaks. It changes only when a record's meaning changes
	// in a way that appending a field cannot express, which the rules above exist to avoid.
	ProtocolVersion uint64 = 1
	// ProtocolMin is the oldest gateway an engine at ProtocolVersion still understands.
	ProtocolMin uint64 = 1

	magic       = "clobber/boundary"
	roleGateway = "gateway"
	roleEngine  = "engine"
)

// QueryKind names a typed read. The numbers are a registry: assigned once, in this package, and
// kept forever. The typed reads of gateway/*_wire.go get theirs when the process split wires
// them (CLO-133); until then the only kind is the one the boundary answers itself.
type QueryKind uint64

const (
	// QueryPing answers with its own payload, from the boundary itself, in line with the acks
	// around it. It is the probe that says "the connection is up and ordered", and it is how the
	// tests observe ordering without an engine.
	QueryPing QueryKind = 1
)

// Engine is what the boundary carries: the engine side of the split, as the gateway sees it.
// gateway.Cell satisfies Submit today; the socket client satisfies both from the other side of
// a connection.
type Engine interface {
	// Submit applies one journaled command and returns its events, or its refusal. The command
	// carries its journal seq; the engine assigns nothing.
	Submit(ctx context.Context, cmd engine.Command) ([]engine.Event, error)
	// Query answers one typed read: the kind names the request, the payload is its encoding,
	// and the answer is the response's encoding.
	Query(ctx context.Context, kind QueryKind, payload []byte) ([]byte, error)
}

// Submitter is the half of Engine that gateway.Cell already implements.
type Submitter interface {
	Submit(ctx context.Context, cmd engine.Command) ([]engine.Event, error)
}

// QueryFunc dispatches a typed read to whatever answers it.
type QueryFunc func(ctx context.Context, kind QueryKind, payload []byte) ([]byte, error)

// InProcess is the boundary with no process behind it: the engine in this address space,
// reached directly, byte for byte what every caller gets today. Queries may be nil, in which
// case only QueryPing is answered.
type InProcess struct {
	Submitter
	Queries QueryFunc
}

func (p InProcess) Query(ctx context.Context, kind QueryKind, payload []byte) ([]byte, error) {
	return answerQuery(ctx, p.Queries, kind, payload)
}

// answerQuery is the one dispatch both sides share: the ping is the boundary's own, everything
// else is the engine's.
func answerQuery(ctx context.Context, q QueryFunc, kind QueryKind, payload []byte) ([]byte, error) {
	if kind == QueryPing {
		return append([]byte{}, payload...), nil
	}
	if q == nil {
		return nil, &UnknownQueryError{Kind: kind}
	}
	return q(ctx, kind, payload)
}

// UnknownQueryError is the refusal for a kind nobody registered: the decoder-side twin of "an
// unknown event kind refuses to guess".
type UnknownQueryError struct{ Kind QueryKind }

func (e *UnknownQueryError) Error() string {
	return fmt.Sprintf("boundary: unknown query kind %d", e.Kind)
}

// Hello is what each side says at connect, before any record.
type Hello struct {
	Protocol  uint64
	Behaviour uint32
	Role      string
	// Accepted is the engine's verdict on the gateway's Hello; a gateway always says true.
	Accepted bool
	Reason   string
}

// HandshakeError is a connect refused at the version handshake, with both versions and the
// reason the engine gave.
type HandshakeError struct {
	Ours, Theirs uint64
	Reason       string
}

func (e *HandshakeError) Error() string {
	return fmt.Sprintf("boundary: handshake refused (ours %d, theirs %d): %s", e.Ours, e.Theirs, e.Reason)
}

// accept is the engine's rule for a gateway's Hello. An empty reason is acceptance.
func accept(h Hello) string {
	switch {
	case h.Role != roleGateway:
		return fmt.Sprintf("the peer says it is %q, and only a gateway connects here", h.Role)
	case h.Protocol > ProtocolVersion:
		return fmt.Sprintf("the gateway speaks protocol %d and this engine understands up to %d: "+
			"deploy the engine first, the door is never newer than what is behind it", h.Protocol, ProtocolVersion)
	case h.Protocol < ProtocolMin:
		return fmt.Sprintf("the gateway speaks protocol %d and this engine needs at least %d: "+
			"deploy both", h.Protocol, ProtocolMin)
	}
	return ""
}

var (
	// ErrDisconnected is what every call in flight gets when the connection dies under it.
	ErrDisconnected = errors.New("boundary: the engine connection is gone")
	// ErrProtocol means the peer sent something this build cannot read: a tag it does not know,
	// a record out of place, a frame that does not fit. The connection closes, never guesses.
	ErrProtocol = errors.New("boundary: protocol violation")
	// ErrClosed is ErrDisconnected's polite twin: the owner closed the client.
	ErrClosed = errors.New("boundary: the client is closed")
)
