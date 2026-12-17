package gateway

import (
	"context"
	"sync"
	"time"

	"github.com/clobberhq/clobber/engine"
	"github.com/clobberhq/clobber/errors"
)

// The M5.3 circuit breaker and the engine time accounting, both living where the signals are:
// the cell's own loop.
//
// Time accounting samples rather than measures: a time.Now pair costs 63ns against a ~750ns
// command (measured, DECISIONS), so every command would be 8.5% overhead while one in 32 is
// 0.26%. The sampled total is scaled back up, which makes it a placement signal and never an
// invoice: the three-numbers decision is explicit that only command counts are auditable.
//
// The breaker watches the one pathological signal the admission path emits today: a market
// hitting the open order caps over and over. A tenant wedged against its cap at high rate is
// runaway automation, and the auto halt is the event measured in seconds where an operator
// does not arrive in time (ROADMAP, phase 4). The halt itself is an ordinary journaled
// UpdateMarket with a halt_reason, so replay reproduces it and the dashboard shows it; resume
// is the operator's PATCH, exactly like any manual halt.

const (
	// engineTimeSampleEvery is the sampling stride for the per tenant nanosecond accounting.
	engineTimeSampleEvery = 32

	// breakerWindow and breakerThreshold: this many cap refusals on one market inside the
	// window trips the halt. Generous on purpose: the breaker exists for runaway loops, not
	// for a busy afternoon.
	breakerWindow    = 10 * time.Second
	breakerThreshold = 100
)

// breakerKey names one market inside one tenant.
type breakerKey struct {
	tenant engine.TenantID
	market engine.MarketID
}

// breaker counts cap refusals per market in a rolling window and trips the halt.
type breaker struct {
	mu     sync.Mutex
	counts map[breakerKey]*breakerBucket
	// tripped remembers what was already halted, so the breaker fires once per episode
	// rather than journaling a halt per refusal.
	tripped map[breakerKey]time.Time
}

type breakerBucket struct {
	windowStart time.Time
	n           int
}

func newBreaker() *breaker {
	return &breaker{
		counts:  make(map[breakerKey]*breakerBucket),
		tripped: make(map[breakerKey]time.Time),
	}
}

// observe records one cap refusal and reports whether the market just crossed the threshold.
func (b *breaker) observe(k breakerKey, now time.Time) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	if at, ok := b.tripped[k]; ok {
		if now.Sub(at) < breakerWindow {
			return false // already halted this episode
		}
		delete(b.tripped, k)
	}
	bucket, ok := b.counts[k]
	if !ok || now.Sub(bucket.windowStart) > breakerWindow {
		bucket = &breakerBucket{windowStart: now}
		b.counts[k] = bucket
	}
	bucket.n++
	if bucket.n >= breakerThreshold {
		delete(b.counts, k)
		b.tripped[k] = now
		return true
	}
	return false
}

// noteRefusal is called on the ack path for every refused command. It watches for the
// breaker's signal and, when a market trips, halts it through the ordinary command path from
// its own goroutine (the appender goroutine cannot submit through the queue it is draining).
func (c *Gateway) noteRefusal(cmd engine.Command, err error) {
	if errors.CodeOf(err) != errors.CodeLimitExceeded {
		return
	}
	place, ok := cmd.Body.(engine.PlaceOrder)
	if !ok {
		return
	}
	k := breakerKey{cmd.Tenant, place.Market}
	if !c.breaker.observe(k, time.Now()) {
		return
	}
	go func() {
		halted := engine.MarketStatusHalted
		_, err := c.Submit(context.Background(), engine.Command{
			Tenant: k.tenant,
			Body: engine.UpdateMarket{
				Market:     k.market,
				Status:     &halted,
				HaltReason: "circuit_breaker: the open order cap was hit repeatedly; resume when the flood stops",
			},
		})
		if err != nil && c.breakerLog != nil {
			c.breakerLog(err)
		}
	}()
}
