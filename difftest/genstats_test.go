package difftest

import (
	"encoding/json"
	"os"
	"sync"

	"github.com/clobberhq/clobber/engine"
)

// Instrumentation for the differential generator itself.
//
// A differential test's power is bounded by the probability that its generator reaches the state
// where the mutation shows. For an intra-level priority bug that state is "two orders from
// different accounts resting at the same price", so the quantity that governs power is the resting
// population n, and n is a property of the generator, not of the engine. This records it.
//
// Off unless CLOBBER_GENSTATS names a file to write, so it costs one nil comparison per command in
// an ordinary run. The recorder is process global because rapid runs the body many times and the
// interesting numbers are pooled over the whole run.

var (
	genStatsOnce sync.Once
	genStatsPath string
	gs           *genStats
)

// stats returns the recorder, or nil when instrumentation is off.
func stats() *genStats {
	genStatsOnce.Do(func() {
		genStatsPath = os.Getenv("CLOBBER_GENSTATS")
		if genStatsPath != "" {
			gs = &genStats{Markets: map[string]*marketStats{}}
		}
	})
	return gs
}

type genStats struct {
	mu sync.Mutex

	// Action mix, counted over the rapid.Repeat phase only: the tail of the body cancels
	// everything and resolves, which is not generated flow.
	Actions       int `json:"actions"`
	Places        int `json:"places"`
	PlaceRejected int `json:"place_rejected"`
	MarketOrders  int `json:"market_orders"`
	GTC           int `json:"gtc"`
	IOC           int `json:"ioc"`
	FOK           int `json:"fok"`
	// PlacesResting is places that left something on the book, the numerator of the fraction of
	// the stream that feeds the resting population.
	PlacesResting int `json:"places_resting"`
	// GTCLimits is limit orders with GTC, the only ones that can rest at all, and
	// GTCLimitsResting is how many of them actually did.
	GTCLimits        int `json:"gtc_limits"`
	GTCLimitsResting int `json:"gtc_limits_resting"`
	// PlacedIntoHalted counts placements aimed at a market that was halted at the time.
	PlacedIntoHalted int `json:"placed_into_halted"`

	CancelActions  int `json:"cancel_actions"`
	CancelSkipped  int `json:"cancel_skipped"`
	CancelSent     int `json:"cancel_sent"`
	CancelAccepted int `json:"cancel_accepted"`
	// CancelOnResting is cancels sent against an order that was actually on the book.
	CancelOnResting int `json:"cancel_on_resting"`

	Markets map[string]*marketStats `json:"markets"`
}

type marketStats struct {
	// Samples is one per command, taken after the command settled.
	Samples int `json:"samples"`
	BidSum  int `json:"bid_orders_total"`
	AskSum  int `json:"ask_orders_total"`
	// MeanPerSide is the headline: mean resting orders per side.
	MeanPerSide float64 `json:"mean_resting_per_side"`
	// Pairs is priority bearing pairs, two orders from different accounts at one price on one
	// side, summed over samples. This is mu in the collision bound, measured rather than
	// predicted.
	Pairs        int     `json:"priority_pairs_total"`
	MeanPairs    float64 `json:"mean_priority_pairs"`
	SamplesWith2 int     `json:"samples_with_a_contested_level"`
	// TouchContested is the same count restricted to the best price on a side, which is the
	// only level a taker is sure to reach. A contested level three ticks deep is a collision
	// the comparison will probably never be shown.
	TouchContested int `json:"samples_with_a_contested_touch"`

	// Prices drawn for this market, from which the effective width 1 / sum p_i^2 is computed.
	Prices   map[int64]int `json:"-"`
	Draws    int           `json:"price_draws"`
	Distinct int           `json:"distinct_prices"`
	WEff     float64       `json:"w_eff"`
	Modal    float64       `json:"modal_share"`
}

func (g *genStats) market(id engine.MarketID) *marketStats {
	m, ok := g.Markets[string(id)]
	if !ok {
		m = &marketStats{Prices: map[int64]int{}}
		g.Markets[string(id)] = m
	}
	return m
}

func (g *genStats) action() {
	if g == nil {
		return
	}
	g.mu.Lock()
	g.Actions++
	g.mu.Unlock()
}

// place records the shape of a placement and whether the market was open to it.
func (g *genStats) place(o engine.PlaceOrder, halted bool) {
	if g == nil {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	g.Places++
	switch o.TIF {
	case engine.TIFGTC:
		g.GTC++
	case engine.TIFIOC:
		g.IOC++
	case engine.TIFFOK:
		g.FOK++
	}
	if o.OrderTp == engine.OrderTypeMarket {
		g.MarketOrders++
	} else {
		m := g.market(o.Market)
		m.Prices[int64(o.Price)]++
		m.Draws++
	}
	if o.OrderTp == engine.OrderTypeLimit && o.TIF == engine.TIFGTC {
		g.GTCLimits++
	}
	if halted {
		g.PlacedIntoHalted++
	}
}

// placed records what became of a placement once both engines had seen it.
func (g *genStats) placed(o engine.PlaceOrder, accepted, resting bool) {
	if g == nil {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if !accepted {
		g.PlaceRejected++
	}
	if resting {
		g.PlacesResting++
		if o.OrderTp == engine.OrderTypeLimit && o.TIF == engine.TIFGTC {
			g.GTCLimitsResting++
		}
	}
}

func (g *genStats) cancel(sent, wasResting, accepted bool) {
	if g == nil {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	g.CancelActions++
	if !sent {
		g.CancelSkipped++
		return
	}
	g.CancelSent++
	if wasResting {
		g.CancelOnResting++
	}
	if accepted {
		g.CancelAccepted++
	}
}

// book samples the resting population after a command.
func (g *genStats) book(id engine.MarketID, b *engine.Book) {
	if g == nil {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	m := g.market(id)
	m.Samples++

	type key struct {
		side  engine.Side
		price engine.Price
	}
	byLevel := map[key][]engine.AccountID{}
	for _, o := range b.Orders() {
		if o.Side == engine.SideBuy {
			m.BidSum++
		} else {
			m.AskSum++
		}
		k := key{o.Side, o.Price}
		byLevel[k] = append(byLevel[k], o.Account)
	}
	contested := func(accounts []engine.AccountID) int {
		n := 0
		for i := range accounts {
			for j := i + 1; j < len(accounts); j++ {
				if accounts[i] != accounts[j] {
					n++
				}
			}
		}
		return n
	}
	pairs, touch := 0, 0
	best := map[engine.Side]engine.Price{}
	for k := range byLevel {
		if p, ok := best[k.side]; !ok ||
			(k.side == engine.SideBuy && k.price > p) ||
			(k.side == engine.SideSell && k.price < p) {
			best[k.side] = k.price
		}
	}
	for k, accounts := range byLevel {
		n := contested(accounts)
		pairs += n
		if n > 0 && best[k.side] == k.price {
			touch += n
		}
	}
	m.Pairs += pairs
	if pairs > 0 {
		m.SamplesWith2++
	}
	if touch > 0 {
		m.TouchContested++
	}
}

// flush writes the accumulated numbers, derived quantities included, over the output file. Called
// at the end of every rapid check so a run that is killed still leaves usable data.
func (g *genStats) flush() {
	if g == nil {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	for _, m := range g.Markets {
		if m.Samples > 0 {
			m.MeanPerSide = float64(m.BidSum+m.AskSum) / float64(2*m.Samples)
			m.MeanPairs = float64(m.Pairs) / float64(m.Samples)
		}
		m.Distinct = len(m.Prices)
		if m.Draws > 0 {
			sum, modal := 0.0, 0
			for _, c := range m.Prices {
				p := float64(c) / float64(m.Draws)
				sum += p * p
				if c > modal {
					modal = c
				}
			}
			if sum > 0 {
				m.WEff = 1 / sum
			}
			m.Modal = float64(modal) / float64(m.Draws)
		}
	}
	out, err := json.MarshalIndent(g, "", "  ")
	if err != nil {
		return
	}
	_ = os.WriteFile(genStatsPath, out, 0o644)
}
