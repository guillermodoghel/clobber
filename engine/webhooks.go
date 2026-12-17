package engine

import (
	"sort"
	"strings"

	"github.com/clobberhq/clobber/errors"
)

// Webhook registrations are journaled tenant state, like API keys: replay, snapshots and
// migration carry them with zero extra machinery. What is deliberately NOT here is the signing
// secret: it is derived at the edge from a region scoped root and the registration's identity,
// so the journal cannot leak a credential (the same rule API keys follow) and a tenant migrated
// within its region keeps its signatures. Delivery, retries and backoff are the query side's
// job; the engine only knows who registered for what.

// WebhookID identifies a registration inside a tenant (the wh_ prefix in the contract).
type WebhookID string

// WebhookEvents is the published vocabulary, the six types the contract names.
var WebhookEvents = []string{
	"market.opened", "market.halted", "market.resolved", "market.settled",
	"order.filled", "account.balance_changed",
}

// maxWebhooks bounds registrations per tenant: engine state must stay snapshot-sized, and
// twenty distinct endpoints is generosity, not a limit anyone hits by design.
const maxWebhooks = 20

// Webhook is one registration.
type Webhook struct {
	ID          WebhookID
	URL         string
	Events      []string // sorted, deduplicated, from WebhookEvents
	Description string
	CreatedAt   int64
}

// Wants reports whether the registration subscribed to one event type.
func (w Webhook) Wants(eventType string) bool {
	for _, e := range w.Events {
		if e == eventType {
			return true
		}
	}
	return false
}

func (s *State) applyCreateWebhook(cmd Command, body CreateWebhook) ([]Event, error) {
	if body.Webhook == "" {
		return nil, errors.New(errors.CodeInvalidRequest, "webhook id is required").WithParam("id")
	}
	if !strings.HasPrefix(body.URL, "https://") {
		return nil, errors.New(errors.CodeInvalidRequest,
			"url must be https").WithParam("url")
	}
	if len(body.Events) == 0 {
		return nil, errors.New(errors.CodeInvalidRequest,
			"events must name at least one type").WithParam("events")
	}
	seen := map[string]bool{}
	for _, e := range body.Events {
		valid := false
		for _, known := range WebhookEvents {
			if e == known {
				valid = true
				break
			}
		}
		if !valid {
			return nil, errors.New(errors.CodeInvalidRequest,
				"unknown event type %q", e).WithParam("events")
		}
		seen[e] = true
	}
	events := make([]string, 0, len(seen))
	for e := range seen {
		events = append(events, e)
	}
	sort.Strings(events)

	ts := s.tenant(cmd.Tenant)
	if len(ts.webhooks) >= maxWebhooks {
		return nil, errors.New(errors.CodeLimitExceeded,
			"this environment holds %d webhooks, the maximum", maxWebhooks).WithParam("id")
	}
	if _, exists := ts.webhooks[body.Webhook]; exists {
		return nil, errors.New(errors.CodeAlreadyExists,
			"webhook %s already exists", body.Webhook).WithParam("id")
	}

	w := Webhook{
		ID: body.Webhook, URL: body.URL, Events: events,
		Description: body.Description, CreatedAt: cmd.IssuedAt,
	}
	ts.webhooks[w.ID] = w
	return []Event{s.event(cmd, ts, WebhookCreated{
		Webhook: w.ID, URL: w.URL, Events: w.Events, Description: w.Description,
	})}, nil
}

func (s *State) applyDeleteWebhook(cmd Command, body DeleteWebhook) ([]Event, error) {
	ts, ok := s.tenants[cmd.Tenant]
	if !ok {
		return nil, errors.New(errors.CodeNotFound,
			"no such webhook: %s", body.Webhook).WithParam("id")
	}
	if _, ok := ts.webhooks[body.Webhook]; !ok {
		return nil, errors.New(errors.CodeNotFound,
			"no such webhook: %s", body.Webhook).WithParam("id")
	}
	delete(ts.webhooks, body.Webhook)
	return []Event{s.event(cmd, ts, WebhookDeleted{Webhook: body.Webhook})}, nil
}

// Webhooks lists a tenant's registrations sorted by id.
func (s *State) Webhooks(t TenantID) []Webhook {
	ts, ok := s.tenants[t]
	if !ok {
		return nil
	}
	out := make([]Webhook, 0, len(ts.webhooks))
	for _, w := range ts.webhooks {
		out = append(out, w)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

// WebhookByID fetches one registration.
func (s *State) WebhookByID(t TenantID, id WebhookID) (Webhook, bool) {
	ts, ok := s.tenants[t]
	if !ok {
		return Webhook{}, false
	}
	w, ok := ts.webhooks[id]
	return w, ok
}
