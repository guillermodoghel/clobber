package solana

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/clobberhq/clobber/solada"
	solanago "github.com/gagliardetto/solana-go"
)

// txFixture builds a recorded getTransaction response (encoding json, the RPC
// default) for a transfer from payer to watched inside one transaction.
func txFixture(sig solanago.Signature, payer, watched solanago.PublicKey, prePayer, postPayer, preWatched, postWatched uint64, failed bool) string {
	metaErr := "null"
	status := `{"Ok":null}`
	if failed {
		metaErr = `{"InstructionError":[0,{"Custom":1}]}`
		status = `{"Err":{"InstructionError":[0,{"Custom":1}]}}`
	}
	return fmt.Sprintf(`{
  "slot": 315000000,
  "blockTime": 1755900000,
  "transaction": {
    "signatures": ["%s"],
    "message": {
      "accountKeys": ["%s", "%s", "11111111111111111111111111111111"],
      "header": {"numRequiredSignatures": 1, "numReadonlySignedAccounts": 0, "numReadonlyUnsignedAccounts": 1},
      "recentBlockhash": "%s",
      "instructions": [{"programIdIndex": 2, "accounts": [0, 1], "data": "3Bxs4NN8M2Yn4TLb"}]
    }
  },
  "meta": {
    "err": %s,
    "status": %s,
    "fee": 5000,
    "preBalances": [%d, %d, 1],
    "postBalances": [%d, %d, 1],
    "innerInstructions": [],
    "logMessages": [],
    "preTokenBalances": [],
    "postTokenBalances": [],
    "rewards": [],
    "loadedAddresses": {"readonly": [], "writable": []},
    "computeUnitsConsumed": 150
  }
}`, sig, payer, watched, testHash(90), metaErr, status, prePayer, preWatched, postPayer, postWatched)
}

// sigListFixture builds a recorded getSignaturesForAddress response, newest
// first, as the RPC returns it.
func sigListFixture(entries ...struct {
	sig    solanago.Signature
	failed bool
},
) string {
	var b strings.Builder
	b.WriteString("[")
	for i, e := range entries {
		if i > 0 {
			b.WriteString(",")
		}
		errField := "null"
		if e.failed {
			errField = `{"InstructionError":[0,{"Custom":1}]}`
		}
		fmt.Fprintf(&b, `{"signature":"%s","slot":%d,"err":%s,"memo":null,"blockTime":1755900000,"confirmationStatus":"finalized"}`,
			e.sig, 315000000-i, errField)
	}
	b.WriteString("]")
	return b.String()
}

type sigEntry = struct {
	sig    solanago.Signature
	failed bool
}

func TestWatcherPollFindsDepositsAndFloorsToMinorUnits(t *testing.T) {
	watched := testPubkey(1)
	payer := testPubkey(40)

	// Oldest to newest: a real deposit, a dust deposit below one minor unit,
	// an outgoing transfer, and a failed transaction.
	deposit := testSig(10)
	dust := testSig(20)
	outgoing := testSig(30)
	failed := testSig(40)

	f := newFakeRPC(t)
	f.handle("getSignaturesForAddress", func(params []json.RawMessage) (string, *rpcError) {
		var opts struct {
			Commitment string `json:"commitment"`
			Until      string `json:"until"`
			Limit      int    `json:"limit"`
		}
		if err := json.Unmarshal(params[1], &opts); err != nil {
			t.Fatalf("opts: %v", err)
		}
		if opts.Commitment != "finalized" {
			t.Errorf("getSignaturesForAddress commitment = %q, want finalized", opts.Commitment)
		}
		if opts.Until != "" {
			// Caught up: nothing newer than the cursor.
			return "[]", nil
		}
		return sigListFixture(
			sigEntry{failed, true},
			sigEntry{outgoing, false},
			sigEntry{dust, false},
			sigEntry{deposit, false},
		), nil
	})
	f.handle("getTransaction", func(params []json.RawMessage) (string, *rpcError) {
		var sig string
		if err := json.Unmarshal(params[0], &sig); err != nil {
			t.Fatalf("sig param: %v", err)
		}
		var opts struct {
			Commitment string `json:"commitment"`
			Encoding   string `json:"encoding"`
		}
		if err := json.Unmarshal(params[1], &opts); err != nil {
			t.Fatalf("opts: %v", err)
		}
		if opts.Commitment != "finalized" {
			t.Errorf("getTransaction commitment = %q, want finalized", opts.Commitment)
		}
		switch sig {
		case deposit.String():
			// 123456789 lamports in: 123 minor units, the 456789 lamports
			// of dust stay on chain.
			return txFixture(deposit, payer, watched, 1_000_000_000, 876_538_211, 0, 123_456_789, false), nil
		case dust.String():
			// 7 lamports: below one minor unit, nothing to credit.
			return txFixture(dust, payer, watched, 876_538_211, 876_538_204, 123_456_789, 123_456_796, false), nil
		case outgoing.String():
			// The watched address pays out: not a deposit.
			return txFixture(outgoing, payer, watched, 876_538_204, 976_538_204, 123_456_796, 23_456_796, false), nil
		case failed.String():
			t.Errorf("getTransaction called for the failed signature %s", sig)
			return "null", nil
		}
		t.Fatalf("getTransaction for unexpected signature %s", sig)
		return "", nil
	})

	w, err := NewWatcher(WatcherConfig{RPCURL: f.URL()})
	if err != nil {
		t.Fatalf("NewWatcher: %v", err)
	}

	addrs := []string{watched.String()}
	deps, cur, err := w.Poll(context.Background(), nil, addrs)
	if err != nil {
		t.Fatalf("Poll: %v", err)
	}
	if len(deps) != 1 {
		t.Fatalf("deposits = %+v, want exactly one", deps)
	}
	want := solada.Deposit{
		Chain:       solada.ChainSolana,
		Address:     watched.String(),
		TxID:        deposit.String(),
		OutIndex:    0,
		AmountMinor: 123,
	}
	if deps[0] != want {
		t.Fatalf("deposit = %+v, want %+v", deps[0], want)
	}

	// The cursor names the newest signature seen, failed ones included: they
	// are history too and the next poll must not walk back over them.
	st, err := decodeCursor(cur)
	if err != nil {
		t.Fatalf("decodeCursor: %v", err)
	}
	if got := st.Last[watched.String()]; got != failed.String() {
		t.Fatalf("cursor last = %s, want %s", got, failed.String())
	}

	// Polling again with the same cursor is safe and returns the same
	// deposits: the caller dedupes by (TxID, OutIndex).
	again, cur2, err := w.Poll(context.Background(), nil, addrs)
	if err != nil {
		t.Fatalf("Poll again: %v", err)
	}
	if len(again) != 1 || again[0] != want {
		t.Fatalf("repeat poll = %+v, want %+v", again, want)
	}
	if !bytes.Equal(cur, cur2) {
		t.Fatalf("repeat poll cursor = %s, want %s", cur2, cur)
	}

	// Polling with the returned cursor asks the node with `until` and finds
	// nothing new, leaving the cursor where it was.
	none, cur3, err := w.Poll(context.Background(), cur, addrs)
	if err != nil {
		t.Fatalf("Poll with cursor: %v", err)
	}
	if len(none) != 0 {
		t.Fatalf("deposits past the cursor = %+v, want none", none)
	}
	if !bytes.Equal(cur, cur3) {
		t.Fatalf("cursor moved on an empty poll: %s -> %s", cur, cur3)
	}
	last := f.calledWith("getSignaturesForAddress")
	var opts struct {
		Until string `json:"until"`
	}
	last[len(last)-1].param(t, 1, &opts)
	if opts.Until != failed.String() {
		t.Fatalf("until = %q, want %q", opts.Until, failed.String())
	}
}

func TestWatcherPollRejectsUnreadableTransaction(t *testing.T) {
	watched := testPubkey(3)
	sig := testSig(11)

	f := newFakeRPC(t)
	f.result("getSignaturesForAddress", sigListFixture(sigEntry{sig, false}))
	// The node that listed the signature cannot serve the transaction: a
	// lagging pool member. The poll must fail rather than step over it.
	f.result("getTransaction", "null")

	w, err := NewWatcher(WatcherConfig{RPCURL: f.URL()})
	if err != nil {
		t.Fatalf("NewWatcher: %v", err)
	}
	deps, cur, err := w.Poll(context.Background(), nil, []string{watched.String()})
	if err == nil {
		t.Fatalf("Poll = %+v, want an error", deps)
	}
	if len(cur) != 0 {
		t.Fatalf("cursor = %s, want the incoming cursor unchanged", cur)
	}
}

func TestWatcherPollPagesBackwards(t *testing.T) {
	watched := testPubkey(5)
	payer := testPubkey(60)
	newest, middle, oldest := testSig(50), testSig(60), testSig(70)

	f := newFakeRPC(t)
	f.handle("getSignaturesForAddress", func(params []json.RawMessage) (string, *rpcError) {
		var opts struct {
			Before string `json:"before"`
		}
		if err := json.Unmarshal(params[1], &opts); err != nil {
			t.Fatalf("opts: %v", err)
		}
		switch opts.Before {
		case "":
			return sigListFixture(sigEntry{newest, false}, sigEntry{middle, false}), nil
		case middle.String():
			return sigListFixture(sigEntry{oldest, false}), nil
		}
		t.Fatalf("unexpected before = %q", opts.Before)
		return "", nil
	})
	f.handle("getTransaction", func(params []json.RawMessage) (string, *rpcError) {
		var sig string
		if err := json.Unmarshal(params[0], &sig); err != nil {
			t.Fatalf("sig param: %v", err)
		}
		return txFixture(solanago.MustSignatureFromBase58(sig), payer, watched, 5_000_000_000, 4_000_000_000, 0, 1_000_000_000, false), nil
	})

	w, err := NewWatcher(WatcherConfig{RPCURL: f.URL(), PageLimit: 2, MaxPages: 5})
	if err != nil {
		t.Fatalf("NewWatcher: %v", err)
	}
	deps, cur, err := w.Poll(context.Background(), nil, []string{watched.String()})
	if err != nil {
		t.Fatalf("Poll: %v", err)
	}
	if len(deps) != 3 {
		t.Fatalf("deposits = %d, want 3 across both pages", len(deps))
	}
	// Oldest first, so the caller credits in chain order.
	if deps[0].TxID != oldest.String() || deps[2].TxID != newest.String() {
		t.Fatalf("deposit order = %s..%s, want %s..%s", deps[0].TxID, deps[2].TxID, oldest, newest)
	}
	st, err := decodeCursor(cur)
	if err != nil {
		t.Fatalf("decodeCursor: %v", err)
	}
	if st.Last[watched.String()] != newest.String() {
		t.Fatalf("cursor last = %s, want %s", st.Last[watched.String()], newest)
	}
}

func TestWatcherPollRefusesToTruncateBackfill(t *testing.T) {
	watched := testPubkey(7)

	f := newFakeRPC(t)
	f.result("getSignaturesForAddress", sigListFixture(sigEntry{testSig(80), false}, sigEntry{testSig(90), false}))

	w, err := NewWatcher(WatcherConfig{RPCURL: f.URL(), PageLimit: 2, MaxPages: 1})
	if err != nil {
		t.Fatalf("NewWatcher: %v", err)
	}
	if _, _, err := w.Poll(context.Background(), nil, []string{watched.String()}); err == nil {
		t.Fatal("Poll succeeded on a truncated backfill, want an error")
	}
}

func TestCursorRoundTrip(t *testing.T) {
	addr := testPubkey(9).String()
	sig := testSig(99).String()

	empty, err := decodeCursor(nil)
	if err != nil {
		t.Fatalf("decodeCursor(nil): %v", err)
	}
	if len(empty.Last) != 0 {
		t.Fatalf("empty cursor = %+v", empty)
	}

	enc, err := encodeCursor(cursorState{Last: map[string]string{addr: sig}})
	if err != nil {
		t.Fatalf("encodeCursor: %v", err)
	}
	back, err := decodeCursor(enc)
	if err != nil {
		t.Fatalf("decodeCursor: %v", err)
	}
	if back.V != cursorVersion || back.Last[addr] != sig {
		t.Fatalf("round trip = %+v, want %s -> %s", back, addr, sig)
	}

	// Same state, same bytes: the caller can compare cursors.
	again, err := encodeCursor(back)
	if err != nil {
		t.Fatalf("encodeCursor again: %v", err)
	}
	if !bytes.Equal(enc, again) {
		t.Fatalf("encoding is not stable: %s vs %s", enc, again)
	}

	if _, err := decodeCursor(solada.Cursor(`{"v":99,"last":{}}`)); err == nil {
		t.Fatal("decodeCursor accepted an unknown version")
	}
	if _, err := decodeCursor(solada.Cursor(`not json`)); err == nil {
		t.Fatal("decodeCursor accepted garbage")
	}
}

func TestMinorFromLamports(t *testing.T) {
	cases := []struct {
		lamports int64
		want     int64
	}{
		{0, 0},
		{999_999, 0},   // dust below one minor unit
		{1_000_000, 1}, // one minor unit exactly
		{1_999_999, 1}, // floored, the 999999 lamports stay behind
		{123_456_789, 123},
		{1_000_000_000, 1_000}, // 1 SOL
		{-5, 0},                // outgoing is not a deposit
	}
	for _, c := range cases {
		if got := minorFromLamports(c.lamports); got != c.want {
			t.Errorf("minorFromLamports(%d) = %d, want %d", c.lamports, got, c.want)
		}
	}
}

func TestLamportsFromMinor(t *testing.T) {
	got, err := lamportsFromMinor(12_345)
	if err != nil {
		t.Fatalf("lamportsFromMinor: %v", err)
	}
	if got != 12_345_000_000 {
		t.Fatalf("lamportsFromMinor = %d, want 12345000000", got)
	}
	if _, err := lamportsFromMinor(0); err == nil {
		t.Fatal("lamportsFromMinor(0) succeeded, want an error")
	}
	if _, err := lamportsFromMinor(-1); err == nil {
		t.Fatal("lamportsFromMinor(-1) succeeded, want an error")
	}
	if _, err := lamportsFromMinor(1 << 62); err == nil {
		t.Fatal("lamportsFromMinor overflowed silently")
	}
}

func TestWatcherBalanceFloorsToMinorUnitsAtFinalized(t *testing.T) {
	vault := testPubkey(7)
	f := newFakeRPC(t)
	// 90_000_000 lamports plus 999_999 of dust: 90 minor units, and the
	// remainder stays on chain, on the safe side of proof of reserves.
	f.handle("getBalance", func(params []json.RawMessage) (string, *rpcError) {
		var addr string
		if err := json.Unmarshal(params[0], &addr); err != nil {
			t.Fatalf("address param: %v", err)
		}
		if addr != vault.String() {
			t.Errorf("getBalance asked for %q, want %q", addr, vault)
		}
		var opts struct {
			Commitment string `json:"commitment"`
		}
		if len(params) > 1 {
			if err := json.Unmarshal(params[1], &opts); err != nil {
				t.Fatalf("opts: %v", err)
			}
		}
		if opts.Commitment != "finalized" {
			t.Errorf("getBalance commitment = %q, want finalized", opts.Commitment)
		}
		return `{"context":{"slot":100},"value":90999999}`, nil
	})

	w, err := NewWatcher(WatcherConfig{RPCURL: f.URL()})
	if err != nil {
		t.Fatalf("NewWatcher: %v", err)
	}
	got, err := w.Balance(context.Background(), vault.String())
	if err != nil {
		t.Fatalf("Balance: %v", err)
	}
	if got != 90 {
		t.Fatalf("Balance = %d, want 90 minor units", got)
	}
	if n := f.countOf("getBalance"); n != 1 {
		t.Fatalf("getBalance called %d times", n)
	}
}

func TestWatcherBalanceRefusesAnAddressThatIsNotOne(t *testing.T) {
	f := newFakeRPC(t)
	w, err := NewWatcher(WatcherConfig{RPCURL: f.URL()})
	if err != nil {
		t.Fatalf("NewWatcher: %v", err)
	}
	if _, err := w.Balance(context.Background(), "not-a-pubkey"); err == nil {
		t.Fatal("Balance accepted an address that is not one")
	}
	if n := f.countOf("getBalance"); n != 0 {
		t.Fatalf("a bad address still reached the node %d times", n)
	}
}

// The scale in adapter.go is what fixes the lamport divisor: 9 on chain
// decimals against a scale 3 currency.
func TestScaleMatchesAdapterContract(t *testing.T) {
	want := int64(1)
	for i := solada.ScaleSOL; i < 9; i++ {
		want *= 10
	}
	if want != lamportsPerMinor {
		t.Fatalf("lamportsPerMinor = %d, want %d for scale %d", lamportsPerMinor, want, solada.ScaleSOL)
	}
}
