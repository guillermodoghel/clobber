package feed

import (
	"context"
	"testing"
	"time"

	"github.com/coder/websocket"
)

// TestCloseMigratingDoesNotWaitOnPeersThatNeverAnswer (CLO-186): a writer handoff closes every
// feed subscriber with 4040 on its way out, and used to do it one connection after another,
// each close waiting up to 5 s for the peer's answer to the close frame. A subscriber whose
// process is paused, or whose connection is half open, never answers, and 504 of them on
// sandbox-1 held the cell's writes for 16.9 s. Now every close starts at once, the call is
// bounded by closeMigratingBudget (the time to write the frames, never the time to hear back),
// and past it every peer is cut with its 4040 already in its receive buffer: the client that
// was reading gets the code at once, and the one that was not gets it whenever it reads.
func TestCloseMigratingDoesNotWaitOnPeersThatNeverAnswer(t *testing.T) {
	f := newFx(t)
	f.market("MIG-BIN")
	reader := dial(t, f.url)
	reader.auth(map[string]any{"key": f.admin.Secret})
	reader.subscribe([]string{"book"}, []string{"MIG-BIN"})
	mute := dial(t, f.url)
	mute.auth(map[string]any{"key": f.admin.Secret})
	mute.subscribe([]string{"book"}, []string{"MIG-BIN"})

	// The reader reads, which is how a client answers a close frame; the mute one does not.
	readerErr := make(chan error, 1)
	go func() {
		readerErr <- readUntilClosed(reader.c, 10*time.Second)
	}()
	time.Sleep(50 * time.Millisecond)

	start := time.Now()
	n := f.srv.CloseMigrating("migrating, reconnect")
	took := time.Since(start)
	if n != 2 {
		t.Fatalf("closed %d connections, want 2", n)
	}
	if took > 4*closeMigratingBudget {
		t.Fatalf("CloseMigrating took %s with one peer that never answers; its budget is %s (twice, at most: the frames, then the cuts)", took, closeMigratingBudget)
	}
	if err := <-readerErr; websocket.CloseStatus(err) != closeMigrating {
		t.Fatalf("the reading client's close: %v, want status %d", err, closeMigrating)
	}
	if err := readUntilClosed(mute.c, 5*time.Second); websocket.CloseStatus(err) != closeMigrating {
		t.Fatalf("the mute client's close, read after the cut: %v, want status %d", err, closeMigrating)
	}
	if f.srv.CloseMigrating("again") != 0 {
		t.Fatal("a second CloseMigrating found connections still live")
	}
}

// readUntilClosed reads frames (the book snapshot, deltas, whatever the feed sends) until the
// connection ends, and returns the error that ended it: the close status is on it.
func readUntilClosed(c *websocket.Conn, within time.Duration) error {
	ctx, cancel := context.WithTimeout(context.Background(), within)
	defer cancel()
	for {
		if _, _, err := c.Read(ctx); err != nil {
			return err
		}
	}
}
