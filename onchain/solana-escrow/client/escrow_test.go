package client

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/clobberhq/clobber/solada/attest"
	solanago "github.com/gagliardetto/solana-go"
)

// fakeRPC is a JSON-RPC server standing in for a Solana node: it answers
// recorded JSON per method and records every call. No test here touches the
// network. It mirrors the pattern in solada/solana/rpcfake_test.go.
type fakeRPC struct {
	t   *testing.T
	srv *httptest.Server

	mu       sync.Mutex
	handlers map[string]func(params []json.RawMessage) string
	calls    []rpcCall
}

type rpcCall struct {
	Method string
	Params []json.RawMessage
}

func newFakeRPC(t *testing.T) *fakeRPC {
	t.Helper()
	f := &fakeRPC{t: t, handlers: map[string]func([]json.RawMessage) string{}}
	f.srv = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeRPC) URL() string { return f.srv.URL }

func (f *fakeRPC) handle(method string, h func([]json.RawMessage) string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.handlers[method] = h
}

func (f *fakeRPC) result(method, raw string) {
	f.handle(method, func([]json.RawMessage) string { return raw })
}

func (f *fakeRPC) calledWith(method string) []rpcCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []rpcCall
	for _, c := range f.calls {
		if c.Method == method {
			out = append(out, c)
		}
	}
	return out
}

func (f *fakeRPC) serve(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	var req struct {
		Method string            `json:"method"`
		Params []json.RawMessage `json:"params"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	f.mu.Lock()
	f.calls = append(f.calls, rpcCall{Method: req.Method, Params: req.Params})
	h, ok := f.handlers[req.Method]
	f.mu.Unlock()

	w.Header().Set("Content-Type", "application/json")
	if !ok {
		f.t.Errorf("fake rpc: unexpected method %q", req.Method)
		fmt.Fprintf(w, `{"jsonrpc":"2.0","id":1,"error":{"code":-32601,"message":"method %s not registered"}}`, req.Method)
		return
	}
	fmt.Fprintf(w, `{"jsonrpc":"2.0","id":1,"result":%s}`, h(req.Params))
}

// --- fixtures -------------------------------------------------------------

func testProgramID() solanago.PublicKey {
	return solanago.MustPublicKeyFromBase58("GyGKxMyg1p9SsHfm15MkNUu1u9TN2JtTspcdmrtGUdse")
}

// deterministic payer key for tests.
func testPayer(t *testing.T) solanago.PrivateKey {
	t.Helper()
	seed := make([]byte, 32)
	for i := range seed {
		seed[i] = 0x11
	}
	return solanago.PrivateKey(ed25519.NewKeyFromSeed(seed))
}

// cellKeyPair returns a deterministic attestation signer and its public key.
func cellKeyPair(t *testing.T) (*attest.KeyPair, []byte) {
	t.Helper()
	seed := make([]byte, 32)
	for i := range seed {
		seed[i] = 0x22
	}
	priv := ed25519.NewKeyFromSeed(seed)
	kp, err := attest.NewKeyPair(priv)
	if err != nil {
		t.Fatalf("NewKeyPair: %v", err)
	}
	return kp, priv.Public().(ed25519.PublicKey)
}

func sampleAttestation(recipient solanago.PublicKey) attest.Attestation {
	return attest.Attestation{
		CellID:      "sandbox-1",
		Market:      "SOL-ADA",
		SwapID:      "swap-unit-0001",
		Chain:       attest.ChainSolana,
		Recipient:   recipient[:],
		Currency:    "SOL",
		AmountMinor: 1_000_000_000,
		SettleSeq:   99,
		IssuedAt:    1_700_000_000,
		Expiry:      4_102_444_800,
	}
}

// wireSendAndBlockhash registers the two methods every submit needs and returns
// the signature string the fake will report for sendTransaction.
func wireSendAndBlockhash(f *fakeRPC) string {
	blockhash := solanago.Hash(testProgramID()).String() // any valid 32-byte base58
	f.result("getLatestBlockhash", fmt.Sprintf(
		`{"context":{"slot":1},"value":{"blockhash":%q,"lastValidBlockHeight":150}}`, blockhash))
	var sig solanago.Signature
	for i := range sig {
		sig[i] = byte(i + 1)
	}
	f.result("sendTransaction", fmt.Sprintf("%q", sig.String()))
	return sig.String()
}

// decodeSentTx pulls the last sendTransaction call and decodes its transaction.
func decodeSentTx(t *testing.T, f *fakeRPC) *solanago.Transaction {
	t.Helper()
	calls := f.calledWith("sendTransaction")
	if len(calls) == 0 {
		t.Fatal("no sendTransaction call recorded")
	}
	last := calls[len(calls)-1]
	var b64 string
	if err := json.Unmarshal(last.Params[0], &b64); err != nil {
		t.Fatalf("sendTransaction param 0: %v", err)
	}
	raw, err := base64.StdEncoding.DecodeString(b64)
	if err != nil {
		t.Fatalf("base64 decode tx: %v", err)
	}
	tx, err := solanago.TransactionFromBytes(raw)
	if err != nil {
		t.Fatalf("decode tx: %v", err)
	}
	return tx
}

// --- tests ----------------------------------------------------------------

func TestAnchorDiscriminatorMatchesAnchorConstant(t *testing.T) {
	// Anchor's well-known discriminator for "initialize" is a fixed constant;
	// reproducing it proves the sha256("global:<name>")[:8] rule is correct.
	got := anchorDiscriminator("initialize")
	want := []byte{175, 175, 109, 31, 13, 152, 155, 237}
	if string(got) != string(want) {
		t.Fatalf("initialize discriminator = %v, want %v", got, want)
	}
}

func TestNewClientRejectsBadConfig(t *testing.T) {
	if _, err := NewClient(Config{Payer: testPayer(t)}); err == nil {
		t.Fatal("expected error when ProgramID is zero")
	}
	if _, err := NewClient(Config{ProgramID: testProgramID()}); err == nil {
		t.Fatal("expected error when Payer is empty")
	}
}

func TestPayoutComposesEd25519AndPayout(t *testing.T) {
	f := newFakeRPC(t)
	wantSig := wireSendAndBlockhash(f)

	payer := testPayer(t)
	c, err := NewClient(Config{RPCURL: f.URL(), ProgramID: testProgramID(), Payer: payer, SkipPreflight: true})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	kp, cellPub := cellKeyPair(t)
	recipient := solanago.MustPublicKeyFromBase58("9hSR6S7WPtxmTojgo6GG3k4yDPecgJY292j7xrsUGWBu")
	att := sampleAttestation(recipient)
	signed, err := kp.Sign(att)
	if err != nil {
		t.Fatalf("Sign: %v", err)
	}

	gotSig, err := c.Payout(context.Background(), signed)
	if err != nil {
		t.Fatalf("Payout: %v", err)
	}
	if gotSig != wantSig {
		t.Fatalf("Payout returned sig %q, want %q", gotSig, wantSig)
	}

	tx := decodeSentTx(t, f)
	if len(tx.Message.Instructions) != 2 {
		t.Fatalf("expected 2 instructions (ed25519 + payout), got %d", len(tx.Message.Instructions))
	}

	// First instruction: the Ed25519 verify, binding the exact pubkey, message
	// and signature.
	edInst := tx.Message.Instructions[0]
	edProg := tx.Message.AccountKeys[edInst.ProgramIDIndex]
	if !edProg.Equals(Ed25519ProgramID) {
		t.Fatalf("instruction 0 program = %s, want Ed25519 program", edProg)
	}
	message, err := attest.Encode(att)
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}
	pk, sig, msg := parseEd25519ForTest(t, []byte(edInst.Data))
	if string(pk) != string(cellPub) {
		t.Fatalf("ed25519 pubkey mismatch")
	}
	if string(sig) != string(signed.Sig) {
		t.Fatalf("ed25519 signature mismatch")
	}
	if string(msg) != string(message) {
		t.Fatalf("ed25519 message mismatch:\n got %x\n want %x", msg, message)
	}

	// Second instruction: the payout, to our program, discriminator + args + sig.
	payoutInst := tx.Message.Instructions[1]
	payoutProg := tx.Message.AccountKeys[payoutInst.ProgramIDIndex]
	if !payoutProg.Equals(testProgramID()) {
		t.Fatalf("instruction 1 program = %s, want escrow program", payoutProg)
	}
	assertPayoutData(t, []byte(payoutInst.Data), att, signed.Sig)

	// The payout account metas, in order, with the right writable/signer flags.
	metas, err := payoutInst.ResolveInstructionAccounts(&tx.Message)
	if err != nil {
		t.Fatalf("ResolveInstructionAccounts: %v", err)
	}
	redeemed := c.RedeemedAddress(att.SwapID)
	want := []struct {
		key      solanago.PublicKey
		writable bool
		signer   bool
	}{
		{c.EscrowAddress(), false, false},
		{c.VaultAddress(), true, false},
		{recipient, true, false},
		{redeemed, true, false},
		{payer.PublicKey(), true, true},
		{solanago.SysVarInstructionsPubkey, false, false},
		{solanago.SystemProgramID, false, false},
	}
	if len(metas) != len(want) {
		t.Fatalf("payout has %d accounts, want %d", len(metas), len(want))
	}
	for i, w := range want {
		if !metas[i].PublicKey.Equals(w.key) {
			t.Fatalf("payout account %d = %s, want %s", i, metas[i].PublicKey, w.key)
		}
		if metas[i].IsWritable != w.writable || metas[i].IsSigner != w.signer {
			t.Fatalf("payout account %d (%s): writable=%v signer=%v, want writable=%v signer=%v",
				i, w.key, metas[i].IsWritable, metas[i].IsSigner, w.writable, w.signer)
		}
	}
}

func TestFundBuildsInstruction(t *testing.T) {
	f := newFakeRPC(t)
	wireSendAndBlockhash(f)
	payer := testPayer(t)
	c, err := NewClient(Config{RPCURL: f.URL(), ProgramID: testProgramID(), Payer: payer, SkipPreflight: true})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	if _, err := c.Fund(context.Background(), 2_000_000_000); err != nil {
		t.Fatalf("Fund: %v", err)
	}
	tx := decodeSentTx(t, f)
	if len(tx.Message.Instructions) != 1 {
		t.Fatalf("expected 1 instruction, got %d", len(tx.Message.Instructions))
	}
	inst := tx.Message.Instructions[0]
	data := []byte(inst.Data)
	if string(data[:8]) != string(anchorDiscriminator("fund")) {
		t.Fatalf("fund discriminator mismatch")
	}
	if got := binary.LittleEndian.Uint64(data[8:16]); got != 2_000_000_000 {
		t.Fatalf("fund amount = %d, want 2000000000", got)
	}
	metas, err := inst.ResolveInstructionAccounts(&tx.Message)
	if err != nil {
		t.Fatalf("ResolveInstructionAccounts: %v", err)
	}
	if len(metas) != 4 {
		t.Fatalf("fund has %d accounts, want 4", len(metas))
	}
	if !metas[1].PublicKey.Equals(c.VaultAddress()) || !metas[1].IsWritable {
		t.Fatalf("fund account 1 must be the writable vault")
	}
	if !metas[2].PublicKey.Equals(payer.PublicKey()) || !metas[2].IsSigner {
		t.Fatalf("fund account 2 must be the signing funder")
	}
}

func TestFundRefusesNonPositiveAmount(t *testing.T) {
	// The amount is int64 to match solada/escrow.Escrow; a non-positive one is
	// refused before any RPC, so this needs no node.
	c, err := NewClient(Config{RPCURL: "http://127.0.0.1:0", ProgramID: testProgramID(), Payer: testPayer(t)})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	for _, amt := range []int64{0, -1} {
		if _, err := c.Fund(context.Background(), amt); !errors.Is(err, ErrBadAmount) {
			t.Errorf("Fund(%d) error = %v, want ErrBadAmount", amt, err)
		}
	}
}

func TestInitializeBuildsInstruction(t *testing.T) {
	f := newFakeRPC(t)
	wireSendAndBlockhash(f)
	payer := testPayer(t)
	c, err := NewClient(Config{RPCURL: f.URL(), ProgramID: testProgramID(), Payer: payer, SkipPreflight: true})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	var cellPub [32]byte
	for i := range cellPub {
		cellPub[i] = byte(i + 3)
	}
	if _, err := c.Initialize(context.Background(), cellPub, 1); err != nil {
		t.Fatalf("Initialize: %v", err)
	}
	tx := decodeSentTx(t, f)
	inst := tx.Message.Instructions[0]
	data := []byte(inst.Data)
	if string(data[:8]) != string(anchorDiscriminator("initialize")) {
		t.Fatalf("initialize discriminator mismatch")
	}
	if string(data[8:40]) != string(cellPub[:]) {
		t.Fatalf("initialize cell pubkey mismatch")
	}
	if data[40] != 1 {
		t.Fatalf("initialize chain tag = %d, want 1", data[40])
	}
}

func TestBalanceReadsVault(t *testing.T) {
	f := newFakeRPC(t)
	f.result("getBalance", `{"context":{"slot":1},"value":123456789}`)
	c, err := NewClient(Config{RPCURL: f.URL(), ProgramID: testProgramID(), Payer: testPayer(t)})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	got, err := c.Balance(context.Background())
	if err != nil {
		t.Fatalf("Balance: %v", err)
	}
	if got != 123456789 {
		t.Fatalf("Balance = %d, want 123456789", got)
	}
	// It queried the vault PDA.
	calls := f.calledWith("getBalance")
	if len(calls) != 1 {
		t.Fatalf("expected 1 getBalance call, got %d", len(calls))
	}
	var addr string
	if err := json.Unmarshal(calls[0].Params[0], &addr); err != nil {
		t.Fatalf("getBalance param: %v", err)
	}
	if addr != c.VaultAddress().String() {
		t.Fatalf("getBalance queried %s, want vault %s", addr, c.VaultAddress())
	}
}

func TestIsRedeemed(t *testing.T) {
	c, err := NewClient(Config{ProgramID: testProgramID(), Payer: testPayer(t)})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	swapID := "swap-unit-0001"

	// exists -> true
	fExists := newFakeRPC(t)
	fExists.result("getAccountInfo", fmt.Sprintf(
		`{"context":{"slot":1},"value":{"lamports":890880,"owner":%q,"data":["","base64"],"executable":false,"rentEpoch":0}}`,
		testProgramID().String()))
	cExists, _ := NewClient(Config{RPCURL: fExists.URL(), ProgramID: testProgramID(), Payer: testPayer(t)})
	red, err := cExists.IsRedeemed(context.Background(), swapID)
	if err != nil {
		t.Fatalf("IsRedeemed(exists): %v", err)
	}
	if !red {
		t.Fatal("expected IsRedeemed true for an existing marker")
	}

	// not found -> false
	fMissing := newFakeRPC(t)
	fMissing.result("getAccountInfo", `{"context":{"slot":1},"value":null}`)
	cMissing, _ := NewClient(Config{RPCURL: fMissing.URL(), ProgramID: testProgramID(), Payer: testPayer(t)})
	red, err = cMissing.IsRedeemed(context.Background(), swapID)
	if err != nil {
		t.Fatalf("IsRedeemed(missing): %v", err)
	}
	if red {
		t.Fatal("expected IsRedeemed false for a missing marker")
	}
	_ = c
}

func TestPayoutRejectsNonSolanaChain(t *testing.T) {
	c, err := NewClient(Config{ProgramID: testProgramID(), Payer: testPayer(t)})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	kp, _ := cellKeyPair(t)
	recipient := solanago.MustPublicKeyFromBase58("9hSR6S7WPtxmTojgo6GG3k4yDPecgJY292j7xrsUGWBu")
	att := sampleAttestation(recipient)
	att.Chain = attest.ChainCardano
	signed, err := kp.Sign(att)
	if err != nil {
		t.Fatalf("Sign: %v", err)
	}
	if _, err := c.Payout(context.Background(), signed); err == nil {
		t.Fatal("expected Payout to reject a non-Solana chain")
	}
}

func TestPayoutRejectsBadRecipientLength(t *testing.T) {
	c, err := NewClient(Config{ProgramID: testProgramID(), Payer: testPayer(t)})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	kp, _ := cellKeyPair(t)
	att := attest.Attestation{
		CellID:      "sandbox-1",
		Market:      "SOL-ADA",
		SwapID:      "swap-unit-0002",
		Chain:       attest.ChainSolana,
		Recipient:   []byte{0x01, 0x02, 0x03}, // not 32 bytes
		Currency:    "SOL",
		AmountMinor: 1,
		SettleSeq:   1,
		IssuedAt:    1,
		Expiry:      2,
	}
	signed, err := kp.Sign(att)
	if err != nil {
		t.Fatalf("Sign: %v", err)
	}
	if _, err := c.Payout(context.Background(), signed); err == nil {
		t.Fatal("expected Payout to reject a non-32-byte recipient")
	}
}

func TestEd25519InstructionRoundTrip(t *testing.T) {
	pk := make([]byte, 32)
	sig := make([]byte, 64)
	for i := range pk {
		pk[i] = byte(i)
	}
	for i := range sig {
		sig[i] = byte(255 - i)
	}
	msg := []byte("hello solada attestation")
	data := buildEd25519InstructionData(pk, sig, msg)
	gotPk, gotSig, gotMsg := parseEd25519ForTest(t, data)
	if string(gotPk) != string(pk) || string(gotSig) != string(sig) || string(gotMsg) != string(msg) {
		t.Fatal("ed25519 instruction data did not round-trip")
	}
	// Offsets match the message-codec layout: pubkey at 16, sig at 48, msg at 112.
	if binary.LittleEndian.Uint16(data[2:4]) != 48 {
		t.Fatalf("signature_offset = %d, want 48", binary.LittleEndian.Uint16(data[2:4]))
	}
	if binary.LittleEndian.Uint16(data[6:8]) != 16 {
		t.Fatalf("public_key_offset = %d, want 16", binary.LittleEndian.Uint16(data[6:8]))
	}
	if binary.LittleEndian.Uint16(data[10:12]) != 112 {
		t.Fatalf("message_data_offset = %d, want 112", binary.LittleEndian.Uint16(data[10:12]))
	}
}

// --- test-only decoders ---------------------------------------------------

// parseEd25519ForTest extracts pubkey, signature and message from an Ed25519
// program instruction data blob, the mirror of solada_message_codec's parser.
func parseEd25519ForTest(t *testing.T, data []byte) (pk, sig, msg []byte) {
	t.Helper()
	if len(data) < 16 {
		t.Fatalf("ed25519 data too short: %d", len(data))
	}
	if data[0] != 1 {
		t.Fatalf("ed25519 num_signatures = %d, want 1", data[0])
	}
	sigOff := binary.LittleEndian.Uint16(data[2:4])
	pkOff := binary.LittleEndian.Uint16(data[6:8])
	msgOff := binary.LittleEndian.Uint16(data[10:12])
	msgLen := binary.LittleEndian.Uint16(data[12:14])
	return data[pkOff : pkOff+32], data[sigOff : sigOff+64], data[msgOff : msgOff+uint16(msgLen)]
}

// assertPayoutData decodes the payout instruction data and checks it against the
// attestation and signature. Layout: 8-byte discriminator, Borsh PayoutArgs, then
// the 64-byte signature.
func assertPayoutData(t *testing.T, data []byte, att attest.Attestation, sig []byte) {
	t.Helper()
	if string(data[:8]) != string(anchorDiscriminator("payout")) {
		t.Fatal("payout discriminator mismatch")
	}
	p := data[8:]
	readStr := func() string {
		n := binary.LittleEndian.Uint32(p[:4])
		p = p[4:]
		s := string(p[:n])
		p = p[n:]
		return s
	}
	if got := readStr(); got != att.CellID {
		t.Fatalf("cell_id = %q, want %q", got, att.CellID)
	}
	if got := readStr(); got != att.Market {
		t.Fatalf("market = %q, want %q", got, att.Market)
	}
	if got := readStr(); got != att.SwapID {
		t.Fatalf("swap_id = %q, want %q", got, att.SwapID)
	}
	if got := p[0]; got != byte(att.Chain) {
		t.Fatalf("chain = %d, want %d", got, byte(att.Chain))
	}
	p = p[1:]
	if got := readStr(); got != att.Currency {
		t.Fatalf("currency = %q, want %q", got, att.Currency)
	}
	if got := binary.LittleEndian.Uint64(p[:8]); got != att.AmountMinor {
		t.Fatalf("amount_minor = %d, want %d", got, att.AmountMinor)
	}
	p = p[8:]
	if got := binary.LittleEndian.Uint64(p[:8]); got != att.SettleSeq {
		t.Fatalf("settle_seq = %d, want %d", got, att.SettleSeq)
	}
	p = p[8:]
	if got := int64(binary.LittleEndian.Uint64(p[:8])); got != att.IssuedAt {
		t.Fatalf("issued_at = %d, want %d", got, att.IssuedAt)
	}
	p = p[8:]
	if got := int64(binary.LittleEndian.Uint64(p[:8])); got != att.Expiry {
		t.Fatalf("expiry = %d, want %d", got, att.Expiry)
	}
	p = p[8:]
	if string(p) != string(sig) {
		t.Fatalf("trailing signature mismatch: got %d bytes", len(p))
	}
}
