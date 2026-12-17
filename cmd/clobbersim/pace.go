package main

// The pace of one environment's simulated activity (CLO-284). The dashboard's Simulated
// activity panel stores it per environment (environments.sim_rate) and the targets listing hands
// it over as `rate`: taker arrivals per second per market, from a few a second to one a day.
// The fleet keeps one pace per environment and sets it on every poll, so a change reaches bots
// that are already running, with no restart and no new accounts.

import (
	"math"
	"math/rand"
	"sync/atomic"
	"time"
)

const (
	minPace = 1.0 / 86400 // once a day
	maxPace = 3.0         // the dashboard's ceiling; the request budget binds before it anyway
	// maxRequote is the slowest a maker quotes, however quiet the market: a book that is only
	// refreshed once a day still reads as a stale screen.
	maxRequote = 15 * time.Minute
	// arrivalChunk bounds one wait of the taker, so a pace that speeds up is heard within it
	// instead of after an arrival that was drawn hours away.
	arrivalChunk = 10 * time.Second
)

type pace struct{ bits atomic.Uint64 }

func newPace(rate float64) *pace {
	p := &pace{}
	p.set(rate)
	return p
}

// set clamps into the range the dashboard offers and reports whether the value moved.
func (p *pace) set(rate float64) bool {
	if math.IsNaN(rate) || rate <= 0 {
		return false
	}
	rate = math.Max(minPace, math.Min(maxPace, rate))
	return p.bits.Swap(math.Float64bits(rate)) != math.Float64bits(rate)
}

func (p *pace) rate() float64 { return math.Float64frombits(p.bits.Load()) }

// requoteFor keeps the configured cadence while a market trades at the default pace or faster,
// and stretches it in proportion below that: a market with one trade an hour does not need its
// quotes redrawn every two seconds, and the requotes are most of what a bot pair costs the cell.
func requoteFor(base time.Duration, defaultRate, rate float64) time.Duration {
	if rate >= defaultRate || rate <= 0 {
		return base
	}
	d := time.Duration(float64(base) * defaultRate / rate)
	if d > maxRequote {
		return maxRequote
	}
	return d
}

// nextWait is one step of a Poisson process at `rate`, drawn so it can be interrupted: it
// returns how long to wait and whether an arrival is due at the end of it. Arrivals are
// memoryless, so drawing again after an empty chunk is the same process, and it is what lets a
// new pace take effect within one chunk.
func nextWait(rnd *rand.Rand, rate float64) (time.Duration, bool) {
	wait := time.Duration(rnd.ExpFloat64() / rate * float64(time.Second))
	if wait > arrivalChunk {
		return arrivalChunk, false
	}
	return wait, true
}
