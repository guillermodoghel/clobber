package monitor

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"strings"

	"github.com/clobberhq/clobber/solada"
	"github.com/clobberhq/clobber/solada/swap"
)

// GET /liquidity is the operator's view of the corridor's money: the same
// solvency picture the Datadog dashboard graphs (vault on chain against what
// the ledger owes, per currency), the daemon's own limits, and every swap that
// moved funds rendered as an inflow into a vault and an outflow from the other
// one, transaction ids included. It is read by the dashboard's admin screen,
// server side, and is not one of the four endpoints the public proxy forwards:
// nothing here is secret, but the vault addresses and the whole swap history
// are the operator's business, not a visitor's.
//
// Amounts are decimal strings, computed from the minor unit integers without a
// float in between: the floats in this package are for gauges, and a number an
// operator reconciles against has to be exact.

// LiquidityConfig is what the handler needs beyond the monitor itself: the
// chain sets carry each chain's minor unit scale, its bounds and its explorer
// template, all of which live in the orchestrator's configuration.
type LiquidityConfig struct {
	Chains map[solada.Chain]swap.ChainSet
	// MaxFlows caps the flows list; zero means DefaultMaxFlows.
	MaxFlows int
}

// DefaultMaxFlows is how many swaps the flows list renders, newest first. The
// state file holds a testnet demo's whole history, and a page does not need
// all of it to answer "what moved today".
const DefaultMaxFlows = 200

// LiquidityResponse is the wire shape of GET /liquidity.
type LiquidityResponse struct {
	At       string `json:"at"`
	Corridor string `json:"corridor"`
	// LedgerOK is false when a balance read failed this collection; then
	// ledger_owed, mm_inventory and por_margin are null rather than a partial
	// sum that would overstate the margin.
	LedgerOK   bool                `json:"ledger_ok"`
	Currencies []LiquidityCurrency `json:"currencies"`
	Quote      *LiquidityQuote     `json:"quote"`
	// WatcherAgeSeconds is seconds since each chain's watcher last completed a
	// poll; a chain that never polled is absent.
	WatcherAgeSeconds map[string]float64 `json:"watcher_age_seconds"`
	SwapsByState      map[string]int     `json:"swaps_by_state"`
	Limits            []ChainLimit       `json:"limits"`
	// Flows is newest first and capped; FlowsTotal is how many there are.
	Flows      []Flow `json:"flows"`
	FlowsTotal int    `json:"flows_total"`
}

// LiquidityCurrency is one leg's solvency. A null means the reading is not
// available this collection (no vault address, a failed chain read, a failed
// ledger read), never that it is zero.
type LiquidityCurrency struct {
	Currency     string  `json:"currency"`
	Chain        string  `json:"chain"`
	VaultOnchain *string `json:"vault_onchain"`
	// EscrowOnchain is what the chain's escrow contract holds for this
	// currency; null outside escrow payout mode or on a failed read, same
	// convention as VaultOnchain.
	EscrowOnchain *string `json:"escrow_onchain"`
	LedgerOwed    *string `json:"ledger_owed"`
	MMInventory   *string `json:"mm_inventory"`
	// PorMargin is vault plus escrow (when present) minus ledger_owed.
	PorMargin *string `json:"por_margin"`
}

// LiquidityQuote is the corridor's current market, as the monitor read it.
type LiquidityQuote struct {
	Mid       string `json:"mid"`
	SpreadBps string `json:"spread_bps"`
}

// ChainLimit is the daemon's policy for one deposit chain, in that chain's
// currency. Max is what the page shows a visitor; the daemon does not refuse a
// larger deposit, which the dashboard says in as many words.
type ChainLimit struct {
	Chain         string `json:"chain"`
	Currency      string `json:"currency"`
	Min           string `json:"min"`
	Max           string `json:"max"`
	MinPayout     string `json:"min_payout"`
	Confirmations int    `json:"confirmations"`
}

// Flow is one swap as a movement of funds: what came into the deposit chain's
// vault and what left the payout chain's vault.
type Flow struct {
	SwapID     string  `json:"swap_id"`
	Direction  string  `json:"direction"`
	State      string  `json:"state"`
	CreatedAt  string  `json:"created_at"`
	UpdatedAt  string  `json:"updated_at"`
	In         *Leg    `json:"in"`
	Out        *Leg    `json:"out"`
	Rate       string  `json:"rate,omitempty"`
	Fee        *string `json:"fee"`
	FailReason string  `json:"fail_reason,omitempty"`
}

// Leg is one side of a flow. Amount is in the chain's currency; TxID is empty
// while the transfer has not happened (a payout not yet sent, a deposit that
// arrived under the minimum and was recorded but never accepted).
type Leg struct {
	Chain    string `json:"chain"`
	Currency string `json:"currency"`
	Address  string `json:"address"`
	Amount   string `json:"amount"`
	TxID     string `json:"txid,omitempty"`
	Explorer string `json:"explorer,omitempty"`
	State    string `json:"state,omitempty"`
}

// LiquidityHandler serves GET /liquidity. The solvency numbers come from the
// monitor's cached collection (at most one chain and ledger read per
// CollectEvery, however often the page reloads); the flows come from the
// state file, which is local and always current.
func (m *Monitor) LiquidityHandler(lc LiquidityConfig) http.Handler {
	maxFlows := lc.MaxFlows
	if maxFlows <= 0 {
		maxFlows = DefaultMaxFlows
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		resp := m.liquidity(r.Context(), lc.Chains, maxFlows)
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		_ = json.NewEncoder(w).Encode(resp)
	})
}

func (m *Monitor) liquidity(ctx context.Context, chains map[solada.Chain]swap.ChainSet, maxFlows int) LiquidityResponse {
	snap := m.Snapshot(ctx)
	resp := LiquidityResponse{
		At:                snap.At.UTC().Format("2006-01-02T15:04:05Z"),
		Corridor:          m.cfg.Corridor,
		LedgerOK:          snap.LedgerOK,
		Currencies:        []LiquidityCurrency{},
		WatcherAgeSeconds: map[string]float64{},
		SwapsByState:      map[string]int{},
		Limits:            []ChainLimit{},
		Flows:             []Flow{},
	}
	for _, l := range snap.Currencies {
		row := LiquidityCurrency{Currency: l.Currency, Chain: string(l.Chain)}
		if l.VaultOK {
			row.VaultOnchain = ptr(decimal(l.VaultMinor, l.Scale))
		}
		if l.EscrowOK {
			row.EscrowOnchain = ptr(decimal(l.EscrowMinor, l.Scale))
		}
		if snap.LedgerOK {
			row.LedgerOwed = ptr(decimal(l.LedgerMinor, l.Scale))
			row.MMInventory = ptr(decimal(l.MMMinor, l.Scale))
			if l.VaultOK {
				reserves := l.VaultMinor
				if l.EscrowOK {
					reserves += l.EscrowMinor
				}
				row.PorMargin = ptr(decimal(reserves-l.LedgerMinor, l.Scale))
			}
		}
		resp.Currencies = append(resp.Currencies, row)
	}
	if snap.QuoteOK {
		resp.Quote = &LiquidityQuote{
			Mid:       formatFloat(snap.Mid),
			SpreadBps: formatFloat(snap.SpreadBps),
		}
	}
	for chain, age := range snap.Ages {
		resp.WatcherAgeSeconds[string(chain)] = age
	}
	for state, n := range snap.States {
		resp.SwapsByState[string(state)] = n
	}

	chainNames := make([]string, 0, len(chains))
	for c := range chains {
		chainNames = append(chainNames, string(c))
	}
	sort.Strings(chainNames)
	for _, name := range chainNames {
		set := chains[solada.Chain(name)]
		resp.Limits = append(resp.Limits, ChainLimit{
			Chain:         name,
			Currency:      set.Currency,
			Min:           decimal(set.MinMinor, set.Scale),
			Max:           decimal(set.MaxMinor, set.Scale),
			MinPayout:     decimal(set.MinPayoutMinor, set.Scale),
			Confirmations: set.Confirmations,
		})
	}

	if m.cfg.Swaps != nil {
		var flows []Flow
		for _, sw := range m.cfg.Swaps.List() {
			if f, ok := flowOf(sw, chains, m.cfg.PriceScale); ok {
				flows = append(flows, f)
			}
		}
		sort.Slice(flows, func(i, j int) bool {
			if flows[i].UpdatedAt != flows[j].UpdatedAt {
				return flows[i].UpdatedAt > flows[j].UpdatedAt
			}
			return flows[i].SwapID > flows[j].SwapID
		})
		resp.FlowsTotal = len(flows)
		if len(flows) > maxFlows {
			flows = flows[:maxFlows]
		}
		resp.Flows = append(resp.Flows, flows...)
	}
	return resp
}

// flowOf renders one swap as a flow, or false when nothing moved: a swap that
// expired unfunded is a row in swaps_by_state, not a movement.
func flowOf(sw swap.Swap, chains map[solada.Chain]swap.ChainSet, priceScale uint8) (Flow, bool) {
	f := Flow{
		SwapID:     sw.ID,
		Direction:  string(sw.Direction),
		State:      string(sw.State),
		CreatedAt:  sw.CreatedAt.UTC().Format("2006-01-02T15:04:05Z"),
		UpdatedAt:  sw.UpdatedAt.UTC().Format("2006-01-02T15:04:05Z"),
		Rate:       sw.Rate,
		FailReason: sw.FailReason,
	}
	if sw.DepositedChainMinor > 0 {
		set := chains[sw.DepositChain]
		leg := &Leg{
			Chain:    string(sw.DepositChain),
			Currency: sw.DepositCurrency,
			Address:  sw.DepositAddress,
			Amount:   decimal(sw.DepositedChainMinor, set.Scale),
			TxID:     sw.DepositTxID,
			Explorer: explorer(set, sw.DepositTxID),
		}
		if sw.DepositTxID == "" {
			// Recorded but never accepted: under the corridor minimum.
			leg.State = "below_minimum"
		}
		f.In = leg
	}
	if sw.WithdrawalID != "" {
		set := chains[sw.PayoutChain]
		f.Out = &Leg{
			Chain:    string(sw.PayoutChain),
			Currency: sw.PayoutCurrency,
			Address:  sw.ToAddress,
			Amount:   decimal(sw.PayoutChainMinor, set.Scale),
			TxID:     sw.PayoutTxID,
			Explorer: explorer(set, sw.PayoutTxID),
			State:    string(sw.PayoutState),
		}
	}
	if sw.OrderID != "" {
		f.Fee = ptr(decimal(sw.FeeMinor, priceScale))
	}
	return f, f.In != nil || f.Out != nil
}

func explorer(set swap.ChainSet, txid string) string {
	if set.ExplorerTx == "" || txid == "" {
		return ""
	}
	return fmt.Sprintf(set.ExplorerTx, txid)
}

func ptr(s string) *string { return &s }

// decimal renders a minor unit integer at a scale, exactly: "1234" at scale 3
// is "1.234", "5" at scale 3 is "0.005", and a negative margin keeps its sign.
func decimal(minor int64, scale uint8) string {
	neg := minor < 0
	digits := strconv.FormatUint(uint64(absInt64(minor)), 10)
	if scale > 0 {
		if len(digits) <= int(scale) {
			digits = strings.Repeat("0", int(scale)-len(digits)+1) + digits
		}
		cut := len(digits) - int(scale)
		digits = digits[:cut] + "." + digits[cut:]
	}
	if neg {
		return "-" + digits
	}
	return digits
}

func absInt64(v int64) int64 {
	if v < 0 {
		return -v
	}
	return v
}
