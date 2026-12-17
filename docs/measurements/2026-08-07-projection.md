# Projection: second-state memory and the 1M reconciliation drill

Date: 2026-08-07. Machine: the development MacBook Pro (Apple Silicon), Go 1.22+, local
Postgres. Numbers here size the projector for the t4g.micro and record the P3 verification
gate result. DECISIONS.md ("The projector is a second engine", 2026-08-07) points here.

## Second engine.State memory

The projector replays the journal through its own `engine.State`. That state is the price of
the design, so it was measured before deploying anywhere small.

Harness: `difftest/statemem_test.go` (`CLOBBER_MEASURE=1 go test -run
TestMeasureSecondStateMemory ./difftest/`). Builds a state with 100,000 resting orders spread
over four markets and ten accounts (limits raised via `SetLimits`), then diffs
`runtime.MemStats.HeapAlloc` across a forced GC.

```
engine.State with 100000 resting orders: 22.6 MiB (237 bytes/order)
```

Reading: 237 bytes per resting order, so even a book ten times the sandbox's expected depth
costs about 23 MiB. Two engines (the cell's and the projector's) fit in a t4g.micro's 1 GiB
with room for Postgres client buffers and the Go runtime. No object pooling or interning is
warranted at this size.

## 1M-command reconciliation drill (P3 gate)

Harness: `difftest/projection_reconcile_test.go` (`CLOBBER_RECONCILE_N=500000 go test -run
TestProjectionReconciliation -timeout 40m ./difftest/`). Two tenants, 500,000 commands each
(1M total), the middle section submitted through 32 concurrent goroutines to stress group
commit and scramble interleavings.

```
--- PASS: TestProjectionReconciliation (248.54s)
```

What passed, in order:

1. Every order still held by the engine (resting plus the 10K retained window) matches its
   projected row field for field.
2. Internal consistency per tenant: fills count is exactly twice trades count, filled
   quantity exactly twice traded quantity.
3. Reprojection from scratch: a second projector on the same journal into a fresh database
   produces byte-identical tables (md5 over `string_agg` of every row in markets, trades,
   fills, orders).

Throughput note: 1M commands journaled, applied, projected and reconciled in 249 seconds end
to end, about 4,000 commands/s for the whole pipeline including the test's own HTTP setup and
three full-table hash passes. The projector alone is not the bottleneck at sandbox rates
(~400K commands/day is under 5/s).
