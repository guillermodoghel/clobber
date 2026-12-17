// Package errors holds the single error catalog for the whole system.
//
// The published contract (docs/api-contract.md, "Errors") promises callers a stable, machine
// readable code they can branch on. That promise only survives if there is exactly one place
// where codes are defined. Nothing anywhere else invents a code: if a new failure mode appears,
// it gets a constant here, a status in the table below, and a line in the docs.
//
// An Error carries no request_id. The engine must stay deterministic, so it never generates one;
// the gateway attaches the request_id it minted for the request when it serialises the response.
package errors

import (
	stderrors "errors"
	"fmt"
	"net/http"
)

// Code is a stable, machine readable error code. Callers branch on these; they never parse
// messages.
type Code string

// The catalog, verbatim from the contract's "Common error codes" table.
const (
	// CodeAccountRequired is returned when an order endpoint is called without the
	// Clobber-Account header.
	CodeAccountRequired Code = "account_required"
	// CodeInvalidTick is returned when a price is not a multiple of the market's tick_size.
	CodeInvalidTick Code = "invalid_tick"
	// CodeInvalidLot is returned when a quantity is not a multiple of the market's lot_size.
	CodeInvalidLot Code = "invalid_lot"
	// CodePriceOutOfBounds is returned when a price sits outside [min_price, max_price].
	CodePriceOutOfBounds Code = "price_out_of_bounds"
	// CodeInsufficientBalance is returned when available balance will not cover the required
	// hold. Note: available, not total.
	CodeInsufficientBalance Code = "insufficient_balance"
	// CodeMarketHalted is returned when the market is halted or closed and only cancels are
	// accepted.
	CodeMarketHalted Code = "market_halted"
	// CodeWouldTakeLiquidity is returned when a post_only order would have crossed.
	CodeWouldTakeLiquidity Code = "would_take_liquidity"
	// CodeSelfTradeBlocked is returned when an order would cross the same account's resting
	// order under cancel_taker.
	CodeSelfTradeBlocked Code = "self_trade_blocked"
	// CodeOrderNotCancellable is returned when the order already reached a terminal state.
	// Usually benign on retry.
	CodeOrderNotCancellable Code = "order_not_cancellable"
	// CodeIdempotencyKeyReused is returned when the same idempotency key arrives with a
	// different body.
	CodeIdempotencyKeyReused Code = "idempotency_key_reused"
	// CodeMarketNotResolvable is returned when resolution is attempted from a state other than
	// open or closed.
	CodeMarketNotResolvable Code = "market_not_resolvable"
)

// Codes that are not in the published catalog yet. Each one here is a debt: it must either be
// added to the docs or replaced by a documented code. See docs/GAPS.md.
//
// The contract's status code table documents 404 and 409 without naming a code for either, and
// the quickstart clearly needs both. These are the readings we chose; they get published with M1.
const (
	// CodeNotImplemented is the placeholder every documented but unbuilt endpoint returns, per
	// the M3 gate in CLAUDE.md. It disappears when GAPS.md empties.
	CodeNotImplemented Code = "not_implemented"
	// CodeNotFound is the 404 of the status table: no such market, order or account in this
	// environment. Note "in this environment": a tenant asking for another tenant's object
	// gets this, never a 403, because acknowledging that the object exists elsewhere would
	// itself leak across the tenant boundary.
	CodeNotFound Code = "not_found"
	// CodeAlreadyExists is the duplicate half of the 409 row: a symbol, an account reference or
	// an id that is already taken inside this tenant.
	CodeAlreadyExists Code = "already_exists"
	// CodeInvalidRequest is the 400 of the status table for a body the engine cannot act on at
	// all: a missing required field, an unparseable enum.
	CodeInvalidRequest Code = "invalid_request"
	// CodeRateLimited is the 429 of the status table, which the contract documents without naming
	// a code for it. It is what a tenant gets when its own ingress queue is full: the cell is
	// still healthy and everyone else is unaffected, this tenant is simply asking faster than its
	// plan allows. The response carries Retry-After.
	CodeRateLimited Code = "rate_limited"
	// CodeLimitExceeded is a per plan cap refused at admission: too many open orders, markets,
	// accounts or subscriptions. The param names which limit was hit. Specified in CLAUDE.md M5.3.
	CodeLimitExceeded Code = "limit_exceeded"
	// CodeInvalidAPIKey is the 401 of the status table: the key is missing, malformed, unknown
	// or revoked. One code for all four on purpose: distinguishing them would tell a probing
	// caller which keys exist.
	CodeInvalidAPIKey Code = "invalid_api_key"
	// CodeInsufficientRole is the 403 of the status table: the key is valid but its role does not
	// permit this operation. The message names the required role; the key's own role is not
	// echoed back.
	CodeInsufficientRole Code = "insufficient_role"
	// CodeInternal is the 500 of the status table: our fault, safe to retry with an idempotency
	// key. The message is generic on purpose; internals are never shown to a caller.
	CodeInternal Code = "internal"
	// CodeCellHalted is returned for a trading command submitted to a cell that is in the sticky
	// invariant halt (KNOWN-ISSUES 4, T20 in docs/BACKLOG.md): its own ledger proof failed, either
	// this run or a previous one, and an operator has not yet cleared the HALTED marker next to
	// the journal. Admin commands and reads are unaffected; only place_order, cancel_order and
	// cancel_all get this code. Retrying does not help until the marker is gone.
	CodeCellHalted Code = "cell_halted"
	// CodeCellHasTenants is returned when DELETE /cp/v1/cells/{id} is called against a cell that
	// still has one or more tenants placed on it (W6-B2 in docs/BACKLOG.md). Evict every tenant
	// first, then delete the cell.
	CodeCellHasTenants Code = "cell_has_tenants"
	// CodeNoCapacity is returned by POST /cp/v1/environments (W6-B3 in docs/BACKLOG.md) when
	// placement finds nothing to place the new tenant on: no free dedicated cell in the
	// requested region for a dedicated kind, or no shared cell in the region with a live scrape
	// showing capacity for any other kind.
	CodeNoCapacity Code = "no_capacity"
	// CodeCellUnavailable is returned by clobber-router (W6-C0 in docs/BACKLOG.md) when the
	// routing table has no cell for the authenticated tenant, or when the tenant's cell is
	// mid-migration away with no target cell chosen yet. Retrying may help once the control
	// plane places or finishes moving the tenant; this is never the cell's own fault.
	CodeCellUnavailable Code = "cell_unavailable"
)

// status maps each code to the HTTP status from the contract's status code table. The gateway
// reads this; the engine does not care about HTTP.
var status = map[Code]int{
	CodeAccountRequired:      http.StatusBadRequest,
	CodeInvalidTick:          http.StatusUnprocessableEntity,
	CodeInvalidLot:           http.StatusUnprocessableEntity,
	CodePriceOutOfBounds:     http.StatusUnprocessableEntity,
	CodeInsufficientBalance:  http.StatusUnprocessableEntity,
	CodeMarketHalted:         http.StatusUnprocessableEntity,
	CodeWouldTakeLiquidity:   http.StatusUnprocessableEntity,
	CodeSelfTradeBlocked:     http.StatusUnprocessableEntity,
	CodeOrderNotCancellable:  http.StatusConflict,
	CodeIdempotencyKeyReused: http.StatusConflict,
	CodeMarketNotResolvable:  http.StatusConflict,
	CodeNotImplemented:       http.StatusNotImplemented,
	CodeNotFound:             http.StatusNotFound,
	CodeAlreadyExists:        http.StatusConflict,
	CodeInvalidRequest:       http.StatusBadRequest,
	CodeRateLimited:          http.StatusTooManyRequests,
	CodeLimitExceeded:        http.StatusUnprocessableEntity,
	CodeInvalidAPIKey:        http.StatusUnauthorized,
	CodeInsufficientRole:     http.StatusForbidden,
	CodeInternal:             http.StatusInternalServerError,
	CodeCellHalted:           http.StatusServiceUnavailable,
	CodeCellHasTenants:       http.StatusConflict,
	CodeNoCapacity:           http.StatusConflict,
	CodeCellUnavailable:      http.StatusServiceUnavailable,
}

// Status returns the HTTP status for a code. An unknown code is a bug in this package, and a bug
// here must not leak a 200: it maps to 500.
func Status(c Code) int {
	if s, ok := status[c]; ok {
		return s
	}
	return http.StatusInternalServerError
}

// Known reports whether the code is in the catalog. Used by a test that walks every code the
// codebase can produce.
func Known(c Code) bool {
	_, ok := status[c]
	return ok
}

// Error is the one error type that crosses package boundaries in Clobber.
type Error struct {
	Code    Code
	Message string
	// Param names the offending request field, when there is one ("qty", "price"). Empty
	// otherwise. It is echoed to the caller, so it must name a field of the public API, never
	// an internal one.
	Param string
}

func (e *Error) Error() string {
	if e.Param != "" {
		return fmt.Sprintf("%s (%s): %s", e.Code, e.Param, e.Message)
	}
	return fmt.Sprintf("%s: %s", e.Code, e.Message)
}

// New builds an error with a formatted message. The message is for humans and is never parsed;
// put anything a caller needs to branch on in the code.
func New(c Code, format string, args ...any) *Error {
	return &Error{Code: c, Message: fmt.Sprintf(format, args...)}
}

// WithParam returns a copy naming the offending public API field.
func (e *Error) WithParam(param string) *Error {
	c := *e
	c.Param = param
	return &c
}

// Is makes errors.Is compare on code alone, so callers can write
// errors.Is(err, errors.Sentinel(CodeInsufficientBalance)) without caring about the message.
func (e *Error) Is(target error) bool {
	var t *Error
	if !stderrors.As(target, &t) {
		return false
	}
	return t.Code == e.Code
}

// Sentinel returns a bare error carrying just this code, for comparisons.
func Sentinel(c Code) *Error { return &Error{Code: c} }

// CodeOf extracts the code from an error, or "" if it is not one of ours. An error without a code
// is an internal fault: the gateway turns it into a 500 and logs it, and never shows its text to
// the caller.
func CodeOf(err error) Code {
	var e *Error
	if stderrors.As(err, &e) {
		return e.Code
	}
	return ""
}
