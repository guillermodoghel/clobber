package swap

import (
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"strings"
	"time"
)

// The HTTP surface, pinned in docs/solada-demo-plan.md: POST /swaps,
// GET /swaps/{id}, GET /quote, GET /healthz. Amounts are minor unit integers
// carried as strings; prices are rates and stay decimal strings, exactly as the
// contract renders them.
//
// Two denominations meet in these responses, and this is which is which:
// deposited_minor, min_minor and max_minor are the DEPOSIT chain's minor units
// (what a wallet sends), payout.amount_minor is the PAYOUT chain's minor units
// (what a wallet receives), and credited_minor and fill.fee_minor are Clobber
// currency minor units (what the ledger holds). fill.fee_minor is denominated
// in the settlement currency in both directions, because that is the currency
// the market charges its fee in.

// APIError is an error with an HTTP status and a machine readable code, in the
// same envelope shape the Clobber contract uses, so a page that already parses
// one parses the other.
type APIError struct {
	Status  int    `json:"-"`
	Code    string `json:"code"`
	Message string `json:"message"`
}

func (e *APIError) Error() string {
	return fmt.Sprintf("soladad: %d %s: %s", e.Status, e.Code, e.Message)
}

// Handler is the daemon's HTTP surface.
func (o *Orchestrator) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /swaps", o.handleCreateSwap)
	mux.HandleFunc("GET /swaps/{id}", o.handleGetSwap)
	mux.HandleFunc("GET /quote", o.handleQuote)
	mux.HandleFunc("GET /healthz", o.handleHealthz)
	return mux
}

type createSwapResponse struct {
	SwapID         string `json:"swap_id"`
	DepositAddress string `json:"deposit_address"`
	DepositChain   string `json:"deposit_chain"`
	Quote          Quote  `json:"quote"`
	MinMinor       string `json:"min_minor"`
	MaxMinor       string `json:"max_minor"`
	ExpiresAt      string `json:"expires_at"`
}

func (o *Orchestrator) handleCreateSwap(w http.ResponseWriter, r *http.Request) {
	var req CreateRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8<<10)).Decode(&req); err != nil {
		writeErr(w, &APIError{Status: http.StatusBadRequest, Code: "invalid_request",
			Message: "the body must be a JSON object"})
		return
	}
	req.ClientIP = o.clientIP(r)
	sw, err := o.Create(r.Context(), req)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, createSwapResponse{
		SwapID:         sw.ID,
		DepositAddress: sw.DepositAddress,
		DepositChain:   string(sw.DepositChain),
		Quote:          sw.Quote,
		MinMinor:       minorString(sw.MinDepositChainMinor),
		MaxMinor:       minorString(sw.MaxDepositChainMinor),
		ExpiresAt:      sw.ExpiresAt.UTC().Format(time.RFC3339),
	})
}

// clientIP is who is asking, as far as the daemon can tell, for the creation
// limit and nothing else. It reads exactly one header, the configured trusted
// one (default CF-Connecting-IP), which the Cloudflare tunnel in front sets and
// overwrites: a value a client tries to supply is replaced, not honoured. It
// never reads X-Forwarded-For, which a client can prepend a forged first hop to
// (and soladad's hostname answers directly, not only through the proxy), so
// trusting it would let one attacker wear a fresh address per request and slip
// the per-IP limit entirely. With the header absent or configured to "-", the
// limit keys on the connection's own RemoteAddr.
func (o *Orchestrator) clientIP(r *http.Request) string {
	if h := o.cfg.TrustedClientIPHeader; h != "" && h != "-" {
		if v := strings.TrimSpace(r.Header.Get(h)); v != "" {
			return v
		}
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

type fillView struct {
	Rate     string `json:"rate"`
	FeeMinor string `json:"fee_minor"`
}

type payoutView struct {
	TxID  string `json:"txid"`
	State string `json:"state"`
	// AmountMinor is what the payout pays on its own chain, in that chain's
	// minor units, so the page can say what the visitor received and not only
	// where to look it up.
	AmountMinor string `json:"amount_minor"`
}

type explorerView struct {
	Deposit string `json:"deposit"`
	Payout  string `json:"payout"`
}

type swapView struct {
	SwapID              string       `json:"swap_id"`
	Direction           string       `json:"direction"`
	State               string       `json:"state"`
	DepositChain        string       `json:"deposit_chain"`
	DepositAddress      string       `json:"deposit_address"`
	ToAddress           string       `json:"to_address"`
	Confirmations       int          `json:"confirmations"`
	ConfirmationsNeeded int          `json:"confirmations_needed"`
	DepositedMinor      string       `json:"deposited_minor"`
	CreditedMinor       string       `json:"credited_minor"`
	MinMinor            string       `json:"min_minor"`
	MaxMinor            string       `json:"max_minor"`
	Fill                fillView     `json:"fill"`
	Payout              payoutView   `json:"payout"`
	Explorer            explorerView `json:"explorer"`
	ExpiresAt           string       `json:"expires_at"`
	FailReason          string       `json:"fail_reason,omitempty"`
}

func (o *Orchestrator) handleGetSwap(w http.ResponseWriter, r *http.Request) {
	sw, ok := o.Get(r.PathValue("id"))
	if !ok {
		writeErr(w, &APIError{Status: http.StatusNotFound, Code: "not_found", Message: "no such swap"})
		return
	}
	writeJSON(w, http.StatusOK, o.View(sw))
}

// View renders a swap the way the plan's GET /swaps/{id} defines it.
func (o *Orchestrator) View(sw Swap) any {
	payoutState := string(sw.PayoutState)
	if payoutState == "" {
		payoutState = "unknown"
	}
	return swapView{
		SwapID:              sw.ID,
		Direction:           string(sw.Direction),
		State:               string(sw.State),
		DepositChain:        string(sw.DepositChain),
		DepositAddress:      sw.DepositAddress,
		ToAddress:           sw.ToAddress,
		Confirmations:       sw.Confirmations,
		ConfirmationsNeeded: sw.ConfirmationsNeeded,
		DepositedMinor:      minorString(sw.DepositedChainMinor),
		CreditedMinor:       minorString(sw.CreditedMinor),
		MinMinor:            minorString(sw.MinDepositChainMinor),
		MaxMinor:            minorString(sw.MaxDepositChainMinor),
		Fill:                fillView{Rate: sw.Rate, FeeMinor: minorString(sw.FeeMinor)},
		Payout: payoutView{
			TxID: sw.PayoutTxID, State: payoutState, AmountMinor: minorString(sw.PayoutChainMinor),
		},
		Explorer: explorerView{
			Deposit: o.ExplorerURL(sw.DepositChain, sw.DepositTxID),
			Payout:  o.ExplorerURL(sw.PayoutChain, sw.PayoutTxID),
		},
		ExpiresAt:  sw.ExpiresAt.UTC().Format(time.RFC3339),
		FailReason: sw.FailReason,
	}
}

type quoteResponse struct {
	Bid       string `json:"bid"`
	Ask       string `json:"ask"`
	RefUSDT   string `json:"ref_usdt"`
	SpreadBps int64  `json:"spread_bps"`
}

func (o *Orchestrator) handleQuote(w http.ResponseWriter, r *http.Request) {
	q, spread, err := o.Quote(r.Context())
	if err != nil {
		writeErr(w, &APIError{Status: http.StatusServiceUnavailable, Code: "quote_unavailable",
			Message: "the corridor has no quote right now"})
		return
	}
	writeJSON(w, http.StatusOK, quoteResponse{Bid: q.Bid, Ask: q.Ask, RefUSDT: q.RefUSDT, SpreadBps: spread})
}

type healthResponse struct {
	OK       bool   `json:"ok"`
	Market   string `json:"market"`
	Swaps    int    `json:"swaps"`
	InFlight int    `json:"in_flight"`
}

func (o *Orchestrator) handleHealthz(w http.ResponseWriter, r *http.Request) {
	swaps := o.store.List()
	inFlight := 0
	for _, sw := range swaps {
		if !sw.State.Terminal() && sw.State != StateExpired {
			inFlight++
		}
	}
	writeJSON(w, http.StatusOK, healthResponse{
		OK: true, Market: o.cfg.Market.Symbol, Swaps: len(swaps), InFlight: inFlight,
	})
}

func writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

func writeErr(w http.ResponseWriter, err error) {
	apiErr, ok := err.(*APIError)
	if !ok {
		apiErr = &APIError{Status: http.StatusInternalServerError, Code: "internal",
			Message: "the daemon could not complete this request"}
	}
	writeJSON(w, apiErr.Status, struct {
		Error *APIError `json:"error"`
	}{apiErr})
}
