# Clobber performance report

2026-08-03. Every number in this document is measured, none is estimated, and each section names
the machine and the source file. Written as the data companion for explaining how the system
works: each section opens with the one-sentence takeaway the numbers support.

Machines: "laptop" is an Apple M1, 8 cores, 16 GiB, APFS, go1.24.1, release build. The AWS boxes
are 2 vCPU Graviton (m7g.large, im4gn.large), Amazon Linux 2023, kernel 6.12, ext4, same Go.
Sources: `docs/measurements/` (raw outputs in `raw/`), DECISIONS.md for the campaign narratives.

## 1. The shape of the system

**Takeaway: matching costs microseconds, durability costs milliseconds, so the disk, not the
engine, is what sizes a cell.**

| Stage | Cost per order | Where measured |
| --- | --- | --- |
| Matching (engine, in memory) | ~1.2 microseconds | laptop |
| Encoding a command for the journal | 92 nanoseconds, 0 allocations | laptop |
| Durable ack (journaled + fsynced before answering) | 0.9 to 5 ms depending on disk and load | AWS, per-disk table below |

The engine processes 694,000 to 1,300,000 commands a second depending on flow; the fastest disk
we deploy sustains about 7,000. That two-orders-of-magnitude gap is why every capacity question
in this document reduces to a storage question.

## 2. The engine

**Takeaway: 850,000 matching commands a second on a laptop, flat from 10 resting orders to
100,000, and the ack a customer sees already includes their fills. Measured 2026-08-02 on the
pre-M3 engine, so this is the shape the system had then, not what a command costs today.**

Every number in this section is that one 2026-08-02 run
(docs/measurements/2026-08-engine-cost.md, "The harness rebuilt, and everything re-measured"),
published here on 2026-08-03, the day `engine.BehaviourVersion` was introduced at 1. The M3
surface then put work on the matching path across BehaviourVersions 2 to 10, all 2026-08-16: a
cross went from 1,772 to 3,221 ns, roughly double, and the post-M3 mixed-flow soak holds 371,000
commands a second on a workload none of the rows below describes. The measured post-M3 cost is
the "2026-08-16: the M3 surface's hot path cost, measured" section at the end of this file, and
it is still the most recent one: BehaviourVersion 11 (2026-08-28) changed only eviction
bookkeeping, not the matching path, and nothing has re-run this table since.

| Flow (200,000 commands each) | Throughput | p50 | p99 | p999 |
| --- | --- | --- | --- | --- |
| Insertion only (book never crosses) | 1,311,961/s +/- 2.9% | 625ns | 2.7us | 26.4us |
| Matching, shallow book (73,259 trades) | 849,531/s +/- 1.8% | 625ns | 9.8us | 21.6us |
| Matching, deep book (17,083 resting, 91,184 trades) | 694,376/s +/- 1.6% | 750ns | 12.1us | 32.2us |

Placement cost against book depth, with the book held at N (each probe cancelled, untimed):

| Resting orders | Passive placement p50 | Aggressive (fills a resting order) p50 |
| --- | --- | --- |
| 10 | 584ns | 1.54us |
| 1,000 | 542ns | 1.67us |
| 100,000 | 666ns | 1.75us |

Why it is flat: most of a command is validation, holds, ledger writes and event building, not
book work. The book structure itself is linear in price levels (110ns at 10 levels to 16.2us at
100,000), which matters only for pair markets with unbounded books; a binary market cannot exceed
99 levels on a one-cent tick.

Per command on the matching flow: ~1.16 microseconds, 12 allocations. The remaining allocation
work is deliberately deferred: the engine is already two orders of magnitude past the disk.

## 3. Memory

**Takeaway: a resting order costs 410 bytes resident, a customer's whole footprint is bounded,
and steady-state growth per command is zero.**

| Object | Cost |
| --- | --- |
| Resting order | 245 B live heap (fitted over 13 counts), ~410 B resident at 1M orders |
| Price level | 52 B |
| Funded account | 294 B |
| Market | ~500 B |
| Finished-order window (per tenant) | 10,000 orders, ~2.4 MiB |

A profiled tenant (10,000 accounts, 20 markets, 5,000 resting, full window) occupies
6.5 MiB, on its first day and on its five hundredth: finished orders live in a bounded window
whose eviction is deterministic state, carried in snapshots. 2 GiB of RAM holds about 5.1
million resting orders in resident terms.

## 4. The journal and the disks (the ceiling)

**Takeaway: throughput is batch size divided by fsync latency; the disk decides both, and we
measured every disk we deploy.**

Group commit with no timer: a writer appends, queues on the sync lock, and whoever flushes
covers everyone who arrived during the in-flight fsync. Zero added delay when idle, one-fsync
effective window under load.

End to end through the journal, every command fsynced before ack (2 vCPU boxes, 2026-08-03):

| | laptop APFS | gp3 | io2 10K IOPS | io2 3K IOPS | NVMe (im4gn) |
| --- | --- | --- | --- | --- | --- |
| fsync, serial | 3.97ms | 2.33ms | 0.88ms | 0.83ms | 0.29ms |
| 1 writer: throughput | 290/s | 378/s | 1,149/s | 1,051/s | 4,427/s |
| 1 writer: p99 | 6.07ms | 2.92ms | 1.18ms | 1.06ms | 0.29ms |
| 1 writer: p999 | | 3.84ms | 1.45ms | 1.26ms | **16.97ms** |
| 8 writers: throughput / p99 | 1,192/s | 1,542/s / 10.7ms | 3,880/s / 4.5ms | 3,529/s / 5.0ms | 6,061/s |
| 64 writers: throughput / p99 | 4,715/s / 32ms | 2,434/s / 69ms | 6,942/s / 24ms | 6,558/s / 24ms | 22,351/s / 19ms |
| batching saturation | ~25x | ~7x | ~8x | ~8x | 8.6x and climbing |

What the table decides:

- **gp3** survives its instance but its p99 at load is tens of milliseconds: Sandbox and Basic run
  on it and sell uptime and correctness, never latency.
- **io2** survives its instance with the cleanest tail measured (p999 1.45ms, no stalls) and
  holds single digit p99 through ~3,900/s: it carries the published latency claim, and since
  2026-09-06 it is Pro's option on request rather than any plan's default. 3,000 and 10,000
  provisioned IOPS are indistinguishable at journal workloads (group commit issues hundreds of
  flushes a second, not thousands), so provisioning above 3,000 buys headroom and a guarantee,
  not measured speed.
- **NVMe** is 3x faster than io2 and dies with its machine, and about one append in a thousand
  pays an unexplained ~17ms stall. It left the catalog: quoted against demonstrated need only.
- EBS batching saturates near 8x on both volume types, which puts a hard ~7,000/s ceiling per
  tenant on catalog hardware. That ceiling is AWS physics, not our code: the same code batches
  25x on APFS.

**2026-08-17: the t4g.micro burst answer (the actual first-rung hardware).** Measured on
sandbox-1 itself: t4g.micro, encrypted gp3, standard credit mode, live demo sharing the disk.
One hour of 64-writer saturation held flat at ~6,800/s; EBSIOBalance% drained a linear
10.4%/hour (sustained-forever ceiling ~6,000/s, about 9.5 hours of runway at absolute maximum),
byte and CPU credit buckets never moved. Post-hour: serial fsync 2.83ms; 1 writer 351/s, p99
3.77ms; 8 writers 1,447/s, p99 8.64ms; 64 writers 7,320/s, p99 17.2ms; batching ~20x. The
micro matches the m7g.large gp3 numbers at low concurrency and triples them at high, riding its
instance EBS burst channel, and the drain rate is what bounds the claim honestly. Campaign and
caveats: `docs/measurements/2026-08-17-t4g-burst.md`. Verdict: the $20/month rung carries the
shared tier.

## 5. Recovery, replay, migration

**Takeaway: a cell that dies is replayed back into existence, byte for byte, and the numbers
are seconds against promises measured in minutes.**

| | Measured |
| --- | --- |
| Snapshot, 100,000 resting orders | 5.6 MiB; 48-112ms to write, 55-149ms to restore (by machine); since format v13 (2026-08-17) both directions stream with ~1 MiB peak transient instead of 3x state, at 73ms/84ms on the laptop |
| Replay, real matching flow, ledger-hash verified | 693,294/s (laptop), 389,000-523,000/s (2 vCPU Graviton) |
| 10 million commands replayed | ~15s laptop, ~26s on 2 vCPU, against the 2 minute RTO the standby add-on carries |
| Crash test (M0 gate) | kill -9 under load: zero acked commands lost, zero duplicate events |
| Tenant migration state (1M open orders, extrapolated from measured 100K) | ~56 MiB, ~0.5s snapshot + ~0.6s restore; the 60s halt budget is dominated by the 10s router drain, not by state |
| Tenant migration, 72.7 MiB (794,703 resting orders), two real cells on loopback, laptop, plain build (2026-09-02) | 2.3 s halt, 1.5 s merge step, 1.3 s to load the tenant through /merge; a resting order costs 96 B of snapshot with a client_order_id, 70 B without. Under -race about 8x slower. `TestMigrationOfATenantBiggerThanASegment` |
| A tenant's snapshot on sandbox-1 before and after the idempotency window's responses left the engine (measured 2026-09-01 and 2026-09-02) | env_demo 242.7 MB (205.7 MB stored responses, 34.8 MB keys, 2.2 MB book and history) produced in 0.48 s, to 38.9 MB in 0.21 s with the same 482K keys; hot responses 1.35 MB. env_solada 11.4 MB to 3.0 MB |
| Round trip deploy, sandbox-1 to an ephemeral t4g.large and back, real tenants (2026-09-02) | halt per leg: env_ae6d95e738b1 127 MB out 2,032 ms, env_demo 242 MB out 4,779 ms (both old-format snapshots with the whole window), env_demo 38.9 MB back 1,411 ms, env_ae6d95e738b1 0.97 MB back 37 ms; every hash equal |
| Round trip deploy, end to end in one run of the script (2026-09-02 04:10 UTC, `c46fb25`) | four minutes, half a cent; halt out / back: env_ae6d95e738b1 (~1 MB) 39 / 37 ms, env_solada (~3 MB) 571 / 568 ms, env_demo (~39 MB, 482K keys) 1,476 / 1,448 ms; the cell restarted empty in between, nobody saw it |

Every replay in these figures is verified: the restored state's ledger hash must equal the
original's, so a replay that reconstructs the wrong state fails instead of reporting a rate.

## 6. Multi-tenant fairness

**Takeaway: a neighbour flooding at 20x its plan rate costs a quiet tenant 2%; even an unpaced
flood a network could not deliver costs microseconds, not milliseconds.**

| Scenario | Quiet tenant's p99 |
| --- | --- |
The scheduler's own price, benchmarked 2026-08-04 (gateway/fairness_bench_test.go, Apple M1,
worst-case-baseline convention): accept path (Submit plus Next, one tenant) ~110ns and one
allocation, which against a 0.83ms io2 fsync is 0.013% of the ack; the queue-full reject (the 429)
~145ns, so a core refuses about 7M requests/s, three orders of magnitude above the rate at which
the disk can accept; Submit under parallel fan-in with a live drainer ~2us, about 450-520K/s
through the global mutex, roughly 70x the io2 journal ceiling. One honest note from the reject
benchmark: the refusal allocates 168 B building its error, so a sustained mega-flood costs GC
pressure, and the layer that answers that is the edge (router token buckets), not the cell.

| Alone on the cell | 7.4us |
| Neighbour at 20x its plan rate (the M5.3 gate, allowance 10%) | 7.5us (+2%) |
| Neighbour flooding unpaced, arrival-order queue (the old design) | 4.0ms (+60,799%) |
| Same flood, per-tenant fair queueing (shipped) | 72us (+885%) |
| Neighbour at 20x its plan rate, gateway + journal end to end (W8-G2, 2026-08-28, laptop Apple M1, run 1 of 2, 60s window, base p99 8.76ms) | 27.23ms (+211.0%), BLOCKED, allowance 10% |
| Same scenario, run 2 of 2 (base p99 9.04ms) | 26.69ms (+195.3%), BLOCKED, allowance 10% |

The 885% residual is garbage collection (shared heap), bounded by per-plan admission caps on
what any tenant may hold: markets, accounts, open orders. One cross-tenant performance coupling
was found and removed: settlement used to walk every tenant's balances (4.6ms once 10,000
foreign accounts existed), and now walks its own tenant only (986us, independent of neighbours).

The two W8-G2 rows are the end to end gate (CLO-23, `make fairness-e2e`), driven over HTTP against a real gateway.Cell on a real on-disk journal, rather than the in-memory harness the rows above come from. It fails the gate on this machine, twice, reproducibly: the ingress scheduler still gives the flood no priority (0 commands refused with 429, so its own queue never filled), but the shared journal's group commit fsync batches every tenant's commands together, and a bigger batch from the flood lengthens the fsync every tenant, quiet included, waits on. The scheduler fixes who goes into the journal next; it does not touch what the journal itself costs once a big neighbour is writing to it. Card marked BLOCKED with these numbers.


## 8. Correctness numbers (the ones that are not speed)

**Takeaway: the engine is checked against an independent oracle, its own reference
implementation, and a conservation invariant after every command.**

- 0 divergences over 330 order book comparisons against exchange-core (Apache 2.0, run as a live
  differential oracle over a JSON pipe).
- Value conservation: every asset sums to zero per tenant across every command, checked after
  every command in test builds; a violation halts the cell rather than trading on.
- 14 real bugs found by the harnesses, each frozen as a hand-written regression case proven to
  fail when its defect is reintroduced.
- Against exchange-core on resources: 1.7x behind on CPU per command (profiled: the gap is the
  Go collector, not matching) and 2.7x on memory per order (the price of string ids and a hash
  map), while also carrying the ledger, multi-tenancy and the durable log inside the engine.

## 9. Honesty section: measurement bugs we found in our own harnesses

**Takeaway: we audit our benchmarks the way we audit the ledger, and three of them were wrong.**

1. The original "856,000 orders/s" was measured on a flow in which no order ever matched: real
   number, wrong name. The matching flows above replaced it.
2. The original replay figure (2.2M/s) fed a log of orders into an engine with no market: it
   measured the speed of rejecting everything. Replays are now hash-verified.
3. A memory harness reported 117 B/order, less than the order struct itself (168 B): it was
   subtracting its own memory. Two independent harnesses now agree at 242-245 B.

Every one of those was found because a second measurement disagreed and the disagreement was
chased. The same discipline produced the storage table: vendor numbers said gp3 fsync was ~1ms;
measurement said 2.3ms and killed a tier assignment.

## 10. What is not in these numbers

The gateway does not exist yet (M1): everything here is the engine, journal and disks, not an
HTTP round trip. The AWS latency figures are closed-loop (saturated writers include queueing an
open-loop arrival would not see); the M1 gate re-measures end to end. Engine figures are from
one laptop; the 2 vCPU Graviton replay numbers are the best current proxy for server-side engine
speed. One market per cell in most harnesses; a cell holding hundreds of books is unmeasured.

## 2026-08-16: the M3 surface's hot path cost, measured

The balances stream (BehaviourVersion 3) and the M3 features put work on the matching path, and
this is what they cost, `BenchmarkApplyOrder*` on the M1 laptop, median of three, before
(BehaviourVersion 2) against after (BehaviourVersion 10):

| Bench | before | after | delta |
| --- | --- | --- | --- |
| Place, resting (NoCross) | 1,568 ns, 965 B, 11 allocs | 1,842 ns, 1,359 B, 13 allocs | +17% ns (the hold announcement) |
| Place, prebuilt state | 1,432 ns, 829 B, 8 allocs | 1,526 ns, 1,261 B, 10 allocs | +7% ns |
| Cross (Matching) | 1,772 ns, 1,220 B, 12 allocs | 3,221 ns, 3,378 B, 17 allocs | +82% ns, +5 allocs |

The cross nearly doubled: four to five extra events per fill (two fill frames, two fee frames,
the occasional release), the probe reads behind their exact triples, and the basis update. The
mixed-flow soak with the extended generator holds 371,000 commands a second with zero steady
state growth. The posture is the same as the 2026-08-02 allocation entry: the engine's ceiling
remains more than an order of magnitude above the fastest journal measured (22,351/s on NVMe),
so this is recorded, not optimised; the first candidates when it matters are pooling the event
slices and folding the probe reads into the choreography's own balance reads.

## 2026-08-28: the first production distributions, sandbox-1 under its own bots

Everything above is a harness. This is the shape of the same two latencies in production, read
out of Datadog with nothing generated for it, at a flat 16.1 commands/s over 12 hours. Full
tables, including the projection lag and the RPO, in
docs/measurements/2026-08-28-status-page-distributions.md.

| Reading | Value |
| --- | --- |
| fsync, mean | 2.9 ms |
| fsync, share in the 2.5 to 5 ms bucket | 98.56% of 630,562 group commits |
| fsync, over 25 ms | 145 commits, 0.023% |
| fsync, over 1 s | 0 |
| ack, share under 10 ms | 98.85% of 692,968 commands |
| ack, over 100 ms | 93 commands, 0.013% |
| ack, over 1 s | 0 |
| group commit batch | 1.10 commands per fsync |

The fsync distribution is one bucket wide almost all of the time, which is the gp3 volume and
not the software, and it is the floor under the ack: 38% of acks finish inside the same 2.5 to
5 ms bucket that holds 98.56% of the fsyncs, so for those the fsync is very nearly the whole ack. The tail past 25 ms is 0.023% of commits and never reaches a second,
so the group commit's own claim (the batch is whatever arrives during the in-flight fsync, so the
window is one fsync latency) survives contact with a real day: 1.10 commands per fsync at this
rate, against the 1.21 measured on 2026-08-26 and the 8x that EBS reaches under load.

## M5 gate: live migration, 2026-08-28

`controlplane.TestLiveMigrationUnderSixtySeconds` (W8-G3), laptop, `go test -run
TestLiveMigrationUnderSixtySeconds -v -timeout 20m ./controlplane/`: two real `gateway.Cell`s
behind httptest listeners (REST, router-fed REST, feed, admin each), a real `controlplane.Server`
on the memory store, a real `router.New` with its live `Client` long-polling that control plane.
A tenant with one market, a funded account and 10,000 resting limit orders submitted through the
router, 8 `feedclient` connections through the router subscribed to the book, then `POST
/cp/v1/migrations {when: "now"}` to the target cell.

| Reading | Value |
| --- | --- |
| resting orders | 10,000 |
| feed clients | 8 |
| halt duration | 23 ms |
| tenant snapshot size | 940,533 bytes |
| merge time | 8.53 ms |
| whole POST wall clock | 26.9 ms |

All 8 clients saw close code 4040, reconnected through the router, resynced and matched the
target's REST book byte for byte; the source cell no longer lists the tenant; the target's hash
equals the hash the source reported before the halt; the routing table settled at the target with
nothing left `Migrating`; an order placed through the router after the flip landed on the target
with its ack seq exactly continuing the target's own post-migration seq (the per-order seq stride
measured on the source before the halt, since a resting order costs more than one market-scoped
seq: an accept and a hold announcement, PERFORMANCE.md section 1's "the hold announcement").
`go test -short ./controlplane/` runs the same choreography at 500 orders in 1.4s.

This run also found and fixed a latent engine bug: `State.Apply`'s post-dispatch idempotency
bookkeeping called the get-or-create `s.tenant(cmd.Tenant)` unconditionally, including right after
a successful `EvictTenant`, which resurrected an empty, default-limits tenant under the very id
`applyEvictTenant` had just deleted. Every existing eviction test checked the ledger hash and the
market list, both of which read empty on the resurrected shell, so it was invisible until this
gate's own tenant-list assertion caught it. `engine/state.go` now skips that block for
`EvictTenant`.

## The edge rate limiter, per request, 2026-09-02

CLO-74 to CLO-76 turned one token bucket per API key into three scopes (key, account, tenant)
times two classes (orders, other), charged in one pass on every request. It sits in front of
everything the gateway and the router serve, so what it costs per request is worth a number
rather than a shrug. Measured on the M2 Mac, `go test -bench`, 500,000 iterations.

| Reading | Value |
| --- | --- |
| `Take`, key and tenant (the shipped default) | 73.9 ns |
| `Take`, all three scopes (account bucket on) | 211.2 ns |
| `Classify`, method and path to a class | 11.3 ns |

**What it means in proportion.** The shipped path is about 85 ns of limiter (`Classify` plus
`Take`) against a p99 ack of 1.43 ms measured at 500/s on io2: **0.006% of the request**, and a
ninth of the 750 ns one command costs the engine. It is not a cost worth designing around.

**The one number that is decision relevant.** Turning the account bucket on takes the charge from
74 ns to 211 ns, roughly three times, because a third map lookup and a third refill join the pass.
Still nothing in absolute terms, and worth knowing while CLO-78 decides whether that bucket ships
on: the reason to leave it off is a product question about what one end user may take of an
environment's allowance, and it is now certain that the reason is not cost.

## 2026-09-06: the sandbox's deploy-safe numbers, first pass (CLO-159)

sandbox-1 (t4g.medium, gp3, the router in the path, four production load tenants, 400 keys,
1,600 connections, 504 feed WebSockets), `docs/measurements/2026-09-06-deploy-safe-sandbox.md`.
Knee under the campaign's client rule (a 10 s window over 250 ms of p99): **800 req/s**, where
400 ran at p50 5.2 / p99 14.4 ms and 800 at p50 5.9 / p99 10 to 16 ms for 50 s before one 2 s
stall of the ack path ended the stage (cause open, CLO-186). 600 req/s sustained for 10 minutes
on a fresh pair: p50 5.8 ms, ack avg 5 ms, gateway 30% of a core, engine 12%, fsync saturation
0.21. Deploy events at 600 req/s: engine handover **8 ms held, 0 errors** (the standby's 61 s
catch-up at a full core is what a client feels: p99 157 ms over the four minutes); router restart
**0 5xx**, one transport error, one window of p99 243 ms; gateway handoff **not safe**: 17 s of
held writes and 118 5xx on a slot that had been the writer for 1h48m (the verify rolled it back
in 966 ms), 70 ms and 20 5xx on a fresh slot at the same rate (CLO-186, CLO-187). At 333 req/s
all three pass with at most one 5xx (gateway handoff 25 ms held). Model: min(knee, tenants x
rate) = min(800, 2,000), the cell binds. The router never bound: 19 to 27% of a core at 600
req/s. Not measured: the ladder, three repetitions, the hold cap, the soak.
