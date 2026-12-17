// Package fake is an in-memory chain: a Watcher, an Executor and an
// AddressSource that satisfy solada's adapter contract without a network. It
// exists so the orchestrator can be driven through every branch of its state
// machine in a test, deposits and payout outcomes included, and so soladad can
// run end to end against a real clobberd before either real chain adapter
// lands.
//
// It is deliberately strict where a real chain is strict: a payout is refused a
// second time for the same withdrawal id, and the counters are exported so a
// test can prove exactly one effect after a crash and replay.
package fake

import (
	"context"
	"fmt"
	"strconv"
	"sync"

	"github.com/clobberhq/clobber/solada"
)

// Outcome is what the executor does with a payout, chosen per chain before the
// run.
type Outcome int

const (
	// OutcomeFinal confirms a payout the moment it is sent.
	OutcomeFinal Outcome = iota
	// OutcomePending leaves it pending until Confirm is called.
	OutcomePending
	// OutcomeFailed sends nothing and reports the payout permanently failed.
	OutcomeFailed
)

// Chain is one side of the corridor, in memory. The zero value is not usable:
// build one with New.
type Chain struct {
	mu       sync.Mutex
	name     solada.Chain
	nextAddr int
	nextTx   int

	// deposits is the chain's history, append only. The cursor is an index
	// into it, which is exactly the shape a real cursor abstracts.
	deposits []solada.Deposit
	// addrs maps a minted address to the swap it belongs to, the audit tie the
	// adapter contract asks for.
	addrs map[string]string

	outcome Outcome
	// sendErr, when set, makes the next Send fail without paying, which is how
	// a test kills the daemon between the journal and the action.
	sendErr error
	// sendErrAfter is the nastier crash: the payout is recorded, and only then
	// does the caller see an error. A daemon that retries after this one must
	// not pay a second time.
	sendErrAfter error
	// statusErr makes the next Status call fail, so a test can keep a daemon
	// from recovering inside the pass that crashed.
	statusErr error
	payouts   map[string]*payout

	// SendCalls counts Send calls per withdrawal id, including the ones this
	// package refuses. A test asserts on it to prove no double payout.
	SendCalls map[string]int
	// PollCalls counts Poll calls, for the same reason.
	PollCalls int

	// The deposit sweeper, exercised by the orchestrator's sweep pass. Deposit
	// balances are seeded per swap by a test; a sweep drains one into the vault
	// exactly once, and a second call for the same swap returns the recorded
	// result without moving funds twice, which is the idempotency the real chain
	// sweepers give.
	depositBalances map[string]int64
	sweeps          map[string]*sweepRec
	sweptToVault    int64
	sweepErr        error
	sweepErrAlways  error
	// SweepCalls counts SweepDepositToVault calls per swap id, refusals included.
	SweepCalls map[string]int
}

type sweepRec struct {
	txID  string
	moved bool
}

type payout struct {
	txID   string
	state  solada.PayoutState
	amount int64
	to     string
}

// New builds an empty chain that confirms every payout immediately.
func New(name solada.Chain) *Chain {
	return &Chain{
		name:            name,
		addrs:           map[string]string{},
		payouts:         map[string]*payout{},
		SendCalls:       map[string]int{},
		depositBalances: map[string]int64{},
		sweeps:          map[string]*sweepRec{},
		SweepCalls:      map[string]int{},
	}
}

// SetOutcome chooses what the executor does with payouts from now on.
func (c *Chain) SetOutcome(o Outcome) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.outcome = o
}

// FailNextSend makes the next Send return err without paying anything. It is
// how a test simulates a daemon that dies with the action half done.
func (c *Chain) FailNextSend(err error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.sendErr = err
}

// FailNextSendAfter records the payout and then returns err, which is the
// crash where the transaction landed and the answer did not.
func (c *Chain) FailNextSendAfter(err error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.sendErrAfter = err
}

// FailNextStatus makes the next Status call fail, which is how a test stops a
// daemon from recovering inside the same pass and forces the resume path.
func (c *Chain) FailNextStatus(err error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.statusErr = err
}

// Confirm moves a pending payout to final, as a block would.
func (c *Chain) Confirm(withdrawalID string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if p, ok := c.payouts[withdrawalID]; ok {
		p.state = solada.PayoutFinal
	}
}

// NewDepositAddress mints a fresh address for a swap. Called twice for the same
// swap it answers the same address: a daemon that crashed before journaling the
// first one must not strand funds at an address nobody watches.
func (c *Chain) NewDepositAddress(ctx context.Context, swapID string) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for addr, id := range c.addrs {
		if id == swapID {
			return addr, nil
		}
	}
	c.nextAddr++
	addr := fmt.Sprintf("%s-addr-%d", c.name, c.nextAddr)
	c.addrs[addr] = swapID
	return addr, nil
}

// Deposit appends a finalized deposit to the chain's history and returns its
// transaction id. An address nobody minted is still accepted: the watcher's job
// is to report what the chain says, not to judge it.
func (c *Chain) Deposit(address string, amountMinor int64) string {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.nextTx++
	txid := fmt.Sprintf("%s-tx-%d", c.name, c.nextTx)
	c.deposits = append(c.deposits, solada.Deposit{
		Chain: c.name, Address: address, TxID: txid, OutIndex: 0, AmountMinor: amountMinor,
	})
	return txid
}

// Poll returns the deposits into addrs that sit past cur, with the cursor to
// resume from. Handing back the same cursor twice returns the same deposits
// again, on purpose: the caller dedupes by identity and the test proves it.
func (c *Chain) Poll(ctx context.Context, cur solada.Cursor, addrs []string) ([]solada.Deposit, solada.Cursor, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.PollCalls++
	from := 0
	if len(cur) > 0 {
		n, err := strconv.Atoi(string(cur))
		if err != nil {
			return nil, cur, fmt.Errorf("fake: bad cursor %q: %w", cur, err)
		}
		from = n
	}
	if from > len(c.deposits) {
		from = len(c.deposits)
	}
	want := make(map[string]bool, len(addrs))
	for _, a := range addrs {
		want[a] = true
	}
	var out []solada.Deposit
	for _, d := range c.deposits[from:] {
		if want[d.Address] {
			out = append(out, d)
		}
	}
	return out, solada.Cursor(strconv.Itoa(len(c.deposits))), nil
}

// Send pays a withdrawal. A second call for the same withdrawal id never pays
// twice: it reports the first attempt, which is the idempotency the adapter
// contract demands of a real executor.
func (c *Chain) Send(ctx context.Context, p solada.Payout) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.SendCalls[p.WithdrawalID]++
	if existing, ok := c.payouts[p.WithdrawalID]; ok {
		return existing.txID, nil
	}
	if c.sendErr != nil {
		err := c.sendErr
		c.sendErr = nil
		return "", err
	}
	if c.outcome == OutcomeFailed {
		c.payouts[p.WithdrawalID] = &payout{state: solada.PayoutFailed, amount: p.AmountMinor, to: p.ToAddress}
		return "", fmt.Errorf("fake: payout %s failed on chain", p.WithdrawalID)
	}
	c.nextTx++
	state := solada.PayoutFinal
	if c.outcome == OutcomePending {
		state = solada.PayoutPending
	}
	txid := fmt.Sprintf("%s-pay-%d", c.name, c.nextTx)
	c.payouts[p.WithdrawalID] = &payout{txID: txid, state: state, amount: p.AmountMinor, to: p.ToAddress}
	if err := c.sendErrAfter; err != nil {
		c.sendErrAfter = nil
		return "", err
	}
	return txid, nil
}

// Status recovers where a payout stands.
func (c *Chain) Status(ctx context.Context, withdrawalID string) (solada.PayoutStatus, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := c.statusErr; err != nil {
		c.statusErr = nil
		return solada.PayoutStatus{}, err
	}
	p, ok := c.payouts[withdrawalID]
	if !ok {
		return solada.PayoutStatus{State: solada.PayoutUnknown}, nil
	}
	return solada.PayoutStatus{State: p.state, TxID: p.txID}, nil
}

// Paid reports what a withdrawal id paid and to whom, for assertions.
func (c *Chain) Paid(withdrawalID string) (amountMinor int64, to string, state solada.PayoutState, ok bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	p, found := c.payouts[withdrawalID]
	if !found {
		return 0, "", solada.PayoutUnknown, false
	}
	return p.amount, p.to, p.state, true
}

// SwapOf returns the swap an address was minted for.
func (c *Chain) SwapOf(address string) (string, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	id, ok := c.addrs[address]
	return id, ok
}

// SetDepositBalance seeds what a swap's deposit address holds on chain, for the
// sweeper to drain. Zero (the default) is an empty address: a sweep of it moves
// nothing.
func (c *Chain) SetDepositBalance(swapID string, amount int64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.depositBalances[swapID] = amount
}

// FailNextSweep makes the next SweepDepositToVault return err without moving
// anything, so a test can hold a swap unswept and prove the mark waits for a
// durable send.
func (c *Chain) FailNextSweep(err error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.sweepErr = err
}

// FailSweepsAlways makes every SweepDepositToVault fail until StopFailingSweeps,
// so a test can keep a credited swap unswept past retention and prove its key is
// held rather than deleted.
func (c *Chain) FailSweepsAlways(err error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.sweepErrAlways = err
}

// StopFailingSweeps clears a persistent sweep failure.
func (c *Chain) StopFailingSweeps() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.sweepErrAlways = nil
}

// SweptToVault is the total this chain has moved from deposit addresses into the
// vault, for assertions that a sweep moves funds exactly once.
func (c *Chain) SweptToVault() int64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.sweptToVault
}

// SweepDepositToVault drains a swap's deposit address into the vault. It is the
// optional capability the orchestrator discovers by interface assertion, so the
// fake carries it exactly as the real chain executors do: idempotent per swap
// (a second call never moves funds twice), and swept=false with no tx for an
// empty address.
func (c *Chain) SweepDepositToVault(ctx context.Context, swapID, vaultAddress string) (string, bool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.SweepCalls[swapID]++
	if rec, ok := c.sweeps[swapID]; ok {
		// Already swept once: report the same outcome without moving again.
		return rec.txID, rec.moved, nil
	}
	if c.sweepErrAlways != nil {
		return "", false, c.sweepErrAlways
	}
	if c.sweepErr != nil {
		err := c.sweepErr
		c.sweepErr = nil
		return "", false, err
	}
	bal := c.depositBalances[swapID]
	if bal <= 0 {
		c.sweeps[swapID] = &sweepRec{moved: false}
		return "", false, nil
	}
	c.nextTx++
	txid := fmt.Sprintf("%s-sweep-%d", c.name, c.nextTx)
	c.sweeps[swapID] = &sweepRec{txID: txid, moved: true}
	c.depositBalances[swapID] = 0
	c.sweptToVault += bal
	return txid, true, nil
}

// Compile time proof that the fake is the contract, not a lookalike.
var (
	_ solada.Watcher       = (*Chain)(nil)
	_ solada.Executor      = (*Chain)(nil)
	_ solada.AddressSource = (*Chain)(nil)
)
