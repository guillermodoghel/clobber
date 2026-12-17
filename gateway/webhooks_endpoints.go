package gateway

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/clobberhq/clobber/engine"
	"github.com/clobberhq/clobber/errors"
)

// Webhooks: registration lives in engine state, the secret never does. It derives from a region
// scoped root and the registration's identity, so the journal cannot leak a credential and a
// tenant migrated within its region keeps its signatures; the derivation is repeated by the
// dispatcher at delivery time, which is why nobody stores it. Shown once at creation, exactly
// as the contract words it, and never recoverable afterwards: rotating means create then
// delete, which is also the contract's own procedure.

// DeriveWebhookSecret is the one derivation: whsec_ plus the urlsafe HMAC of the registration's
// identity under the region root.
func DeriveWebhookSecret(root []byte, tenant engine.TenantID, id engine.WebhookID) string {
	mac := hmac.New(sha256.New, root)
	fmt.Fprintf(mac, "%s/%s", tenant, id)
	return "whsec_" + base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

// SignWebhookPayload renders the Clobber-Signature header: t=<unix>,v1=<hex hmac sha256 over
// "{t}.{raw_body}" keyed with the secret string>, exactly the published verification recipe.
func SignWebhookPayload(secret string, ts int64, body []byte) string {
	mac := hmac.New(sha256.New, []byte(secret))
	fmt.Fprintf(mac, "%d.", ts)
	mac.Write(body)
	return fmt.Sprintf("t=%d,v1=%s", ts, hex.EncodeToString(mac.Sum(nil)))
}

// WithWebhooks enables the registration endpoints, with the region root the secrets derive
// from. Deliveries additionally need the projection (the durable retry queue); a cell with the
// root and no projection still refuses the surface, because registering an endpoint nothing
// will ever call is a trap, not a feature.
func WithWebhooks(root []byte) V1Option {
	return func(e *endpoints) { e.webhookRoot = root }
}

type webhookBody struct {
	ID          string   `json:"id"`
	URL         string   `json:"url"`
	Events      []string `json:"events"`
	Status      string   `json:"status"`
	Description string   `json:"description,omitempty"`
	Secret      string   `json:"secret,omitempty"`
	CreatedAt   string   `json:"created_at"`
	// The breaker's half of the registration, present only once it has suspended this endpoint
	// (gateway/history.go, WebhookEndpointState). suspended_at and suspended_reason say when we
	// stopped and why; dropped_events is what that has cost, and it survives the resume, because
	// a customer needs to know what they lost after they fix their server.
	SuspendedAt     string `json:"suspended_at,omitempty"`
	SuspendedReason string `json:"suspended_reason,omitempty"`
	DroppedEvents   int64  `json:"dropped_events,omitempty"`
}

// withEndpointState folds the breaker's state into a registration. status is the one word a
// client switches on: enabled, suspended (we are not queueing), or disabled (deleted).
func withEndpointState(b webhookBody, st WebhookEndpointState) webhookBody {
	b.DroppedEvents = st.Dropped
	if st.Suspended {
		b.Status = "suspended"
		b.SuspendedAt = rfc3339(st.Since)
		b.SuspendedReason = st.Reason
	}
	return b
}

func webhookBodyOf(w engine.Webhook, status string) webhookBody {
	return webhookBody{
		ID: string(w.ID), URL: w.URL, Events: w.Events, Status: status,
		Description: w.Description, CreatedAt: rfc3339(w.CreatedAt),
	}
}

func (e *endpoints) createWebhook(w http.ResponseWriter, r *http.Request) {
	var req struct {
		URL         string   `json:"url"`
		Events      []string `json:"events"`
		Description string   `json:"description"`
	}
	raw, ok := decode(w, r, &req)
	if !ok {
		return
	}
	id := engine.WebhookID(newID("wh"))
	events, err := e.submit(w, r, raw, engine.Command{
		Tenant: tenantOf(r),
		Body: engine.CreateWebhook{
			Webhook: id, URL: req.URL, Events: req.Events, Description: req.Description,
		},
	})
	if err != nil {
		WriteError(w, r, err)
		return
	}
	for _, ev := range events {
		if created, ok := ev.Body.(engine.WebhookCreated); ok {
			body := webhookBodyOf(engine.Webhook{
				ID: created.Webhook, URL: created.URL, Events: created.Events,
				Description: created.Description, CreatedAt: ev.At,
			}, "enabled")
			// The one time the secret exists in a response. An idempotent replay re-derives
			// the identical string, so the retry story holds.
			body.Secret = DeriveWebhookSecret(e.webhookRoot, tenantOf(r), created.Webhook)
			WriteJSON(w, http.StatusCreated, body)
			return
		}
	}
	WriteError(w, r, errors.New(errors.CodeInternal, "the engine emitted no webhook"))
}

func (e *endpoints) listWebhooks(w http.ResponseWriter, r *http.Request) {
	listed, err := e.webhookReads().ListWebhooks(ListWebhooksReq{Tenant: tenantOf(r)})
	if err != nil {
		WriteError(w, r, err)
		return
	}
	// The registration is engine state and the breaker's verdict is the query side's, so the
	// listing is the one place they meet. A projection that cannot answer is not a reason to
	// refuse the listing: the endpoints are still registered, so the read is best effort and a
	// failure leaves every row reading enabled.
	states := map[engine.WebhookID]WebhookEndpointState{}
	if rows, serr := e.history.WebhookEndpoints(r.Context(), tenantOf(r)); serr == nil {
		for _, st := range rows {
			states[st.Webhook] = st
		}
	}
	out := listEnvelope[webhookBody]{Data: []webhookBody{}}
	for _, h := range listed.Webhooks {
		out.Data = append(out.Data, withEndpointState(webhookBodyOf(h, "enabled"), states[h.ID]))
	}
	WriteJSON(w, http.StatusOK, out)
}

// POST /v1/webhooks/{id}/resume: put a suspended endpoint back in service.
//
// The breaker suspends an endpoint that has gone a quarter of an hour without accepting
// anything, and comes back on its own when the hourly probe lands. This is the way back for
// somebody who has just fixed their server and does not want to wait for it, and it is the only
// way back for a registration whose tenant produces no events to probe with.
//
// Idempotent, and admin like the rest of the registration surface: the postcondition a caller
// wants is "this endpoint is live", which is true whether or not it was suspended when they
// asked.
func (e *endpoints) resumeWebhook(w http.ResponseWriter, r *http.Request) {
	id := engine.WebhookID(chi.URLParam(r, "id"))
	got, err := e.webhookReads().WebhookByID(WebhookByIDReq{Tenant: tenantOf(r), Webhook: id})
	if err != nil {
		WriteError(w, r, err)
		return
	}
	if !got.Found {
		WriteError(w, r, errors.New(errors.CodeNotFound, "no such webhook: %s", id).WithParam("id"))
		return
	}
	st, err := e.history.ResumeWebhookEndpoint(r.Context(), tenantOf(r), id, time.Now().UnixNano())
	if err != nil {
		WriteError(w, r, errors.New(errors.CodeInternal, "resuming a webhook endpoint: %v", err))
		return
	}
	WriteJSON(w, http.StatusOK, withEndpointState(webhookBodyOf(got.Webhook, "enabled"), st))
}

func (e *endpoints) deleteWebhook(w http.ResponseWriter, r *http.Request) {
	id := engine.WebhookID(chi.URLParam(r, "id"))
	// The response answers with the registration as it was; read it before the delete.
	got, err := e.webhookReads().WebhookByID(WebhookByIDReq{Tenant: tenantOf(r), Webhook: id})
	if err != nil {
		WriteError(w, r, err)
		return
	}
	if !got.Found {
		WriteError(w, r, errors.New(errors.CodeNotFound,
			"no such webhook: %s", id).WithParam("id"))
		return
	}
	if _, err := e.submit(w, r, nil, engine.Command{
		Tenant: tenantOf(r),
		Body:   engine.DeleteWebhook{Webhook: id},
	}); err != nil {
		WriteError(w, r, err)
		return
	}
	WriteJSON(w, http.StatusOK, webhookBodyOf(got.Webhook, "disabled"))
}

// deliveryBody is one queue row on the wire: what the queue knows (how many times we knocked,
// when the next attempt is due, when it landed) and what the endpoint answered the last time we
// reached it (CLO-266).
//
// last_status is a pointer and carries no omitempty, so it publishes as null on a row nothing has
// been attempted against and as 0 on one where the request never got a response, which are two
// different facts and must not collapse into the same JSON. last_error and last_body are omitted
// when empty, which is the normal case for a healthy endpoint that answers 200 with no body.
type deliveryBody struct {
	Event          string `json:"event"`
	Type           string `json:"type"`
	Status         string `json:"status"`
	Attempts       int    `json:"attempts"`
	CreatedAt      string `json:"created_at"`
	NextAttempt    string `json:"next_attempt,omitempty"`
	DeliveredAt    string `json:"delivered_at,omitempty"`
	LastStatus     *int   `json:"last_status"`
	LastDurationMS *int   `json:"last_duration_ms"`
	LastError      string `json:"last_error,omitempty"`
	LastBody       string `json:"last_body,omitempty"`
}

// deliveryBodyOf renders one queue row. next_attempt is published only while the row is
// pending, because on a finished one it is the time of an attempt that will never happen.
func deliveryBodyOf(d HistWebhookDelivery) deliveryBody {
	body := deliveryBody{
		Event: d.EventID, Type: d.EventType, Status: d.Status,
		Attempts: d.Attempts, CreatedAt: rfc3339(d.CreatedAt),
	}
	if d.Status == "pending" {
		body.NextAttempt = rfc3339(d.NextAt)
	}
	if d.DeliveredAt != 0 {
		body.DeliveredAt = rfc3339(d.DeliveredAt)
	}
	if d.HasResponse {
		status, ms := d.LastStatus, d.LastDurationMS
		body.LastStatus, body.LastDurationMS = &status, &ms
		body.LastError, body.LastBody = d.LastError, d.LastBody
	}
	return body
}

// validDeliveryStatus is the closed set the queue writes. A filter outside it is a typo, and
// answering it with an empty page would read as "nothing was ever sent".
func validDeliveryStatus(s string) bool {
	switch s {
	case "pending", "delivered", "failed", "cancelled":
		return true
	}
	return false
}

// GET /v1/webhooks/{id}/deliveries: what this registration has been sent, newest first. The one
// question a customer has when a webhook did not arrive, and until this endpoint the answer
// lived only in our database.
func (e *endpoints) listWebhookDeliveries(w http.ResponseWriter, r *http.Request) {
	id := engine.WebhookID(chi.URLParam(r, "id"))
	// The registration resolves inside the authed tenant or reads not_found, the same rule the
	// account scoped listings follow: another tenant's registration must be indistinguishable
	// from one that never existed, so this is 404 and never 403.
	got, err := e.webhookReads().WebhookByID(WebhookByIDReq{Tenant: tenantOf(r), Webhook: id})
	if err != nil {
		WriteError(w, r, err)
		return
	}
	if !got.Found {
		WriteError(w, r, errors.New(errors.CodeNotFound, "no such webhook: %s", id).WithParam("id"))
		return
	}

	limit, err := parseLimit(r)
	if err != nil {
		WriteError(w, r, err)
		return
	}
	cursorKey, err := parseCursor(r)
	if err != nil {
		WriteError(w, r, err)
		return
	}
	var before *WebhookDeliveryCursor
	if cursorKey != "" {
		at, evt, ok := strings.Cut(cursorKey, "|")
		ts, perr := strconv.ParseInt(at, 10, 64)
		if !ok || perr != nil {
			WriteError(w, r, errors.New(errors.CodeInvalidRequest,
				"cursor is not a cursor this API produced").WithParam("cursor"))
			return
		}
		before = &WebhookDeliveryCursor{CreatedAt: ts, EventID: evt}
	}
	status := r.URL.Query().Get("status")
	if status != "" && !validDeliveryStatus(status) {
		WriteError(w, r, errors.New(errors.CodeInvalidRequest,
			"status must be pending, delivered, failed or cancelled").WithParam("status"))
		return
	}
	var since int64
	if v := r.URL.Query().Get("since"); v != "" {
		ts, perr := time.Parse(time.RFC3339, v)
		if perr != nil {
			WriteError(w, r, errors.New(errors.CodeInvalidRequest,
				"since must be an RFC 3339 timestamp").WithParam("since"))
			return
		}
		since = ts.UnixNano()
	}

	rows, err := e.history.WebhookDeliveries(r.Context(), tenantOf(r), WebhookDeliveriesQuery{
		Webhook: id, Status: status, Since: since, Before: before, Limit: limit + 1,
	})
	if err != nil {
		WriteError(w, r, errors.New(errors.CodeInternal, "reading webhook deliveries: %v", err))
		return
	}

	out := listEnvelope[deliveryBody]{Data: []deliveryBody{}}
	for i, d := range rows {
		if i == limit {
			last := rows[limit-1]
			out.NextCursor = encodeCursor(fmt.Sprintf("%d|%s", last.CreatedAt, last.EventID))
			break
		}
		out.Data = append(out.Data, deliveryBodyOf(d))
	}
	WriteJSON(w, http.StatusOK, out)
}

// GET /v1/webhooks/{id}/deliveries/{event}: one delivery, by the event id the listing hands out.
//
// It exists because following a single delivery through the listing is a walk: the order is
// newest first, so the row you just retried is as deep in the queue as it is old. That is the
// shape of the question after a retry ("did it land this time"), and it is the shape of any
// customer alert that names an event id and wants the row behind it.
func (e *endpoints) getWebhookDelivery(w http.ResponseWriter, r *http.Request) {
	id := engine.WebhookID(chi.URLParam(r, "id"))
	// Same rule as the listing and the retry: a registration outside the authed tenant reads
	// not_found, never 403, so another tenant's registration is indistinguishable from one that
	// never existed.
	got, err := e.webhookReads().WebhookByID(WebhookByIDReq{Tenant: tenantOf(r), Webhook: id})
	if err != nil {
		WriteError(w, r, err)
		return
	}
	if !got.Found {
		WriteError(w, r, errors.New(errors.CodeNotFound, "no such webhook: %s", id).WithParam("id"))
		return
	}
	event := chi.URLParam(r, "event")
	row, found, err := e.history.WebhookDelivery(r.Context(), tenantOf(r), id, event)
	if err != nil {
		WriteError(w, r, errors.New(errors.CodeInternal, "reading a webhook delivery: %v", err))
		return
	}
	if !found {
		// Also the answer for a delivery the 3 day sweep has deleted, which the contract states
		// rather than leaving a customer to discover it as a 404.
		WriteError(w, r, errors.New(errors.CodeNotFound,
			"no delivery %s for webhook %s", event, id).WithParam("event"))
		return
	}
	WriteJSON(w, http.StatusOK, deliveryBodyOf(row))
}

// POST /v1/webhooks/{id}/deliveries/{event}/retry: send one delivery again, now. Two cases, and
// the second one is the common one while somebody is building: the endpoint that was down longer
// than the 24 hour ladder, whose row reads failed and whose event cannot be reconstructed from
// the REST surface (a balance change, a fill they never saw), and the row still on the ladder,
// whose next attempt is up to an hour away because the ladder caps there. Admin, because it
// makes us call somebody's server.
//
// It carries no body and takes no Idempotency-Key. There is no journal command behind it, so
// the record machinery has nothing to store, and the endpoint is self-arbitrating anyway: the
// second call finds the row already pending and says so.
func (e *endpoints) retryWebhookDelivery(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("Idempotency-Key") != "" {
		WriteError(w, r, errors.New(errors.CodeInvalidRequest,
			"the delivery retry endpoint does not accept an Idempotency-Key: it journals no "+
				"command, and a repeat call answers that the delivery is already queued").
			WithParam("Idempotency-Key"))
		return
	}
	id := engine.WebhookID(chi.URLParam(r, "id"))
	// Same rule as the listing: a registration outside the authed tenant is indistinguishable
	// from one that never existed, so this is 404 and never 403.
	got, err := e.webhookReads().WebhookByID(WebhookByIDReq{Tenant: tenantOf(r), Webhook: id})
	if err != nil {
		WriteError(w, r, err)
		return
	}
	if !got.Found {
		WriteError(w, r, errors.New(errors.CodeNotFound, "no such webhook: %s", id).WithParam("id"))
		return
	}
	event := chi.URLParam(r, "event")
	if event == "" {
		WriteError(w, r, errors.New(errors.CodeInvalidRequest,
			"the event id is missing from the path").WithParam("event"))
		return
	}

	res, err := e.history.RetryWebhookDelivery(r.Context(), tenantOf(r), id, event, time.Now().UnixNano())
	if err != nil {
		WriteError(w, r, errors.New(errors.CodeInternal, "retrying a webhook delivery: %v", err))
		return
	}
	if !res.Found {
		// Also the answer for a delivery the 3 day sweep has already deleted, which the
		// contract states rather than leaving a customer to discover it as a 404.
		WriteError(w, r, errors.New(errors.CodeNotFound,
			"no delivery %s for webhook %s", event, id).WithParam("event"))
		return
	}
	WriteJSON(w, http.StatusOK, deliveryBodyOf(res.Delivery))
}
