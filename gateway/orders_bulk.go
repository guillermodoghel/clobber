package gateway

import (
	"net/http"

	"github.com/clobberhq/clobber/engine"
	"github.com/clobberhq/clobber/errors"
)

// The bulk order surface: the panic button and the batch.

type cancelAllRequest struct {
	Market string `json:"market"`
}

// POST /v1/orders/cancel_all: every resting order of the account in the header, optionally
// scoped to one market. The response is the list of cancelled ids, per the contract's sentence;
// the shape (a "cancelled" array) is designed here, the same way every response the contract
// shows no schema for was (DECISIONS, "Response bodies the contract shows no schema for").
func (e *endpoints) cancelAll(w http.ResponseWriter, r *http.Request) {
	account := engine.AccountID(r.Header.Get("Clobber-Account"))
	if account == "" {
		WriteError(w, r, errors.New(errors.CodeAccountRequired,
			"Order endpoints require the Clobber-Account header naming the account that trades."))
		return
	}
	var req cancelAllRequest
	raw, ok := decode(w, r, &req)
	if !ok {
		return
	}
	var market engine.MarketID
	if req.Market != "" {
		info, found, err := e.lookupMarket(tenantOf(r), req.Market)
		if err != nil {
			WriteError(w, r, err)
			return
		}
		if !found {
			WriteError(w, r, errors.New(errors.CodeNotFound,
				"no such market: %s", req.Market).WithParam("market"))
			return
		}
		market = info.ID
	}

	events, err := e.submit(w, r, raw, engine.Command{
		Tenant: tenantOf(r),
		Body:   engine.CancelAll{Account: account, Market: market},
	})
	if err != nil {
		WriteError(w, r, err)
		return
	}

	cancelled := []string{}
	for _, ev := range events {
		if b, ok := ev.Body.(engine.OrderCancelled); ok {
			cancelled = append(cancelled, string(b.Order))
		}
	}
	WriteJSON(w, http.StatusOK, struct {
		Cancelled []string `json:"cancelled"`
	}{cancelled})
}

// The two things one batch entry can be. An entry with no "op" is a placement, which is what
// every entry was before CLO-228 and what every client written against the older contract still
// sends, so the zero value has to mean opPlace and not an error.
const (
	opPlace  = "place"
	opCancel = "cancel"
)

// batchEntryRequest is one entry: a placement, with placeOrderRequest's fields inlined exactly as
// they were when the batch took nothing else, or a cancel naming an order id.
//
// Adding fields to the entry is safe in the direction that matters: decode() disallows unknown
// fields, so before this existed a body carrying "op" was refused, and every body that parsed
// then still parses now and still means a placement.
type batchEntryRequest struct {
	// Op is opPlace (the default) or opCancel.
	Op string `json:"op"`
	// OrderID is the order a cancel entry cancels, and is refused on a placement rather than
	// ignored: an entry that names an order id and places a new one is a client that thinks it
	// is amending, which is not what this does (CLO-228 chose cancels in the batch over a
	// replace primitive), and silently placing would be the worst possible answer to that.
	OrderID string `json:"order_id"`
	placeOrderRequest
}

// cancelledBody is a cancel entry's answer: the order, and where it ended up.
//
// Deliberately not an orderBody. A cancel names an order id and nothing else, so the gateway
// does not know that order's market, side or size without a read, and a read per entry is the
// cost the batch exists to avoid. An orderBody with those fields left as empty strings would
// read as data rather than as absence.
type cancelledBody struct {
	ID     string `json:"id"`
	Status string `json:"status"`
}

// batchOrders is POST /v1/orders/batch: up to 100 entries, each processed independently and in
// array order, the response mirroring the input positionally. A rejected entry never aborts the
// rest, exactly as published.
//
// Since CLO-228 an entry may also be a cancel, which is what lets a market maker move a ladder
// without emptying its book first. The two requests it replaces (a cancel_all, then a batch)
// leave the book empty on both sides for a network round trip between them, thirty times a
// minute at a two second requote. In one batch the cancels and the placements are adjacent in
// the command stream with nothing in between, because the engine is a single writer that
// applies one command at a time: the window stops being a round trip and becomes the gap
// between two commands in that loop.
//
// It is NOT one atomic command, and the contract does not claim it is: each entry is still its
// own command, still journaled on its own, still able to fail on its own without aborting the
// rest. What the batch buys is adjacency, not atomicity, and adjacency is what the empty book
// needed.
//
// The batch refuses an Idempotency-Key instead of accepting one it cannot honour: the record
// machinery stores one command's events, and a batch is up to one hundred commands. Give each
// entry a client_order_id instead; the per-account uniqueness makes a retried entry refuse
// itself, which is the same protection stated per order.
func (e *endpoints) batchOrders(w http.ResponseWriter, r *http.Request) {
	account := engine.AccountID(r.Header.Get("Clobber-Account"))
	if account == "" {
		WriteError(w, r, errors.New(errors.CodeAccountRequired,
			"Order endpoints require the Clobber-Account header naming the account that trades."))
		return
	}
	if r.Header.Get("Idempotency-Key") != "" {
		WriteError(w, r, errors.New(errors.CodeInvalidRequest,
			"the batch endpoint does not accept an Idempotency-Key: it journals one command per "+
				"entry; give each entry a client_order_id instead").WithParam("Idempotency-Key"))
		return
	}
	// The field is still "orders" though an entry can now be a cancel: renaming it would break
	// every client written against the published contract, and the batch is the order surface
	// whatever an individual entry does to an order.
	var req struct {
		Orders []batchEntryRequest `json:"orders"`
	}
	if _, ok := decode(w, r, &req); !ok {
		return
	}
	if len(req.Orders) == 0 {
		WriteError(w, r, errors.New(errors.CodeInvalidRequest,
			"orders must hold at least one entry").WithParam("orders"))
		return
	}
	if len(req.Orders) > 100 {
		WriteError(w, r, errors.New(errors.CodeInvalidRequest,
			"orders holds up to 100 entries").WithParam("orders"))
		return
	}

	// A failed entry mirrors the error envelope's inner object, positionally, per the
	// contract: same code, message and param vocabulary as a standalone refusal.
	type entryError struct {
		Code    errors.Code `json:"code"`
		Message string      `json:"message"`
		Param   string      `json:"param,omitempty"`
	}
	type batchEntry struct {
		*orderBody
		Error *entryError `json:"error,omitempty"`
	}
	// []any because the two entry shapes cannot both be embedded in one struct: they would
	// collide on "id". A placement's entry marshals exactly as it did before cancels existed.
	out := make([]any, 0, len(req.Orders))
	fail := func(err error) {
		ee := entryError{Code: errors.CodeOf(err)}
		if ee.Code == "" {
			ee.Code = errors.CodeInternal
			ee.Message = "Something went wrong on our side. Safe to retry this entry."
		} else {
			var e *errors.Error
			if stdAs(err, &e) {
				ee.Message = e.Message
				ee.Param = e.Param
			}
		}
		out = append(out, batchEntry{Error: &ee})
	}

	tenant := tenantOf(r)
	for _, entry := range req.Orders {
		switch entry.Op {
		case "", opPlace:
			if entry.OrderID != "" {
				fail(errors.New(errors.CodeInvalidRequest,
					"order_id belongs to a cancel entry; a placement creates an order rather "+
						"than naming one").WithParam("order_id"))
				continue
			}
			body, info, err := e.parsePlaceOrder(tenant, account, entry.placeOrderRequest)
			if err != nil {
				fail(err)
				continue
			}
			events, err := e.cell.Submit(r.Context(), engine.Command{Tenant: tenant, Body: body})
			if err != nil {
				fail(err)
				continue
			}
			ack, err := orderBodyOf(info, info.Scale, events)
			if err != nil {
				fail(err)
				continue
			}
			ack.ExpiresAt = rfc3339OrEmpty(body.ExpiresAt)
			if body.OrderTp == engine.OrderTypeLimit {
				ack.Price = FormatPrice(body.Price, info.Scale)
			}
			out = append(out, batchEntry{orderBody: &ack})
		case opCancel:
			answer, err := e.cancelEntry(r, tenant, account, entry)
			if err != nil {
				fail(err)
				continue
			}
			out = append(out, answer)
		default:
			fail(errors.New(errors.CodeInvalidRequest,
				"op must be %q or %q", opPlace, opCancel).WithParam("op"))
		}
	}
	WriteJSON(w, http.StatusOK, struct {
		Data []any `json:"data"`
	}{out})
}

// cancelEntry runs one cancel entry of a batch, with the same idempotency the single cancel
// publishes: DELETE /v1/orders/{id} treats an already terminal order as a benign 200 with the
// order as it stands, so an entry naming one is an answer and not an error here either. A client
// requoting a ladder against active takers finds some of its own orders already filled, which is
// exactly the case the batch exists to make cheap, and refusing those entries would put the
// noise back that this replaced.
//
// The happy path costs one command and no read: the cancel succeeded, so the status is known
// without asking anybody. Only the already-terminal path reads, and only to find out WHICH
// terminal state it is, which the engine's refusal does not say.
func (e *endpoints) cancelEntry(r *http.Request, tenant engine.TenantID, account engine.AccountID,
	entry batchEntryRequest) (cancelledBody, error) {
	if entry.OrderID == "" {
		return cancelledBody{}, errors.New(errors.CodeInvalidRequest,
			"a cancel entry requires order_id").WithParam("order_id")
	}
	id := engine.OrderID(entry.OrderID)
	_, err := e.cell.Submit(r.Context(), engine.Command{
		Tenant: tenant,
		Body:   engine.CancelOrder{Order: id, Account: account},
	})
	switch {
	case err == nil:
		return cancelledBody{ID: entry.OrderID, Status: "cancelled"}, nil
	case errors.CodeOf(err) != errors.CodeOrderNotCancellable:
		return cancelledBody{}, err
	}

	snap, found, rerr := e.readOrder(tenant, id)
	if rerr != nil {
		return cancelledBody{}, rerr
	}
	if !found {
		return cancelledBody{}, errors.New(errors.CodeNotFound,
			"no such order: %s", entry.OrderID).WithParam("order_id")
	}
	return cancelledBody{ID: entry.OrderID, Status: orderReadBody(snap).Status}, nil
}
