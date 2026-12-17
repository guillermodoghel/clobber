# Fanout publish cost, 2026-08-07

Machine: Apple M1 (dev laptop). The number that gates the merge is the no-subscriber overhead on
the engine goroutine; absolute delivery costs will be re-measured on the sandbox t4g.micro when
the feed goes live there, but the shape (zero-sub fast path, per-sub filtered copies) is
machine-independent.

Method: `go test -run '^$' -bench BenchmarkFanoutPublish -benchmem -count 3 ./gateway/`. The
batch is a realistic crossed order: trade, two fills, four balance changes (two accounts),
accepted, book delta, 8 events. Every subscribed sub carries an account filter, so every delivery
builds a filtered copy: this is the WORST case for the delivery path. Subs are drained inline so
none drops; a drop fails the bench (it would silently measure the skip path).

| Case | ns/op | B/op | allocs/op |
| --- | --- | --- | --- |
| publish, 0 subs | 2.21 to 2.38 | 0 | 0 |
| publish, 1 sub | 416 to 478 | 416 | 1 |
| publish, 8 subs | 2978 to 3235 | 3328 | 8 |
| publish, 64 subs | 26317 to 31547 | 26624 | 64 |

Readings:

- **Gate green.** The no-subscriber path costs 2.2 to 2.4 ns against a 10 ns budget on a ~750 ns
  command: a counter check and a return. Zero allocations.
- Per-sub delivery in the worst case (mixed private batch, filtered copy per sub) is ~420 ns and
  one 416 B allocation. A public-only sub receiving a public-only batch gets the shared slice:
  zero copies. The alloc only exists when a batch mixes visibilities, which is exactly the
  crossed-order case benchmarked.
- 64 subscribers on ONE market cost ~30 us on the engine goroutine per command touching that
  market. At sandbox order rates (tens per second) this is noise; at 10K commands/s with 64 subs
  per hot market it would be 30% of a core, which is the point where the per-market relay escape
  hatch written down in gateway/fanout.go gets built. Not before.
- `BenchmarkApplyOrder` (engine-level) is unchanged by construction: the engine has zero new
  lines. The seam lives entirely in gateway.Cell.loop.
