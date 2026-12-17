package monitor

import (
	"context"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/clobberhq/clobber/solada"
	"github.com/clobberhq/clobber/solada/clobber"
	"github.com/clobberhq/clobber/solada/swap"
)

var errDevnet = errors.New("devnet said no")

func TestDecimalIsExact(t *testing.T) {
	cases := []struct {
		minor int64
		scale uint8
		want  string
	}{
		{1234, 3, "1.234"},
		{5, 3, "0.005"},
		{0, 6, "0.000000"},
		{-60000, 6, "-0.060000"},
		{42, 0, "42"},
		{2000000000, 6, "2000.000000"},
	}
	for _, c := range cases {
		if got := decimal(c.minor, c.scale); got != c.want {
			t.Errorf("decimal(%d, %d) = %q, want %q", c.minor, c.scale, got, c.want)
		}
	}
}

func TestLiquidityRendersTheSolvencyPictureAndTheFlows(t *testing.T) {
	api, client := newFakeClobber(t)
	api.account("solada-mm", "acct_mm",
		clobber.Balance{Currency: "SOL", Total: "1.000", Available: "1.000"},
		clobber.Balance{Currency: "ADA", Total: "5.000000", Available: "5.000000"})
	api.account("solada-sw_done", "acct_done", clobber.Balance{Currency: "SOL", Total: "0.100", Available: "0.100"})

	done := swap.Swap{
		ID: "sw_done", Direction: "ada_to_sol", State: swap.StateDone,
		CreatedAt: testNow.Add(-time.Hour), UpdatedAt: testNow.Add(-30 * time.Minute),
		DepositChain: solada.ChainCardano, PayoutChain: solada.ChainSolana,
		DepositCurrency: "ADA", PayoutCurrency: "SOL",
		DepositAddress: "addr_test1deposit", DepositTxID: "txdep", DepositedChainMinor: 10_000_000,
		Account: "acct_done", AccountRef: "solada-sw_done",
		OrderID: "ord_1", Rate: "0.012500", FeeMinor: 12_500,
		ToAddress: "So1anaDestination", WithdrawalID: "wd-sw_done",
		PayoutChainMinor: 123_456_789, PayoutTxID: "txpay", PayoutState: solada.PayoutFinal,
	}
	waiting := swap.Swap{
		ID: "sw_wait", Direction: "sol_to_ada", State: swap.StateAwaitingDeposit,
		CreatedAt: testNow.Add(-time.Minute), UpdatedAt: testNow.Add(-time.Minute),
		DepositChain: solada.ChainSolana, PayoutChain: solada.ChainCardano,
		DepositAddress: "So1anaDeposit",
	}
	store := testStore(t, done, waiting)

	m, err := New(Config{
		Corridor: "SOL-ADA",
		Currencies: []Currency{
			{Code: "SOL", Chain: solada.ChainSolana, Scale: 3,
				Vault:  func(context.Context) (int64, error) { return 1_040, nil },
				Escrow: func(context.Context) (int64, error) { return 200, nil }},
			{Code: "ADA", Chain: solada.ChainCardano, Scale: 6,
				Vault: func(context.Context) (int64, error) { return 0, errDevnet }},
		},
		MMRefs:     []string{"solada-mm"},
		Swaps:      store,
		Ledger:     client,
		PriceScale: 6,
		LastPolls: func() map[solada.Chain]time.Time {
			return map[solada.Chain]time.Time{solada.ChainSolana: testNow.Add(-12 * time.Second)}
		},
		Now: func() time.Time { return testNow },
		Log: quiet(),
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	chains := map[solada.Chain]swap.ChainSet{
		solada.ChainSolana: {Chain: solada.ChainSolana, Currency: "SOL", Scale: 9,
			MinMinor: 10_000_000, MaxMinor: 5_000_000_000, MinPayoutMinor: 10_000_000,
			Confirmations: 1, ExplorerTx: "https://explorer.solana.com/tx/%s?cluster=devnet"},
		solada.ChainCardano: {Chain: solada.ChainCardano, Currency: "ADA", Scale: 6,
			MinMinor: 5_000_000, MaxMinor: 2_000_000_000, MinPayoutMinor: 2_000_000,
			Confirmations: 3, ExplorerTx: "https://preprod.cardanoscan.io/transaction/%s"},
	}

	rec := httptest.NewRecorder()
	m.LiquidityHandler(LiquidityConfig{Chains: chains}).ServeHTTP(rec, httptest.NewRequest("GET", "/liquidity", nil))
	if rec.Code != 200 {
		t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
	}
	var resp LiquidityResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}

	if resp.Corridor != "SOL-ADA" || !resp.LedgerOK {
		t.Errorf("corridor %q ledger_ok %v", resp.Corridor, resp.LedgerOK)
	}
	if len(resp.Currencies) != 2 {
		t.Fatalf("currencies = %d, want 2", len(resp.Currencies))
	}
	sol := resp.Currencies[0]
	// Vault 1.040 SOL plus escrow 0.200 against a ledger owing 1.000 (MM) +
	// 0.100 (the done swap's remainder): margin folds escrow in.
	if sol.VaultOnchain == nil || *sol.VaultOnchain != "1.040" {
		t.Errorf("SOL vault = %v, want 1.040", sol.VaultOnchain)
	}
	if sol.EscrowOnchain == nil || *sol.EscrowOnchain != "0.200" {
		t.Errorf("SOL escrow = %v, want 0.200", sol.EscrowOnchain)
	}
	if sol.LedgerOwed == nil || *sol.LedgerOwed != "1.100" {
		t.Errorf("SOL owed = %v, want 1.100", sol.LedgerOwed)
	}
	if sol.MMInventory == nil || *sol.MMInventory != "1.000" {
		t.Errorf("SOL mm = %v, want 1.000", sol.MMInventory)
	}
	if sol.PorMargin == nil || *sol.PorMargin != "0.140" {
		t.Errorf("SOL margin = %v, want 0.140", sol.PorMargin)
	}
	ada := resp.Currencies[1]
	if ada.VaultOnchain != nil || ada.PorMargin != nil {
		t.Errorf("a failed ADA vault read must leave vault and margin null, got %v %v", ada.VaultOnchain, ada.PorMargin)
	}
	if ada.EscrowOnchain != nil {
		t.Errorf("ADA has no escrow reader configured, got %v", ada.EscrowOnchain)
	}
	if ada.LedgerOwed == nil || *ada.LedgerOwed != "5.000000" {
		t.Errorf("ADA owed = %v, want 5.000000", ada.LedgerOwed)
	}

	if got := resp.WatcherAgeSeconds["solana"]; got != 12 {
		t.Errorf("solana watcher age = %v, want 12", got)
	}
	if resp.SwapsByState["done"] != 1 || resp.SwapsByState["awaiting_deposit"] != 1 {
		t.Errorf("swaps_by_state = %v", resp.SwapsByState)
	}

	if len(resp.Limits) != 2 || resp.Limits[0].Chain != "cardano" || resp.Limits[1].Chain != "solana" {
		t.Fatalf("limits = %+v", resp.Limits)
	}
	if resp.Limits[1].Max != "5.000000000" || resp.Limits[0].Max != "2000.000000" || resp.Limits[0].MinPayout != "2.000000" {
		t.Errorf("limits = %+v", resp.Limits)
	}

	// The unfunded swap is not a flow; the done one is one inflow and one outflow.
	if resp.FlowsTotal != 1 || len(resp.Flows) != 1 {
		t.Fatalf("flows = %d (%d total), want 1", len(resp.Flows), resp.FlowsTotal)
	}
	f := resp.Flows[0]
	if f.SwapID != "sw_done" || f.State != "done" || f.Rate != "0.012500" {
		t.Errorf("flow = %+v", f)
	}
	if f.In == nil || f.In.Amount != "10.000000" || f.In.Currency != "ADA" || f.In.TxID != "txdep" ||
		f.In.Explorer != "https://preprod.cardanoscan.io/transaction/txdep" || f.In.State != "" {
		t.Errorf("in = %+v", f.In)
	}
	if f.Out == nil || f.Out.Amount != "0.123456789" || f.Out.Currency != "SOL" || f.Out.Address != "So1anaDestination" ||
		f.Out.TxID != "txpay" || f.Out.State != "final" ||
		f.Out.Explorer != "https://explorer.solana.com/tx/txpay?cluster=devnet" {
		t.Errorf("out = %+v", f.Out)
	}
	if f.Fee == nil || *f.Fee != "0.012500" {
		t.Errorf("fee = %v, want 0.012500", f.Fee)
	}
}

func TestLiquidityFlowsAreNewestFirstAndCapped(t *testing.T) {
	var swaps []swap.Swap
	for i := 0; i < 5; i++ {
		swaps = append(swaps, swap.Swap{
			ID: "sw_" + string(rune('a'+i)), Direction: "ada_to_sol", State: swap.StateCredited,
			CreatedAt: testNow, UpdatedAt: testNow.Add(time.Duration(i) * time.Minute),
			DepositChain: solada.ChainCardano, DepositCurrency: "ADA",
			DepositTxID: "tx", DepositedChainMinor: 7_000_000,
		})
	}
	m, err := New(Config{Corridor: "SOL-ADA", Swaps: testStore(t, swaps...),
		Now: func() time.Time { return testNow }, Log: quiet()})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	resp := m.liquidity(context.Background(), map[solada.Chain]swap.ChainSet{
		solada.ChainCardano: {Chain: solada.ChainCardano, Currency: "ADA", Scale: 6},
	}, 2)
	if resp.FlowsTotal != 5 || len(resp.Flows) != 2 {
		t.Fatalf("flows = %d of %d, want 2 of 5", len(resp.Flows), resp.FlowsTotal)
	}
	if resp.Flows[0].SwapID != "sw_e" || resp.Flows[1].SwapID != "sw_d" {
		t.Errorf("order = %s, %s; want sw_e, sw_d", resp.Flows[0].SwapID, resp.Flows[1].SwapID)
	}
	if resp.Flows[0].In.Amount != "7.000000" {
		t.Errorf("in amount = %q", resp.Flows[0].In.Amount)
	}
}
