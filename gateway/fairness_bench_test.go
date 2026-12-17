package gateway

import (
	"fmt"
	"sync/atomic"
	"testing"

	"github.com/clobberhq/clobber/engine"
)

// The scheduler sits on the ack path, so its cost is part of every answer the cell gives. These
// benchmarks measure the three prices that matter: what an accepted command pays, what a rejected
// one costs the cell, and how the Submit lock behaves when many handlers arrive at once. The
// question they answer for capacity planning: can the machine afford to say 429 at a rate far above
// the rate at which it can afford to say yes.

// The accept path, one tenant, no contention: Submit plus Next per command. This is the fairness
// machinery's tax on the quiet case, to be read against a ~1 ms fsync.
func BenchmarkSchedulerAcceptPath(b *testing.B) {
	s := NewScheduler(0)
	defer s.Close()
	r := req("a", "cmd")
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if err := s.Submit(r); err != nil {
			b.Fatalf("submit: %v", err)
		}
		if _, ok := s.Next(); !ok {
			b.Fatal("closed early")
		}
	}
}

// The reject path: the tenant's queue is full, so Submit refuses without touching the journal or
// the engine. This is what a flood costs once the queue is full, and it is the number that says how
// hard a spike the cell survives while still answering everyone else.
func BenchmarkSchedulerSubmitReject(b *testing.B) {
	s := NewScheduler(0)
	defer s.Close()
	for i := 0; i < defaultDepth; i++ {
		if err := s.Submit(req("flooder", fmt.Sprint(i))); err != nil {
			b.Fatalf("filling the queue: %v", err)
		}
	}
	r := req("flooder", "over")
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if err := s.Submit(r); err == nil {
			b.Fatal("a full queue accepted a command")
		}
	}
}

// Submit under contention: parallel handlers for distinct tenants, the shape of a real burst. One
// goroutine drains so the queues never fill; what is measured is the Submit lock under fan-in.
func BenchmarkSchedulerSubmitParallel(b *testing.B) {
	s := NewScheduler(0)
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			if _, ok := s.Next(); !ok {
				return
			}
		}
	}()
	var tenants atomic.Int64
	b.ReportAllocs()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		tenant := engine.TenantID(fmt.Sprintf("t%d", tenants.Add(1)))
		r := req(tenant, "cmd")
		for pb.Next() {
			for {
				if err := s.Submit(r); err == nil {
					break
				}
			}
		}
	})
	b.StopTimer()
	s.Close()
	<-done
}
