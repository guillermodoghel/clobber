package swap

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"path/filepath"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/clobberhq/clobber/solada"
	"github.com/clobberhq/clobber/solada/fake"
)

// recordingEvents is a monitor, as far as the machine can tell.
type recordingEvents struct {
	mu       sync.Mutex
	created  int
	entered  []State
	payouts  map[solada.Chain]int
	rejected int
}

func newRecordingEvents() *recordingEvents {
	return &recordingEvents{payouts: map[solada.Chain]int{}}
}

func (r *recordingEvents) SwapCreated() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.created++
}

func (r *recordingEvents) SwapEntered(state State) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.entered = append(r.entered, state)
}

func (r *recordingEvents) PayoutSent(chain solada.Chain) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.payouts[chain]++
}

func (r *recordingEvents) ThrottleRejected() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.rejected++
}

func (r *recordingEvents) count(state State) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	n := 0
	for _, s := range r.entered {
		if s == state {
			n++
		}
	}
	return n
}

func TestEventsCountOneSwapExactlyOnce(t *testing.T) {
	rec := newRecordingEvents()
	h := newHarnessWithEvents(t, rec)
	sw := h.create(ADAToSOL)
	h.ada.Deposit(sw.DepositAddress, adaChain(t, adaMinor(t, "40")))
	done := h.drive(sw.ID, 12)
	if done.State != StateDone {
		t.Fatalf("swap ended %s (%s)", done.State, done.FailReason)
	}

	if rec.created != 1 {
		t.Errorf("created = %d, want 1", rec.created)
	}
	if got := rec.count(StateDone); got != 1 {
		t.Errorf("entered done %d times, want 1: a state a swap sits in must not be counted every pass", got)
	}
	if got := rec.payouts[solada.ChainSolana]; got != 1 {
		t.Errorf("solana payouts = %d, want 1", got)
	}
	if rec.rejected != 0 {
		t.Errorf("rejections = %d, want 0", rec.rejected)
	}
	// Every state the swap passed through is reported once, in order.
	for _, state := range []State{StateAwaitingDeposit, StateConfirming, StateCredited, StateFilled, StatePaying, StateDone} {
		if got := rec.count(state); got != 1 {
			t.Errorf("entered %s %d times, want 1 (%v)", state, got, rec.entered)
		}
	}
}

func TestEventsCountAnExpiryAndAFailure(t *testing.T) {
	rec := newRecordingEvents()
	h := newHarnessWithEvents(t, rec)

	expiring := h.create(ADAToSOL)
	h.now = h.now.Add(31 * time.Minute)
	h.step()
	h.mustState(expiring.ID, StateExpired)
	if got := rec.count(StateExpired); got != 1 {
		t.Errorf("expired = %d, want 1", got)
	}

	// A payout the chain refuses parks the swap in failed, and a payout that
	// never happened is not counted as one.
	failing := h.create(ADAToSOL)
	h.sol.SetOutcome(fake.OutcomeFailed)
	h.ada.Deposit(failing.DepositAddress, adaChain(t, adaMinor(t, "40")))
	sw := h.drive(failing.ID, 12)
	if sw.State != StateFailed {
		t.Fatalf("swap ended %s, want failed", sw.State)
	}
	if got := rec.count(StateFailed); got != 1 {
		t.Errorf("failed = %d, want 1", got)
	}
	if got := rec.payouts[solada.ChainSolana]; got != 0 {
		t.Errorf("payouts = %d: a payout the chain refused is not a payout", got)
	}
}

func TestEventsCountAThrottleRejection(t *testing.T) {
	rec := newRecordingEvents()
	h := newHarnessWithEvents(t, rec)
	store, err := Open(filepath.Join(t.TempDir(), "limits.json"))
	if err != nil {
		t.Fatal(err)
	}
	market, err := DiscoverMarket(context.Background(), h.api, "SOL-ADA")
	if err != nil {
		t.Fatal(err)
	}
	orch, err := New(Config{
		Store: store, Market: market, Admin: h.api, Trading: h.api, Chains: h.chain,
		MaxOpenSwaps: 1, Events: rec,
		Now:   func() time.Time { return h.now },
		NewID: func() string { h.ids++; return "sw_limit_" + strconv.Itoa(h.ids) },
		Log:   slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	req := CreateRequest{Direction: ADAToSOL, ToAddress: "w", ClientIP: "198.51.100.9"}
	if _, err := orch.Create(ctx, req); err != nil {
		t.Fatalf("first swap: %v", err)
	}
	if _, err := orch.Create(ctx, req); err == nil {
		t.Fatal("the second swap should have hit the global cap")
	}
	if rec.rejected != 1 {
		t.Errorf("rejections = %d, want 1", rec.rejected)
	}
}

func TestLastPollsStartsAtBootAndFollowsThePasses(t *testing.T) {
	h := newHarness(t)
	start := h.orch.LastPolls()
	for _, chain := range []solada.Chain{solada.ChainSolana, solada.ChainCardano} {
		if at, ok := start[chain]; !ok || !at.Equal(h.now) {
			t.Fatalf("%s starts at %v, want the boot time %v: a watcher that has never answered must still have an age", chain, at, h.now)
		}
	}

	// A pass with no addresses to watch still counts: an idle corridor is not a
	// stalled watcher.
	h.now = h.now.Add(time.Minute)
	h.step()
	idle := h.orch.LastPolls()
	if !idle[solada.ChainCardano].Equal(h.now) {
		t.Fatalf("an empty pass did not count: %v", idle[solada.ChainCardano])
	}

	// With an address to watch, a successful Poll moves it too.
	sw := h.create(ADAToSOL)
	h.now = h.now.Add(time.Minute)
	h.step()
	after := h.orch.LastPolls()
	if !after[solada.ChainCardano].Equal(h.now) {
		t.Fatalf("a successful poll did not move the mark: %v", after[solada.ChainCardano])
	}

	// A failing watcher leaves the mark where it was, which is the whole point
	// of the gauge: the age grows while the chain is unreachable. The swap above
	// keeps an address on the Cardano side, so the loop really does ask.
	if sw.DepositChain != solada.ChainCardano {
		t.Fatalf("an ada_to_sol swap deposits on %s", sw.DepositChain)
	}
	set := h.chain[solada.ChainCardano]
	set.Watcher = brokenWatcher{}
	h.chain[solada.ChainCardano] = set
	h.restart()
	stuck := h.now

	h.now = h.now.Add(2 * time.Minute)
	if err := h.orch.Step(context.Background()); err == nil {
		t.Fatal("a broken watcher must report its error")
	}
	broken := h.orch.LastPolls()
	if !broken[solada.ChainCardano].Equal(stuck) {
		t.Fatalf("a failed poll moved the mark to %v, want it left at %v", broken[solada.ChainCardano], stuck)
	}
	if !broken[solada.ChainSolana].Equal(h.now) {
		t.Fatalf("one chain failing must not freeze the other: solana is at %v", broken[solada.ChainSolana])
	}
}

// brokenWatcher is a chain that cannot be reached at all.
type brokenWatcher struct{}

func (brokenWatcher) Poll(ctx context.Context, cur solada.Cursor, addrs []string) ([]solada.Deposit, solada.Cursor, error) {
	return nil, cur, errors.New("fake: the chain is unreachable")
}
