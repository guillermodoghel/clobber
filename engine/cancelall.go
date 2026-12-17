package engine

import (
	"sort"

	"github.com/clobberhq/clobber/errors"
)

// CancelAll is the contract's panic button: every resting order of one account, optionally
// scoped to one market. Each cancel is exactly the single-order cancel (same events, same
// releases), swept in a deterministic order; an account with nothing resting succeeds with
// nothing to report, because a kill switch that errors when there is nothing to kill trains
// people not to wire it.
func (s *State) applyCancelAll(cmd Command, body CancelAll) ([]Event, error) {
	if body.Account == "" {
		return nil, errors.New(errors.CodeInvalidRequest, "account is required").WithParam("account")
	}
	ts := s.tenants[cmd.Tenant]
	if ts == nil {
		return nil, errors.New(errors.CodeNotFound,
			"no such account: %s", body.Account).WithParam("account")
	}
	if _, ok := ts.accounts[body.Account]; !ok {
		return nil, errors.New(errors.CodeNotFound,
			"no such account: %s", body.Account).WithParam("account")
	}

	var markets []*Market
	if body.Market != "" {
		m, ok := ts.markets[body.Market]
		if !ok {
			return nil, errors.New(errors.CodeNotFound,
				"no such market: %s", body.Market).WithParam("market")
		}
		markets = append(markets, m)
	} else {
		ids := make([]MarketID, 0, len(ts.markets))
		for id := range ts.markets {
			ids = append(ids, id)
		}
		sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
		for _, id := range ids {
			markets = append(markets, ts.markets[id])
		}
	}

	var events []Event
	for _, m := range markets {
		// Collect first: cancelling mutates the book underneath its own iteration order.
		var mine []*Order
		for _, o := range m.book.Orders() {
			if o.Account == body.Account {
				mine = append(mine, o)
			}
		}
		for _, o := range mine {
			remaining := o.Remaining()
			s.unrest(ts, m, o)
			posRel, cashRel := s.releaseAll(cmd.Tenant, m, o)
			o.Cancelled += remaining
			s.retire(ts, o, OrderStatusCancelled)
			events = append(events, s.marketEvent(cmd, m, OrderCancelled{
				Order: o.ID, Account: o.Account, ClientOrderID: o.ClientOrderID,
				RemainingQty: remaining, Reason: CancelByUser,
			}))
			events = append(events, s.releaseEvents(cmd, m, o.Account, cashRel, posRel)...)
		}
		events = append(events, s.bookDelta(cmd, m)...)
	}
	return events, nil
}
