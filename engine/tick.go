package engine

import "sort"

// Time enters the engine as a command. Everything that happens "when a time is reached", a
// market hitting closes_at, an expires_at arriving, a day order's market closing, happens here,
// because a Tick carrying that time was journaled, and never because a timer fired. Replay sees
// the same Ticks at the same positions and reproduces the same expiries to the sequence number.
//
// A Tick is tenant scoped like every other command. The gateway asks NextDeadlines which
// tenants have anything due and journals a Tick per due tenant, so an idle cell journals
// nothing and a busy one pays per deadline, not per second.

func (s *State) applyTick(cmd Command, _ Tick) ([]Event, error) {
	ts, ok := s.tenants[cmd.Tenant]
	if !ok {
		return nil, nil
	}
	now := cmd.IssuedAt

	// Deterministic sweep order: markets by id, and within a market the book's own priority
	// order, because the event stream is deterministic state.
	ids := make([]MarketID, 0, len(ts.markets))
	for id := range ts.markets {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })

	var events []Event
	for _, id := range ids {
		m := ts.markets[id]
		if m.ClosesAt != 0 && now >= m.ClosesAt &&
			(m.Status == MarketStatusOpen || m.Status == MarketStatusHalted) {
			events = append(events, s.closeMarket(cmd, ts, m, nil)...)
		}
		var due []*Order
		for _, o := range m.book.Orders() {
			if o.ExpiresAt != 0 && now >= o.ExpiresAt {
				due = append(due, o)
			}
		}
		for _, o := range due {
			events = append(events, s.expireOrder(cmd, ts, m, o)...)
		}
		events = append(events, s.bookDelta(cmd, m)...)
	}
	return events, nil
}

// closeMarket is the one close path: the status transition, then the day orders expiring,
// because a day order expires when its market closes whoever closed it: the Tick that reached
// closes_at and a PATCH to closed both come through here. metadata rides the update event on
// the PATCH path and is nil on the Tick path.
func (s *State) closeMarket(cmd Command, ts *tenantState, m *Market, metadata map[string]string) []Event {
	m.Status = MarketStatusClosed
	m.HaltReason = ""
	events := []Event{s.marketEvent(cmd, m, MarketUpdated{
		Market:      m.ID,
		Status:      m.Status,
		ClosesAt:    m.ClosesAt,
		MakerFeeBps: m.MakerFeeBps,
		TakerFeeBps: m.TakerFeeBps,
		Metadata:    metadata,
	})}

	var day []*Order
	for _, o := range m.book.Orders() {
		if o.TIF == TIFDay {
			day = append(day, o)
		}
	}
	for _, o := range day {
		events = append(events, s.expireOrder(cmd, ts, m, o)...)
	}
	return events
}

// expireOrder takes one resting order off the book as expired: the expires_at sweep and the day
// close end here. Expiry is not a cancel; the contract's status table separates running out of
// time from being told to stop, and the event vocabulary follows it.
func (s *State) expireOrder(cmd Command, ts *tenantState, m *Market, o *Order) []Event {
	remaining := o.Remaining()
	s.unrest(ts, m, o)
	o.Cancelled += remaining
	s.retire(ts, o, OrderStatusExpired)
	posRel, cashRel := s.releaseAll(cmd.Tenant, m, o)

	events := []Event{s.marketEvent(cmd, m, OrderExpired{
		Order: o.ID, Account: o.Account, ClientOrderID: o.ClientOrderID,
		RemainingQty: remaining,
	})}
	return append(events, s.releaseEvents(cmd, m, o.Account, cashRel, posRel)...)
}

// NextDeadlines reports, per tenant, the earliest moment at which a Tick would change anything:
// the nearest closes_at of an open or halted market, or the nearest expires_at of a resting
// order. Tenants with nothing pending are absent. The gateway's timer polls this through a read
// closure and journals a Tick only for tenants that are due, which is what keeps time out of
// the journal while nothing is waiting for it.
func (s *State) NextDeadlines() map[TenantID]int64 {
	out := make(map[TenantID]int64)
	for id, ts := range s.tenants {
		var next int64
		consider := func(t int64) {
			if t != 0 && (next == 0 || t < next) {
				next = t
			}
		}
		for _, m := range ts.markets {
			if m.Status == MarketStatusOpen || m.Status == MarketStatusHalted {
				consider(m.ClosesAt)
			}
			for _, o := range m.book.Orders() {
				consider(o.ExpiresAt)
			}
		}
		if next != 0 {
			out[id] = next
		}
	}
	return out
}
