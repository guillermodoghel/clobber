package difftest

import (
	"bufio"
	"fmt"
	"math/rand"
	"os"
	"os/exec"
	"strconv"
	"testing"
	"time"

	"github.com/clobberhq/clobber/engine"
	"github.com/clobberhq/clobber/journal"
)

// The crash test from the M0 gate: kill a cell with SIGKILL while it is under load, start it
// again, replay, and check that no acknowledged command was lost, no event was produced twice, and
// the invariants still hold.
//
// SIGKILL is the honest signal to use. There is no handler, no flush, no chance to tidy up: the
// process stops between two instructions and whatever was in a userspace buffer is gone. Anything
// that survives, survived because it was fsynced, which is exactly the promise being tested.
//
// The child is this same test binary, re-executed with an environment variable that sends it down
// the writer path. It prints the sequence of every command it has acknowledged, so the parent
// knows precisely what durability was promised before the kill.

const (
	crashDirEnv  = "CLOBBER_CRASH_DIR"
	crashAckWait = 300 // acknowledged commands to wait for before pulling the plug
)

// crashCommand builds command number i of a deterministic script the child and the parent both
// agree on. It has to be a pure function of i: the parent replays what the child wrote and needs
// the same commands to make sense of it.
func crashCommand(i int) engine.CommandBody {
	switch {
	case i == 0:
		return engine.CreateMarket{
			Market: propMarket, Symbol: "PROP-MARKET", MarketKd: engine.MarketKindBinary,
			Status: engine.MarketStatusOpen, SettlementCurrency: propCurrency,
			TickSize: 1, LotSize: 1, QtyScale: 0, MinPrice: 0, MaxPrice: propContractValue,
			MakerFeeBps: -5, TakerFeeBps: 20,
		}
	case i <= len(propAccounts):
		return engine.CreateAccount{
			Account: propAccounts[i-1], Reference: string(propAccounts[i-1]),
		}
	case i <= 2*len(propAccounts):
		return engine.Credit{
			Account:  propAccounts[i-len(propAccounts)-1],
			Currency: propCurrency, Amount: 100_000_000,
		}
	}

	n := i - 2*len(propAccounts)
	side := engine.SideBuy
	if n%2 == 0 {
		side = engine.SideSell
	}
	return engine.PlaceOrder{
		Order:   engine.OrderID(fmt.Sprintf("ord_%d", n)),
		Account: propAccounts[n%len(propAccounts)],
		Market:  propMarket,
		Side:    side,
		OrderTp: engine.OrderTypeLimit,
		TIF:     engine.TIFGTC,
		Price:   engine.Price(40 + n%31),
		Qty:     engine.Qty(1 + n%50),
	}
}

// TestCrashHelper is the child. It journals and applies commands as fast as it can, announcing
// every acknowledgement, until somebody kills it.
func TestCrashHelper(t *testing.T) {
	dir := os.Getenv(crashDirEnv)
	if dir == "" {
		t.Skip("not the crash test child")
	}

	j, err := journal.Open(dir)
	if err != nil {
		fmt.Fprintln(os.Stderr, "child: open journal:", err)
		os.Exit(2)
	}
	// Rebuild from whatever the last life left behind, then carry on from there. A cell that has
	// crashed before is the ordinary case, not a special one, and the interesting bugs live in
	// recovering from a recovery.
	st := engine.NewState()
	if err := j.Replay(0, func(cmd engine.Command) error {
		_, err := st.Apply(cmd)
		if err != nil && fatalError(err) {
			return err
		}
		return nil
	}); err != nil {
		fmt.Fprintln(os.Stderr, "child: replay:", err)
		os.Exit(2)
	}

	for i := int(j.LastSeq()); ; i++ {
		cmd := engine.Command{
			Tenant:   propTenant,
			ID:       engine.CommandID(fmt.Sprintf("req_%d", i)),
			IssuedAt: int64(i) * 1_000_000,
			Body:     crashCommand(i),
		}
		// Journal first, then apply: nothing is acknowledged that is not already durable.
		seq, err := j.Append(cmd)
		if err != nil {
			fmt.Fprintln(os.Stderr, "child: append:", err)
			os.Exit(2)
		}
		if _, err := st.Apply(cmd); err != nil && fatalError(err) {
			fmt.Fprintln(os.Stderr, "child: apply:", err)
			os.Exit(2)
		}
		// Unbuffered on purpose. A buffered write could be lost with the process, and then the
		// parent would be checking a weaker promise than the one that was made.
		fmt.Fprintf(os.Stdout, "%d\n", seq)
	}
}

func TestCrashAndReplay(t *testing.T) {
	if testing.Short() {
		t.Skip("the crash test forks a process and writes to disk")
	}
	dir := t.TempDir()

	// Kill it repeatedly on the same log. One kill proves recovery works; twenty prove that
	// recovering from a recovery works, which is the case an operator actually meets: a cell that
	// crashes tends to crash again, and each restart writes on top of a file the previous life
	// left half finished.
	kills := 20
	if v := os.Getenv("CLOBBER_CRASH_KILLS"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil {
			t.Fatalf("CLOBBER_CRASH_KILLS: %v", err)
		}
		kills = n
	}

	rng := rand.New(rand.NewSource(20260801))
	var acked uint64

	for kill := 1; kill <= kills; kill++ {
		// A different amount of work each time, so the kill lands at a different point in the
		// write path: mid record, mid fsync, between the two.
		target := 40 + rng.Intn(200)
		before := acked
		acked = runUntilKilled(t, dir, before, target)

		if acked < before {
			t.Fatalf("kill %d: the log went backwards, from %d to %d", kill, before, acked)
		}

		// Recover exactly as a restarting cell does, and check the whole thing every time.
		j, err := journal.Open(dir)
		if err != nil {
			t.Fatalf("kill %d: reopening the journal: %v", kill, err)
		}
		if got := j.LastSeq(); got < acked {
			t.Fatalf("kill %d: the log ends at %d but %d was acknowledged: a durable command was lost",
				kill, got, acked)
		}

		st := engine.NewState()
		var replayed []uint64
		if err := j.Replay(0, func(cmd engine.Command) error {
			replayed = append(replayed, cmd.Seq)
			if _, err := st.Apply(cmd); err != nil && fatalError(err) {
				return err
			}
			want := crashCommand(int(cmd.Seq) - 1)
			if fmt.Sprintf("%T", cmd.Body) != fmt.Sprintf("%T", want) {
				return fmt.Errorf("command %d is a %T, the script says %T", cmd.Seq, cmd.Body, want)
			}
			return nil
		}); err != nil {
			t.Fatalf("kill %d: replay: %v", kill, err)
		}
		if len(replayed) < int(acked) {
			t.Fatalf("kill %d: replayed %d commands but %d were acknowledged", kill, len(replayed), acked)
		}
		for i, seq := range replayed {
			if seq != uint64(i+1) {
				t.Fatalf("kill %d: replay is not one to one at position %d: got seq %d", kill, i, seq)
			}
		}
		if err := engine.CheckInvariants(st.Ledger(), st); err != nil {
			t.Fatalf("kill %d: the recovered state breaks its invariants: %v", kill, err)
		}
		if err := j.Close(); err != nil {
			t.Fatalf("kill %d: close: %v", kill, err)
		}
	}

	t.Logf("survived %d kills, %d commands acknowledged and recovered", kills, acked)
}

// runUntilKilled starts a child on an existing log, waits for it to acknowledge target commands
// beyond what was already there, then kills it with SIGKILL. It returns the last sequence the
// child said was durable.
func runUntilKilled(t *testing.T, dir string, from uint64, target int) uint64 {
	t.Helper()

	child := exec.Command(os.Args[0], "-test.run=TestCrashHelper", "-test.timeout=120s")
	child.Env = append(os.Environ(), crashDirEnv+"="+dir)
	child.Stderr = os.Stderr
	stdout, err := child.StdoutPipe()
	if err != nil {
		t.Fatalf("pipe: %v", err)
	}
	if err := child.Start(); err != nil {
		t.Fatalf("start child: %v", err)
	}

	acked := make(chan uint64, 1)
	go func() {
		scanner := bufio.NewScanner(stdout)
		var last uint64
		count := 0
		for scanner.Scan() {
			seq, err := strconv.ParseUint(scanner.Text(), 10, 64)
			if err != nil {
				continue
			}
			last = seq
			count++
			if count == target {
				acked <- last
			}
		}
	}()

	var last uint64
	select {
	case last = <-acked:
	case <-time.After(60 * time.Second):
		child.Process.Kill()
		t.Fatal("the child never acknowledged enough commands")
	}

	if err := child.Process.Kill(); err != nil {
		t.Fatalf("kill: %v", err)
	}
	_ = child.Wait()

	if last < from {
		t.Fatalf("the child reported sequence %d, below the %d already in the log", last, from)
	}
	return last
}
