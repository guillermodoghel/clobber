package main

import (
	"math/rand"
	"testing"
	"time"
)

func TestPaceClampsToTheDashboardRange(t *testing.T) {
	p := newPace(0.5)
	if !p.set(100) || p.rate() != maxPace {
		t.Fatalf("a pace above the ceiling should clamp to %v, got %v", maxPace, p.rate())
	}
	if !p.set(1e-9) || p.rate() != minPace {
		t.Fatalf("a pace below once a day should clamp to %v, got %v", minPace, p.rate())
	}
	if p.set(0) || p.set(-1) || p.rate() != minPace {
		t.Fatalf("a non positive pace should be ignored, got %v", p.rate())
	}
	if p.set(minPace) {
		t.Fatal("setting the same pace should report no change")
	}
}

func TestRequoteStretchesOnlyBelowTheDefault(t *testing.T) {
	base := 2 * time.Second
	if got := requoteFor(base, 0.5, 3); got != base {
		t.Fatalf("a fast market keeps the base cadence, got %v", got)
	}
	if got := requoteFor(base, 0.5, 0.05); got != 20*time.Second {
		t.Fatalf("ten times slower should requote ten times less often, got %v", got)
	}
	if got := requoteFor(base, 0.5, minPace); got != maxRequote {
		t.Fatalf("a daily market should requote at the ceiling, got %v", got)
	}
}

func TestNextWaitIsThePoissonRate(t *testing.T) {
	rnd := rand.New(rand.NewSource(1))
	for _, rate := range []float64{3, 0.5, 1.0 / 60, 1.0 / 3600} {
		var elapsed time.Duration
		arrivals := 0
		for arrivals < 4000 {
			w, due := nextWait(rnd, rate)
			if w > arrivalChunk {
				t.Fatalf("a wait longer than the chunk: %v", w)
			}
			elapsed += w
			if due {
				arrivals++
			}
		}
		got := float64(arrivals) / elapsed.Seconds()
		if got < rate*0.9 || got > rate*1.1 {
			t.Fatalf("rate %v: measured %v arrivals a second", rate, got)
		}
	}
}
