package boundary

import (
	"bytes"
	"context"
	stderrors "errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"testing/iotest"
	"time"

	"github.com/clobberhq/clobber/engine"
	"github.com/clobberhq/clobber/errors"
	"github.com/clobberhq/clobber/journal"
)

// fakeEngine is the engine side without an engine: two events per accepted command, a refusal
// for one tenant, and a second query kind next to the boundary's own ping. It is deterministic,
// so two of them fed the same commands produce the same bytes, which is what the equivalence
// test leans on.
type fakeEngine struct {
	mu      sync.Mutex
	seq     map[engine.TenantID]uint64
	applied []uint64
	delay   time.Duration
}

func newFake() *fakeEngine { return &fakeEngine{seq: map[engine.TenantID]uint64{}} }

const queryEcho QueryKind = 2

func (f *fakeEngine) Submit(_ context.Context, cmd engine.Command) ([]engine.Event, error) {
	time.Sleep(f.delay)
	f.mu.Lock()
	defer f.mu.Unlock()
	f.applied = append(f.applied, cmd.Seq)
	if cmd.Tenant == "refuse" {
		return nil, errors.New(errors.CodeInvalidRequest, "refused on purpose").WithParam("account")
	}
	ca, ok := cmd.Body.(engine.CreateAccount)
	if !ok {
		return nil, fmt.Errorf("the fake engine only creates accounts")
	}
	var out []engine.Event
	for i := 0; i < 2; i++ {
		f.seq[cmd.Tenant]++
		out = append(out, engine.Event{
			Seq: f.seq[cmd.Tenant], Tenant: cmd.Tenant, Cause: cmd.ID, At: cmd.IssuedAt,
			Body: engine.AccountCreated{Account: ca.Account, Reference: fmt.Sprintf("%s#%d", ca.Reference, i)},
		})
	}
	return out, nil
}

func (f *fakeEngine) Query(_ context.Context, kind QueryKind, payload []byte) ([]byte, error) {
	if kind == queryEcho {
		return append([]byte("echo:"), payload...), nil
	}
	return nil, &UnknownQueryError{Kind: kind}
}

func command(seq uint64, tenant string) engine.Command {
	return engine.Command{
		Seq:      seq,
		Tenant:   engine.TenantID(tenant),
		IssuedAt: 1_756_000_000_000_000_000 + int64(seq),
		ID:       engine.CommandID(fmt.Sprintf("cmd_%d", seq)),
		Body:     engine.CreateAccount{Account: engine.AccountID(fmt.Sprintf("acc_%d", seq)), Reference: "ref"},
	}
}

// socketServer starts Serve on a Unix socket in a short temp path (macOS caps socket paths at
// 104 bytes, and t.TempDir is longer than that) and returns the path.
func socketServer(t *testing.T, eng Engine) string {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "bnd")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	path := filepath.Join(dir, "engine.sock")
	ln, err := ListenUnix(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() { _ = Serve(ln, eng) }()
	return path
}

func dial(t *testing.T, path string) *Client {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c, err := DialUnix(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	return c
}

// rawGateway is a test speaking the protocol by hand over one end of a net.Pipe, so the
// downstream can be inspected record by record instead of through the client.
type rawGateway struct {
	t    *testing.T
	conn net.Conn
	r    io.Reader
}

func newRawGateway(t *testing.T, eng Engine, oneByteAtATime bool) *rawGateway {
	t.Helper()
	server, client := net.Pipe()
	go func() { _ = ServeConn(server, eng) }()
	t.Cleanup(func() { client.Close() })
	g := &rawGateway{t: t, conn: client, r: client}
	if oneByteAtATime {
		g.r = iotest.OneByteReader(client)
	}
	g.send(helloFrame(Hello{Protocol: ProtocolVersion, Behaviour: engine.BehaviourVersion, Role: roleGateway, Accepted: true}))
	if rec := g.next(); rec.tag != tagHello || !rec.hello.Accepted {
		t.Fatalf("handshake: %+v", rec)
	}
	return g
}

func (g *rawGateway) send(f []byte) {
	g.t.Helper()
	if _, err := g.conn.Write(f); err != nil {
		g.t.Fatal(err)
	}
}

func (g *rawGateway) next() record {
	g.t.Helper()
	body, err := readFrame(g.r)
	if err != nil {
		g.t.Fatal(err)
	}
	rec, err := decodeRecord(body)
	if err != nil {
		g.t.Fatal(err)
	}
	return rec
}

func (g *rawGateway) sendCommand(cmd engine.Command) {
	g.t.Helper()
	payload, err := journal.EncodeCommand(nil, cmd)
	if err != nil {
		g.t.Fatal(err)
	}
	// net.Pipe is synchronous: this write returns once the server has read the whole frame,
	// which it does before it writes anything back, so the command is on the far side, in
	// order, when this returns. A query sent after it has to go on a goroutine, because the
	// server does not read it until the command's events and ack have been read here.
	g.send(commandFrame(cmd.Seq, payload))
}

// The downstream, record by record: a command's events, then its ack, and nothing of the next
// command before that ack. A refusal is an ack with no events in front of it. A query sent
// after a command answers after that command's ack.
func TestEventsArriveBeforeTheAck(t *testing.T) {
	g := newRawGateway(t, newFake(), false)

	g.sendCommand(command(7, "t_1"))
	for i := 0; i < 2; i++ {
		rec := g.next()
		if rec.tag != tagEvent || rec.seq != 7 {
			t.Fatalf("record %d: want an event for seq 7, got tag %d seq %d", i, rec.tag, rec.seq)
		}
		ev, err := engine.DecodeEvent(rec.payload)
		if err != nil {
			t.Fatal(err)
		}
		if ev.Cause != "cmd_7" || ev.Seq != uint64(i+1) {
			t.Fatalf("event %d: %+v", i, ev)
		}
	}
	ack := g.next()
	if ack.tag != tagAck || ack.seq != 7 || ack.count != 2 || ack.err != nil {
		t.Fatalf("want a clean ack for seq 7 counting 2 events, got %+v", ack)
	}

	g.sendCommand(command(8, "refuse"))
	ack = g.next()
	if ack.tag != tagAck || ack.seq != 8 || ack.count != 0 {
		t.Fatalf("want an ack with no events for the refused seq 8, got %+v", ack)
	}
	if errors.CodeOf(ack.err) != errors.CodeInvalidRequest {
		t.Fatalf("refusal crossed as %v", ack.err)
	}
	var ce *errors.Error
	if !stderrors.As(ack.err, &ce) || ce.Param != "account" || ce.Message != "refused on purpose" {
		t.Fatalf("refusal lost its fields: %+v", ce)
	}

	// A command and then a query, sent back to back: the query answers after the ack.
	g.sendCommand(command(9, "t_1"))
	go g.send(queryFrame(41, QueryPing, []byte("ping")))
	tags := []uint64{}
	for i := 0; i < 4; i++ {
		rec := g.next()
		tags = append(tags, rec.tag)
		if rec.tag == tagResponse {
			if rec.id != 41 || string(rec.payload) != "ping" || rec.err != nil {
				t.Fatalf("ping came back as %+v", rec)
			}
		}
	}
	want := []uint64{tagEvent, tagEvent, tagAck, tagResponse}
	if fmt.Sprint(tags) != fmt.Sprint(want) {
		t.Fatalf("downstream order %v, want %v", tags, want)
	}
}

// The worst legal reader, one byte per call, against the framing: what a socket may hand a
// reader at any chunking, the frame reader reassembles.
func TestOneByteReaderReassemblesEveryFrame(t *testing.T) {
	g := newRawGateway(t, newFake(), true)
	g.sendCommand(command(3, "t_1"))
	got := []string{}
	for i := 0; i < 3; i++ {
		rec := g.next()
		switch rec.tag {
		case tagEvent:
			ev, err := engine.DecodeEvent(rec.payload)
			if err != nil {
				t.Fatal(err)
			}
			got = append(got, fmt.Sprintf("event %d %s", ev.Seq, ev.Body.(engine.AccountCreated).Reference))
		case tagAck:
			got = append(got, fmt.Sprintf("ack %d/%d", rec.seq, rec.count))
		}
	}
	want := "event 1 ref#0, event 2 ref#1, ack 3/2"
	if s := strings.Join(got, ", "); s != want {
		t.Fatalf("got %q, want %q", s, want)
	}
	go g.send(queryFrame(1, queryEcho, []byte("x")))
	if rec := g.next(); rec.tag != tagResponse || string(rec.payload) != "echo:x" {
		t.Fatalf("echo through one-byte reads: %+v", rec)
	}
}

// A mismatch is caught at connect, with a reason that says what to deploy, and no record ever
// follows a refused hello.
func TestHandshakeRefusesAVersionMismatch(t *testing.T) {
	cases := []struct {
		name  string
		hello Hello
		want  string
	}{
		{"gateway newer than the engine", Hello{Protocol: ProtocolVersion + 1, Role: roleGateway, Accepted: true}, "deploy the engine first"},
		{"gateway older than the engine reads", Hello{Protocol: ProtocolMin - 1, Role: roleGateway, Accepted: true}, "deploy both"},
		{"not a gateway at all", Hello{Protocol: ProtocolVersion, Role: "feed", Accepted: true}, "only a gateway connects here"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			server, client := net.Pipe()
			serverErr := make(chan error, 1)
			go func() { serverErr <- ServeConn(server, newFake()) }()
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_, err := dialAs(ctx, client, tc.hello, Hooks{})
			var he *HandshakeError
			if !stderrors.As(err, &he) {
				t.Fatalf("want a HandshakeError, got %v", err)
			}
			if he.Theirs != ProtocolVersion || he.Ours != tc.hello.Protocol || !strings.Contains(he.Reason, tc.want) {
				t.Fatalf("handshake error %+v, want reason containing %q", he, tc.want)
			}
			if err := <-serverErr; !stderrors.As(err, &he) {
				t.Fatalf("the engine side did not record the refusal: %v", err)
			}
		})
	}

	t.Run("matching versions connect", func(t *testing.T) {
		c := dial(t, socketServer(t, newFake()))
		if p := c.Peer(); p.Protocol != ProtocolVersion || p.Role != roleEngine || p.Behaviour != engine.BehaviourVersion {
			t.Fatalf("peer hello %+v", p)
		}
	})
}

// The same commands through the in-process boundary and through the socket give the same
// events, byte for byte, and the same refusals, field for field.
func TestSocketMatchesInProcess(t *testing.T) {
	local := InProcess{Submitter: newFake(), Queries: newFake().Query}
	remote := dial(t, socketServer(t, newFake()))
	ctx := context.Background()

	for seq := uint64(1); seq <= 30; seq++ {
		tenant := "t_1"
		if seq%5 == 0 {
			tenant = "refuse"
		}
		cmd := command(seq, tenant)
		lev, lerr := local.Submit(ctx, cmd)
		rev, rerr := remote.Submit(ctx, cmd)
		lb, _ := engine.EncodeEvents(lev)
		rb, _ := engine.EncodeEvents(rev)
		if !bytes.Equal(lb, rb) {
			t.Fatalf("seq %d: events differ\n local %x\nremote %x", seq, lb, rb)
		}
		if (lerr == nil) != (rerr == nil) {
			t.Fatalf("seq %d: local err %v, remote err %v", seq, lerr, rerr)
		}
		if lerr != nil {
			var le, re *errors.Error
			stderrors.As(lerr, &le)
			stderrors.As(rerr, &re)
			if le == nil || re == nil || *le != *re {
				t.Fatalf("seq %d: refusal differs: %+v vs %+v", seq, le, re)
			}
		}
	}

	for _, kind := range []QueryKind{QueryPing, queryEcho, 3} {
		lp, lerr := local.Query(ctx, kind, []byte("payload"))
		rp, rerr := remote.Query(ctx, kind, []byte("payload"))
		if !bytes.Equal(lp, rp) || (lerr == nil) != (rerr == nil) {
			t.Fatalf("query %d: local (%q, %v) remote (%q, %v)", kind, lp, lerr, rp, rerr)
		}
		if kind == 3 && !strings.Contains(rerr.Error(), "unknown query kind 3") {
			t.Fatalf("the unknown kind crossed as %v", rerr)
		}
	}
}

// Many submitters at once: every ack reaches the goroutine that sent the command, with that
// command's events and nobody else's, and the engine saw every command exactly once.
func TestConcurrentSubmitsKeepTheirAcks(t *testing.T) {
	fake := newFake()
	c := dial(t, socketServer(t, fake))
	const workers, per = 8, 30
	var wg sync.WaitGroup
	fail := make(chan string, workers*per)
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for i := 0; i < per; i++ {
				cmd := command(uint64(w*1000+i+1), fmt.Sprintf("t_%d", w))
				events, err := c.Submit(context.Background(), cmd)
				if err != nil {
					fail <- fmt.Sprintf("seq %d: %v", cmd.Seq, err)
					return
				}
				if len(events) != 2 || events[0].Cause != cmd.ID || events[1].Cause != cmd.ID {
					fail <- fmt.Sprintf("seq %d: got someone else's events: %+v", cmd.Seq, events)
					return
				}
				if i%7 == 0 {
					if out, err := c.Query(context.Background(), QueryPing, []byte(cmd.ID)); err != nil || string(out) != string(cmd.ID) {
						fail <- fmt.Sprintf("ping after seq %d: %q %v", cmd.Seq, out, err)
						return
					}
				}
			}
		}(w)
	}
	wg.Wait()
	close(fail)
	for f := range fail {
		t.Error(f)
	}
	fake.mu.Lock()
	defer fake.mu.Unlock()
	seen := map[uint64]bool{}
	for _, s := range fake.applied {
		if seen[s] {
			t.Fatalf("seq %d applied twice", s)
		}
		seen[s] = true
	}
	if len(seen) != workers*per {
		t.Fatalf("engine applied %d commands, want %d", len(seen), workers*per)
	}
}

// A connection that dies fails the calls in flight with the reason, and every call after it
// without touching the wire. A command without a seq, or with one already in flight, never
// reaches the wire at all.
func TestDisconnectFailsEveryWaiter(t *testing.T) {
	slow := newFake()
	slow.delay = 150 * time.Millisecond
	server, client := net.Pipe()
	go func() { _ = ServeConn(server, slow) }()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c, err := Dial(ctx, client)
	if err != nil {
		t.Fatal(err)
	}

	if _, err := c.Submit(context.Background(), engine.Command{Tenant: "t_1", Body: engine.CreateAccount{}}); err == nil ||
		!strings.Contains(err.Error(), "has none") {
		t.Fatalf("a command without a seq went through: %v", err)
	}

	result := make(chan error, 1)
	go func() {
		_, err := c.Submit(context.Background(), command(5, "t_1"))
		result <- err
	}()
	time.Sleep(30 * time.Millisecond)
	if _, err := c.Submit(context.Background(), command(5, "t_1")); err == nil || !strings.Contains(err.Error(), "already in flight") {
		t.Fatalf("a duplicate seq went through: %v", err)
	}
	server.Close()

	select {
	case err := <-result:
		if !stderrors.Is(err, ErrDisconnected) {
			t.Fatalf("the waiter got %v, want ErrDisconnected", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the waiter never heard the connection die")
	}
	select {
	case <-c.Done():
	case <-time.After(time.Second):
		t.Fatal("Done never closed")
	}
	if _, err := c.Submit(context.Background(), command(6, "t_1")); !stderrors.Is(err, ErrDisconnected) {
		t.Fatalf("a submit after the death got %v", err)
	}
	if _, err := c.Query(context.Background(), QueryPing, nil); !stderrors.Is(err, ErrDisconnected) {
		t.Fatalf("a query after the death got %v", err)
	}
	if !stderrors.Is(c.Err(), ErrDisconnected) {
		t.Fatalf("Err() is %v", c.Err())
	}
}

// Close is the polite death: the same failure path, ErrClosed as the reason.
func TestCloseFailsWithErrClosed(t *testing.T) {
	c := dial(t, socketServer(t, newFake()))
	if _, err := c.Submit(context.Background(), command(1, "t_1")); err != nil {
		t.Fatal(err)
	}
	c.Close()
	if _, err := c.Submit(context.Background(), command(2, "t_1")); !stderrors.Is(err, ErrClosed) {
		t.Fatalf("after Close: %v", err)
	}
}

// The framing refuses what cannot be a record: an empty frame, a frame past the ceiling, a
// truncated body, a tag nobody assigned, and bytes after the last field.
func TestFramingRefusesWhatItCannotRead(t *testing.T) {
	if _, err := readFrame(bytes.NewReader([]byte{0, 0, 0, 0})); !stderrors.Is(err, ErrProtocol) {
		t.Fatalf("empty frame: %v", err)
	}
	if _, err := readFrame(bytes.NewReader([]byte{0xff, 0xff, 0xff, 0xff})); !stderrors.Is(err, ErrProtocol) {
		t.Fatalf("oversized frame: %v", err)
	}
	if _, err := readFrame(bytes.NewReader([]byte{0, 0, 0, 5, 1, 2})); !stderrors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("truncated body: %v", err)
	}
	if _, err := decodeRecord([]byte{99}); !stderrors.Is(err, ErrProtocol) {
		t.Fatalf("unknown tag: %v", err)
	}
	f := ackFrame(1, 0, nil)
	body := append(append([]byte(nil), f[frameHeader:]...), 0)
	if _, err := decodeRecord(body); !stderrors.Is(err, ErrProtocol) {
		t.Fatalf("trailing byte: %v", err)
	}
	for i := 1; i < len(f)-frameHeader; i++ {
		if _, err := decodeRecord(f[frameHeader : frameHeader+i]); err == nil {
			t.Fatalf("an ack truncated to %d bytes decoded", i)
		}
	}

	// An error with no code crosses as its text and comes back codeless, so a gateway still
	// answers it as an internal fault rather than inventing a code.
	rec, err := decodeRecord(ackFrame(3, 0, fmt.Errorf("the disk is gone"))[frameHeader:])
	if err != nil {
		t.Fatal(err)
	}
	if rec.err == nil || rec.err.Error() != "the disk is gone" || errors.CodeOf(rec.err) != "" {
		t.Fatalf("codeless error crossed as %v", rec.err)
	}
}
