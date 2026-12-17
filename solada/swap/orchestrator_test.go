package swap

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/clobberhq/clobber/solada"
	"github.com/clobberhq/clobber/solada/clobber"
	"github.com/clobberhq/clobber/solada/fake"
)

// harness is one daemon: a stub Clobber, two fake chains, a clock a test can
// move, and a state file on disk that a restart reopens. Restart is the point:
// the crash tests build a second orchestrator over the same file, which is
// exactly what a daemon does when systemd starts it again.
type harness struct {
	t     *testing.T
	path  string
	api   *stubClobber
	sol   *fake.Chain
	ada   *fake.Chain
	now   time.Time
	ids   int
	orch  *Orchestrator
	chain map[solada.Chain]ChainSet
	// events is the monitor's sink, nil unless a test asked for one. It is read
	// by start, so a restart carries it too.
	events Events
	// attestor is the cell signer, nil unless an escrow-mode test wired one. It is
	// read by start so a restart carries it, the same way the chains do.
	attestor AttestationClient
	// logw captures the daemon's log when a test cares about it; nil discards, which is what
	// every test that is not about logging wants. Read by start, so a restart keeps writing to
	// the same buffer.
	logw io.Writer
}

func newHarness(t *testing.T) *harness { return newHarnessWithEvents(t, nil) }

func newHarnessWithEvents(t *testing.T, events Events) *harness {
	t.Helper()
	h := &harness{
		events: events,
		t:      t,
		path:   filepath.Join(t.TempDir(), "state.json"),
		api:    newStubClobber(),
		sol:    fake.New(solada.ChainSolana),
		ada:    fake.New(solada.ChainCardano),
		now:    time.Date(2026, 8, 23, 12, 0, 0, 0, time.UTC),
	}
	h.chain = map[solada.Chain]ChainSet{
		solada.ChainSolana: {
			Chain: solada.ChainSolana, Currency: "SOL", Scale: solada.ScaleSOL, Confirmations: 1,
			MinMinor: solMinor(t, "0.01"), MaxMinor: solMinor(t, "5"), MinPayoutMinor: solMinor(t, "0.01"),
			Watcher: h.sol, Executor: h.sol, Addresses: h.sol,
			ExplorerTx: "https://example.invalid/sol/%s",
		},
		solada.ChainCardano: {
			Chain: solada.ChainCardano, Currency: "ADA", Scale: solada.ScaleADA, Confirmations: 15,
			MinMinor: adaMinor(t, "5"), MaxMinor: adaMinor(t, "2000"), MinPayoutMinor: adaMinor(t, "2"),
			Watcher: h.ada, Executor: h.ada, Addresses: h.ada,
			ExplorerTx: "https://example.invalid/ada/%s",
		},
	}
	h.start()
	return h
}

// start builds an orchestrator over whatever the state file currently holds.
func (h *harness) start() {
	h.t.Helper()
	store, err := Open(h.path)
	if err != nil {
		h.t.Fatalf("Open: %v", err)
	}
	market, err := DiscoverMarket(context.Background(), h.api, "SOL-ADA")
	if err != nil {
		h.t.Fatalf("DiscoverMarket: %v", err)
	}
	orch, err := New(Config{
		Store: store, Market: market, Admin: h.api, Trading: h.api, Chains: h.chain,
		SwapTTL: 30 * time.Minute, LateDepositGrace: time.Hour, SlippageBps: 50,
		AccountPrefix: "solada", QuoteTTL: 0, Events: h.events,
		Attestor: h.attestor, AttestationTTL: 5 * time.Minute,
		Now:   func() time.Time { return h.now },
		NewID: func() string { h.ids++; return "sw_" + strconv.Itoa(h.ids) },
		Log:   h.logger(),
	})
	if err != nil {
		h.t.Fatalf("New: %v", err)
	}
	h.orch = orch
}

// restart is the crash: everything in memory is gone, the file is all that is
// left, and the daemon comes back and resumes from it.
func (h *harness) restart() {
	h.t.Helper()
	h.start()
}

func (h *harness) create(direction Direction) Swap {
	h.t.Helper()
	sw, err := h.orch.Create(context.Background(), CreateRequest{
		Direction: direction, ToAddress: "user-wallet", ClientIP: "203.0.113.7",
	})
	if err != nil {
		h.t.Fatalf("Create: %v", err)
	}
	return sw
}

func (h *harness) step() {
	h.t.Helper()
	if err := h.orch.Step(context.Background()); err != nil {
		h.t.Fatalf("Step: %v", err)
	}
}

func (h *harness) stepErr() error { return h.orch.Step(context.Background()) }

// solChain converts an amount in SOL currency minor units into the Solana
// chain's own minor units, so nothing in these tests hardcodes either scale.
func solChain(t *testing.T, currencyMinor int64) int64 {
	t.Helper()
	v, err := ToChainMinor(currencyMinor, solCurrencyScale, solada.ScaleSOL)
	if err != nil {
		t.Fatalf("converting %d SOL minor units to chain units: %v", currencyMinor, err)
	}
	return v
}

// adaChain does the same for the Cardano side, where the currency and the chain
// happen to share a scale today and might not tomorrow.
func adaChain(t *testing.T, currencyMinor int64) int64 {
	t.Helper()
	v, err := ToChainMinor(currencyMinor, adaCurrencyScale, solada.ScaleADA)
	if err != nil {
		t.Fatalf("converting %d ADA minor units to chain units: %v", currencyMinor, err)
	}
	return v
}

// solMinor and adaMinor read a decimal string at a chain's own scale, which is
// how the corridor's bounds are configured: a number of minor units in a test
// would mean something else the day a scale moves.
func solMinor(t *testing.T, decimal string) int64 {
	t.Helper()
	v, err := clobber.ParseMinor(decimal, solada.ScaleSOL)
	if err != nil {
		t.Fatalf("parsing %q at the Solana scale: %v", decimal, err)
	}
	return v
}

func adaMinor(t *testing.T, decimal string) int64 {
	t.Helper()
	v, err := clobber.ParseMinor(decimal, solada.ScaleADA)
	if err != nil {
		t.Fatalf("parsing %q at the Cardano scale: %v", decimal, err)
	}
	return v
}

// drive steps until the swap is terminal or the budget runs out.
func (h *harness) drive(id string, steps int) Swap {
	h.t.Helper()
	for i := 0; i < steps; i++ {
		sw, ok := h.orch.Get(id)
		if !ok {
			h.t.Fatalf("swap %s vanished", id)
		}
		if sw.State.Terminal() {
			return sw
		}
		h.step()
	}
	sw, _ := h.orch.Get(id)
	return sw
}

func (h *harness) mustState(id string, want State) Swap {
	h.t.Helper()
	sw, ok := h.orch.Get(id)
	if !ok {
		h.t.Fatalf("no swap %s", id)
	}
	if sw.State != want {
		h.t.Fatalf("swap %s is %s, want %s (reason %q)", id, sw.State, want, sw.FailReason)
	}
	return sw
}

func TestSwapADAToSOLEndToEnd(t *testing.T) {
	h := newHarness(t)
	sw := h.create(ADAToSOL)
	if sw.State != StateAwaitingDeposit {
		t.Fatalf("a new swap is %s, want awaiting_deposit", sw.State)
	}
	if sw.DepositChain != solada.ChainCardano || sw.PayoutChain != solada.ChainSolana {
		t.Fatalf("ada_to_sol deposits on %s and pays on %s", sw.DepositChain, sw.PayoutChain)
	}
	if owner, ok := h.ada.SwapOf(sw.DepositAddress); !ok || owner != sw.ID {
		t.Fatalf("the deposit address must be minted for this swap, got %q %v", owner, ok)
	}
	if sw.Quote.Ask != "12.340000" {
		t.Errorf("quoted ask %q", sw.Quote.Ask)
	}

	// 100 ADA arrive, finalized.
	txid := h.ada.Deposit(sw.DepositAddress, adaChain(t, 100_000_000))
	final := h.drive(sw.ID, 8)
	if final.State != StateDone {
		t.Fatalf("swap ended %s (%s)", final.State, final.FailReason)
	}

	// The deposit was credited once, at the currency's scale.
	if final.CreditedMinor != 100_000_000 {
		t.Errorf("credited %d, want the whole 100 ADA", final.CreditedMinor)
	}
	if got := h.api.keyUsed("dep-" + txid + "-0"); got == 0 {
		t.Error("the credit must carry the pinned dep-<txid>-<ix> key")
	}
	if got := h.api.keyUsed("swap-" + sw.ID); got == 0 {
		t.Error("the order must carry the pinned swap-<id> key")
	}
	if got := h.api.keyUsed("wd-" + sw.ID); got == 0 {
		t.Error("the debit must carry the pinned wd-<id> key")
	}

	// The fill bought SOL inside the limit, and every minor unit of it left.
	if final.FilledQtyMinor <= 0 {
		t.Fatal("the swap filled nothing")
	}
	if final.PayoutMinor != final.FilledQtyMinor {
		t.Errorf("paid out %d of %d filled: the whole proceeds leave", final.PayoutMinor, final.FilledQtyMinor)
	}
	if got := h.api.Balance(final.Account, "SOL"); got != 0 {
		t.Errorf("the swap account still holds %d SOL after the payout", got)
	}
	// The payout landed on the other chain, in that chain's minor units.
	wantChain := solChain(t, final.PayoutMinor)
	amount, to, state, ok := h.sol.Paid("wd-" + sw.ID)
	if !ok || amount != wantChain || to != "user-wallet" || state != solada.PayoutFinal {
		t.Fatalf("payout %d to %q state %s ok %v, want %d to the user's wallet", amount, to, state, ok, wantChain)
	}
	if h.sol.SendCalls["wd-"+sw.ID] != 1 {
		t.Errorf("Send was called %d times, want once", h.sol.SendCalls["wd-"+sw.ID])
	}
	if final.PayoutTxID == "" || final.Rate != "12.410000" { //nolint
		t.Errorf("payout txid %q, rate %q", final.PayoutTxID, final.Rate)
	}
	// The fee is denominated in the settlement currency, both directions.
	if final.FeeMinor <= 0 {
		t.Errorf("fee %d, want the taker fee in ADA", final.FeeMinor)
	}
}

func TestSwapSOLToADAEndToEnd(t *testing.T) {
	h := newHarness(t)
	sw := h.create(SOLToADA)
	if sw.DepositChain != solada.ChainSolana || sw.PayoutChain != solada.ChainCardano {
		t.Fatalf("sol_to_ada deposits on %s and pays on %s", sw.DepositChain, sw.PayoutChain)
	}
	// One whole SOL plus a fraction of a currency minor unit: the swap is
	// credited the whole unit and the dust stays in the vault, on the safe side
	// of proof of reserves. When the chain and the currency share a scale there
	// is no dust to leave, and the assertion below holds either way.
	h.sol.Deposit(sw.DepositAddress, solChain(t, 1_000)+solChain(t, 1)/2)
	final := h.drive(sw.ID, 8)
	if final.State != StateDone {
		t.Fatalf("swap ended %s (%s)", final.State, final.FailReason)
	}
	if final.CreditedMinor != 1_000 {
		t.Errorf("credited %d, want 1000 (one whole SOL, dust dropped)", final.CreditedMinor)
	}
	amount, _, state, ok := h.ada.Paid("wd-" + sw.ID)
	if !ok || state != solada.PayoutFinal || amount != final.PayoutMinor {
		t.Fatalf("payout %d state %s ok %v, want %d final", amount, state, ok, final.PayoutMinor)
	}
	// Selling 1 SOL at 12.23 (the bid, narrowed by the slippage allowance and
	// rounded onto the tick) less 20 bps of fee.
	if final.Rate != "12.230000" {
		t.Errorf("rate %q", final.Rate)
	}
	if got := h.api.Balance(final.Account, "ADA"); got != 0 {
		t.Errorf("the swap account still holds %d ADA after the payout", got)
	}
}

func TestCrashBetweenTheJournalAndTheCredit(t *testing.T) {
	h := newHarness(t)
	sw := h.create(ADAToSOL)
	txid := h.ada.Deposit(sw.DepositAddress, adaChain(t, 100_000_000))
	depositKey := "dep-" + txid + "-0"

	// The deposit is journaled, and the credit never reaches Clobber.
	h.api.failCreditBefore = errors.New("connection reset")
	if err := h.stepErr(); err == nil {
		t.Fatal("the failing credit must surface as an error")
	}
	h.mustState(sw.ID, StateConfirming)
	if h.api.CreditApplied != 0 {
		t.Fatalf("credit applied %d times, want none: the call never landed", h.api.CreditApplied)
	}

	// The daemon comes back and resumes from the file.
	h.restart()
	final := h.drive(sw.ID, 8)
	if final.State != StateDone {
		t.Fatalf("after the restart the swap is %s (%s)", final.State, final.FailReason)
	}
	if got := h.api.applied(depositKey); got != 1 {
		t.Errorf("the deposit was credited %d times, want exactly once", got)
	}
}

func TestCrashAfterTheCreditLandedAndBeforeItWasJournaled(t *testing.T) {
	h := newHarness(t)
	sw := h.create(ADAToSOL)
	txid := h.ada.Deposit(sw.DepositAddress, adaChain(t, 100_000_000))

	// The credit lands and the answer is lost: the worst crash there is.
	depositKey := "dep-" + txid + "-0"
	h.api.failCreditAfter = errors.New("timeout waiting for the response")
	if err := h.stepErr(); err == nil {
		t.Fatal("the lost answer must surface as an error")
	}
	h.mustState(sw.ID, StateConfirming)
	if got := h.api.applied(depositKey); got != 1 {
		t.Fatalf("the credit applied %d times, want once", got)
	}

	h.restart()
	final := h.drive(sw.ID, 8)
	if final.State != StateDone {
		t.Fatalf("after the restart the swap is %s (%s)", final.State, final.FailReason)
	}
	// The retry is the same call with the same key, so Clobber replays the
	// first answer and the balance moves exactly once.
	if got := h.api.applied(depositKey); got != 1 {
		t.Errorf("the deposit was credited %d times, want exactly once", got)
	}
	if h.api.keyUsed(depositKey) < 2 {
		t.Error("the retry must reuse the deposit's idempotency key")
	}
	if final.CreditedMinor != 100_000_000 {
		t.Errorf("credited %d", final.CreditedMinor)
	}
}

func TestCrashAfterTheOrderLandedAndBeforeItWasJournaled(t *testing.T) {
	h := newHarness(t)
	sw := h.create(ADAToSOL)
	h.ada.Deposit(sw.DepositAddress, adaChain(t, 100_000_000))
	h.step() // credit
	h.mustState(sw.ID, StateCredited)

	h.api.failOrderAfter = errors.New("timeout waiting for the ack")
	if err := h.stepErr(); err == nil {
		t.Fatal("the lost ack must surface as an error")
	}
	h.mustState(sw.ID, StateFilling)
	if h.api.OrderApplied != 1 {
		t.Fatalf("the order applied %d times, want once", h.api.OrderApplied)
	}

	h.restart()
	final := h.drive(sw.ID, 8)
	if final.State != StateDone {
		t.Fatalf("after the restart the swap is %s (%s)", final.State, final.FailReason)
	}
	if got := h.api.applied("swap-" + sw.ID); got != 1 {
		t.Errorf("the swap traded %d times, want exactly once", got)
	}
	if h.api.keyUsed("swap-"+sw.ID) < 2 {
		t.Error("the resend must reuse the swap's idempotency key")
	}
}

func TestCrashAfterThePayoutLandedAndBeforeItWasJournaled(t *testing.T) {
	h := newHarness(t)
	sw := h.create(ADAToSOL)
	h.ada.Deposit(sw.DepositAddress, adaChain(t, 100_000_000))
	h.step() // credit
	h.step() // fill
	h.mustState(sw.ID, StateFilled)

	// The transaction is broadcast and the daemon dies before it hears back,
	// and before it can even ask: the process is gone until the restart below.
	h.sol.FailNextSendAfter(errors.New("rpc timeout"))
	h.sol.FailNextStatus(errors.New("rpc timeout"))
	if err := h.stepErr(); err == nil {
		t.Fatal("the lost payout answer must surface as an error")
	}
	paying := h.mustState(sw.ID, StatePaying)
	if !paying.Debited {
		t.Fatal("the debit is journaled before the payout is attempted")
	}

	h.restart()
	final := h.drive(sw.ID, 8)
	if final.State != StateDone {
		t.Fatalf("after the restart the swap is %s (%s)", final.State, final.FailReason)
	}
	// Status told the resumed daemon the payout already existed, so it did not
	// send a second one, and the chain paid exactly once.
	amount, _, _, ok := h.sol.Paid("wd-" + sw.ID)
	if !ok || amount != solChain(t, final.PayoutMinor) {
		t.Fatalf("paid %d, want %d once", amount, solChain(t, final.PayoutMinor))
	}
	if got := h.api.applied("wd-" + sw.ID); got != 1 {
		t.Errorf("the debit applied %d times, want exactly once", got)
	}
	if got := h.sol.SendCalls["wd-"+sw.ID]; got != 1 {
		t.Errorf("Send was called %d times, want once: the resumed daemon asks Status first and finds the transaction that already landed", got)
	}
	if final.PayoutTxID == "" {
		t.Error("the recovered payout must carry the chain's transaction id")
	}
}

func TestPayoutThatFailsOnChainLeavesTheBalanceCredited(t *testing.T) {
	h := newHarness(t)
	h.sol.SetOutcome(fake.OutcomeFailed)
	sw := h.create(ADAToSOL)
	h.ada.Deposit(sw.DepositAddress, adaChain(t, 100_000_000))
	for i := 0; i < 6; i++ {
		_ = h.stepErr() // the failing send surfaces as an error on the way
		if got, _ := h.orch.Get(sw.ID); got.State.Terminal() {
			break
		}
	}
	final := h.mustState(sw.ID, StateFailed)
	if final.Debited {
		t.Error("a failed payout must not leave the swap debited")
	}
	if got := h.api.Balance(final.Account, "SOL"); got != final.PayoutMinor {
		t.Errorf("the account holds %d SOL, want the %d the payout could not deliver", got, final.PayoutMinor)
	}
}

func TestExpiryAndTheLateDeposit(t *testing.T) {
	h := newHarness(t)
	sw := h.create(ADAToSOL)
	h.now = h.now.Add(31 * time.Minute)
	h.step()
	h.mustState(sw.ID, StateExpired)

	// Inside the grace the address is still watched, so a deposit that lost a
	// race with the clock is honoured rather than stranded.
	h.ada.Deposit(sw.DepositAddress, adaChain(t, 100_000_000))
	final := h.drive(sw.ID, 8)
	if final.State != StateDone {
		t.Fatalf("a late deposit inside the grace must still swap, got %s (%s)", final.State, final.FailReason)
	}

	// Past the grace the address leaves the watch set for good.
	other := h.create(ADAToSOL)
	h.now = h.now.Add(31 * time.Minute)
	h.step()
	h.mustState(other.ID, StateExpired)
	h.now = h.now.Add(2 * time.Hour)
	h.ada.Deposit(other.DepositAddress, adaChain(t, 100_000_000))
	h.step()
	h.mustState(other.ID, StateExpired)
}

func TestWatchedAddressesCoverEveryLiveSwap(t *testing.T) {
	// A watcher prunes its cursor to the addresses it is handed, so an address
	// that leaves the set and comes back rescans the chain. Every swap that is
	// not terminal must therefore stay in the set the whole way through.
	h := newHarness(t)
	sw := h.create(ADAToSOL)
	h.ada.Deposit(sw.DepositAddress, adaChain(t, 100_000_000))
	states := map[State]bool{}
	for i := 0; i < 8; i++ {
		got, _ := h.orch.Get(sw.ID)
		states[got.State] = true
		watched := h.orch.watchedAddresses(solada.ChainCardano)
		if got.State.Terminal() {
			if len(watched) != 0 {
				t.Fatalf("a terminal swap still has %d addresses watched", len(watched))
			}
			break
		}
		if len(watched) != 1 || watched[0] != sw.DepositAddress {
			t.Fatalf("in state %s the watched set is %v, want the swap's own address", got.State, watched)
		}
		h.step()
	}
	for _, want := range []State{StateAwaitingDeposit, StateCredited, StateDone} {
		if !states[want] {
			t.Errorf("the swap never passed through %s", want)
		}
	}
}

func TestDepositBelowTheMinimumDoesNotStartASwap(t *testing.T) {
	h := newHarness(t)
	sw := h.create(ADAToSOL)
	if sw.MinDepositChainMinor != adaMinor(t, "5") {
		t.Fatalf("minimum %d, want the configured 5 ADA", sw.MinDepositChainMinor)
	}
	h.ada.Deposit(sw.DepositAddress, adaChain(t, 1_000_000)) // 1 ADA, under the minimum
	h.step()
	got := h.mustState(sw.ID, StateAwaitingDeposit)
	if got.FailReason == "" || got.DepositedChainMinor != 1_000_000 {
		t.Errorf("the swap should record what arrived and why it was not enough, got %+v", got)
	}
	if h.api.CreditApplied != 0 {
		t.Error("a deposit under the minimum must not be credited: its payout could not land")
	}
	// A second, adequate deposit into the same address still works.
	h.ada.Deposit(sw.DepositAddress, adaChain(t, 100_000_000))
	final := h.drive(sw.ID, 8)
	if final.State != StateDone {
		t.Fatalf("the adequate deposit ended %s (%s)", final.State, final.FailReason)
	}
}

func TestMinimumRisesToClearThePayoutFloor(t *testing.T) {
	h := newHarness(t)
	// A destination floor of 5 SOL at 12.34 ADA per SOL needs a deposit far
	// above the configured 5 ADA minimum, and the quote has to say so.
	set := h.chain[solada.ChainSolana]
	set.MinPayoutMinor = solMinor(t, "5")
	h.chain[solada.ChainSolana] = set
	h.start()

	sw := h.create(ADAToSOL)
	// 5 SOL at 12.34 is 61.7 ADA, plus fee, slippage and margin.
	if sw.MinDepositChainMinor < adaMinor(t, "61.7") {
		t.Fatalf("minimum %d, want at least the 61.7 ADA the floor costs", sw.MinDepositChainMinor)
	}
	if sw.MinDepositChainMinor > adaMinor(t, "70") {
		t.Fatalf("minimum %d is more head room than the corridor needs", sw.MinDepositChainMinor)
	}
}

func TestOrderThatFindsNoLiquidityFailsWithTheBalanceCredited(t *testing.T) {
	h := newHarness(t)
	sw := h.create(ADAToSOL)
	h.ada.Deposit(sw.DepositAddress, adaChain(t, 100_000_000))
	h.step() // credit
	h.api.setFill(0)
	h.step() // the order takes nothing
	final := h.mustState(sw.ID, StateFailed)
	if got := h.api.Balance(final.Account, "ADA"); got != 100_000_000 { //
		t.Errorf("the account holds %d ADA, want the credit still there and visible", got)
	}
}

func TestAnEmptyBookDoesNotSpendTheOrderKey(t *testing.T) {
	h := newHarness(t)
	sw := h.create(ADAToSOL)
	h.ada.Deposit(sw.DepositAddress, adaChain(t, 100_000_000))
	h.step() // credit
	h.api.emptyBook()
	h.step()
	h.mustState(sw.ID, StateCredited)
	if h.api.OrderCalls != 0 {
		t.Fatal("with nothing to lift the order must not be sent: its key can only be spent once")
	}
}

func TestCreateRefusesWhenTheSideIsEmpty(t *testing.T) {
	h := newHarness(t)
	h.api.emptyBook()
	_, err := h.orch.Create(context.Background(), CreateRequest{Direction: ADAToSOL, ToAddress: "w"})
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.Code != "no_liquidity" {
		t.Fatalf("Create returned %v, want no_liquidity", err)
	}
}

func TestCreateValidatesItsInput(t *testing.T) {
	h := newHarness(t)
	for _, req := range []CreateRequest{
		{Direction: "sideways", ToAddress: "w"},
		{Direction: ADAToSOL, ToAddress: "  "},
	} {
		if _, err := h.orch.Create(context.Background(), req); err == nil {
			t.Errorf("Create(%+v) must be refused", req)
		}
	}
}

func TestCreationLimits(t *testing.T) {
	h := newHarness(t)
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
		MaxOpenSwaps: 3, MaxOpenSwapsPerIP: 2, MaxSwapsPerIPWindow: 2, CreationWindow: time.Hour,
		Now:   func() time.Time { return h.now },
		NewID: func() string { h.ids++; return "sw_" + strconv.Itoa(h.ids) },
		Log:   slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	mk := func(ip string) error {
		_, err := orch.Create(ctx, CreateRequest{Direction: ADAToSOL, ToAddress: "w", ClientIP: ip})
		return err
	}
	if err := mk("198.51.100.1"); err != nil {
		t.Fatalf("first swap: %v", err)
	}
	if err := mk("198.51.100.1"); err != nil {
		t.Fatalf("second swap: %v", err)
	}
	err = mk("198.51.100.1")
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.Status != 429 || apiErr.Code != "too_many_swaps" {
		t.Fatalf("the third swap from one address returned %v, want a 429", err)
	}
	// A different address gets through, and then the global cap bites.
	if err := mk("198.51.100.2"); err != nil {
		t.Fatalf("another address: %v", err)
	}
	err = mk("198.51.100.3")
	if !errors.As(err, &apiErr) || apiErr.Status != 429 {
		t.Fatalf("the global cap returned %v, want a 429", err)
	}
}

func TestGenerationDropsWhatWasInFlight(t *testing.T) {
	h := newHarness(t)
	sw := h.create(ADAToSOL)
	store, err := Open(h.path)
	if err != nil {
		t.Fatal(err)
	}
	market, err := DiscoverMarket(context.Background(), h.api, "SOL-ADA")
	if err != nil {
		t.Fatal(err)
	}
	orch, err := New(Config{
		Store: store, Market: market, Admin: h.api, Trading: h.api, Chains: h.chain,
		Generation: "2026-08-24", Now: func() time.Time { return h.now },
		Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatal(err)
	}
	got, ok := orch.Get(sw.ID)
	if !ok || got.State != StateExpired {
		t.Fatalf("after a reset the swap is %+v, want expired", got.State)
	}
}

func TestMarketOrderModeSendsAMarketOrder(t *testing.T) {
	h := newHarness(t)
	store, err := Open(filepath.Join(t.TempDir(), "market-mode.json"))
	if err != nil {
		t.Fatal(err)
	}
	market, err := DiscoverMarket(context.Background(), h.api, "SOL-ADA")
	if err != nil {
		t.Fatal(err)
	}
	orch, err := New(Config{
		Store: store, Market: market, Admin: h.api, Trading: h.api, Chains: h.chain,
		OrderMode: OrderModeMarket, SlippageBps: 50, SwapTTL: time.Hour,
		Now:   func() time.Time { return h.now },
		NewID: func() string { h.ids++; return "sw_m" + strconv.Itoa(h.ids) },
		Log:   slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatal(err)
	}
	sw, err := orch.Create(context.Background(), CreateRequest{Direction: SOLToADA, ToAddress: "w"})
	if err != nil {
		t.Fatal(err)
	}
	h.sol.Deposit(sw.DepositAddress, solChain(t, 1_000))
	for i := 0; i < 8; i++ {
		if got, _ := orch.Get(sw.ID); got.State.Terminal() {
			break
		}
		if err := orch.Step(context.Background()); err != nil {
			t.Fatalf("Step: %v", err)
		}
	}
	got, _ := orch.Get(sw.ID)
	if got.State != StateDone {
		t.Fatalf("market mode ended %s (%s)", got.State, got.FailReason)
	}
	// A market order sweeps at the top of book, not at a limit of its own.
	if got.Rate != "12.300000" {
		t.Errorf("rate %q, want the bid the sweep took", got.Rate)
	}
}
