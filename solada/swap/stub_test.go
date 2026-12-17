package swap

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sync"

	"github.com/clobberhq/clobber/solada/clobber"
)

// stubClobber is a Clobber environment small enough to hold in a test and
// faithful about the two things the orchestrator's correctness rests on: an
// idempotency key replays the first answer without repeating the effect, and a
// fill moves both legs of the balance the way the engine would.
//
// The failure injectors are the whole point of it. failAfter models the crash
// that matters most, the one where the call landed and the answer never came
// back: the effect is applied and recorded, and then the client sees an error.
type stubClobber struct {
	mu sync.Mutex

	market     clobber.Market
	currencies []clobber.Currency
	book       clobber.Book

	nextAcct int
	nextSeq  uint64                      // a monotonic journal seq stamped on acks
	accounts map[string]string           // reference -> id
	bal      map[string]map[string]int64 // account -> currency -> minor
	idem     map[string]any              // key -> the answer that was stored

	// What happened, for assertions.
	CreditCalls   int
	CreditApplied int
	OrderCalls    int
	OrderApplied  int
	Keys          []string
	// Applied counts the effects that actually happened, per idempotency key.
	// One key must never move the ledger twice, however many times it is sent.
	Applied map[string]int

	// Injection.
	failCreditBefore error
	failCreditAfter  error
	failOrderBefore  error
	failOrderAfter   error

	// fillNumerator over 100 is how much of a requested quantity trades.
	fillNumerator int64
	takerFeeBps   int32
}

// The corridor's own scales. SOL is 3 in the demo tenant, not because a
// lamport is 1e-3 but because a pair market's lot has to carry exactly the base
// currency's decimals and tick times lot has to land on the settlement grid,
// which leaves nothing usable at a finer scale. The chain's own scale is
// solada.ScaleSOL and the tests derive every chain amount from it, so nothing
// here has to change again when it moves.
const (
	solCurrencyScale = 3
	adaCurrencyScale = 6
)

func newStubClobber() *stubClobber {
	return &stubClobber{
		market: clobber.Market{
			ID: "mkt_1", Symbol: "SOL-ADA", Kind: "pair", Status: "open",
			TickSize: "0.010000", LotSize: clobber.FormatMinor(1, solCurrencyScale),
			MinPrice: "0.000000", MaxPrice: "10000.000000",
			SettlementCurrency: "ADA", BaseCurrency: "SOL", MakerFeeBps: -5, TakerFeeBps: 20,
		},
		currencies: []clobber.Currency{
			{Code: "ADA", Scale: adaCurrencyScale}, {Code: "SOL", Scale: solCurrencyScale},
		},
		book: clobber.Book{
			Symbol: "SOL-ADA", Seq: 1,
			Bids: [][]string{{"12.300000", "10.000"}},
			Asks: [][]string{{"12.340000", "10.000"}},
		},
		accounts:      map[string]string{},
		bal:           map[string]map[string]int64{},
		idem:          map[string]any{},
		Applied:       map[string]int{},
		fillNumerator: 100,
		takerFeeBps:   20,
	}
}

func apiError(status int, code string) error {
	return &clobber.Error{Status: status, Code: code, Message: code}
}

func (s *stubClobber) CreateAccount(ctx context.Context, reference, idemKey string) (clobber.Account, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.accounts[reference]; ok {
		return clobber.Account{}, apiError(http.StatusConflict, "already_exists")
	}
	s.nextAcct++
	id := fmt.Sprintf("acc_%d", s.nextAcct)
	s.accounts[reference] = id
	s.bal[id] = map[string]int64{}
	return clobber.Account{ID: id, Reference: reference}, nil
}

func (s *stubClobber) AccountByReference(ctx context.Context, reference string) (clobber.Account, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	id, ok := s.accounts[reference]
	if !ok {
		return clobber.Account{}, false, nil
	}
	return clobber.Account{ID: id, Reference: reference}, true, nil
}

func (s *stubClobber) AvailableMinor(ctx context.Context, accountID, currency string, scale uint8) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.bal[accountID][currency], nil
}

func (s *stubClobber) Balance(accountID, currency string) int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.bal[accountID][currency]
}

func (s *stubClobber) Credit(ctx context.Context, accountID, currency string, amountMinor int64, scale uint8, reason, idemKey string) (clobber.CreditResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.CreditCalls++
	s.Keys = append(s.Keys, idemKey)
	if err := s.failCreditBefore; err != nil {
		s.failCreditBefore = nil
		return clobber.CreditResult{}, err
	}
	if stored, ok := s.idem[idemKey]; ok && idemKey != "" {
		return stored.(clobber.CreditResult), nil
	}
	if s.bal[accountID] == nil {
		s.bal[accountID] = map[string]int64{}
	}
	if amountMinor < 0 && s.bal[accountID][currency]+amountMinor < 0 {
		return clobber.CreditResult{}, apiError(http.StatusUnprocessableEntity, "insufficient_balance")
	}
	s.bal[accountID][currency] += amountMinor
	s.CreditApplied++
	s.Applied[idemKey]++
	res := clobber.CreditResult{
		Account: accountID, Currency: currency, Amount: clobber.FormatMinor(amountMinor, scale), Reason: reason,
		Balance: clobber.Balance{
			Currency:  currency,
			Total:     clobber.FormatMinor(s.bal[accountID][currency], scale),
			Held:      clobber.FormatMinor(0, scale),
			Available: clobber.FormatMinor(s.bal[accountID][currency], scale),
		},
	}
	if idemKey != "" {
		s.idem[idemKey] = res
	}
	if err := s.failCreditAfter; err != nil {
		s.failCreditAfter = nil
		return clobber.CreditResult{}, err
	}
	return res, nil
}

func (s *stubClobber) PlaceOrder(ctx context.Context, accountID string, req clobber.OrderRequest, idemKey string) (clobber.Order, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.OrderCalls++
	s.Keys = append(s.Keys, idemKey)
	if err := s.failOrderBefore; err != nil {
		s.failOrderBefore = nil
		return clobber.Order{}, err
	}
	if stored, ok := s.idem[idemKey]; ok && idemKey != "" {
		return stored.(clobber.Order), nil
	}

	price := req.PriceMinor
	if req.Type == "market" {
		// A market order sweeps at the top of book.
		side := s.book.Asks
		if req.Side == "sell" {
			side = s.book.Bids
		}
		v, err := clobber.ParseMinor(side[0][0], req.PriceScale)
		if err != nil {
			return clobber.Order{}, err
		}
		price = v
	}
	qty := req.QtyMinor * s.fillNumerator / 100
	notional, err := Notional(price, qty, req.QtyScale)
	if err != nil {
		return clobber.Order{}, err
	}
	fee, err := Fee(notional, s.takerFeeBps)
	if err != nil {
		return clobber.Order{}, err
	}
	if s.bal[accountID] == nil {
		s.bal[accountID] = map[string]int64{}
	}
	if req.Side == "buy" {
		if s.bal[accountID]["ADA"] < notional+fee {
			return clobber.Order{}, apiError(http.StatusUnprocessableEntity, "insufficient_balance")
		}
		s.bal[accountID]["ADA"] -= notional + fee
		s.bal[accountID]["SOL"] += qty
	} else {
		if s.bal[accountID]["SOL"] < qty {
			return clobber.Order{}, apiError(http.StatusUnprocessableEntity, "insufficient_balance")
		}
		s.bal[accountID]["SOL"] -= qty
		s.bal[accountID]["ADA"] += notional - fee
	}
	s.OrderApplied++
	s.Applied[idemKey]++

	status := "filled"
	switch {
	case qty == 0:
		status = "expired"
	case qty < req.QtyMinor:
		status = "expired" // an ioc that took what it could and gave up the rest
	}
	s.nextSeq++
	order := clobber.Order{
		ID: fmt.Sprintf("ord_%d", s.OrderApplied), ClientOrderID: req.ClientOrderID, Account: accountID,
		Market: req.Market, Side: req.Side, Type: req.Type, Status: status,
		Qty:          clobber.FormatMinor(req.QtyMinor, req.QtyScale),
		FilledQty:    clobber.FormatMinor(qty, req.QtyScale),
		RemainingQty: clobber.FormatMinor(req.QtyMinor-qty, req.QtyScale),
		AvgFillPrice: clobber.FormatMinor(price, req.PriceScale),
		FeesPaid:     clobber.FormatMinor(fee, req.PriceScale),
		TimeInForce:  req.TimeInForce,
		// The ack's seq is the fill's journal seq, the settle_seq anchor the v2
		// escrow attestation names.
		Seq: s.nextSeq,
	}
	if qty > 0 {
		order.Fills = []clobber.Fill{{
			ID: "fil_1", Price: order.AvgFillPrice, Qty: order.FilledQty, Liquidity: "taker",
		}}
	}
	if idemKey != "" {
		s.idem[idemKey] = order
	}
	if err := s.failOrderAfter; err != nil {
		s.failOrderAfter = nil
		return clobber.Order{}, err
	}
	return order, nil
}

func (s *stubClobber) Order(ctx context.Context, accountID, id string) (clobber.Order, error) {
	return clobber.Order{}, errors.New("stub: no order lookup")
}

func (s *stubClobber) BookAt(ctx context.Context, symbol string, depth int) (clobber.Book, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.book, nil
}

func (s *stubClobber) Market(ctx context.Context, symbol string) (clobber.Market, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.market, nil
}

func (s *stubClobber) Currencies(ctx context.Context) ([]clobber.Currency, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.currencies, nil
}

func (s *stubClobber) emptyBook() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.book.Bids, s.book.Asks = nil, nil
}

func (s *stubClobber) setFill(numerator int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.fillNumerator = numerator
}

// applied is how many times the effect behind a key actually happened, which
// is the number the crash tests are really about.
func (s *stubClobber) applied(key string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.Applied[key]
}

func (s *stubClobber) keyUsed(key string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, k := range s.Keys {
		if k == key {
			n++
		}
	}
	return n
}
