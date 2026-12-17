// Package swap is soladad's orchestrator: the state machine that turns a
// deposit on one chain into a fill in a Clobber pair market and a payout on the
// other, plus the JSON store it journals to and the HTTP API the demo page
// talks to.
//
// The shape of the thing, and its whole failover story, is this: every
// transition is written to the state file BEFORE the action it triggers, and
// every action carries an idempotency key derived from facts already in the
// file. A daemon that dies anywhere resumes by replay and cannot double an
// effect, because the second attempt is the same call with the same key.
//
// Denominations, since two scales meet here. Amounts named "chain minor" are in
// the adapter's minor units (solada.ScaleSOL, solada.ScaleADA), which is what a
// watcher reports and an executor pays. Amounts named "minor" without
// qualification are Clobber currency minor units, at whatever scale the
// environment configured the currency with. Conversion between the two is a
// floor division on the way in (dust stays in the vault, on the safe side of
// proof of reserves) and an exact multiplication on the way out.
package swap

import (
	"time"

	"github.com/clobberhq/clobber/solada"
)

// State is where a swap stands. The happy path runs quoted, awaiting_deposit,
// confirming, credited, filling, filled, paying, done; expired and failed are
// the two terminal detours.
type State string

// The states, verbatim from docs/solada-demo-plan.md.
const (
	StateQuoted          State = "quoted"
	StateAwaitingDeposit State = "awaiting_deposit"
	StateConfirming      State = "confirming"
	StateCredited        State = "credited"
	StateFilling         State = "filling"
	StateFilled          State = "filled"
	StatePaying          State = "paying"
	StateDone            State = "done"
	StateExpired         State = "expired"
	StateFailed          State = "failed"
)

// Terminal reports whether a state is an end the happy path recognises: nothing
// advances out of it. It is Done or Failed only, and watchedAddresses and admit
// lean on that narrow meaning, so it is left alone.
func (s State) Terminal() bool {
	return s == StateDone || s == StateFailed
}

// Ended reports whether a swap in this state has reached the end of its life:
// the two Terminal states plus Expired. The retention sweep reaps ended swaps,
// which is broader than Terminal because an expired swap has also stopped
// advancing and still holds a deposit key file on disk. The sweep's safety
// rests on TerminalRetention being far larger than LateDepositGrace: by the
// time an expired swap is old enough to reap, its late-deposit grace is long
// gone and it can no longer be revived.
func (s State) Ended() bool {
	return s.Terminal() || s == StateExpired
}

// Direction is which way the corridor runs, in the plan's own words: buying the
// market's base currency is ada_to_sol, selling it is sol_to_ada.
type Direction string

// The two directions.
const (
	ADAToSOL Direction = "ada_to_sol"
	SOLToADA Direction = "sol_to_ada"
)

// Side maps a direction onto the order side that expresses it.
func (d Direction) Side() string {
	if d == ADAToSOL {
		return "buy"
	}
	return "sell"
}

// Valid reports whether d is one of the two directions.
func (d Direction) Valid() bool { return d == ADAToSOL || d == SOLToADA }

// Quote is the rate a swap was quoted at, as decimal strings. Prices are rates,
// not amounts, so they stay in the contract's decimal form all the way to the
// page; only amounts are minor unit integers.
type Quote struct {
	Bid     string `json:"bid"`
	Ask     string `json:"ask"`
	RefUSDT string `json:"ref_usdt"`
}

// Swap is one visitor's swap, and the only row this daemon stores. Every field
// is a plain value: the record is copied by assignment all over this package,
// and a reference type in here would turn a copy into a shared mutation.
type Swap struct {
	ID        string    `json:"id"`
	Direction Direction `json:"direction"`
	State     State     `json:"state"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
	ExpiresAt time.Time `json:"expires_at"`
	// TerminalAt is when the swap entered an ended state (see State.Ended),
	// stamped on the transition and cleared if the swap ever leaves one (a late
	// deposit can revive an expired swap). The retention sweep measures a swap's
	// age from here, never from CreatedAt, so a long-lived swap that only just
	// failed is not swept early.
	TerminalAt time.Time `json:"terminal_at,omitempty"`

	// What the visitor asked for.
	ToAddress  string `json:"to_address"`
	RefundNote string `json:"refund_note,omitempty"`
	// CreatorIP is the client address the proxy forwarded, kept only to make
	// the per-address creation limit possible: the swap API is public and
	// unauthenticated, and every call to it mints a chain address.
	CreatorIP string `json:"creator_ip,omitempty"`

	// The corridor's two edges for this direction.
	DepositChain    solada.Chain `json:"deposit_chain"`
	PayoutChain     solada.Chain `json:"payout_chain"`
	DepositCurrency string       `json:"deposit_currency"`
	PayoutCurrency  string       `json:"payout_currency"`

	// Deposit side. The bounds are in the deposit chain's minor units and are
	// pinned at quote time: the minimum is derived from the destination
	// chain's payout floor at the quoted rate, so it cannot drift under the
	// visitor while they are funding the address.
	MinDepositChainMinor int64  `json:"min_deposit_chain_minor"`
	MaxDepositChainMinor int64  `json:"max_deposit_chain_minor"`
	DepositAddress       string `json:"deposit_address"`
	Confirmations        int    `json:"confirmations"`
	ConfirmationsNeeded  int    `json:"confirmations_needed"`
	DepositTxID          string `json:"deposit_txid,omitempty"`
	DepositOutIndex      int    `json:"deposit_out_index"`
	// DepositedChainMinor is what arrived, in the deposit chain's minor units.
	DepositedChainMinor int64 `json:"deposited_chain_minor"`
	// CreditedMinor is what that became in Clobber currency minor units, after
	// the floor division that leaves dust behind.
	CreditedMinor int64 `json:"credited_minor"`
	Credited      bool  `json:"credited"`

	// Swept records that the deposit address has been drained into the vault
	// (SweepTxID set) or found empty (Swept true, no tx). It is set only after the
	// sweep send is durable, so a crash before it re-sweeps, which the chain
	// sweeper makes idempotent. Once a deposit is credited it is already on the
	// ledger, so moving the funds from the deposit address to the vault is proof
	// of reserves neutral. The retention sweep will not delete a credited swap's
	// deposit key until Swept is set (when the sweeper is enabled for that chain),
	// so real funds are never stranded: see reapTerminal.
	Swept     bool      `json:"swept,omitempty"`
	SweptAt   time.Time `json:"swept_at,omitempty"`
	SweepTxID string    `json:"sweep_txid,omitempty"`

	// Clobber side.
	Account        string `json:"account"`
	AccountRef     string `json:"account_ref"`
	Quote          Quote  `json:"quote"`
	OrderID        string `json:"order_id,omitempty"`
	OrderStatus    string `json:"order_status,omitempty"`
	LimitMinor     int64  `json:"limit_minor"`
	OrderQtyMinor  int64  `json:"order_qty_minor"`
	FilledQtyMinor int64  `json:"filled_qty_minor"`
	// Rate is the average fill price, a decimal string exactly as the ack
	// rendered it.
	Rate     string `json:"rate,omitempty"`
	FeeMinor int64  `json:"fee_minor"`
	// SettleSeq is the journal seq of the fill this swap settles, read off the
	// order ack. It is the deterministic anchor the v2 escrow attestation names,
	// so the cell signer can tie its signature to the exact fill in the log. Zero
	// until the order fills; carried whatever the payout mode, read only by the
	// escrow path.
	SettleSeq uint64 `json:"settle_seq,omitempty"`

	// Payout side.
	WithdrawalID string `json:"withdrawal_id,omitempty"`
	// PayoutMinor is the debit taken from the swap account, in Clobber minor
	// units; PayoutChainMinor is the same value in the payout chain's units.
	PayoutMinor      int64              `json:"payout_minor"`
	PayoutChainMinor int64              `json:"payout_chain_minor"`
	Debited          bool               `json:"debited"`
	PayoutTxID       string             `json:"payout_txid,omitempty"`
	PayoutState      solada.PayoutState `json:"payout_state,omitempty"`
	// PayoutSentAt is when the last send was attempted, journaled before the
	// attempt: a resumed daemon has to know a transaction may exist even when
	// the answer never arrived. PayoutAttempts counts those attempts.
	PayoutSentAt   time.Time `json:"payout_sent_at"`
	PayoutAttempts int       `json:"payout_attempts"`

	// FailReason is set on the failed state and never cleared: it is what the
	// page shows and what an operator reads first.
	FailReason string `json:"fail_reason,omitempty"`
}
