package swap

import (
	"context"
	"log/slog"
	"time"

	"github.com/clobberhq/clobber/solada"
)

// The swap log: one wide event per durable transition, plus one line per on-chain send.
//
// Why it exists. Until now the machine logged almost nothing on the happy path: a swap could be
// created, funded, credited, filled and paid out without writing a single line, and the only
// trace of the transactions it signed lived in the state file on the box. So the two questions
// an operator actually has, "what happened to swap sw_x" and "which transaction did we send for
// it", could not be answered from Datadog at all, and after the retention sweep reaped the row
// they could not be answered anywhere.
//
// The shape is one event with every relevant fact on it rather than a trail of narrow lines that
// has to be stitched back together by swap id. The same shape was built for the cell's HTTP
// surface and reverted the same day on cost: a line per request there is about USD 100 a month
// indexed. Here it is free, and that is the whole difference. A swap has around eight
// transitions in its life and the corridor is a demo with a handful of swaps an hour, so the
// whole life of every swap is a rounding error in a log bill and nothing here samples anything.
// See DECISIONS 2026-08-26, "El evento ancho es del corredor, no del gateway".
//
// put is the seam. Every durable transition in this package goes through it, by construction
// ("every transition is written to the state file BEFORE the action it triggers"), which is
// exactly the property that makes one call site enough. The on-chain sends get their own line
// because a send that errors, or one whose answer never arrives, never reaches put with a
// transaction id, and that is precisely the case an operator has to be able to see.
//
// Field vocabulary, shared with the rest of the daemon:
//
//	swap, state, prev_state, direction, state_ms, age_ms     where the swap is and how it got there
//	deposit_chain, deposit_currency, deposit_address, deposit_txid, deposit_out_index
//	deposited_chain_minor, confirmations, confirmations_needed, credited_minor, credited
//	swept, sweep_txid                                        the deposit's move into the vault
//	account, account_ref, order_id, order_status, limit_minor, order_qty_minor
//	filled_qty_minor, rate, fee_minor, settle_seq            the Clobber leg
//	payout_chain, payout_currency, to_address, withdrawal_id, payout_minor
//	payout_chain_minor, debited, payout_txid, payout_state, payout_attempts
//	deposit_explorer, payout_explorer                        the links a human opens next
//	fail_reason                                              why a swap parked

// logTransition writes the wide event for one durable transition. It is called from put, after
// the state file has the row and after the counters, so nothing is logged that did not happen.
func (o *Orchestrator) logTransition(prev Swap, existed bool, sw Swap) {
	if o.cfg.Log == nil {
		return
	}
	level := slog.LevelInfo
	switch {
	case sw.State == StateFailed:
		level = slog.LevelError
	case sw.State == StateExpired:
		level = slog.LevelWarn
	case existed && prev.State == sw.State && !newFact(prev, sw):
		// A re-put that moved nothing an operator would ask about (a payout attempt counter,
		// a confirmation count). Real, but not news.
		level = slog.LevelDebug
	}
	if !o.cfg.Log.Enabled(context.Background(), level) {
		return
	}

	a := attrs{}
	a.str("swap", sw.ID)
	a.str("state", string(sw.State))
	if existed && prev.State != sw.State {
		a.str("prev_state", string(prev.State))
	}
	a.str("direction", string(sw.Direction))
	if existed {
		a.ms("state_ms", sw.UpdatedAt.Sub(prev.UpdatedAt))
	}
	if !sw.CreatedAt.IsZero() {
		a.ms("age_ms", sw.UpdatedAt.Sub(sw.CreatedAt))
	}

	// The deposit side, including the transaction that funded it.
	a.str("deposit_chain", string(sw.DepositChain))
	a.str("deposit_currency", sw.DepositCurrency)
	a.str("deposit_address", sw.DepositAddress)
	a.str("deposit_txid", sw.DepositTxID)
	a.int("deposit_out_index", int64(sw.DepositOutIndex))
	a.int("deposited_chain_minor", sw.DepositedChainMinor)
	a.int("confirmations", int64(sw.Confirmations))
	a.int("confirmations_needed", int64(sw.ConfirmationsNeeded))
	a.int("credited_minor", sw.CreditedMinor)
	a.yes("credited", sw.Credited)
	a.yes("swept", sw.Swept)
	a.str("sweep_txid", sw.SweepTxID)

	// The Clobber leg: the account the value landed in and the order that moved it.
	a.str("account", sw.Account)
	a.str("account_ref", sw.AccountRef)
	a.str("order_id", sw.OrderID)
	a.str("order_status", sw.OrderStatus)
	a.int("limit_minor", sw.LimitMinor)
	a.int("order_qty_minor", sw.OrderQtyMinor)
	a.int("filled_qty_minor", sw.FilledQtyMinor)
	a.str("rate", sw.Rate)
	a.int("fee_minor", sw.FeeMinor)
	a.int("settle_seq", int64(sw.SettleSeq))

	// The payout side, including the transaction that paid the visitor.
	a.str("payout_chain", string(sw.PayoutChain))
	a.str("payout_currency", sw.PayoutCurrency)
	a.str("to_address", sw.ToAddress)
	a.str("withdrawal_id", sw.WithdrawalID)
	a.int("payout_minor", sw.PayoutMinor)
	a.int("payout_chain_minor", sw.PayoutChainMinor)
	a.yes("debited", sw.Debited)
	a.str("payout_txid", sw.PayoutTxID)
	a.str("payout_state", string(sw.PayoutState))
	a.int("payout_attempts", int64(sw.PayoutAttempts))

	// The links a human opens next, rendered here so nobody has to paste an id into an
	// explorer by hand at three in the morning.
	a.str("deposit_explorer", o.ExplorerURL(sw.DepositChain, sw.DepositTxID))
	a.str("payout_explorer", o.ExplorerURL(sw.PayoutChain, sw.PayoutTxID))

	a.str("fail_reason", sw.FailReason)

	msg := "swap"
	if !existed {
		msg = "swap created"
	}
	o.cfg.Log.LogAttrs(context.Background(), level, msg, a...)
}

// newFact reports whether a re-put in the same state brought something an operator would ask
// about: a transaction id, an order, a credit, a sweep. It is what keeps a confirmation count
// ticking up from writing an info line per pass.
func newFact(prev, sw Swap) bool {
	return prev.DepositTxID != sw.DepositTxID ||
		prev.SweepTxID != sw.SweepTxID ||
		prev.PayoutTxID != sw.PayoutTxID ||
		prev.OrderID != sw.OrderID ||
		prev.OrderStatus != sw.OrderStatus ||
		prev.Credited != sw.Credited ||
		prev.Debited != sw.Debited ||
		prev.Swept != sw.Swept ||
		prev.PayoutState != sw.PayoutState ||
		prev.FailReason != sw.FailReason
}

// logChainSend writes the line for one on-chain send: the moment the daemon hands a transaction
// to a chain. It is the only record of a send that failed or never answered, since neither
// leaves a transaction id on the swap for the transition line to carry.
func (o *Orchestrator) logChainSend(kind string, chain solada.Chain, swapID, withdrawal, to string,
	amountChainMinor int64, txid string, d time.Duration, err error) {
	if o.cfg.Log == nil {
		return
	}
	a := attrs{}
	a.str("send", kind)
	a.str("chain", string(chain))
	a.str("swap", swapID)
	a.str("withdrawal_id", withdrawal)
	a.str("to_address", to)
	a.int("amount_chain_minor", amountChainMinor)
	a.str("txid", txid)
	a.str("explorer", o.ExplorerURL(chain, txid))
	a.ms("duration_ms", d)
	level := slog.LevelInfo
	if err != nil {
		// A send that errored is not necessarily a failed payout (the caller asks the chain
		// what happened), so it is a warning and never an error: the swap's own line says
		// whether it ended badly.
		level = slog.LevelWarn
		a = append(a, slog.String("error", err.Error()))
	}
	o.cfg.Log.LogAttrs(context.Background(), level, "chain send", a...)
}

// attrs collects the fields of one line, skipping the empty ones so a swap that has not been
// paid yet does not carry ten zeros about its payout. A zero that matters (a deposit of zero, a
// count of zero) is not a thing this machine records, so "empty means absent" holds.
type attrs []slog.Attr

func (a *attrs) str(k, v string) {
	if v != "" {
		*a = append(*a, slog.String(k, v))
	}
}

func (a *attrs) int(k string, v int64) {
	if v != 0 {
		*a = append(*a, slog.Int64(k, v))
	}
}

func (a *attrs) yes(k string, v bool) {
	if v {
		*a = append(*a, slog.Bool(k, v))
	}
}

// ms renders a duration as fractional milliseconds, the same field shape internal/clog uses on
// the Go side of the house, so duration_ms means one thing across both services.
func (a *attrs) ms(k string, d time.Duration) {
	if d <= 0 {
		return
	}
	*a = append(*a, slog.Float64(k, float64(d.Microseconds())/1000))
}
