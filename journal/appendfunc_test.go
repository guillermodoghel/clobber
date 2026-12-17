package journal

import (
	"sync"
	"testing"

	"github.com/clobberhq/clobber/engine"
)

// The hook order is the whole point of AppendFunc: a cell feeds its engine from the hook, and the
// engine must apply commands in exactly the order the log will replay them. Concurrent writers,
// hooks collected as they fire, then the log read back: the two sequences must be identical.
func TestAppendFuncHooksFireInJournalOrder(t *testing.T) {
	j, err := Open(t.TempDir())
	if err != nil {
		t.Fatalf("open: %v", err)
	}

	// The hook runs under the append lock, so appending to the shared slice needs no lock of its
	// own: that serialization is exactly the property under test.
	var hooked []uint64
	var wg sync.WaitGroup
	const writers, perWriter = 8, 50
	for w := 0; w < writers; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for i := 0; i < perWriter; i++ {
				_, err := j.AppendFunc(engine.Command{
					Tenant: "ten_order",
					ID:     engine.CommandID("cmd"),
					Body:   engine.Credit{Account: "acc_1", Currency: "USDC", Amount: 1},
				}, func(stamped engine.Command) {
					hooked = append(hooked, stamped.Seq)
				})
				if err != nil {
					t.Errorf("append: %v", err)
					return
				}
			}
		}(w)
	}
	wg.Wait()

	if len(hooked) != writers*perWriter {
		t.Fatalf("hooks fired %d times for %d appends", len(hooked), writers*perWriter)
	}
	for i, seq := range hooked {
		if seq != uint64(i+1) {
			t.Fatalf("hook %d saw seq %d: hooks fired out of journal order", i, seq)
		}
	}

	if err := j.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	reopened, err := Open(j.dir)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer reopened.Close()
	next := uint64(1)
	if err := reopened.Replay(0, func(cmd engine.Command) error {
		if cmd.Seq != next {
			t.Fatalf("replay delivered seq %d, want %d", cmd.Seq, next)
		}
		next++
		return nil
	}); err != nil {
		t.Fatalf("replay: %v", err)
	}
	if next != uint64(writers*perWriter)+1 {
		t.Fatalf("replay delivered %d commands, want %d", next-1, writers*perWriter)
	}
}

// The window DurableSeq exists to close. Inside the hook the command is stamped and buffered and
// it is not on disk yet: a follower fed from here and forwarded without a watermark check would
// hold a command a crash can still take back, and after the restart that same sequence belongs to
// a different command, which is the one disagreement determinism cannot survive. The hook is also
// where a follower's publish would run, so DurableSeq has to be callable from inside it, which is
// why it reads an atomic instead of queueing behind the fsync.
func TestDurableSeqLagsTheHookAndCatchesUpAtReturn(t *testing.T) {
	j, err := Open(t.TempDir())
	if err != nil {
		t.Fatalf("open: %v", err)
	}

	var inHook, stamped uint64
	seq, err := j.AppendFunc(engine.Command{
		Tenant: "ten_watermark",
		ID:     engine.CommandID("cmd"),
		Body:   engine.Credit{Account: "acc_1", Currency: "USDC", Amount: 1},
	}, func(c engine.Command) {
		inHook = j.DurableSeq()
		stamped = c.Seq
	})
	if err != nil {
		t.Fatalf("append: %v", err)
	}
	if stamped != seq {
		t.Fatalf("the hook saw seq %d, Append returned %d", stamped, seq)
	}
	if inHook >= stamped {
		t.Fatalf("DurableSeq was %d inside the hook for seq %d: the hook runs before durability, "+
			"and anything that trusts it can be handed a command the disk never took", inHook, stamped)
	}
	if got := j.DurableSeq(); got != seq {
		t.Fatalf("DurableSeq is %d once Append returned, want %d: an acked command is a durable command", got, seq)
	}
	if got := j.LastSeq(); got != seq {
		t.Fatalf("LastSeq %d and DurableSeq %d disagree with nothing in flight", got, seq)
	}

	// A reopened journal is durable up to its last record by construction: it just read it off
	// the disk. A follower resuming against a restarted cell reads this, not zero.
	if err := j.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	reopened, err := Open(j.dir)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer reopened.Close()
	if got := reopened.DurableSeq(); got != seq {
		t.Fatalf("a reopened journal reports DurableSeq %d, want %d", got, seq)
	}
}
