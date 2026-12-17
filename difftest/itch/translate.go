package itch

import (
	"strconv"
	"strings"

	"github.com/clobberhq/clobber/engine"
)

// The translator drives the engine with the displayed order flow of the ITCH day.
//
// The model is deliberately thin. One tenant, one pair market per symbol (tick one, lot one
// share), prices carried through unchanged because the ITCH unit of 1/10000 dollar simply becomes
// the settlement currency's minor unit. Two synthetic accounts, one per side, funded so heavily
// that no hold is ever refused: the ledger invariants stay live and meaningful, but funding is
// never the thing under test.
//
// What is under test is matching. Adds become resting GTC limits, deletes become cancels, and the
// executed messages become the oracle: ITCH never shows the aggressing order, only which resting
// order traded, so the translator synthesizes an opposite side IOC limit at the resting order's
// own price for exactly the executed shares, and then checks that the engine's maker fill names
// exactly the order the exchange's engine picked. Price time priority is the property being replayed
// against a full production day.
//
// Two ITCH operations have no exact counterpart here and are approximated, counted every time so
// the approximation is quantified rather than hidden:
//
//   - X, partial cancel: the engine has no reduce in place, so the order is cancelled and the
//     remainder re-placed at the same price. The remainder loses its queue position.
//   - C, executed with price: the trade happened at a non displayed price (crosses mostly), so no
//     synthetic aggressor at the displayed price can reproduce it. The displayed shares are
//     reduced the same cancel and re-place way, without matching.
//
// One more known limit: before the opening cross the displayed book is allowed to lock and
// cross, and this engine's book is not, so an early add that crosses simply trades. Those adds
// are counted (CrossingAdds) and taint their symbol the same way the approximations do, because
// every one of them is a divergence from the reference book with a known cause.

const (
	itchTenant  = engine.TenantID("env_itch")
	buyAccount  = engine.AccountID("acc_itch_buy")
	sellAccount = engine.AccountID("acc_itch_sell")

	// The settlement currency's minor unit is 1/10000 dollar, exactly the ITCH price unit, so
	// prices cross the boundary with no arithmetic at all.
	cashCurrency = engine.CurrencyCode("USD4")
	// One shared pool of shares backs every market's sell side. The books are compared per
	// symbol against the reference builder, so nothing is lost by not segregating positions,
	// and the ledger stays small enough that the debug invariant walk is affordable.
	sharesCurrency = engine.CurrencyCode("SHR")

	// Every command carries the same id: the ack correlation it exists for has no meaning in a
	// replay, and a fresh string per command would be an allocation for nobody.
	cmdID = engine.CommandID("itch")

	// The ITCH price field is four bytes, so this ceiling admits every price the format can
	// express while keeping one lot at the ceiling representable.
	marketMaxPrice = engine.Price(1) << 32

	// Funding for a full day. The venue trades on the order of 10^15 minor units of notional in a
	// day (about 200 billion dollars), so 9x10^17 of cash and 10^18 shares leave two orders of
	// magnitude of headroom without approaching int64.
	fundCash   = engine.Amount(900_000_000_000_000_000)
	fundShares = engine.Amount(1_000_000_000_000_000_000)
)

// Taint flags per symbol. A divergent book on a tainted symbol has a known cause; a divergent
// book on a clean symbol is a bug.
const (
	taintApprox  uint8 = 1 // touched by an X or C approximation
	taintAnomaly uint8 = 2 // crossing add, oracle mismatch, unknown ref, or a rejected command
)

// Counters is everything the translator counts. All exported so the report can publish them.
type Counters struct {
	CommandsIssued   uint64
	CommandsRejected uint64

	CrossingAdds           uint64 // adds that traded on entry, mostly the pre open crossed book
	PartialCancels         uint64 // X messages, approximated by cancel and re-place
	ExecutionsAtOtherPrice uint64 // C messages, approximated the same way
	Replaces               uint64 // U messages, modelled exactly as cancel plus place
	UnknownOrderRefs       uint64

	OracleExecutions     uint64 // E messages driven through the synthetic aggressor
	OracleMatched        uint64 // engine's maker was exactly the order ITCH named
	OracleMismatched     uint64
	OracleWrongMaker     uint64 // filled fully, single maker, but not the one ITCH named
	OracleMultipleMakers uint64 // the synthetic aggressor swept more than one resting order
	OracleUnderFilled    uint64 // the aggressor could not fill the executed quantity at all
}

// liveOrder is what the translator remembers about a displayed order it placed. remaining tracks
// the ITCH truth; the engine's own copy can drift after a mismatch, and ITCH stays authoritative.
type liveOrder struct {
	id        engine.OrderID
	locate    uint16
	side      engine.Side
	price     int64
	remaining int64
	gen       uint32 // bumped on every re-place so minted order ids never collide
}

type marketSlot struct {
	id      engine.MarketID
	symbol  string // the original ITCH symbol, trimmed
	created bool
}

// Translator owns the engine state and the ITCH to engine order mapping.
type Translator struct {
	st *engine.State

	markets []marketSlot // indexed by stock locate code
	taint   []uint8      // indexed by stock locate code
	symbols map[string]struct{}

	orders map[uint64]liveOrder // ITCH order reference to live engine order

	idBuf  []byte
	aggSeq uint64

	c Counters
}

// NewTranslator builds the engine, lifts the admission caps (an exchange day holds thousands of
// markets and millions of resting orders, far past any plan tier), and funds the two accounts.
func NewTranslator() (*Translator, error) {
	tr := &Translator{
		st:      engine.NewState(),
		markets: make([]marketSlot, 65536),
		taint:   make([]uint8, 65536),
		symbols: make(map[string]struct{}),
		orders:  make(map[uint64]liveOrder, 1<<20),
		idBuf:   make([]byte, 0, 32),
	}
	setup := []engine.CommandBody{
		// Limits{} is the OFF value, not a plan: this harness replays a whole ITCH session and
		// must never be refused by a cap. It used to say LimitsDedicated, which meant the same
		// thing until Pro grew a real ceiling (CLO-207).
		engine.SetLimits{Limits: engine.Limits{}},
		engine.CreateAccount{Account: buyAccount, Reference: "itch-buy-side"},
		engine.CreateAccount{Account: sellAccount, Reference: "itch-sell-side"},
		engine.Credit{Account: buyAccount, Currency: cashCurrency, Amount: fundCash},
		engine.Credit{Account: sellAccount, Currency: sharesCurrency, Amount: fundShares},
	}
	for _, body := range setup {
		if _, err := tr.apply(0, body); err != nil {
			return nil, err
		}
	}
	return tr, nil
}

// State exposes the engine for the end of stream comparison and for tests.
func (tr *Translator) State() *engine.State { return tr.st }

// Counters returns a copy of everything counted so far.
func (tr *Translator) Counters() Counters { return tr.c }

// RestingOrders is how many orders the engine holds on its books at this moment.
func (tr *Translator) RestingOrders() int { return tr.st.OpenOrderCount(itchTenant) }

func (tr *Translator) apply(ts uint64, body engine.CommandBody) ([]engine.Event, error) {
	tr.c.CommandsIssued++
	evs, err := tr.st.Apply(engine.Command{
		Tenant: itchTenant, ID: cmdID, IssuedAt: int64(ts), Body: body,
	})
	if err != nil {
		tr.c.CommandsRejected++
	}
	return evs, err
}

// Handle translates one parsed message. S, H, P, Q and B are counted by the harness's per type
// tally and deliberately not modelled: halts, hidden liquidity and crosses are v2 questions, and
// pretending to model them would contaminate the oracle.
func (tr *Translator) Handle(m *Msg) {
	switch m.Type {
	case 'R':
		tr.ensureMarket(m)
	case 'A', 'F':
		tr.handleAdd(m)
	case 'E':
		tr.handleExecute(m)
	case 'C':
		tr.c.ExecutionsAtOtherPrice++
		tr.reduceDisplayed(m, int64(m.Shares))
	case 'X':
		tr.c.PartialCancels++
		tr.reduceDisplayed(m, int64(m.Shares))
	case 'D':
		tr.handleDelete(m)
	case 'U':
		tr.handleReplace(m)
	}
}

// ensureMarket creates the pair market for a locate code the first time it is seen, whether that
// is the stock directory record or an add that beat it.
func (tr *Translator) ensureMarket(m *Msg) *marketSlot {
	slot := &tr.markets[m.Locate]
	if slot.created {
		return slot
	}
	slot.symbol = m.StockString()
	slot.id = engine.MarketID("mkt_itch_" + strconv.FormatUint(uint64(m.Locate), 10))
	_, err := tr.apply(m.Timestamp, engine.CreateMarket{
		Market:             slot.id,
		Symbol:             tr.engineSymbol(slot.symbol),
		MarketKd:           engine.MarketKindPair,
		Status:             engine.MarketStatusOpen,
		SettlementCurrency: cashCurrency,
		BaseCurrency:       sharesCurrency,
		TickSize:           1,
		LotSize:            1,
		QtyScale:           0,
		MinPrice:           0,
		MaxPrice:           marketMaxPrice,
	})
	if err != nil {
		// A refused market would orphan every message for this locate. It cannot happen with
		// the parameters above, but if it ever does the taint flag keeps the report honest.
		tr.taint[m.Locate] |= taintAnomaly
		return slot
	}
	slot.created = true
	return slot
}

// engineSymbol maps an ITCH symbol onto the contract's symbol grammar (uppercase, digits and
// hyphens, at least three characters). ITCH symbols can carry dots, plus signs and spaces and can
// be a single letter, so everything is prefixed and the odd characters become hyphens, with a
// numeric suffix on the rare sanitized collision.
func (tr *Translator) engineSymbol(sym string) string {
	var b strings.Builder
	b.WriteString("ITCH-")
	for _, r := range sym {
		if (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
		} else {
			b.WriteByte('-')
		}
	}
	s := b.String()
	if _, taken := tr.symbols[s]; taken {
		for i := 2; ; i++ {
			c := s + "-" + strconv.Itoa(i)
			if _, taken := tr.symbols[c]; !taken {
				s = c
				break
			}
		}
	}
	tr.symbols[s] = struct{}{}
	return s
}

func sideOf(b byte) engine.Side {
	if b == 'S' {
		return engine.SideSell
	}
	return engine.SideBuy
}

func accountFor(s engine.Side) engine.AccountID {
	if s == engine.SideSell {
		return sellAccount
	}
	return buyAccount
}

// mintOrderID builds the engine id for an ITCH order reference. The generation suffix exists
// because a re-place needs a fresh id: the engine keeps terminal orders and refuses a duplicate.
func (tr *Translator) mintOrderID(ref uint64, gen uint32) engine.OrderID {
	b := tr.idBuf[:0]
	b = append(b, 'i')
	b = strconv.AppendUint(b, ref, 10)
	if gen > 0 {
		b = append(b, 'g')
		b = strconv.AppendUint(b, uint64(gen), 10)
	}
	tr.idBuf = b
	return engine.OrderID(b)
}

// takerFilled sums what the just placed order itself traded on entry.
func takerFilled(evs []engine.Event, id engine.OrderID) int64 {
	var total int64
	for _, e := range evs {
		if f, ok := e.Body.(engine.Fill); ok && f.Liquidity == engine.LiquidityTaker && f.Order == id {
			total += int64(f.Qty)
		}
	}
	return total
}

func (tr *Translator) handleAdd(m *Msg) {
	slot := tr.ensureMarket(m)
	if !slot.created {
		return
	}
	side := sideOf(m.Side)
	id := tr.mintOrderID(m.OrderRef, 0)
	evs, err := tr.apply(m.Timestamp, engine.PlaceOrder{
		Order: id, Account: accountFor(side), Market: slot.id,
		Side: side, OrderTp: engine.OrderTypeLimit, TIF: engine.TIFGTC,
		Price: engine.Price(m.Price), Qty: engine.Qty(m.Shares),
	})
	if err != nil {
		tr.taint[m.Locate] |= taintAnomaly
		return
	}
	remaining := int64(m.Shares)
	if filled := takerFilled(evs, id); filled > 0 {
		// The exchange left this order resting (it is in the displayed feed) but our book crossed,
		// which is the pre open crossed book showing through. The engine traded it, so from
		// here this symbol's book is known to differ from the reference.
		tr.c.CrossingAdds++
		tr.taint[m.Locate] |= taintAnomaly
		remaining -= filled
	}
	if remaining > 0 {
		tr.orders[m.OrderRef] = liveOrder{
			id: id, locate: m.Locate, side: side,
			price: int64(m.Price), remaining: remaining,
		}
	}
}

// handleExecute is the oracle. The aggressing order is invisible in ITCH, so an opposite side IOC
// limit at the resting order's own price, for exactly the executed shares, is synthesized. If the
// engine's book matches the exchange's, the maker fill names exactly the order ITCH named; anything
// else is counted as a mismatch, classified by how it went wrong.
func (tr *Translator) handleExecute(m *Msg) {
	lo, ok := tr.orders[m.OrderRef]
	if !ok {
		tr.c.UnknownOrderRefs++
		tr.taint[m.Locate] |= taintAnomaly
		return
	}
	exec := int64(m.Shares)
	tr.c.OracleExecutions++

	aggSide := lo.side.Opposite()
	tr.aggSeq++
	aggID := engine.OrderID("a" + strconv.FormatUint(tr.aggSeq, 10))
	evs, err := tr.apply(m.Timestamp, engine.PlaceOrder{
		Order: aggID, Account: accountFor(aggSide), Market: tr.markets[lo.locate].id,
		Side: aggSide, OrderTp: engine.OrderTypeLimit, TIF: engine.TIFIOC,
		Price: engine.Price(lo.price), Qty: engine.Qty(exec),
	})
	if err != nil {
		tr.c.OracleMismatched++
		tr.c.OracleUnderFilled++
		tr.taint[lo.locate] |= taintAnomaly
	} else {
		var makerFills int
		var filled, onTarget int64
		for _, e := range evs {
			f, ok := e.Body.(engine.Fill)
			if !ok || f.Liquidity != engine.LiquidityMaker {
				continue
			}
			makerFills++
			filled += int64(f.Qty)
			if f.Order == lo.id {
				onTarget += int64(f.Qty)
			}
		}
		switch {
		case makerFills == 1 && onTarget == exec:
			tr.c.OracleMatched++
		default:
			tr.c.OracleMismatched++
			tr.taint[lo.locate] |= taintAnomaly
			switch {
			case filled < exec:
				tr.c.OracleUnderFilled++
			case makerFills > 1:
				tr.c.OracleMultipleMakers++
			default:
				tr.c.OracleWrongMaker++
			}
		}
	}

	// ITCH is authoritative for the remaining shares, whatever the engine just did: after a
	// mismatch the engine's copy has drifted, and tracking our own view keeps later messages
	// for this order meaningful.
	lo.remaining -= exec
	if lo.remaining <= 0 {
		delete(tr.orders, m.OrderRef)
	} else {
		tr.orders[m.OrderRef] = lo
	}
}

// reduceDisplayed takes shares off a resting order by cancelling it and re-placing the remainder
// at the same price. Both X and C funnel here; the caller counts which. The re-placed order joins
// the back of its price level, so time priority is lost, which is exactly why every call taints
// the symbol and is counted: the loss is a known approximation with a number attached.
func (tr *Translator) reduceDisplayed(m *Msg, by int64) {
	lo, ok := tr.orders[m.OrderRef]
	if !ok {
		tr.c.UnknownOrderRefs++
		tr.taint[m.Locate] |= taintAnomaly
		return
	}
	tr.taint[lo.locate] |= taintApprox
	if _, err := tr.apply(m.Timestamp, engine.CancelOrder{Order: lo.id, Account: accountFor(lo.side)}); err != nil {
		// The engine's copy already finished (an earlier mismatch traded it away). Still
		// re-place the ITCH remainder below: converging back toward the displayed book is
		// better than compounding the drift.
		tr.taint[lo.locate] |= taintAnomaly
	}
	remaining := lo.remaining - by
	if remaining <= 0 {
		delete(tr.orders, m.OrderRef)
		return
	}
	lo.gen++
	lo.id = tr.mintOrderID(m.OrderRef, lo.gen)
	evs, err := tr.apply(m.Timestamp, engine.PlaceOrder{
		Order: lo.id, Account: accountFor(lo.side), Market: tr.markets[lo.locate].id,
		Side: lo.side, OrderTp: engine.OrderTypeLimit, TIF: engine.TIFGTC,
		Price: engine.Price(lo.price), Qty: engine.Qty(remaining),
	})
	if err != nil {
		tr.taint[lo.locate] |= taintAnomaly
		delete(tr.orders, m.OrderRef)
		return
	}
	if filled := takerFilled(evs, lo.id); filled > 0 {
		tr.c.CrossingAdds++
		tr.taint[lo.locate] |= taintAnomaly
		remaining -= filled
		if remaining <= 0 {
			delete(tr.orders, m.OrderRef)
			return
		}
	}
	lo.remaining = remaining
	tr.orders[m.OrderRef] = lo
}

func (tr *Translator) handleDelete(m *Msg) {
	lo, ok := tr.orders[m.OrderRef]
	if !ok {
		tr.c.UnknownOrderRefs++
		tr.taint[m.Locate] |= taintAnomaly
		return
	}
	if _, err := tr.apply(m.Timestamp, engine.CancelOrder{Order: lo.id, Account: accountFor(lo.side)}); err != nil {
		tr.taint[lo.locate] |= taintAnomaly
	}
	delete(tr.orders, m.OrderRef)
}

// handleReplace is exact, not an approximation: an ITCH replace also loses time priority on the
// real venue, so cancel plus place is precisely its semantics. The new order inherits side and
// symbol from the old and takes the new reference, shares and price from the message.
func (tr *Translator) handleReplace(m *Msg) {
	lo, ok := tr.orders[m.OrderRef]
	if !ok {
		tr.c.UnknownOrderRefs++
		tr.taint[m.Locate] |= taintAnomaly
		return
	}
	tr.c.Replaces++
	if _, err := tr.apply(m.Timestamp, engine.CancelOrder{Order: lo.id, Account: accountFor(lo.side)}); err != nil {
		tr.taint[lo.locate] |= taintAnomaly
	}
	delete(tr.orders, m.OrderRef)

	id := tr.mintOrderID(m.NewOrderRef, 0)
	evs, err := tr.apply(m.Timestamp, engine.PlaceOrder{
		Order: id, Account: accountFor(lo.side), Market: tr.markets[lo.locate].id,
		Side: lo.side, OrderTp: engine.OrderTypeLimit, TIF: engine.TIFGTC,
		Price: engine.Price(m.Price), Qty: engine.Qty(m.Shares),
	})
	if err != nil {
		tr.taint[lo.locate] |= taintAnomaly
		return
	}
	remaining := int64(m.Shares)
	if filled := takerFilled(evs, id); filled > 0 {
		tr.c.CrossingAdds++
		tr.taint[lo.locate] |= taintAnomaly
		remaining -= filled
	}
	if remaining > 0 {
		tr.orders[m.NewOrderRef] = liveOrder{
			id: id, locate: lo.locate, side: lo.side,
			price: int64(m.Price), remaining: remaining,
		}
	}
}
