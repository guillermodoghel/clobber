package engine

import (
	"sort"

	"github.com/clobberhq/clobber/errors"
)

// A market is a book plus the rules that decide what may enter it and what a contract is worth at
// the end. Everything here arrives already converted from the decimal strings the API speaks: the
// gateway does that once, at the edge.

// Market is one book inside one tenant.
type Market struct {
	ID     MarketID
	Symbol string
	Kind   MarketKind
	Status MarketStatus

	// SettlementCurrency is what positions settle in, and what every hold and fee on this
	// market is denominated in.
	SettlementCurrency CurrencyCode
	// BaseCurrency is what a pair market trades against the settlement currency. Empty for
	// binary and scalar markets, which trade contracts rather than an asset. Not in the
	// published contract yet, see docs/GAPS.md.
	BaseCurrency CurrencyCode

	TickSize Price
	LotSize  Qty
	QtyScale uint8
	MinPrice Price
	MaxPrice Price

	MakerFeeBps int32
	TakerFeeBps int32
	ClosesAt    int64
	CreatedAt   int64
	// HaltReason explains an automatic halt. The contract exposes it on the market object.
	HaltReason string

	// seq is this market's event sequence: monotonic, no gaps, shared by book deltas, trades
	// and private events, exactly as the contract promises.
	seq uint64
	// trades counts executions, and is what trade ids are minted from: deterministic, replayable,
	// no clock and no randomness.
	trades uint64
	book   *Book
	// shortObligation is how many contracts each account's resting sell orders still have to
	// deliver from a short. Contracts an account owns can only be reserved by a covered sell
	// once these are accounted for: otherwise a resting short delivers, the position drops, and
	// a covered sell is left holding contracts that are no longer there.
	shortObligation map[AccountID]Qty
	// netCash is what each account has put into this market, net: premiums paid minus premiums
	// received, plus collateral posted minus collateral refunded, plus fees. It is what a void
	// refunds, and summed over every account it equals escrow plus the fees this market
	// collected, which is why a void always balances exactly.
	netCash map[AccountID]Amount
	// feesCollected is what this market has moved to the tenant's fee account, which a void has
	// to give back.
	feesCollected Amount
	// lastTrade is the price of the market's most recent execution, zero before the first one.
	// It is the mark the positions endpoint values unrealized pnl against, and it is engine
	// state because it is a pure function of the log.
	lastTrade Price
	// basis is, per account, the notional of the open position at its entry prices: what the
	// position cost to build, in settlement minor units of absolute price. Increases add at the
	// fill price, reductions release proportionally, a flip re-opens at the flip price. It is
	// what avg_price divides out of. Never kept for pair markets, which hold assets rather than
	// positions.
	basis map[AccountID]Amount
}

// updateBasis folds one fill into an account's cost basis. before is the position ahead of the
// fill's position leg; delta is signed fill quantity (positive for the buyer).
func (m *Market) updateBasis(acc AccountID, before, delta Amount, price Price) {
	if m.Kind == MarketKindPair || delta == 0 {
		return
	}
	mag := delta
	if mag < 0 {
		mag = -mag
	}
	n, err := Notional(price, Qty(mag), m.QtyScale)
	if err != nil {
		return // admission already proved representability; nothing sane to do here
	}
	b := m.basis[acc]
	absBefore := before
	if absBefore < 0 {
		absBefore = -absBefore
	}
	switch {
	case before == 0 || (before > 0) == (delta > 0):
		b += n
	default:
		reduce := mag
		if reduce > absBefore {
			reduce = absBefore
		}
		released, rerr := MulDivRound(b, reduce, uint64(absBefore))
		if rerr == nil {
			b -= released
		}
		if mag > absBefore {
			// Flipped through zero: the remainder is a fresh position at this price.
			if nOpen, oerr := Notional(price, Qty(mag-absBefore), m.QtyScale); oerr == nil {
				b = nOpen
			}
		} else if reduce == absBefore {
			b = 0 // flat: rounding dust does not outlive the position
		}
	}
	if b == 0 {
		delete(m.basis, acc)
	} else {
		m.basis[acc] = b
	}
}

// PositionAsset is what trading this market moves between accounts. Binary and scalar markets
// mint contracts; a pair market moves the base currency itself, which is why a pair market has no
// escrow and no shorts.
func (m *Market) PositionAsset() Asset {
	if m.Kind == MarketKindPair {
		return Cash(m.BaseCurrency)
	}
	return Contract(m.ID)
}

// AllowsShort reports whether an account may sell what it does not hold. Binary and scalar markets
// allow it, fully collateralised. A pair market is plain spot: you must hold the asset you sell.
func (m *Market) AllowsShort() bool { return m.Kind != MarketKindPair }

// ContractValue is what one whole contract is worth at settlement, in settlement currency minor
// units: the full width of the price range. For a binary market on a two decimal currency that is
// 100, meaning 1.00. It is the amount escrow must hold per open contract.
func (m *Market) ContractValue() Amount { return Amount(m.MaxPrice - m.MinPrice) }

// Premium is the cash that changes hands per contract at a price. For a market that mints
// contracts it is the price above the floor, because the floor is the part of the payout a long is
// guaranteed and therefore never has to pay for: a scalar market on [10.00, 40.00] trading at
// 25.00 moves 15.00 per contract, and escrow holds the 30.00 that covers the whole range. For a
// binary market the floor is zero and this is simply the price, which is why the contract's own
// examples read the way they do.
//
// A pair market mints nothing and settles never: there the price is the exchange rate, in full.
func (m *Market) Premium(p Price) Price {
	if m.Kind == MarketKindPair {
		return p
	}
	return p - m.MinPrice
}

// EscrowAccount is where this market's collateral sits.
func (m *Market) EscrowAccount() AccountID { return EscrowAccount(m.ID) }

// Seq returns the market's current event sequence.
func (m *Market) Seq() uint64 { return m.seq }

// Book exposes the order book for reads: snapshots, the depth endpoint, tests.
func (m *Market) Book() *Book { return m.book }

// Market returns a market by id, inside one tenant.
func (s *State) Market(t TenantID, id MarketID) (*Market, bool) {
	ts, ok := s.tenants[t]
	if !ok {
		return nil, false
	}
	m, ok := ts.markets[id]
	return m, ok
}

// MarketBySymbol resolves the human facing symbol, which the contract lets callers use anywhere a
// market id is accepted.
func (s *State) MarketBySymbol(t TenantID, symbol string) (*Market, bool) {
	ts, ok := s.tenants[t]
	if !ok {
		return nil, false
	}
	id, ok := ts.bySymbol[symbol]
	if !ok {
		return nil, false
	}
	return ts.markets[id], true
}

// Markets returns every market of the tenant, sorted by symbol. Map iteration order is random, so
// the sort is what makes a listing built on this stable across requests, restarts and replicas.
// Read-only: callers must not mutate through the returned pointers, and gateway callers must not
// retain them past their read closure.
func (s *State) Markets(t TenantID) []*Market {
	ts, ok := s.tenants[t]
	if !ok {
		return nil
	}
	out := make([]*Market, 0, len(ts.markets))
	for _, m := range ts.markets {
		out = append(out, m)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Symbol < out[j].Symbol })
	return out
}

// PositionView is one row of the positions surface: an account's open stake in one market,
// with what it cost to build (basis, at absolute entry prices) and the market's mark.
type PositionView struct {
	Market MarketID
	Symbol string
	// Qty is signed: negative is short. In the market's own quantity units.
	Qty Amount
	// Basis is the notional of the position at its entry prices, absolute value, settlement
	// minor units. Zero with a nonzero Qty means the basis is unknown (a position restored
	// from a pre-basis snapshot) or genuinely free (entered at the floor).
	Basis Amount
	// LastTrade is the market's mark, zero before the first execution.
	LastTrade Price
	QtyScale  uint8
	Currency  CurrencyCode
	MinPrice  Price
	MaxPrice  Price
}

// Positions lists the account's open positions across the tenant's markets, sorted by symbol.
// Pair markets never appear: what they move are currency balances, which the balances surface
// already reports.
func (s *State) Positions(t TenantID, account AccountID) []PositionView {
	ts, ok := s.tenants[t]
	if !ok {
		return nil
	}
	out := make([]PositionView, 0, 4)
	for _, m := range ts.markets {
		if m.Kind == MarketKindPair {
			continue
		}
		b := s.ledger.Balance(t, account, Contract(m.ID))
		if b.Total == 0 {
			continue
		}
		out = append(out, PositionView{
			Market: m.ID, Symbol: m.Symbol, Qty: b.Total,
			Basis: m.basis[account], LastTrade: m.lastTrade,
			QtyScale: m.QtyScale, Currency: m.SettlementCurrency,
			MinPrice: m.MinPrice, MaxPrice: m.MaxPrice,
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Symbol < out[j].Symbol })
	return out
}

// MarketCollateral implements CollateralSource, which is what turns the escrow invariant on: from
// here every command has to prove that escrow holds exactly one contract's worth of settlement
// currency per open contract.
//
// Pair markets report false: they mint nothing, so there is no escrow to check.
func (s *State) MarketCollateral(t TenantID, id MarketID) (CurrencyCode, Amount, uint8, bool) {
	m, ok := s.Market(t, id)
	if !ok || m.Kind == MarketKindPair {
		return "", 0, 0, false
	}
	return m.SettlementCurrency, m.ContractValue(), m.QtyScale, true
}

// maxFeeBps bounds fees at 100%. The contract does not name a limit, but a market that charges
// more than the notional, or rebates more than it, is a configuration mistake and not a business
// model. Recorded in docs/DECISIONS.md.
const maxFeeBps = 10_000

// validateMarketConfig judges the configuration shape shared by creation and a draft's edit:
// the symbol, kind and currency rules, the grids, the fees, the representability floor. Both
// paths judge the whole merged configuration, so an edit cannot smuggle in a combination a
// creation would have refused.
func validateMarketConfig(body CreateMarket) error {
	if err := validSymbol(body.Symbol); err != nil {
		return err
	}
	if body.SettlementCurrency == "" {
		return errors.New(errors.CodeInvalidRequest,
			"settlement_currency is required").WithParam("settlement_currency")
	}
	if body.QtyScale > maxQtyScale {
		return errors.New(errors.CodeInvalidRequest,
			"lot size is finer than %d decimals", maxQtyScale).WithParam("lot_size")
	}
	if body.TickSize <= 0 {
		return errors.New(errors.CodeInvalidRequest,
			"tick_size must be positive").WithParam("tick_size")
	}
	if body.LotSize <= 0 {
		return errors.New(errors.CodeInvalidRequest,
			"lot_size must be positive").WithParam("lot_size")
	}
	if err := validPriceRange(body); err != nil {
		return err
	}
	if err := validKind(body); err != nil {
		return err
	}
	if !IsMultiple(int64(body.MinPrice), int64(body.TickSize)) || !IsMultiple(int64(body.MaxPrice), int64(body.TickSize)) {
		return errors.New(errors.CodeInvalidTick,
			"min_price and max_price must sit on the tick grid").WithParam("tick_size")
	}
	// The rule that removes rounding from everything downstream: if tick times lot does not
	// land on the currency's minor unit grid, some notional in this market would not be
	// representable. Reject the market rather than round a fill later.
	if !GridIsExact(int64(body.TickSize), int64(body.LotSize), body.QtyScale) {
		return errors.New(errors.CodeInvalidRequest,
			"tick_size times lot_size does not land on the settlement currency grid, "+
				"so some fills in this market could not be represented exactly").WithParam("tick_size")
	}
	if err := validFees(body.MakerFeeBps, body.TakerFeeBps); err != nil {
		return err
	}
	// A market has to be able to price its own smallest order at its own highest price. If one
	// lot at the ceiling already overflows, nothing can ever trade here and the market is a
	// trap: it would be created happily and then refuse every order that reached it.
	if _, err := Notional(body.MaxPrice, body.LotSize, body.QtyScale); err != nil {
		return errors.New(errors.CodeInvalidRequest,
			"one lot at max_price is not representable, so no order could ever trade in this market").
			WithParam("lot_size")
	}
	return nil
}

func (s *State) applyCreateMarket(cmd Command, body CreateMarket) ([]Event, error) {
	if body.Market == "" {
		return nil, errors.New(errors.CodeInvalidRequest, "market id is required").WithParam("id")
	}
	if body.Status != MarketStatusDraft && body.Status != MarketStatusOpen {
		return nil, errors.New(errors.CodeInvalidRequest,
			"a market is created draft or open, not %s", body.Status).WithParam("status")
	}
	if err := validateMarketConfig(body); err != nil {
		return nil, err
	}
	// A market born already due is a configuration mistake; refusing it here mirrors the
	// expires_at rule on orders. An UPDATE to a past closes_at stays legal and means "close at
	// the next tick", because an update is an instruction where a creation is a definition.
	if body.ClosesAt != 0 && body.ClosesAt <= cmd.IssuedAt {
		return nil, errors.New(errors.CodeInvalidRequest,
			"closes_at is in the past").WithParam("closes_at")
	}

	ts := s.tenant(cmd.Tenant)
	if err := ts.limits.check(len(ts.markets), ts.limits.MaxMarkets, "markets", "markets"); err != nil {
		return nil, err
	}
	if _, exists := ts.markets[body.Market]; exists {
		return nil, errors.New(errors.CodeAlreadyExists,
			"market %s already exists", body.Market).WithParam("id")
	}
	if _, taken := ts.bySymbol[body.Symbol]; taken {
		return nil, errors.New(errors.CodeAlreadyExists,
			"symbol %s is already used in this environment", body.Symbol).WithParam("symbol")
	}

	m := &Market{
		ID:                 body.Market,
		Symbol:             body.Symbol,
		Kind:               body.MarketKd,
		Status:             body.Status,
		SettlementCurrency: body.SettlementCurrency,
		BaseCurrency:       body.BaseCurrency,
		TickSize:           body.TickSize,
		LotSize:            body.LotSize,
		QtyScale:           body.QtyScale,
		MinPrice:           body.MinPrice,
		MaxPrice:           body.MaxPrice,
		MakerFeeBps:        body.MakerFeeBps,
		TakerFeeBps:        body.TakerFeeBps,
		ClosesAt:           body.ClosesAt,
		CreatedAt:          cmd.IssuedAt,
		book:               NewBook(),
		shortObligation:    make(map[AccountID]Qty),
		netCash:            make(map[AccountID]Amount),
		basis:              make(map[AccountID]Amount),
	}
	ts.markets[m.ID] = m
	ts.bySymbol[m.Symbol] = m.ID

	return []Event{s.marketEvent(cmd, m, MarketCreated{
		Market:             m.ID,
		Symbol:             m.Symbol,
		MarketKd:           m.Kind,
		Status:             m.Status,
		SettlementCurrency: m.SettlementCurrency,
		TickSize:           m.TickSize,
		LotSize:            m.LotSize,
		QtyScale:           m.QtyScale,
		MinPrice:           m.MinPrice,
		MaxPrice:           m.MaxPrice,
		MakerFeeBps:        m.MakerFeeBps,
		TakerFeeBps:        m.TakerFeeBps,
		ClosesAt:           m.ClosesAt,
		Metadata:           body.Metadata,
	})}, nil
}

func (s *State) applyUpdateMarket(cmd Command, body UpdateMarket) ([]Event, error) {
	m, ok := s.Market(cmd.Tenant, body.Market)
	if !ok {
		return nil, errors.New(errors.CodeNotFound,
			"no such market: %s", body.Market).WithParam("market")
	}
	if body.Status != nil {
		if err := checkTransition(m.Status, *body.Status); err != nil {
			return nil, err
		}
	}
	if body.MakerFeeBps != nil || body.TakerFeeBps != nil {
		maker, taker := m.MakerFeeBps, m.TakerFeeBps
		if body.MakerFeeBps != nil {
			maker = *body.MakerFeeBps
		}
		if body.TakerFeeBps != nil {
			taker = *body.TakerFeeBps
		}
		if err := validFees(maker, taker); err != nil {
			return nil, err
		}
		m.MakerFeeBps, m.TakerFeeBps = maker, taker
	}
	// The draft-only configuration edit: the contract's lifecycle table says a draft market's
	// configuration is still editable, and this is where that becomes true. The whole merged
	// configuration re-validates through the same judge creation uses, so an edit cannot reach
	// a shape a creation would have refused; the symbol re-indexes, which is what makes a
	// mistyped symbol cost an edit instead of a symbol.
	configEdit := body.Symbol != nil || body.MarketKd != nil || body.SettlementCurrency != nil ||
		body.BaseCurrency != nil || body.TickSize != nil || body.LotSize != nil ||
		body.MinPrice != nil || body.MaxPrice != nil
	if configEdit {
		if m.Status != MarketStatusDraft {
			return nil, errors.New(errors.CodeInvalidRequest,
				"only a draft market's configuration is editable; once open, only status, "+
					"closes_at, the fees and metadata may change").WithParam("status")
		}
		merged := CreateMarket{
			Market: m.ID, Symbol: m.Symbol, MarketKd: m.Kind, Status: MarketStatusDraft,
			SettlementCurrency: m.SettlementCurrency, BaseCurrency: m.BaseCurrency,
			TickSize: m.TickSize, LotSize: m.LotSize, QtyScale: m.QtyScale,
			MinPrice: m.MinPrice, MaxPrice: m.MaxPrice,
			MakerFeeBps: m.MakerFeeBps, TakerFeeBps: m.TakerFeeBps,
		}
		if body.Symbol != nil {
			merged.Symbol = *body.Symbol
		}
		if body.MarketKd != nil {
			merged.MarketKd = *body.MarketKd
		}
		if body.SettlementCurrency != nil {
			merged.SettlementCurrency = *body.SettlementCurrency
		}
		if body.BaseCurrency != nil {
			merged.BaseCurrency = *body.BaseCurrency
		}
		if body.TickSize != nil {
			merged.TickSize = *body.TickSize
		}
		if body.LotSize != nil {
			merged.LotSize = *body.LotSize
		}
		if body.QtyScale != nil {
			merged.QtyScale = *body.QtyScale
		}
		if body.MinPrice != nil {
			merged.MinPrice = *body.MinPrice
		}
		if body.MaxPrice != nil {
			merged.MaxPrice = *body.MaxPrice
		}
		if err := validateMarketConfig(merged); err != nil {
			return nil, err
		}
		ts := s.tenants[cmd.Tenant]
		if merged.Symbol != m.Symbol {
			if _, taken := ts.bySymbol[merged.Symbol]; taken {
				return nil, errors.New(errors.CodeAlreadyExists,
					"symbol %s is already used in this environment", merged.Symbol).WithParam("symbol")
			}
			delete(ts.bySymbol, m.Symbol)
			ts.bySymbol[merged.Symbol] = m.ID
		}
		m.Symbol = merged.Symbol
		m.Kind = merged.MarketKd
		m.SettlementCurrency = merged.SettlementCurrency
		m.BaseCurrency = merged.BaseCurrency
		m.TickSize = merged.TickSize
		m.LotSize = merged.LotSize
		m.QtyScale = merged.QtyScale
		m.MinPrice = merged.MinPrice
		m.MaxPrice = merged.MaxPrice
	}

	if body.ClosesAt != nil {
		m.ClosesAt = *body.ClosesAt
	}
	if body.Status != nil && *body.Status == MarketStatusClosed && m.Status != MarketStatusClosed {
		// Closing goes through the one close path, whoever closes: a day order expires when
		// its market closes, and a manual close is a close.
		ts := s.tenants[cmd.Tenant]
		return s.closeMarket(cmd, ts, m, body.Metadata), nil
	}
	if body.Status != nil {
		m.Status = *body.Status
		m.HaltReason = ""
		if *body.Status == MarketStatusHalted {
			m.HaltReason = body.HaltReason
		}
	}

	return []Event{s.marketEvent(cmd, m, MarketUpdated{
		Market:      m.ID,
		Status:      m.Status,
		ClosesAt:    m.ClosesAt,
		MakerFeeBps: m.MakerFeeBps,
		TakerFeeBps: m.TakerFeeBps,
		Metadata:    body.Metadata,
		HaltReason:  m.HaltReason,
	})}, nil
}

// transitions is the lifecycle table from the contract, as code. Resolution moves a market to
// resolved and then settled, so those two are not reachable from an update: they belong to the
// resolve command.
var transitions = map[MarketStatus][]MarketStatus{
	MarketStatusDraft:  {MarketStatusOpen},
	MarketStatusOpen:   {MarketStatusHalted, MarketStatusClosed},
	MarketStatusHalted: {MarketStatusOpen, MarketStatusClosed},
	MarketStatusClosed: {MarketStatusOpen},
}

func checkTransition(from, to MarketStatus) error {
	if from == to {
		return nil // idempotent: halting a halted market is not an error
	}
	for _, allowed := range transitions[from] {
		if allowed == to {
			return nil
		}
	}
	return errors.New(errors.CodeInvalidRequest,
		"a market cannot go from %s to %s", from, to).WithParam("status")
}

// validSymbol enforces the contract: uppercase letters, digits and hyphens, 3 to 48 characters.
func validSymbol(symbol string) error {
	if len(symbol) < 3 || len(symbol) > 48 {
		return errors.New(errors.CodeInvalidRequest,
			"symbol must be 3 to 48 characters").WithParam("symbol")
	}
	for _, r := range symbol {
		switch {
		case r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-':
		default:
			return errors.New(errors.CodeInvalidRequest,
				"symbol accepts uppercase letters, digits and hyphens only").WithParam("symbol")
		}
	}
	return nil
}

func validPriceRange(body CreateMarket) error {
	if body.MinPrice < 0 {
		return errors.New(errors.CodeInvalidRequest,
			"min_price must not be negative").WithParam("min_price")
	}
	// Binary is the only kind with a ceiling of its own (1.00, the payout of a contract that wins).
	// Scalar and pair markets have to name theirs, and the field is not a formality: a market order
	// is a limit order at the worst price the market permits, so max_price is exactly what a market
	// buy has to reserve. Say "required" rather than let a caller who sent neither bound read
	// "max_price must be above min_price" and go looking for the min_price they never wrote.
	if body.MaxPrice == 0 && (body.MarketKd == MarketKindScalar || body.MarketKd == MarketKindPair) {
		return errors.New(errors.CodeInvalidRequest,
			"max_price is required for a %s market: it is the ceiling a market order sweeps to",
			body.MarketKd).WithParam("max_price")
	}
	if body.MaxPrice <= body.MinPrice {
		return errors.New(errors.CodeInvalidRequest,
			"max_price must be above min_price").WithParam("max_price")
	}
	return nil
}

func validKind(body CreateMarket) error {
	switch body.MarketKd {
	case MarketKindBinary, MarketKindScalar:
		if body.BaseCurrency != "" {
			return errors.New(errors.CodeInvalidRequest,
				"base_currency belongs to pair markets only").WithParam("base_currency")
		}
	case MarketKindPair:
		if body.BaseCurrency == "" {
			return errors.New(errors.CodeInvalidRequest,
				"base_currency is required for a pair market").WithParam("base_currency")
		}
		if body.BaseCurrency == body.SettlementCurrency {
			return errors.New(errors.CodeInvalidRequest,
				"a pair market cannot trade a currency against itself").WithParam("base_currency")
		}
	default:
		return errors.New(errors.CodeInvalidRequest,
			"kind must be binary, scalar or pair").WithParam("kind")
	}
	return nil
}

func validFees(maker, taker int32) error {
	if maker > maxFeeBps || maker < -maxFeeBps {
		return errors.New(errors.CodeInvalidRequest,
			"maker_fee_bps must be within plus or minus %d", maxFeeBps).WithParam("maker_fee_bps")
	}
	if taker > maxFeeBps || taker < -maxFeeBps {
		return errors.New(errors.CodeInvalidRequest,
			"taker_fee_bps must be within plus or minus %d", maxFeeBps).WithParam("taker_fee_bps")
	}
	return nil
}
