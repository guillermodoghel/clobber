package client

import (
	"context"
	"crypto/ed25519"
	"encoding/hex"
	"errors"
	"sync"
	"testing"

	"github.com/clobberhq/clobber/solada/attest"
)

// The escrow instance the tests drive. The state name is "solada-escrow".
const (
	testScriptAddr = "addr_test1wqescrowvalidatoraddressplaceholder000000000000000000000"
	testPolicyID   = "11111111111111111111111111111111111111111111111111111111"
	testStateName  = "736f6c6164612d657363726f77"
)

// The frozen cell key seed (0x01..0x20) from the P1 vector generator; deriving
// the key here keeps the Go tests using the same signature the Aiken tests do.
func frozenCellKey() ed25519.PrivateKey {
	seed := make([]byte, 32)
	for i := range seed {
		seed[i] = byte(i + 1)
	}
	return ed25519.NewKeyFromSeed(seed)
}

func frozenRecipient(t *testing.T) []byte {
	t.Helper()
	b, err := hex.DecodeString("600c6d5d405d2e9a2122624963ea3ffeeb6570b31a790db08d6e3cd38d")
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func frozenAttestation(t *testing.T) attest.Attestation {
	return attest.Attestation{
		CellID:      "sandbox-1",
		Market:      "SOL-ADA",
		SwapID:      "swap-0001",
		Chain:       attest.ChainCardano,
		Recipient:   frozenRecipient(t),
		Currency:    "ADA",
		AmountMinor: 2_500_000,
		SettleSeq:   4242,
		IssuedAt:    1_724_000_000,
		Expiry:      1_724_003_600,
	}
}

func sign(t *testing.T, att attest.Attestation) attest.Signed {
	t.Helper()
	kp, err := attest.NewKeyPair(frozenCellKey())
	if err != nil {
		t.Fatal(err)
	}
	s, err := kp.Sign(att)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

type fakeRunner struct {
	mu   sync.Mutex
	reqs []sidecarRequest
	resp sidecarResponse
	err  error
}

func (r *fakeRunner) run(_ context.Context, req sidecarRequest) (sidecarResponse, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.reqs = append(r.reqs, req)
	return r.resp, r.err
}

func (r *fakeRunner) calls() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.reqs)
}

func (r *fakeRunner) last() sidecarRequest {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.reqs[len(r.reqs)-1]
}

type testClient struct {
	*Client
	bf     *fakeBlockfrost
	runner *fakeRunner
}

func newTestClient(t *testing.T, tweak func(*Config)) *testClient {
	t.Helper()
	bf := newFakeBlockfrost(t)
	runner := &fakeRunner{resp: sidecarResponse{TxID: "tx-happy-0001"}}
	cfg := Config{
		Network:        "preprod",
		ScriptAddress:  testScriptAddr,
		StatePolicyID:  testPolicyID,
		StateNameHex:   testStateName,
		CellVKHex:      hex.EncodeToString(frozenCellKey().Public().(ed25519.PublicKey)),
		MintScriptCBOR: "590abc",
		GenesisTxHash:  "aa00",
		GenesisIndex:   0,
		BlockfrostURL:  bf.server.URL,
		runner:         runner,
	}
	if tweak != nil {
		tweak(&cfg)
	}
	c, err := New(cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return &testClient{Client: c, bf: bf, runner: runner}
}

func TestClientImplementsEscrow(t *testing.T) {
	var _ Escrow = (*Client)(nil)
}

func TestPayoutHappyPath(t *testing.T) {
	tc := newTestClient(t, nil)
	tc.runner.resp = sidecarResponse{TxID: "tx-payout-1"}
	txID, err := tc.Payout(context.Background(), sign(t, frozenAttestation(t)))
	if err != nil {
		t.Fatalf("Payout: %v", err)
	}
	if txID != "tx-payout-1" {
		t.Fatalf("txID = %q, want tx-payout-1", txID)
	}
	if tc.runner.calls() != 1 {
		t.Fatalf("runner called %d times, want 1", tc.runner.calls())
	}
	req := tc.runner.last()
	if req.Op != "payout" {
		t.Errorf("op = %q, want payout", req.Op)
	}
	if req.SwapID != "swap-0001" {
		t.Errorf("swap_id = %q", req.SwapID)
	}
	if req.AmountMinor != "2500000" {
		t.Errorf("amount_minor = %q, want 2500000", req.AmountMinor)
	}
	if req.SettleSeq != "4242" {
		t.Errorf("settle_seq = %q, want 4242", req.SettleSeq)
	}
	if req.Chain != 2 {
		t.Errorf("chain = %d, want 2", req.Chain)
	}
	if req.Expiry != 1_724_003_600 {
		t.Errorf("expiry = %d", req.Expiry)
	}
	wantRecipient := hex.EncodeToString(frozenRecipient(t))
	if req.RecipientHex != wantRecipient {
		t.Errorf("recipient_hex = %q, want %q", req.RecipientHex, wantRecipient)
	}
	if req.SignatureHex == "" || req.CellPubKeyHex == "" {
		t.Errorf("signature or pubkey missing from request")
	}
}

func TestPayoutRejectsWrongChain(t *testing.T) {
	tc := newTestClient(t, nil)
	att := frozenAttestation(t)
	att.Chain = attest.ChainSolana
	signed := sign(t, att) // validly signed, but for Solana
	_, err := tc.Payout(context.Background(), signed)
	if !errors.Is(err, ErrWrongChain) {
		t.Fatalf("want ErrWrongChain, got %v", err)
	}
	if tc.runner.calls() != 0 {
		t.Fatalf("runner must not be called for a wrong-chain attestation")
	}
}

func TestPayoutRejectsBadSignature(t *testing.T) {
	tc := newTestClient(t, nil)
	signed := sign(t, frozenAttestation(t))
	signed.Sig[0] ^= 0xff // corrupt the signature
	_, err := tc.Payout(context.Background(), signed)
	if !errors.Is(err, attest.ErrBadSignature) {
		t.Fatalf("want ErrBadSignature, got %v", err)
	}
	if tc.runner.calls() != 0 {
		t.Fatalf("runner must not be called for a bad signature")
	}
}

func TestPayoutForwardsSidecarError(t *testing.T) {
	tc := newTestClient(t, nil)
	tc.runner.err = errSidecarUnresolved
	_, err := tc.Payout(context.Background(), sign(t, frozenAttestation(t)))
	if !errors.Is(err, errSidecarUnresolved) {
		t.Fatalf("want errSidecarUnresolved, got %v", err)
	}
}

func TestFundGenesis(t *testing.T) {
	tc := newTestClient(t, nil)
	// No escrow UTxO exists (fake returns none): the fund is a genesis.
	txID, err := tc.Fund(context.Background(), 10_000_000)
	if err != nil {
		t.Fatalf("Fund: %v", err)
	}
	if txID != "tx-happy-0001" {
		t.Fatalf("txID = %q", txID)
	}
	req := tc.runner.last()
	if req.Op != "fund" {
		t.Errorf("op = %q, want fund", req.Op)
	}
	if !req.Genesis {
		t.Errorf("genesis = false, want true when no escrow exists")
	}
	if req.MintScriptCbor == "" || req.GenesisTxHash == "" {
		t.Errorf("genesis fund must carry the mint script and genesis ref")
	}
	if req.AmountLovelace != 10_000_000 {
		t.Errorf("amount = %d", req.AmountLovelace)
	}
}

func TestFundTopUp(t *testing.T) {
	tc := newTestClient(t, nil)
	tc.bf.setEscrow(5_000_000, "datumhash1", tc.cfg.CellVKHex, nil)
	_, err := tc.Fund(context.Background(), 3_000_000)
	if err != nil {
		t.Fatalf("Fund: %v", err)
	}
	req := tc.runner.last()
	if req.Genesis {
		t.Errorf("genesis = true, want false when the escrow already exists")
	}
}

func TestFundGenesisMissingConfig(t *testing.T) {
	tc := newTestClient(t, func(cfg *Config) { cfg.MintScriptCBOR = "" })
	_, err := tc.Fund(context.Background(), 10_000_000)
	if !errors.Is(err, ErrConfig) {
		t.Fatalf("want ErrConfig, got %v", err)
	}
}

func TestFundRejectsNonPositive(t *testing.T) {
	tc := newTestClient(t, nil)
	if _, err := tc.Fund(context.Background(), 0); !errors.Is(err, ErrInvalidAmount) {
		t.Fatalf("want ErrInvalidAmount, got %v", err)
	}
}

func TestIsRedeemed(t *testing.T) {
	tc := newTestClient(t, nil)
	tc.bf.setEscrow(7_500_000, "datumhash2", tc.cfg.CellVKHex, []string{"swap-0001", "swap-0007"})

	yes, err := tc.IsRedeemed(context.Background(), "swap-0001")
	if err != nil {
		t.Fatalf("IsRedeemed: %v", err)
	}
	if !yes {
		t.Errorf("swap-0001 should be redeemed")
	}
	no, err := tc.IsRedeemed(context.Background(), "swap-9999")
	if err != nil {
		t.Fatalf("IsRedeemed: %v", err)
	}
	if no {
		t.Errorf("swap-9999 should not be redeemed")
	}
}

func TestIsRedeemedEmptyWhenNoEscrow(t *testing.T) {
	tc := newTestClient(t, nil)
	tc.bf.assetNotFound = true
	yes, err := tc.IsRedeemed(context.Background(), "swap-0001")
	if err != nil {
		t.Fatalf("IsRedeemed: %v", err)
	}
	if yes {
		t.Errorf("an escrow that does not exist has redeemed nothing")
	}
}

func TestBalance(t *testing.T) {
	tc := newTestClient(t, nil)
	tc.bf.setEscrow(7_500_000, "datumhash3", tc.cfg.CellVKHex, []string{"swap-0001"})
	bal, err := tc.Balance(context.Background())
	if err != nil {
		t.Fatalf("Balance: %v", err)
	}
	if bal != 7_500_000 {
		t.Fatalf("balance = %d, want 7500000", bal)
	}
}

func TestBalanceZeroWhenNoEscrow(t *testing.T) {
	tc := newTestClient(t, nil)
	bal, err := tc.Balance(context.Background())
	if err != nil {
		t.Fatalf("Balance: %v", err)
	}
	if bal != 0 {
		t.Fatalf("balance = %d, want 0", bal)
	}
}
