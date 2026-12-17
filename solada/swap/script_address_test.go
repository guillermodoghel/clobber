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
	"github.com/clobberhq/clobber/solada/cardanosign"
	"github.com/clobberhq/clobber/solada/fake"
)

// Two clearly-derived preprod enterprise addresses over the same 28 byte
// credential of 0xAB: one whose payment credential is a script (header type 7)
// and one whose payment credential is a key (header type 6). Reproduce them by
// bech32 encoding {0x70|0xAB*28} and {0x60|0xAB*28} under hrp addr_test. The
// classifier (cardanosign.EnsurePayable) is what decides them, so a wrong string
// here would surface as a decode error rather than a script refusal, and this
// test would fail loudly.
const (
	scriptAddrTestnet = "addr_test1wz46h2at4w46h2at4w46h2at4w46h2at4w46h2at4w46h2c8u0yty"
	keyAddrTestnet    = "addr_test1vz46h2at4w46h2at4w46h2at4w46h2at4w46h2at4w46h2cw5nyuy"
)

// validatingCardano is the fake Cardano side plus the real payout-address check,
// so the creation path can be tested against a real script address through the
// same predicate the executor uses.
type validatingCardano struct {
	*fake.Chain
}

func (v validatingCardano) ValidatePayoutAddress(addr string) error {
	return cardanosign.EnsurePayable(addr)
}

// scriptHarness wires an orchestrator whose Cardano executor validates payout
// addresses, so a sol_to_ada creation (which pays out on Cardano) runs the
// script-address guard.
type scriptHarness struct {
	orch  *Orchestrator
	store *Store
	sol   *fake.Chain
}

func newScriptHarness(t *testing.T) *scriptHarness {
	t.Helper()
	sol := fake.New(solada.ChainSolana)
	ada := validatingCardano{Chain: fake.New(solada.ChainCardano)}
	store, err := Open(filepath.Join(t.TempDir(), "state.json"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	api := newStubClobber()
	market, err := DiscoverMarket(context.Background(), api, "SOL-ADA")
	if err != nil {
		t.Fatalf("DiscoverMarket: %v", err)
	}
	now := time.Date(2026, 8, 23, 12, 0, 0, 0, time.UTC)
	ids := 0
	chains := map[solada.Chain]ChainSet{
		solada.ChainSolana: {
			Chain: solada.ChainSolana, Currency: "SOL", Scale: solada.ScaleSOL, Confirmations: 1,
			MinMinor: solMinor(t, "0.01"), MaxMinor: solMinor(t, "5"), MinPayoutMinor: solMinor(t, "0.01"),
			Watcher: sol, Executor: sol, Addresses: sol,
		},
		solada.ChainCardano: {
			Chain: solada.ChainCardano, Currency: "ADA", Scale: solada.ScaleADA, Confirmations: 15,
			MinMinor: adaMinor(t, "5"), MaxMinor: adaMinor(t, "2000"), MinPayoutMinor: adaMinor(t, "2"),
			Watcher: ada, Executor: ada, Addresses: ada,
		},
	}
	orch, err := New(Config{
		Store: store, Market: market, Admin: api, Trading: api, Chains: chains,
		SwapTTL: 30 * time.Minute, LateDepositGrace: time.Hour, SlippageBps: 50,
		AccountPrefix: "solada", QuoteTTL: 0,
		Now:   func() time.Time { return now },
		NewID: func() string { ids++; return "sw_" + strconv.Itoa(ids) },
		Log:   slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return &scriptHarness{orch: orch, store: store, sol: sol}
}

// TestCreateRefusesScriptAddress is the funds-safety guard at the earliest honest
// point: a sol_to_ada swap to a Cardano script address is refused at creation,
// with a clear API error, before any address is minted or deposit taken.
func TestCreateRefusesScriptAddress(t *testing.T) {
	h := newScriptHarness(t)

	_, err := h.orch.Create(context.Background(), CreateRequest{
		Direction: SOLToADA, ToAddress: scriptAddrTestnet, ClientIP: "203.0.113.1",
	})
	var apiErr *APIError
	if !errors.As(err, &apiErr) {
		t.Fatalf("Create to a script address = %v, want an APIError", err)
	}
	if apiErr.Status != 400 {
		t.Errorf("status %d, want 400", apiErr.Status)
	}
	if apiErr.Code != "script_address" {
		t.Errorf("code %q, want script_address", apiErr.Code)
	}
	const wantMsg = "this Cardano address is a script address; payouts to script addresses are refused because funds can be permanently locked"
	if apiErr.Message != wantMsg {
		t.Errorf("message %q, want %q", apiErr.Message, wantMsg)
	}

	// A rejected creation mints nothing: no swap row, no account, no address.
	if got := len(h.store.List()); got != 0 {
		t.Errorf("a refused creation left %d swaps, want 0", got)
	}
}

// TestCreateAcceptsKeyAddress: the guard refuses only script addresses, not the
// key addresses the corridor is meant to pay.
func TestCreateAcceptsKeyAddress(t *testing.T) {
	h := newScriptHarness(t)

	sw, err := h.orch.Create(context.Background(), CreateRequest{
		Direction: SOLToADA, ToAddress: keyAddrTestnet, ClientIP: "203.0.113.2",
	})
	if err != nil {
		t.Fatalf("Create to a key address = %v, want acceptance", err)
	}
	if sw.State != StateAwaitingDeposit {
		t.Errorf("a created swap is %s, want awaiting_deposit", sw.State)
	}
}

// TestCreateGuardIsScopedToTheCardanoPayout: the guard runs against the payout
// chain, so an ada_to_sol swap (which pays out on Solana, no validator) is not
// second-guessing a Cardano string handed as its Solana destination.
func TestCreateGuardIsScopedToTheCardanoPayout(t *testing.T) {
	h := newScriptHarness(t)

	sw, err := h.orch.Create(context.Background(), CreateRequest{
		Direction: ADAToSOL, ToAddress: scriptAddrTestnet, ClientIP: "203.0.113.3",
	})
	if err != nil {
		t.Fatalf("ada_to_sol creation should not run the Cardano guard: %v", err)
	}
	if sw.PayoutChain != solada.ChainSolana {
		t.Fatalf("ada_to_sol pays on %s, want solana", sw.PayoutChain)
	}
}
