package swap

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/clobberhq/clobber/solada"
	"github.com/clobberhq/clobber/solada/cardanosign"
)

// countingExecutor reports the most payouts it ever saw in flight at once. The
// Cardano executor starts a Node sidecar that peaks past 200 MiB and the box
// has a gigabyte, so the answer has to be one.
type countingExecutor struct {
	mu       sync.Mutex
	inFlight int
	peak     int
	release  chan struct{}
}

func (c *countingExecutor) Send(ctx context.Context, p solada.Payout) (string, error) {
	c.mu.Lock()
	c.inFlight++
	if c.inFlight > c.peak {
		c.peak = c.inFlight
	}
	c.mu.Unlock()
	<-c.release
	c.mu.Lock()
	c.inFlight--
	c.mu.Unlock()
	return "tx", nil
}

func (c *countingExecutor) Status(ctx context.Context, withdrawalID string) (solada.PayoutStatus, error) {
	return solada.PayoutStatus{State: solada.PayoutUnknown}, nil
}

func TestPayoutsAreSerialisedDaemonWide(t *testing.T) {
	h := newHarness(t)
	ex := &countingExecutor{release: make(chan struct{})}
	var wg sync.WaitGroup
	const senders = 4
	wg.Add(senders)
	for i := 0; i < senders; i++ {
		go func(n int) {
			defer wg.Done()
			_, _ = h.orch.send(context.Background(), ex, solada.Payout{
				Chain: solada.ChainSolana, WithdrawalID: "wd-" + string(rune('a'+n)), AmountMinor: 1,
			})
		}(i)
	}
	// Let them pile up against the semaphore, then let them through one by one.
	deadline := time.Now().Add(2 * time.Second)
	for {
		ex.mu.Lock()
		started := ex.inFlight
		ex.mu.Unlock()
		if started > 0 || time.Now().After(deadline) {
			break
		}
		time.Sleep(time.Millisecond)
	}
	for i := 0; i < senders; i++ {
		ex.release <- struct{}{}
	}
	wg.Wait()
	if ex.peak != 1 {
		t.Fatalf("%d payouts were in flight at once, want one: the sidecar does not fit twice in a gigabyte", ex.peak)
	}
}

// unresolvedError is what an executor answers when a previous attempt might
// still be sitting in a mempool it cannot see.
type unresolvedError struct{}

func (unresolvedError) Error() string    { return "payout unresolved, a prior attempt may still land" }
func (unresolvedError) Unresolved() bool { return true }

// unresolvedExecutor answers unresolved for a while, then behaves.
type unresolvedExecutor struct {
	mu sync.Mutex
	// sends counts every attempt; landed is set by the attempt that finally
	// went through, and nothing before it is visible to the chain index, which
	// is the whole difficulty this state models.
	sends  int
	settle bool
	landed bool
}

func (u *unresolvedExecutor) Send(ctx context.Context, p solada.Payout) (string, error) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.sends++
	if !u.settle {
		return "", unresolvedError{}
	}
	u.landed = true
	return "tx-settled", nil
}

func (u *unresolvedExecutor) Status(ctx context.Context, withdrawalID string) (solada.PayoutStatus, error) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.landed {
		return solada.PayoutStatus{State: solada.PayoutFinal, TxID: "tx-settled"}, nil
	}
	return solada.PayoutStatus{State: solada.PayoutUnknown}, nil
}

func (u *unresolvedExecutor) count() int {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.sends
}

func TestUnresolvedPayoutWaitsRatherThanFailingOrResending(t *testing.T) {
	h := newHarness(t)
	ex := &unresolvedExecutor{}
	set := h.chain[solada.ChainSolana]
	set.Executor = ex
	h.chain[solada.ChainSolana] = set
	h.start()

	sw := h.create(ADAToSOL)
	h.ada.Deposit(sw.DepositAddress, adaChain(t, 100_000_000))
	h.step() // credit
	h.step() // fill
	h.step() // payout attempt: the executor cannot say

	got := h.mustState(sw.ID, StatePaying)
	if got.PayoutAttempts != 1 {
		t.Fatalf("attempts %d, want one", got.PayoutAttempts)
	}
	if ex.count() != 1 {
		t.Fatalf("Send was called %d times", ex.count())
	}

	// Inside the retry grace the daemon asks Status and does not broadcast a
	// second transaction, however often it steps.
	for i := 0; i < 5; i++ {
		if err := h.orch.Step(context.Background()); err != nil {
			t.Fatalf("an unresolved payout must not surface as a failure: %v", err)
		}
	}
	h.mustState(sw.ID, StatePaying)
	if ex.count() != 1 {
		t.Fatalf("Send was called %d times inside the grace, want once", ex.count())
	}

	// Past the grace it tries again, and this time the chain answers.
	ex.mu.Lock()
	ex.settle = true
	ex.mu.Unlock()
	h.now = h.now.Add(6 * time.Minute)
	h.step()
	final := h.mustState(sw.ID, StateDone)
	if final.PayoutTxID != "tx-settled" || final.PayoutAttempts != 2 {
		t.Fatalf("final payout %+v", final)
	}
}

// The orchestrator refuses to import a chain package, so it recognises an
// unresolved payout by shape rather than by identity. This test is the only
// place the two meet, and it exists to catch the day the real error stops
// matching: a test may import what the code under it must not.
func TestTheRealCardanoUnresolvedErrorIsRecognised(t *testing.T) {
	if !unresolved(cardanosign.ErrUnresolved) {
		t.Fatalf("cardanosign.ErrUnresolved (%v) is not recognised as unresolved, so a payout that "+
			"may already be in a mempool would be retried or failed instead of waited out", cardanosign.ErrUnresolved)
	}
	if !unresolved(fmt.Errorf("sending payout wd-1: %w", cardanosign.ErrUnresolved)) {
		t.Fatal("a wrapped unresolved error must still be recognised")
	}
	if unresolved(errors.New("rpc refused the transaction")) {
		t.Fatal("an ordinary failure must not be mistaken for an unresolved one")
	}
}

func TestSendErrorThatIsNotUnresolvedStillSurfaces(t *testing.T) {
	h := newHarness(t)
	sw := h.create(ADAToSOL)
	h.ada.Deposit(sw.DepositAddress, adaChain(t, 100_000_000))
	h.step() // credit
	h.step() // fill
	h.sol.FailNextSend(errors.New("rpc refused the transaction"))
	if err := h.stepErr(); err == nil {
		t.Fatal("a plain send failure must surface, or an operator never learns of it")
	}
	h.mustState(sw.ID, StatePaying)
}
