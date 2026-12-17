# Engine cost campaigns, 2026-08-01 to 2026-08-02

Moved verbatim from docs/DECISIONS.md on 2026-08-03 so DECISIONS stays readable at session
start. The decisions these campaigns produced remain in DECISIONS.md as stubs with the same
headings, pointing here. Nothing below was edited in the move; sections appear in their
original order and the dates in the headings are the original dates.

# Hardening pass (2026-08-01): what the engine costs, measured

## The performance table

Measured with `make perf` on the development machine: darwin/arm64, 8 cores, Go 1.24, Apple SSD on
APFS. Built without the debug tag, so the invariant checker is not walking every balance after
every command, which is what a test does and not what a cell does.

None of this is a pass or fail. The targets in CLAUDE.md are written for two vCPU on AWS, and a
threshold measured on a laptop would be theatre. What these numbers are for is knowing the shape of
the system.

| Measurement | Result |
| --- | --- |
| Engine only, throughput | 856,000 orders/s |
| Engine only, latency | p50 708ns, p99 3.4us, p999 37us |
| Per command | 1,061ns, 1,104 bytes, 13 allocations |
| With the journal, one writer | 278 orders/s, p50 3.1ms, p99 8.0ms |
| Journal alone, 8 writers | 1,256 commands/s, p50 6.1ms, p99 13.9ms |
| Journal alone, 64 writers | 6,045 commands/s, p50 8.1ms, p99 26.1ms |
| Book depth, 10 to 100,000 resting | p50 flat at roughly 700ns |
| Memory per resting order | 242 bytes live heap, so 230 MiB per million. Superseded: see the memory entry at the end of this file, the cell pays about 410 bytes resident |
| Snapshot, 100,000 orders | 5.6 MiB, 46ms to write, 70ms to restore |
| Replay | 2,223,000 commands/s |

## What the numbers say

**Matching is not the problem and will not become the problem.** 856,000 orders a second with a p99
of 3.4 microseconds, and it does not degrade with book depth: placing an order against 100,000
resting orders costs the same as against 10. The sorted slice was the right call, and the btree
stays unwritten.

**The fsync is the whole cost.** One writer gets 278 orders a second because every command waits on
its own fsync, and APFS makes that a full barrier. Sixty four writers in flight get 6,045 a second
from the same disk, which is group commit doing exactly what it is for: cost per command falls by a
factor of twenty as concurrency rises, because the batch grows.

This is the evidence behind correcting the contract's "acks under a millisecond at p99" to single
digit milliseconds. It was never a tuning question.

**What that implies for the M1 gate** (10,000 orders/s with p99 under 5ms on 2 vCPU): the engine has
two orders of magnitude of headroom and the disk does not. Getting there is a question of how many
commands share one fsync and how fast the fsync is, so the levers are batch size and storage, in
that order. EBS gp3 and NVMe fsync considerably faster than APFS, which is unusually slow, but the
gate should be treated as unproven until it is measured on the target hardware.

**Recovery is fast enough to ignore for now.** 2.2 million commands a second replayed, so a log of
ten million commands comes back in under five seconds, against a contractual RTO of two minutes for
the Dedicated tier. Superseded: that replay figure fed orders into an engine with no market, so it
measured the speed of rejecting everything, see PERFORMANCE.md retraction 2. The hash-verified
number on a real matching flow is 693,294/s on the laptop and 389,000 to 523,000/s on 2 vCPU, which
puts ten million commands at about 15s and 26s respectively, still inside the two minute RTO. Snapshots make it faster still and are cheap: 5.6 MiB and 46 milliseconds for a
hundred thousand resting orders.

**Memory has a number now.** 242 bytes of live heap per resting order, 230 MiB per million, and the
process is resident at about 410 bytes per order, which is the number the caps are actually sized
against. See the memory entry at the end of this file. That is what the per
plan caps in M5.3 have to be set against, and it makes the shared cell economics concrete: a
machine with a few gigabytes holds tens of millions of open orders.

Thirteen allocations per command is the number to watch, since allocation is what turns into
collection pauses and pauses are what a p99 is made of. Not worth optimising before there is a
gateway to measure end to end.

## The retained order leak, measured

The engine never discards terminal orders, so its memory grows with the number of orders it has
ever seen rather than with the number currently resting. That was recorded as a note when the
journal landed. The soak test turns it into a number.

Two million commands under realistic flow, sampling every hundred thousand:

	commands     heap MiB     resting orders
	100,000      22.9         8
	500,000      100.8        7
	1,000,000    200.1        19
	1,500,000    332.8        14
	2,000,000    398.7        15

Perfectly linear at roughly 207 bytes per command, while the book itself never holds more than a
couple of dozen orders. The heap is entirely orders that finished and were never released.

What it means in the pricing ladder's own terms: a Production tenant doing its included million
orders a month accumulates about 200 MB a month of state nobody can query. A Scale tenant at ten
million accumulates two gigabytes. On a shared cell with several tenants that is the memory budget
gone within weeks, and the only cure today is restarting the process.

The fix belongs to M1 with the Postgres projections, which is where a terminal order should be
looked up from. Two things have to be settled when it is done: what the engine keeps in order to
answer a cancel for an order it has forgotten (today it answers order_not_cancellable, and it would
become not_found), and how long an order stays resident before it is dropped. Until then, a cell
has a memory budget measured in months of traffic, which is worth knowing before a customer finds
it.

## Perf after the M5.3 work, 2026-08-02

The hot path was touched twice today (Book.Len became a counter, admission checks were added to the
order path, executeFill grew a parameter), so it was measured again. Same machine, Apple M1, 8
cores, go1.24.1.

	engine only, no journal        888,259 orders/s   p50 667ns   p99 4.0us
	placement against 10 resting   p50 1.08us
	placement against 100,000      p50 667ns
	per resting order              242 bytes (260 at two million)
	per command                    1,216 ns, 1,157 B, 13 allocs
	snapshot, 100k resting         5.6 MiB, 58ms write, 57ms restore
	replay                         2,497,120 commands/s

No regression: throughput is if anything slightly up on the 856,000 recorded before, which is run to
run noise, and placement cost is still flat from ten resting orders to a hundred thousand. The
admission checks are two integer comparisons and the counter removed a walk, so this is roughly what
it should be.

The journal numbers are unchanged and remain the real ceiling: 279 orders/s with one writer
fsyncing every command, 5,866 commands/s with 64 writers in flight. Throughput is a question about
how many commands share an fsync, not about matching.

## The whitepaper gets a formal companion, 2026-08-02

`site/whitepaper/fundamentals.md` states the claims the narrative whitepaper argues in prose as
numbered propositions with proofs, measurements and an explicit list of what is not proven. The
split is deliberate: the narrative document persuades, the fundamentals document can be checked.
They link to each other, and the rule between them is that where they disagree the fundamentals are
right and say so in place.

Writing it turned up five things worth recording, one of which is a new entry in KNOWN-ISSUES.md
and one of which is a change to `journal/journal_bench_test.go` (the concurrency sweep now runs to
128 writers, because the fit needed a point outside its own range).

**The group commit numbers were miscited in two places.** The journal microbenchmark
(`journal/journal_bench_test.go:50`) stops at thirty two writers, so the published 0.27 ms per
command is the k=32 point and the improvement over one writer is a factor of fourteen. The factor of
twenty belongs to `make perf`, a different harness that does run sixty four writers: 278 to 6,045
commands a second. Every individual number was measured; the sentence in the whitepaper and in
ARCHITECTURE.md paired the k=32 cost with the k=64 writer count. Both corrected.

**Group commit obeys a power law whose exponent halves under load.** The microbenchmark was
extended from 32 to 128 writers and the whole sweep rerun (2026-08-02, Apple M1, APFS, -benchtime
2s): 3.974 / 2.743 / 0.928 / 0.286 / 0.212 / 0.160 ms per command at k = 1, 2, 8, 32, 64, 128. With
effective batch b(k) = c(1)/c(k), a single power law gives b(k) = 0.99 k^0.70 at R^2 = 0.991, but
the residuals are a curve, not noise: the local exponent climbs to 0.85 through k = 32 and then
falls to 0.42. The k <= 64 data alone fits an exponent of 0.75 and predicts b(128) = 38; measured
24.9, so the earlier fit overpredicts throughput at 128 writers by 54%. Where the missing batching
goes has not been measured; the append lock, late arrivals missing the batch, and an fsync whose own
cost grows with dirty pages all predict different things.

What follows for M1. Under b(k) = k^a, a target of X* commands a second at mean ack latency L* is
feasible only when F <= L*^a X*^-(1-a), and by Little's Law the concurrency it needs is X* L*
regardless of a: about 22 writers in flight for this gate. The exponent decides the disk, not the
gateway. Deflating the 5 ms p99 by the measured p99/mean tail factor of about 2.3, the gate needs
fsync at or under 1.37 ms if a = 0.85, 1.00 ms if a = 0.75, and 0.36 ms if a = 0.42. Since the gate
puts k in exactly the region where a is 0.42, plan against 0.36 ms: APFS at 3.9 ms fails by a factor
of ten, EBS gp3 at 0.5 to 1 ms also fails and is the case that must be measured rather than argued,
local NVMe at 0.05 to 0.1 ms clears it. Provision NVMe. All of this is a prediction until it is
measured on target hardware, and it is a prediction that has already moved once inside a single
session.

**The collateral bug was in the safe direction.** With C(x) = V max(0,-x), the per-trade rule is
C(delta) and the correct rule is C(x+delta) - C(x). Since the positive part is subadditive,
C(x+delta) - C(x) <= C(delta) always, so the discarded rule over-collateralises and can never leave
escrow short. It was a capital-efficiency and liveness defect, not a solvency defect. Also, the
whitepaper says the naive rule is right only when both sides start flat; the sharper statement is
that it is right whenever the position and the trade point the same way, and it fails in exactly two
cases, buying while short (a missing refund) and selling while long (a phantom collateral charge).

**Aggregate depth cannot see time priority, ever.** The level size after a fill is the level total
minus the amount consumed, whichever orders were consumed, so a comparison restricted to
(price, size) is invariant under any permutation of the intra-level queue. The exchange-core harness
(`difftest/oracle_test.go:290`) compares exactly that, so its immediate detection power against an
inverted time priority is structurally zero for every generator at every band width. Narrowing the
price band was necessary but is not what makes it able to catch the injection: the divergence is
lifted into the comparison later, by a cancel naming an order whose remaining quantity differs
between the two engines. The naive harness compares per-order Status and Filled and does not need
that extra step.

**And the injection was measured, which corrected the theory twice.** Time priority was inverted in
`Book.Best` and the naive harness swept over price band widths, R = 100 runs per configuration, with
an unmutated control arm at every point. Three results.

1. The control arm was not optional. The first sweep read 90% detection at the widest binary band
   and it was almost entirely a different bug: at binary prices 0 and 100 a hold of zero is rejected
   by `ledger.Hold` as not positive and accepted by the naive reference, so the unmutated engine
   fails 18 of 20 there. Logged in KNOWN-ISSUES.md. Every configuration was then re-run unmutated:
   0 false positives out of 100 everywhere.
2. Detection power is linear in the *effective* width 1/sum(p_i^2), not in the nominal band. Against
   nominal W the fit is hopeless on the pair market (exponent 0.29): the band widens 3,300x and the
   cost of detection rises 17x. Against effective width the exponents are 1.14 and 0.97 where theory
   says 1, at R^2 of 0.995 and 0.982. rapid's integer generator is far from uniform, so effective
   width saturates near 40 however wide the band gets, and widening past W = 100 buys nothing.
3. The binding constraint is not the band at all. Mean resting orders per side is 0.12 to 0.23, flat
   in W: the book is empty almost all the time, because only about 6% of generated actions leave
   anything resting. Power goes as n^2 and as 1/W_eff, and W_eff is already pinned, so n is the only
   remaining lever and it pays quadratically. The comment at `difftest/naive_prop_test.go:177` names
   the wrong mechanism and should be revised. As shipped the harness detects the inversion 76 times
   out of 100 within a hundred cases, which is the honest version of "fails within a hundred cases".

The lesson generalises past this repo: a differential test's power is bounded independently by the
reachability of its generator and by the resolution of its observation function, and neither is
visible in a passing run.

## Two blind spots that were hiding each other, 2026-08-02

Building the comparison against exchange-core turned up two defects in this repository, and neither
could be seen while the other existed.

**Every published engine number was measured on a flow in which nothing matched.** `perfOrder(i, 50)`
puts even i sells at 100,000 plus an even residue and odd i buys at 100,000 minus an odd residue, so
the best bid is 99,999, the best ask is 100,000, and the book never crosses. Reproduced command for
command: 200,000 accepted, zero trades, zero orders reaching a terminal state. `perfBookDepth`,
`perfMemoryPerOrder` and `perfOneBigMarket` are worse: they force one side into a band with no
opposing orders.

So 856,000 orders/s was the cost of inserting an order into a book. Real number, wrong name, and the
sentence it was used to support ("matching is not the problem and will not become the problem") did
not follow from it. Same machine, same binary: 1,309,702 commands/s on the no cross flow, 68,674 on a
flow with 93,451 trades, 52,217 when every cancel also lands on a live order. Factor of twenty five.
The replay figure has the same defect: 2,223,000/s is replay of a log with no matches, against 55,571
on a real one.

**And the reason the real flow was slow was `evictRetired`.** Bounding the finished order window
(42aefbc, the memory leak fix) kept an eviction queue and copied the whole remaining queue on every
eviction, so the evicted ids were not pinned by the backing array. Correct about memory, O(window)
per command: in steady state exactly one order is evicted per retirement, so every fill and every
cancel allocated and copied ten thousand string headers, 160 KB of pointer bearing memory, plus write
barriers, plus the garbage for the collector to walk. A profile put 2.31s of an 11.67s run inside
that function, 2.30 of it in the copy, with the collector doing about 3.7 cores of work behind one
engine thread. The cliff sits exactly at the constant: 1,033,939 commands/s at 5,000 commands,
339,872 once the window fills at 20,000, 61,711 at 200,000.

**No test could see it, because of the first defect.** The performance harness never retires an
order, since nothing in its flow ever finishes. The soak test that validated the memory fix measured
the heap and not the rate. A benchmark that cannot reach the retirement path and a hot path defect on
the retirement path: each one is why the other survived.

Fixed by advancing a head index and compacting in batches, clearing each slot as it is passed so the
ids stay collectable without the copy. The retained set after every command is identical, the window
is still exactly 10,000, and snapshots encode the same bytes, which is what determinism requires. The
compaction threshold is 4,096, which is an allocation detail and not state: any value produces the
same retained set and the same snapshot bytes, so it cannot change a replay.

	matching flow throughput      68,674/s -> 765,385/s
	throughput per CPU second     13,943/s -> 449,664/s
	p99 closed loop              453.975us -> 11.383us
	p99 open loop at 20,000/s     35.177ms -> 561.866us
	replay                        55,571/s -> 601,155/s

The memory row that originally sat in this table (118B -> 117B, "unchanged") is withdrawn: both
sides of it came from the broken measurement described in the memory entry at the end of this file.
The conclusion it supported still holds, since the fix touches an eviction queue of order ids and
not the orders themselves, but it is now an argument and not a measurement.

The lesson is the same one this project keeps meeting: a measurement that returns a large number does
not feel like a test that cannot fail, which is exactly why nobody checked what its workload was
doing. A performance harness that does not report the shape of its own workload is not reporting a
measurement, it is reporting a number.

## The harness rebuilt, and everything re-measured, 2026-08-02

The entry above found the defect from outside, with a separate tool. This one repairs
`difftest/perf_test.go` itself, which is the thing that produced the published table, and re-measures
every number on the current tree (which already has the `evictRetired` fix, so none of these are the
pre-fix figures).

Fixing it turned up two more defects on top of the known one. All three had the same shape: the
harness reported a rate and nothing else, so nothing about the workload could be checked.

**1. The flow could not cross.** Known. Kept and renamed rather than deleted, because the number is
real: `perfNoCrossOrder` is now documented as passive insertion into a book that cannot match. Beside
it there is a matching flow built from the `Flow` generator the soak and differential suites already
use, measured at two depths, because the generator's own steady state is a book of about ten orders
and that is not a venue. It also runs on 32 accounts rather than 4: with 4, one in four crosses is an
account meeting itself and self trade prevention turns the match into a cancellation, which is a
cancellation benchmark wearing a matching benchmark's name.

**2. The depth curve added 20,000 orders to every book it measured.** `perfBookDepth` seeded N
resting orders and then placed 20,000 more without ever removing one, so the "10 resting" row
finished with 20,010 resting and every row of the curve was dominated by the same 20,000 additions.
That is part of why it looked flat. Each probe is now cancelled again, untimed, and the section
asserts the book is still at N when it finishes.

**3. Replay was measured against an engine with no market in it.** The recovery case built the market
by calling `Apply` directly and journaled only the orders, so `Replay` fed a log of orders into a
fresh `engine.NewState()` and every single one was refused with market_not_found. The published
2,223,000 commands/s (and the later 2,497,120) was the rate at which this engine can decode a command
and reject it. The setup commands are now in the log and the replayed state is compared with the
original by ledger hash, so a replay that reconstructs nothing fails instead of reporting a number.

Every result now prints the shape of its own workload: accepted, rejected, trades, orders reaching a
terminal state, cancels split by reason, mean and maximum resting depth. `perfRequireMatching` fails
a flow that claims to match and produces no trades.

### The numbers, both flows

Apple M1, 8 cores, 16 GiB, go1.24.1, release build (no debug tag), on a laptop with a desktop session
running. Five repetitions per throughput figure, dispersion in the table. Run to run dispersion is
larger than within a run: a second full run of the same section, with another process on the machine,
gave 1,236,288 / 786,829 / 665,267, about 6% low across the board. The workload counters were
identical to the digit, which is what a deterministic engine and a seeded generator should give.

| Measurement | No cross (insertion) | Matching, shallow book | Matching, seeded deep book |
| --- | --- | --- | --- |
| Engine only, throughput | 1,311,961/s +/- 2.9% | 849,531/s +/- 1.8% | 694,376/s +/- 1.6% |
| Latency p50 | 625ns | 625ns | 750ns |
| Latency p99 | 2.708us | 9.834us | 12.125us |
| Latency p999 | 26.375us | 21.584us | 32.166us |
| Trades in 200,000 commands | 0 | 73,259 | 91,184 |
| Orders reaching a terminal state | 0 | 145,158 | 153,036 |
| Cancels (user / self trade) | 0 | 54,826 / 2,438 | 52,524 / 3,030 |
| Mean resting depth | 99,501 and rising | 9 | 17,083 |

Per command, from the benchmarks (500,000 iterations, 5 repetitions):

	no cross, command built in the loop   1,005 to 1,061 ns   1,150 B   13 allocs
	no cross, engine alone                  859 to   935 ns   1,014 B   10 allocs
	matching                              1,233 to 1,353 ns   1,414 B   14 allocs

The first row is the published 1,061ns and 13 allocations. It included a `fmt.Sprintf` per command,
because the old harness built each command inside the timed region. That is 13% of the reported cost
per command, and the same mistake is in the published 856,000 orders/s: on this machine the same
loop measures 1,129,422/s with the generator inside it and 1,301,914/s without.

Placement cost against a book of N, with the book actually held at N:

	                    passive (rests)      aggressive (fills one resting order)
	     10 resting     p50 584ns            p50 1.541us
	    100 resting     p50 542ns            p50 1.541us
	  1,000 resting     p50 542ns            p50 1.667us
	 10,000 resting     p50 583ns            p50 1.583us
	100,000 resting     p50 666ns            p50 1.750us

### Memory, journal, recovery

Memory per resting order is unchanged and was never affected by the flow defect: it measures what a
resting order costs while it rests, which is a question a matching flow cannot answer because a
matching flow retires most of what it places. `perfMemoryPerRestingOrder` and `perfOneBigRestingBook`
are now named and commented for that, deliberately no cross, with the reason written down. The
matching flow's memory behaviour has its own measurement already, in `TestSoak`.

	100,000 resting     242 bytes per order   (230 MiB per million, live heap)
	2,000,000 resting   260 bytes per order   (496 MiB)

Those two points imply a marginal cost of 261 bytes per order, so the harness is internally
consistent. It also agrees, now, with the other campaign: `difftest/oracleperf` first reported 117
bytes, a factor of 2.2 apart, and chasing that disagreement found the bug in the other harness rather
than in this one (it materialised its command list before the baseline heap reading and the list was
unreachable by the final one, so it subtracted its own 128 bytes per order from the engine's growth).
Their corrected figure is 245, fitted over thirteen order counts. Two independent harnesses at 242
and 245 is as settled as this number gets.

One caveat that belongs on this harness and is now printed with the table: the capacity ladder is
computed from live heap, and the machine pays resident. At a million resting orders the process is
resident at about 410 bytes per order at default GOGC against 245 of live heap, so every "N GiB
holds" row is optimistic by roughly 1.6x.

The journal numbers are unchanged and remain the ceiling, and they are the same on both flows because
the journal does not know what a command means:

	one writer, no cross     290 commands/s   p50 3.068ms   p99 6.071ms
	one writer, matching     292 commands/s   p50 3.067ms   p99 6.193ms
	8 writers in flight    1,192 commands/s   p50 6.619ms   p99 14.553ms
	64 writers in flight   4,715 commands/s   p50 12.995ms  p99 32.001ms

Recovery, with the setup commands in the log and the replayed state verified against the original by
ledger hash, so these are replays that actually reconstruct something:

	                        no cross                  matching
	state at the end        100,000 resting           4 resting, 10,004 retained
	snapshot size           5,637 KiB                 593 KiB
	snapshot write          48.164ms                  9.290ms
	snapshot restore        55.118ms                  10.741ms
	replay                  1,035,075/s +/- 0.5%      693,294/s +/- 0.7%
	commands refused        0 of 100,110              0 of 100,110

Replay is 2.1x slower than published on the no cross log and 3.2x slower on a real one. It is still
comfortably inside the two minute RTO: ten million commands of real flow come back in about fifteen
seconds.

### What the measurements change about the architecture

Five things follow from the numbers above that were not obvious before them. None of them reopens a
settled decision; three of them correct a threshold or a co-location that was chosen without a
measurement behind it.

**A cell is sized by its disk, not by its instance type.** The engine runs at 694,376 commands/s and
the journal at 4,715, a factor of 147. Average CPU says fifteen thousand tenants fit on a cell and
memory says 1,755; the fsync says thousands of commands a second, full stop. So the cell's capacity
is set by batch size divided by fsync latency, which means the group commit window in the gateway is
the single most important piece of code for capacity in the whole system, ahead of anything in the
engine. Buy fsync latency, not vCPUs.

**Which makes the projection database's placement a capacity decision.** Postgres on the same volume
as the journal would put the one thing that binds a cell in contention with a query workload. The
projections are query side and rebuilt from the event stream, so they can live anywhere: a separate
volume at minimum, a separate host by preference. This is now a sizing rule rather than a taste.

**The engine thread is not one core, it is about 1.4.** Total samples in the matching profile are
137% of wall clock, and the extra is the collector. Any cell sizing that budgets one core for the
engine plus the gateway plus the feed on 2 vCPU is short by roughly half a core under load, and GOGC
is a real lever with a known price: resident memory is about 1.6x live heap.

**The M5.5 rebalancer's trigger is measuring the wrong resource.** The spec says to propose moves
when a cell exceeds 70% sustained engine time or memory. Engine time is the resource with two orders
of magnitude of headroom, so that trigger will essentially never fire, and the cell will fill up
against the journal while the gauge reads green. The signals that describe a full cell are journal
queue depth and fsync batch saturation, memory headroom, and the p99 of the tenants that are behaving,
which is the SLO rather than a resource. Engine time stays useful for attribution (whose commands
cost what) and not as the trigger.

**Migration is far cheaper than the design assumes, and the halt is dominated by the routing flip.**
Snapshot of 100,000 resting orders is 5.6 MiB, 48ms to write and 55ms to restore, and real flow
replays at 693,294 commands/s with the result hash verified. Scaling that to the M5.5 target of a
tenant with a million open orders gives roughly 56 MiB, about half a second to write and about six
tenths to restore, plus the delta replay which is trivial. The 60 second halt target is two orders of
magnitude of slack. What actually costs seconds is the ten second router drain and the network
transfer, so if that halt ever needs shortening the work is in the flip, not in the state transfer.
The useful consequence is the opposite of an optimisation: because moving a tenant is cheap, cells
can be smaller and moves can be routine rather than exceptional.

**And the noisy neighbour residual has the same root cause as the exchange-core gap.** The fairness
work left a residual of 885% above a quiet cell after per tenant queues removed the queueing, and it
was attributed to garbage collection. The profile below says garbage collection is also where the
1.7x per CPU second goes. It is one defect with two symptoms, which means the allocation work is
worth more than the benchmark alone suggests: it buys a tail latency guarantee on shared cells, which
is a thing customers pay for, as well as a number in a comparison table.

### Metering a tenant: one measurement, and a proposal that is not mine to close

**This subsection is not a closed decision, and the file it sits in is for closed decisions, so the
line has to be drawn explicitly.** What is settled here is a measurement and the engineering
constraint it puts on a design CLAUDE.md already specifies. What follows it, which meter the invoice
should read, is pricing, and pricing is not decided by whoever happened to be holding a profiler.
Treat the second half as a recommendation with its evidence attached, to be accepted or rejected by
someone whose call it is.

Three quantities, three different jobs, and they have three different properties. Conflating them is
the easy mistake, because "per tenant metrics" sounds like one feature.

**Commands are the meter, because they are the only one of the three that is auditable.** A command
count is deterministic, it is in the journal, and the journal replays. That means an invoice can be
recomputed from the shipped segments and come out identical, and the customer can count the same
thing on their side. The determinism that exists for failover and for the test oracle turns out to
pay a third time here: the bill is reproducible from the audit log, which is not something a
metering pipeline built on counters can say.

**Memory is a cap, and it is computed rather than measured.** Go has no per tenant heap accounting
and there is no point wanting one, because the number can be derived exactly from state: open
orders times 260 bytes, plus accounts times 294, plus markets times about 500, plus whatever the
retirement window holds. Every one of those counts already exists (`OpenOrderCount`, `OrderCount`,
the per tenant maps) and the invariant checker recomputes them in debug builds, so the figure is deterministic and
reproducible instead of sampled. Two caveats to carry with it: resident memory is about 1.6x live
heap, and collector overhead is not attributable to anybody, so the model wants periodic
reconciliation against process RSS, and a drift alarm when the sum of the parts stops tracking the
whole. Memory is a reservation rather than a consumption, which is why it belongs in the plan caps and
not on the invoice.

**CPU is a placement signal and must never be a meter.** The clock read is deliberately outside
deterministic state, as the contract requires, and that has consequences: the number is not
reproducible from the log, it changes when the tenant is migrated to a different instance type, and
the customer cannot verify it. Billing on engine nanoseconds means billing on a figure that moves
without the customer doing anything and that they have no way to check. As a placement and attribution
signal, where being approximately right is enough, it is exactly the right instrument.

**And it should be measured per batch, not per command.** Measured on this machine: a `time.Now` pair
costs 63.4ns and a single read 43.1ns, against a command that costs 750ns matching. So per command
accounting is an 8.5% tax on the engine, which is a lot to pay for a metric. The scheduler already
drains per tenant queues in slices, so timing the slice and dividing by its command count gives the
same number at tenant granularity for 0.26% at a batch of 32. Thirty two times cheaper for the same
information, and the only thing given up is per command resolution that nothing needs.

**The counter that is missing is price levels.** Per KNOWN-ISSUES 12, cost per command scales with the
number of live price levels and nothing measures it. Two tenants with identical order counts and
identical command counts can be two orders of magnitude apart in what they cost the cell. If the
placement signal is going to be honest, live levels per market has to be one of the numbers it reads,
and it is also the natural input for the circuit breaker.

So the proposed shape of M5.4, with those three roles made explicit: commands and volume flow
through the event pipeline into the projection database and would be the billing record, retained
thirteen months because a year of invoices has to be re-derivable. Memory is emitted as a computed gauge per tenant
plus a reconciliation against RSS. Engine nanoseconds and live levels are Prometheus gauges with
tenant labels only, per the cardinality rule, and they feed placement, the capacity gauge and the
breaker, never the invoice.

### Moving a live tenant to another machine: what exists, what is missing

The migration in M5.5 is designed and its primitives are measured, but the entry point it needs does
not exist yet, and the gap is worth writing down before somebody schedules the work.

**What exists and is measured.** `State.Snapshot` plus `RestoreState` plus `Journal.Replay` plus
`Ledger.Hash` are exactly the four pieces the runbook calls for, and the recovery section above times
all of them: 5.6 MiB for 100,000 resting orders, 48ms to write, 55ms to restore, real flow replaying
at 693,294 commands a second with the restored state verified against the original by ledger hash.
Extrapolated to the M5.5 target of a tenant with a million open orders that is about 56 MiB, half a
second to snapshot and six tenths to restore. Against a 60 second halt budget there are two orders of
magnitude of slack, and what actually dominates is the router's ten second drain.

**What is missing.** `Snapshot` writes the whole cell: every tenant, sorted, in one stream, and
`RestoreState` returns a whole new `State`. There is no way to extract one tenant or to merge one
tenant into a running engine. Moving a whole cell to another machine works today; moving one tenant
off a shared cell does not, and that is the case the rebalancer is for.

It is a small addition rather than a redesign, and the reason is the rule at the top of CLAUDE.md
about tenant_id being the first field of every key. The snapshot format is already per tenant
internally (`encodeTenant` and `decodeTenant` are separate functions over `s.tenants`) and the ledger
key carries the tenant, so extracting one is mechanical filtering rather than new structure. What has
to be designed carefully is the merge side: restoring a tenant into an engine that is already serving
others, without disturbing them, and per market seq counters continuing without a gap, which they do
because seq is engine state and travels inside the snapshot.

**Two things that will surprise whoever builds it.**

The idempotency window moves with the tenant or it does not move at all. The contract promises a 24
hour replay window, so a client retrying across the flip must get the recorded response and not a
second order. That state will live in the gateway once M1 exists, and it has to be part of the
migration payload from the day it is written, not retrofitted.

The query side does not travel. The engine state moves in a snapshot; the Postgres projections
(orders, fills, ledger history) do not, and a tenant that lands on a new cell would find its history
missing if the projection database belongs to the cell. Two workable answers, and the choice should be
made before `store/` is written rather than after: a projection database per region that several cells
write into, so a move changes nothing on the read path, or a rebuild on the target from the shipped
journal segments, which is correct but is the one part of a migration that would genuinely take
minutes rather than seconds. The regional option is the one that keeps the 60 second promise.

**And the granularity does not go below a tenant.** Moving one market is the same problem as splitting
the log below: an account holds one balance per currency across every market in its environment, so a
market cannot leave without taking a share of a balance with it. The documented answer stands and
needs no new engineering: a market that deserves its own machine goes in its own environment, which is
its own tenant, which gets its own cell. The billable unit and the movable unit are the same object on
purpose.

### Splitting the log per market would make it slower, measured

The recurring idea is that if the fsync is the ceiling, the log should be split so that fsyncs happen
in parallel, per market or per tenant. It is the wrong direction, and the reason is a property of the
device rather than of the design.

Two experiments on the same disk, same record size, same total bytes. One gives every writer its own
file and fsyncs each write; the other is the journal's shape, one file with group commit:

	writers   independent files   one file, group commit
	      1         293 fsyncs/s              325 cmd/s
	      2         315                       410
	      4         374                       573
	      8         553                     1,075
	     16         596                     2,043
	     32         587                     3,939

**Device parallelism is worth about 2x and then it stops.** Independent files plateau at roughly 590
fsyncs a second at sixteen writers, because a cache flush on this device is a device wide barrier, so
sixteen of them in flight do not cost meaningfully less than sixteen in sequence.

**Batching is worth about 21x and keeps going.** The journal's own benchmark, run to 128 writers:

	serial            276 cmd/s
	2 writers         427
	8 writers       1,225
	32 writers      4,096
	64 writers      5,804
	128 writers     5,654   (saturated)

At thirty two writers the shared log is 6.7x faster than the same concurrency spread over separate
files. The arithmetic is the whole story: throughput is batch divided by fsync latency, splitting the
log divides the numerator by the number of shards and leaves the denominator alone, and the scarce
resource being spent is fsyncs, of which the device grants about 590 a second no matter how they are
arranged. Splitting eight ways at sixty four writers works out to roughly 2,400 commands a second
against 5,804 for one log.

Which settles it on performance grounds alone, before the correctness argument is even needed. The
correctness argument is still the decisive one: matching needs only per market order, but the ledger
does not, because one account holds one balance per currency across every market in the tenant. Two
logs with no order between them cannot answer deterministically which of two orders in two markets
took the last dollar of a shared balance. That is the documented stage two design (a treasury shard
owning balances, market shards owning books) and it is a distributed transaction problem, not a disk
optimisation.

The split that does work is the one that already exists: a cell. Cells are shared nothing, each with
its own device, so K cells really is K times the fsync budget. **The granularity for splitting is the
tenant onto another machine, never the market onto another file.**

Two things worth doing instead, both cheaper than any of this. Better storage: at 0.1ms fsync on NVMe
with power loss protection, the same batch of twenty gives 200,000 commands a second and the journal
stops being the constraint at all, which makes this entire question moot for a hardware bill. And per
tier durability: Sandbox has no SLA and does not need an fsync per commit, which is a product decision
with no physics in it.

One open thread: the group commit curve saturates between 64 and 128 writers, and it is not obvious
whether that is the device or our own append mutex. On target hardware that is worth ten minutes with
a profiler, because if it is the mutex it is a free 2x.

**Several disks on one instance is a different question, and it has a different answer.** The
experiment above says separate files on the same device do not help, because the flush is device
wide. Separate devices are genuinely independent, each with its own flush domain, bounded on EC2 by
the instance's EBS attachment rather than by the volumes. That part is physics and AWS documentation,
not something measurable on a laptop with one disk, and it should be labelled as such wherever it is
repeated.

What a second disk cannot do is speed up one cell. A cell is one total order, therefore one log,
therefore one device, and that is not a limitation to engineer around, it is the property the product
sells. The way to use N disks is N cells, one process each, which is the architecture as it already
stands: cells are shared nothing and do not know or care whether they are on the same instance. Zero
new engineering, and one non obvious benefit, since a Go heap is per process: several smaller cells
have shorter collector pauses than one large one, which is the same mechanism behind the noisy
neighbour residual, so denser cells per instance would improve the tail rather than degrade it.

Two reasons not to reach for it anyway. The failure domain: a cell is the unit of blast radius, and N
cells on one instance means one instance failure takes out N of them, which is tolerable for shared
tiers and is not tolerable for Dedicated, where physical isolation is the thing being sold. And the
arithmetic: at 0.1ms fsync a single cell carries roughly 200,000 commands a second, against a
Production tenant averaging 0.39, so a second disk will not be needed for throughput before it is
needed for something else entirely. The use for the extra volumes today is the one already recorded
above, keeping the projection database and snapshot staging off the journal's device.

### Where the 1.7x against exchange-core actually goes

The companion campaign put us 1.7x behind exchange-core on throughput per CPU second, which is the
only throughput number that means the same thing for a one thread engine and a five thread pipeline.
Profiling the matching benchmark says that gap is not in the matching:

	runtime.memclrNoHeapPointers   20.4% flat    zeroing fresh allocations
	runtime.scanobject             26.4% cum     collector marking
	runtime.madvise                 9.6% flat    returning memory to the OS
	heapBitsSmallForAddr            7.8% flat
	engine.applyPlaceOrder         34.1% cum, 1.8% flat
	engine.Book.sideFor             0.6% flat
	engine.Ledger.Balance           1.8% flat

Over half the CPU is the allocator and the collector. The benchmark's total samples are 137% of its
wall clock, so a single threaded engine is burning about 1.38 cores, and the extra 0.38 is the
collector on other threads. That is exactly the quantity the per CPU second comparison measures, and
exactly where a pooled-object Java engine wins.

The allocation profile names the sources, and none of them are matching:

	side.markDirty      13.5%   allocates a fresh map[Price]struct{} per command, because takeDelta
	                            sets it to nil rather than clearing it
	bookDelta/takeDelta 22.1%   a []Level per command
	executeFill         23.9%   fill and trade events, plus trade ids built with strconv
	EscrowAccount        3.9%   a string concatenation per fill, for a value derived from the market
	                            id that never changes

Four fixes, all of them local and none of them touching determinism (the values are identical, only
where the bytes come from changes): reuse the dirty map with `clear` instead of nil, precompute the
escrow account id on the Market, reuse a delta buffer, and let `Apply` write events into a caller
supplied slice. That plausibly takes 14 allocations per command to about 4.

**Not scheduled, deliberately.** The engine is already about two orders of magnitude faster than the
fsync underneath it, so a 1.7x engine win moves the product's actual ceiling by nothing. This is
written down so that the answer to "are you slower than exchange-core" is a measured yes with a known
cause and a known fix, rather than an argument, and so that whoever eventually needs it does not have
to profile it again. The trigger to do the work is the M5.4 capacity gauge showing a shared cell
limited by engine time, not a benchmark.

### What this still does not measure

One machine, and a laptop with a desktop session on it, so run to run dispersion is around 6% and
nothing here transfers to a server without being run there. One generator and one seed, so the shape
nobody thought to generate is still the shape that would change the answer. One market: nothing here
says what happens when a cell holds hundreds of books, and no measurement in this repo does. The
gateway is not in any of these numbers: this is `State.Apply`, not an HTTP request, so the M1 gate
(10,000 orders/s, p99 under 5ms on 2 vCPU) remains unproven on the path a customer actually uses.
The disagreement about memory per resting order, 242 to 260 bytes here against 117 in the
whitepaper, is resolved: see the memory entry at the end of this file. The other harness was
subtracting its own memory from the engine's, and the honest figure is about 245 bytes of live heap
and about 410 resident.

### "Flat from ten resting orders to a hundred thousand" is true of orders and false of levels

The claim is repeated in `ARCHITECTURE.md` and in the whitepaper, and it does not distinguish the two
quantities. Measured separately (`engine/book_bench_test.go`, add plus cancel at a random price, 5
repetitions):

	levels, one order each          orders per level, ten levels
	     10        110 ns                1         98.8 ns
	    100        149 ns               10         70.7 ns
	  1,000        307 ns              100        101.4 ns
	 10,000      1,894 ns            1,000        317.1 ns
	100,000     16,163 ns           10,000      2,631.8 ns

Both terms are linear and neither is flat. Creating or destroying a price level shifts a sorted
slice, so it costs O(levels); cancelling an order walks the FIFO queue at its price, so it costs
O(orders at that level). The 3.3x from 10 to 1,000 that the other campaign found is confirmed: 3.0x
on the isolated level benchmark, 3.4x on the original `BenchmarkBookAddCancel`.

What makes the published claim survive anyway is that most of a command is not book work. A whole
`Apply` that places a passive order costs 542 to 666 ns across the depth curve, while an isolated add
plus cancel at 1,000 levels costs 291 ns for the pair, so validation, holds, ledger writes and event
building dominate until the level count reaches the tens of thousands. That is why the curve measured
through `Apply` looks flat while the structure underneath it is not. The
distinction matters exactly where the comment in `book.go` already says it does: a binary market
cannot have more than 99 levels, and a pair market has no bound at all. A pair book that reaches
100,000 live levels pays 16us per add and cancel pair, which is 30x the whole cost of a command
today. The sorted slice is still the right call at present sizes, and the level count, not the order
count, is the number that decides when it stops being one.

## Memory per resting order: 245 live, 410 resident, and the 118 was impossible, 2026-08-02

Two harnesses on this tree disagreed by 2.2x about the number the M5.3 admission caps are sized
against. `perf_test.go` said 242 bytes at 100,000 resting; `difftest/oracleperf` said 117. Chased
rather than averaged.

**`oracleperf` was wrong, by exactly 128 bytes per order.** It materialised its command list before
taking the baseline heap reading, and the list was unreachable by the time it took the final one, so
the forced collection in between swept it and the harness subtracted its own memory from the
engine's growth. `sizeof(PlaceOrder)` is 112 plus 16 for the interface slot in the slice. Adding a
single `runtime.KeepAlive(setup)` moved the reported figure from 117 to 245, a difference of exactly
128 at both measurement points.

The falsification that needed no harness: `unsafe.Sizeof(engine.Order)` is 168 bytes and one is
allocated per order. **117 bytes per resting order is less than the order struct alone.** It was
never a possible number. An assertion that the reported figure exceeds the size of the thing being
counted would have caught it the day it was written, and `difftest/oracleperf` should get one along
with building its bodies inside the measured window.

**The honest numbers**, Apple M1, go1.24.1, release build, live heap after a forced collection:

	fitted over 13 order counts        251 B/order, sd 8
	per price level                     52 B/level
	100,000 resting over 5,000 levels  243 B/order   (what perf_test reports as 242)
	with realistic long identifiers    315 B/order   (projection: the gateway does not exist yet)
	resident at 1M resting             410 B/order, 391 MiB, against 248 MiB of live heap

Three things follow that were not previously written down.

**The marginal cost is a sawtooth, not a constant.** Between Go map growth steps it is 192 bytes; at
a growth step it spikes to 541. Any figure derived by differencing two adjacent points is quoting a
position on that sawtooth, which is why the 261 implied by our own two points is not so much wrong
as not a measurement. Fit a line.

**The caps need total footprint, not the derivative.** The arithmetic the caps do is cap times bytes
against cell RAM, from empty, in resident bytes the machine actually pays for. That is 410, not 245,
and the capacity table in `perfOneBigRestingBook` is computed from live heap and is therefore
optimistic by about 1.6x: 2 GiB holds roughly 5.1M resting orders, not 8.3M.

**The level term is separate and should stay separate.** 52 bytes per level, so a market with one
order per level costs about 50 B/order more than one with a hundred. Folding it into the per order
number hides which of the two a plan is actually constrained by.

**Against exchange-core: 245 against 92, so 2.7x them**, or 227 against 92 on the strictest
comparison that excludes the bytes we spend on order id strings, which they do not have because
their ids are longs. Neither reading is under 2.5x. Their figure was re-measured here and is honest:
their command array stays live across both readings. The cause on our side is structural and has
nothing to do with matching: a separately allocated 176 byte order, a map from string order id to
order pointer, and identifier strings retained per order, against pooled objects in a radix tree
keyed by long. It is the price of a string id API contract plus a hash map.

`site/whitepaper/performance.md` had published the 118 against their 92 as a comfortable 1.3x. It
now publishes 2.7x and the story of how the wrong number got there, because a document whose thesis
is that unchecked measurements flatter their authors does not get to make an exception for itself.

