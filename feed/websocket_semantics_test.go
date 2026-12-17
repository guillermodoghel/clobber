package feed

// Pinning tests for the coder/websocket behaviours this package builds on. The library is new to
// the repo, so the assumptions worth money are proven here rather than trusted from its docs: if
// an upgrade ever changes one of them, this file fails before a feed test gets confusing.
//
// The three assumptions:
//  1. Application close codes in the 4000-4999 range travel to the peer intact, code and reason.
//  2. Ping round-trips only while BOTH sides are reading: control frames are processed inside
//     Read, so the peer must be reading to send its pong and the pinger must be reading to
//     receive it. A peer that stops reading makes Ping block until its context expires, which is
//     exactly the mechanism the 4008 heartbeat uses; it also means the feed's own reader
//     goroutine must stay alive for the heartbeat to work.
//  3. A server can keep reading while writing from another goroutine (reader and writer are the
//     two halves the conn splits into).

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
)

func TestCloseCodesReachThePeerIntact(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(w, r, nil)
		if err != nil {
			t.Errorf("accept: %v", err)
			return
		}
		c.Close(websocket.StatusCode(4009), "slow consumer")
	}))
	defer srv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http"), nil)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer c.CloseNow()

	_, _, err = c.Read(ctx)
	status := websocket.CloseStatus(err)
	if status != websocket.StatusCode(4009) {
		t.Fatalf("close status: got %d (%v), want 4009", status, err)
	}
	var ce websocket.CloseError
	if !asCloseError(err, &ce) || ce.Reason != "slow consumer" {
		t.Fatalf("close reason: %v, want %q", err, "slow consumer")
	}
}

func TestPingBlocksWhenThePeerStopsReading(t *testing.T) {
	t.Parallel()
	conns := make(chan *websocket.Conn, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(w, r, nil)
		if err != nil {
			t.Errorf("accept: %v", err)
			return
		}
		conns <- c
		// Keep the handler alive; the test owns the conn now.
		<-r.Context().Done()
	}))
	defer srv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	client, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http"), nil)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer client.CloseNow()
	server := <-conns
	defer server.CloseNow()

	// The server reads throughout: its Read is what processes the incoming pong. The feed's
	// reader goroutine plays this role on a real connection.
	go func() {
		for {
			if _, _, err := server.Read(ctx); err != nil {
				return
			}
		}
	}()

	// While the client reads, a ping round-trips fast.
	readCtx, stopReading := context.WithCancel(ctx)
	readerDone := make(chan struct{})
	go func() {
		defer close(readerDone)
		for {
			if _, _, err := client.Read(readCtx); err != nil {
				return
			}
		}
	}()
	pingCtx, cancelPing := context.WithTimeout(ctx, 2*time.Second)
	err = server.Ping(pingCtx)
	cancelPing()
	if err != nil {
		t.Fatalf("ping with a reading peer: %v", err)
	}

	// Once the client stops reading, the pong never arrives and Ping times out.
	stopReading()
	<-readerDone
	pingCtx, cancelPing = context.WithTimeout(ctx, 500*time.Millisecond)
	err = server.Ping(pingCtx)
	cancelPing()
	if err == nil {
		t.Fatal("ping with a non-reading peer succeeded, want a timeout")
	}
}

func TestReadAndWriteSplitAcrossGoroutines(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(w, r, nil)
		if err != nil {
			t.Errorf("accept: %v", err)
			return
		}
		defer c.CloseNow()
		ctx := r.Context()
		// Writer goroutine floods; reader goroutine echoes lengths. The two never coordinate.
		go func() {
			for i := 0; i < 100; i++ {
				if err := c.Write(ctx, websocket.MessageText, []byte("tick")); err != nil {
					return
				}
			}
		}()
		for {
			_, msg, err := c.Read(ctx)
			if err != nil {
				return
			}
			if err := c.Write(ctx, websocket.MessageText, msg); err != nil {
				return
			}
		}
	}))
	defer srv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	c, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http"), nil)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer c.CloseNow()

	if err := c.Write(ctx, websocket.MessageText, []byte("hello")); err != nil {
		t.Fatalf("write: %v", err)
	}
	sawEcho := false
	for i := 0; i < 200 && !sawEcho; i++ {
		_, msg, err := c.Read(ctx)
		if err != nil {
			t.Fatalf("read %d: %v", i, err)
		}
		sawEcho = string(msg) == "hello"
	}
	if !sawEcho {
		t.Fatal("echo never arrived among the flood")
	}
}

func asCloseError(err error, target *websocket.CloseError) bool {
	for err != nil {
		if ce, ok := err.(websocket.CloseError); ok {
			*target = ce
			return true
		}
		u, ok := err.(interface{ Unwrap() error })
		if !ok {
			return false
		}
		err = u.Unwrap()
	}
	return false
}
