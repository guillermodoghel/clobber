package swap

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/clobberhq/clobber/solada"
	"github.com/clobberhq/clobber/solada/attest"
	"github.com/clobberhq/clobber/solada/escrow"
)

// mockSigner is the cell signer (P5) a test drives: it holds a real ed25519 key
// and produces genuine attestations the escrow.Fake verifies bit for bit, so a
// test that passes here is one the real signer and the real contract must also
// pass. Its knobs model the two ways the signer can go wrong: bad corrupts the
// signature so the escrow rejects it, and fail returns an error instead of a
// signature.
type mockSigner struct {
	kp     *attest.KeyPair
	cellID string
	now    func() time.Time

	mu      sync.Mutex
	calls   int
	bad     bool
	fail    error
	lastReq AttestationRequest
}

func newMockSigner(t *testing.T, now func() time.Time) (*mockSigner, ed25519.PublicKey) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("generating a cell key: %v", err)
	}
	kp, err := attest.NewKeyPair(priv)
	if err != nil {
		t.Fatalf("wrapping the cell key: %v", err)
	}
	return &mockSigner{kp: kp, cellID: "sandbox-1", now: now}, pub
}

func (m *mockSigner) Attest(ctx context.Context, req AttestationRequest) (attest.Signed, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.calls++
	m.lastReq = req
	if m.fail != nil {
		return attest.Signed{}, m.fail
	}
	issued := m.now().Unix()
	signed, err := m.kp.Sign(attest.Attestation{
		CellID:      m.cellID,
		Market:      req.Market,
		SwapID:      req.SwapID,
		Chain:       req.Chain,
		Recipient:   req.Recipient,
		Currency:    req.Currency,
		AmountMinor: req.AmountMinor,
		SettleSeq:   req.SettleSeq,
		IssuedAt:    issued,
		Expiry:      issued + int64(req.TTL/time.Second),
	})
	if err != nil {
		return attest.Signed{}, err
	}
	if m.bad {
		// Flip a byte so the signature no longer verifies: the escrow must refuse
		// it, and soladad must surface a fault rather than a silent success.
		signed.Sig = append([]byte(nil), signed.Sig...)
		signed.Sig[0] ^= 0xFF
	}
	return signed, nil
}

func (m *mockSigner) callCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.calls
}

// newFundedEscrow builds a fake escrow trusting the signer's key on the given
// chain, clocked by the harness so an attestation lands on the valid side of its
// expiry, and funds it well above any payout the tests make.
func newFundedEscrow(t *testing.T, h *harness, chain attest.Chain, cellPub ed25519.PublicKey) *escrow.Fake {
	t.Helper()
	f := escrow.NewFake(escrow.Config{Chain: chain, CellPub: cellPub})
	f.SetNow(func() time.Time { return h.now })
	if _, err := f.Fund(context.Background(), 1_000_000_000_000); err != nil {
		t.Fatalf("funding the escrow: %v", err)
	}
	return f
}

// useEscrow puts a chain into escrow payout mode with the given escrow and cell
// signer, then rebuilds the daemon over the same state file.
func (h *harness) useEscrow(chain solada.Chain, esc escrow.Escrow, signer AttestationClient) {
	h.t.Helper()
	set := h.chain[chain]
	set.PayoutMode = PayoutModeEscrow
	set.Escrow = esc
	h.chain[chain] = set
	h.attestor = signer
	h.start()
}

func TestEscrowPayoutReleasesViaAVerifiedAttestation(t *testing.T) {
	h := newHarness(t)
	signer, cellPub := newMockSigner(t, func() time.Time { return h.now })
	esc := newFundedEscrow(t, h, attest.ChainSolana, cellPub)
	h.useEscrow(solada.ChainSolana, esc, signer)

	sw := h.create(ADAToSOL) // deposits ADA, pays SOL
	h.ada.Deposit(sw.DepositAddress, adaChain(t, 100_000_000))
	final := h.drive(sw.ID, 8)

	if final.State != StateDone {
		t.Fatalf("escrow swap ended %s (%s)", final.State, final.FailReason)
	}
	if final.PayoutState != solada.PayoutFinal {
		t.Errorf("payout state %s, want final", final.PayoutState)
	}
	// The escrow marked the swap_id redeemed, and the recorded transfer is what
	// the daemon read off the fill: the payout amount in the chain's minor units,
	// to the user's wallet, anchored to the fill's journal seq.
	red, ok := esc.Redeemed(sw.ID)
	if !ok {
		t.Fatal("the escrow did not mark the swap redeemed")
	}
	wantLamports, err := escrowOnchainMinor(solada.ChainSolana, final.PayoutChainMinor, solada.ScaleSOL)
	if err != nil {
		t.Fatal(err)
	}
	if red.AmountMinor != wantLamports {
		t.Errorf("escrow paid %d lamports, want %d", red.AmountMinor, wantLamports)
	}
	if string(red.Recipient) != "user-wallet" {
		t.Errorf("escrow paid recipient %q, want the user's wallet", red.Recipient)
	}
	if final.SettleSeq == 0 || red.SettleSeq != final.SettleSeq {
		t.Errorf("settle_seq: swap %d, attestation %d, want a matching non-zero fill seq", final.SettleSeq, red.SettleSeq)
	}
	if final.PayoutTxID != red.TxID || final.PayoutTxID == "" {
		t.Errorf("payout txid %q, want the escrow tx %q", final.PayoutTxID, red.TxID)
	}
	// The attestation named the payout chain, currency and market the swap settles.
	if signer.lastReq.Chain != attest.ChainSolana || signer.lastReq.Currency != "SOL" ||
		signer.lastReq.Market != "SOL-ADA" || signer.lastReq.SwapID != sw.ID {
		t.Errorf("attestation request %+v does not describe this swap", signer.lastReq)
	}
	// The custodial executor was never asked to send: escrow mode does not touch it.
	if h.sol.SendCalls["wd-"+sw.ID] != 0 {
		t.Errorf("the raw executor sent %d times in escrow mode, want none", h.sol.SendCalls["wd-"+sw.ID])
	}
	// The account was debited exactly once and holds nothing after.
	if got := h.api.Balance(final.Account, "SOL"); got != 0 {
		t.Errorf("the swap account still holds %d SOL after the escrow payout", got)
	}
	if got := h.api.applied("wd-" + sw.ID); got != 1 {
		t.Errorf("the debit applied %d times, want exactly once", got)
	}
}

// crashingEscrow is a fake whose Payout lands (funds move, the swap_id is
// redeemed) but whose answer is then lost, once, which is the crash the escrow
// idempotency has to survive: the daemon must not re-attest and pay twice, it
// must ask IsRedeemed and recover.
type crashingEscrow struct {
	*escrow.Fake
	mu       sync.Mutex
	failNext error
}

func (c *crashingEscrow) Payout(ctx context.Context, s attest.Signed) (string, error) {
	tx, err := c.Fake.Payout(ctx, s) // the transfer and the redeem happen here
	if err != nil {
		return "", err
	}
	c.mu.Lock()
	fn := c.failNext
	c.failNext = nil
	c.mu.Unlock()
	if fn != nil {
		// The redeem landed on chain; the daemon just never heard the txID back.
		return "", fn
	}
	return tx, nil
}

func TestEscrowPayoutRetryAfterACrashDoesNotDoublePay(t *testing.T) {
	h := newHarness(t)
	signer, cellPub := newMockSigner(t, func() time.Time { return h.now })
	esc := &crashingEscrow{Fake: newFundedEscrow(t, h, attest.ChainSolana, cellPub)}
	esc.failNext = errors.New("timeout waiting for the escrow response")
	h.useEscrow(solada.ChainSolana, esc, signer)

	sw := h.create(ADAToSOL)
	h.ada.Deposit(sw.DepositAddress, adaChain(t, 100_000_000))
	h.step() // credit
	h.step() // fill

	// The payout is submitted, the escrow redeems the swap_id and moves the funds,
	// and the answer is lost: the step surfaces the error, the swap stays paying.
	if err := h.stepErr(); err == nil {
		t.Fatal("the lost escrow answer must surface as an error")
	}
	paying := h.mustState(sw.ID, StatePaying)
	if !paying.Debited {
		t.Fatal("the debit is journaled before the attestation is submitted")
	}
	if esc.PayoutCalls[sw.ID] != 1 {
		t.Fatalf("escrow Payout was called %d times before the crash, want once", esc.PayoutCalls[sw.ID])
	}

	// The daemon comes back from the file. IsRedeemed tells it the payout already
	// happened, so it recovers the txID instead of re-attesting or resubmitting.
	balBefore, _ := esc.Balance(context.Background())
	h.restart()
	callsBefore := signer.callCount()
	final := h.drive(sw.ID, 8)

	if final.State != StateDone {
		t.Fatalf("after the restart the escrow swap is %s (%s)", final.State, final.FailReason)
	}
	if esc.PayoutCalls[sw.ID] != 1 {
		t.Errorf("escrow Payout was called %d times total, want exactly once: the resumed daemon asks IsRedeemed first", esc.PayoutCalls[sw.ID])
	}
	if got := signer.callCount(); got != callsBefore {
		t.Errorf("the resumed daemon requested %d more attestations, want none: a redeemed swap is not re-attested", got-callsBefore)
	}
	if balAfter, _ := esc.Balance(context.Background()); balAfter != balBefore {
		t.Errorf("the escrow balance moved from %d to %d on recovery, want no second transfer", balBefore, balAfter)
	}
	red, _ := esc.Redeemed(sw.ID)
	if final.PayoutTxID != red.TxID || final.PayoutTxID == "" {
		t.Errorf("the recovered payout txid %q, want the escrow's %q", final.PayoutTxID, red.TxID)
	}
	if got := h.api.applied("wd-" + sw.ID); got != 1 {
		t.Errorf("the debit applied %d times, want exactly once across the crash", got)
	}
}

func TestEscrowRejectsABadAttestationAsAFaultNotASilentSuccess(t *testing.T) {
	h := newHarness(t)
	signer, cellPub := newMockSigner(t, func() time.Time { return h.now })
	signer.bad = true // the signer hands back a signature that does not verify
	esc := newFundedEscrow(t, h, attest.ChainSolana, cellPub)
	h.useEscrow(solada.ChainSolana, esc, signer)

	sw := h.create(ADAToSOL)
	h.ada.Deposit(sw.DepositAddress, adaChain(t, 100_000_000))
	final := h.drive(sw.ID, 8)

	if final.State != StateFailed {
		t.Fatalf("a rejected attestation must fail the swap, got %s", final.State)
	}
	if final.FailReason == "" {
		t.Error("a rejected attestation must leave a reason an operator can read")
	}
	// Nothing was paid: the escrow did not redeem the swap and its balance stands.
	if _, ok := esc.Redeemed(sw.ID); ok {
		t.Fatal("the escrow redeemed a swap whose attestation did not verify")
	}
	if bal, _ := esc.Balance(context.Background()); bal != 1_000_000_000_000 {
		t.Errorf("the escrow balance is %d, want the untouched funding", bal)
	}
	// The debit was reversed, so the balance stays credited and visible.
	if final.Debited {
		t.Error("a faulted payout must not leave the swap debited")
	}
	if got := h.api.Balance(final.Account, "SOL"); got != final.PayoutMinor {
		t.Errorf("the account holds %d SOL, want the %d the escrow would not release", got, final.PayoutMinor)
	}
}

// spyEscrow fails the test the moment any of its methods is called: it is wired
// into a custodial-mode chain to prove escrow mode is opt-in and the default
// never consults an escrow.
type spyEscrow struct{ t *testing.T }

func (s spyEscrow) Fund(ctx context.Context, amountMinor int64) (string, error) {
	s.t.Error("escrow.Fund consulted in custodial mode")
	return "", nil
}
func (s spyEscrow) Payout(ctx context.Context, sig attest.Signed) (string, error) {
	s.t.Error("escrow.Payout consulted in custodial mode")
	return "", nil
}
func (s spyEscrow) IsRedeemed(ctx context.Context, swapID string) (bool, error) {
	s.t.Error("escrow.IsRedeemed consulted in custodial mode")
	return false, nil
}
func (s spyEscrow) Balance(ctx context.Context) (int64, error) {
	s.t.Error("escrow.Balance consulted in custodial mode")
	return 0, nil
}

func TestCustodialModeNeverConsultsTheEscrow(t *testing.T) {
	h := newHarness(t)
	// The escrow is present but the mode is the custodial default: it must be
	// ignored end to end, and the attestor is never wired.
	set := h.chain[solada.ChainSolana]
	set.Escrow = spyEscrow{t: t}
	h.chain[solada.ChainSolana] = set
	h.start()

	sw := h.create(ADAToSOL)
	h.ada.Deposit(sw.DepositAddress, adaChain(t, 100_000_000))
	final := h.drive(sw.ID, 8)

	if final.State != StateDone {
		t.Fatalf("the custodial swap ended %s (%s)", final.State, final.FailReason)
	}
	// The custodial executor did the payout, not the escrow.
	if h.sol.SendCalls["wd-"+sw.ID] != 1 {
		t.Errorf("the raw executor sent %d times, want once", h.sol.SendCalls["wd-"+sw.ID])
	}
}

// countingEscrow reports the most Payout calls it ever saw in flight at once, so
// a test can prove the escrow path holds the same daemon-wide semaphore the raw
// path does: exactly one payout in flight, because an escrow client can be as
// expensive as an executor.
type countingEscrow struct {
	mu       sync.Mutex
	inFlight int
	peak     int
	release  chan struct{}
}

func (c *countingEscrow) Payout(ctx context.Context, s attest.Signed) (string, error) {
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
	return "escrow-tx", nil
}

func (c *countingEscrow) Fund(ctx context.Context, amountMinor int64) (string, error) { return "", nil }
func (c *countingEscrow) IsRedeemed(ctx context.Context, swapID string) (bool, error) {
	return false, nil
}
func (c *countingEscrow) Balance(ctx context.Context) (int64, error) { return 0, nil }

// trivialSigner returns an empty signed attestation: the countingEscrow ignores
// it, so the semaphore test does not need a real signature.
type trivialSigner struct{}

func (trivialSigner) Attest(ctx context.Context, req AttestationRequest) (attest.Signed, error) {
	return attest.Signed{}, nil
}

func TestEscrowPayoutsAreSerialisedDaemonWide(t *testing.T) {
	h := newHarness(t)
	h.attestor = trivialSigner{}
	h.start() // rebuild so the orchestrator carries the attestor

	esc := &countingEscrow{release: make(chan struct{})}
	set := ChainSet{Chain: solada.ChainSolana, Escrow: esc, Executor: h.sol}

	var wg sync.WaitGroup
	const payers = 4
	wg.Add(payers)
	for i := 0; i < payers; i++ {
		go func(n int) {
			defer wg.Done()
			sw := Swap{
				ID: "sw_esc_" + string(rune('a'+n)), PayoutChain: solada.ChainSolana,
				PayoutCurrency: "SOL", PayoutChainMinor: 1, ToAddress: "user-wallet",
			}
			_, _ = h.orch.payViaEscrow(context.Background(), sw, set)
		}(i)
	}
	// Let them pile up against the semaphore, then let them through one by one.
	deadline := time.Now().Add(2 * time.Second)
	for {
		esc.mu.Lock()
		started := esc.inFlight
		esc.mu.Unlock()
		if started > 0 || time.Now().After(deadline) {
			break
		}
		time.Sleep(time.Millisecond)
	}
	for i := 0; i < payers; i++ {
		esc.release <- struct{}{}
	}
	wg.Wait()
	if esc.peak != 1 {
		t.Fatalf("%d escrow payouts were in flight at once, want one: the semaphore must serialise the escrow path too", esc.peak)
	}
}

func TestNewRefusesEscrowModeWithoutItsWiring(t *testing.T) {
	h := newHarness(t)

	// Escrow mode with no escrow client is refused at startup, by chain.
	set := h.chain[solada.ChainSolana]
	set.PayoutMode = PayoutModeEscrow
	h.chain[solada.ChainSolana] = set
	if _, err := newOrchestrator(t, h); err == nil {
		t.Fatal("escrow mode without an escrow client must be refused")
	}

	// With an escrow but no attestor, still refused.
	_, cellPub := newMockSigner(t, func() time.Time { return h.now })
	set.Escrow = newFundedEscrow(t, h, attest.ChainSolana, cellPub)
	h.chain[solada.ChainSolana] = set
	h.attestor = nil
	if _, err := newOrchestrator(t, h); err == nil {
		t.Fatal("escrow mode without an attestation client must be refused")
	}

	// The multisig rung is a documented seam: selecting it is refused clearly.
	set.PayoutMode = PayoutModeMultisig
	set.Escrow = nil
	h.chain[solada.ChainSolana] = set
	if _, err := newOrchestrator(t, h); err == nil {
		t.Fatal("multisig mode is a seam and must be refused until it is built")
	}
}

// newOrchestrator builds an orchestrator over the harness config without
// touching h.orch, so a New that is expected to fail does not replace a good one.
func newOrchestrator(t *testing.T, h *harness) (*Orchestrator, error) {
	t.Helper()
	store, err := Open(h.path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	market, err := DiscoverMarket(context.Background(), h.api, "SOL-ADA")
	if err != nil {
		t.Fatalf("DiscoverMarket: %v", err)
	}
	return New(Config{
		Store: store, Market: market, Admin: h.api, Trading: h.api, Chains: h.chain,
		Attestor: h.attestor, Now: func() time.Time { return h.now },
	})
}
