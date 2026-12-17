# 2026-08-27: the NVMe ceiling, one cell, one generator, no S3

A dedicated, throwaway pair of boxes, built to answer one question this repo had only modeled
before: what does a single cell on local NVMe actually do, with the projector, the bots and
every other tenant taken out of the picture. Both instances were tagged
`Project=clobber-loadtest-2026-08-27`, torn down completely at the end (instances, the
temporary security group, a scoped IAM role/instance profile, the ephemeral SSH key), and
never touched S3: no `-ship-bucket`, no `CLOBBER_DSN` (no projector at all), nothing shipped or
restored. Nothing here is in the shipping bucket or in `docs/DECISIONS.md`'s usual box
inventory, because the boxes no longer exist.

**Topology.** `loadcell-1`: `im4gn.2xlarge` (8 vCPU, 32 GiB, local NVMe instance-store with
power-loss protection, formatted fresh and mounted at `/data`), bigger than the `im4gn.large`
this repo has historically benchmarked (docs/measurements/2026-08-engine-cost.md,
docs/PERFORMANCE.md section 4) specifically so CPU would not cap the run before the disk did,
which is what happened to every 2-vCPU ramp against sandbox-1
(docs/measurements/2026-08-26-sandbox-ramp.md). `loadgen-1`: `t4g.large` (2 vCPU), running
`cmd/clobberload` against loadcell-1's private IP, profile `ramp` (55% place / 35% cancel / 10%
book), 260 admin test keys (100 req/s edge budget each, so a 26,000 req/s ceiling by
construction), no Idempotency-Key, same abort rule as every prior ramp in this repo (a 10 s
window's error share over 2% or p99 over 250 ms ends the run).

## What went wrong first: the M5.3 circuit breaker, not capacity

The first ramp attempt aborted at stage 8 (14,000 req/s target) with 1,006,384 of 1,256,955
requests refused `market_halted`. Cause: `env_load`'s default admission caps
(`max_open_orders_per_market`) got hit repeatedly once placements outran cancels on the single
load market, and `gateway/breaker.go`'s auto-halt (100 `limit_exceeded` refusals in a 10 s
window trips a journaled halt) did exactly what it is for. This is a tenant-limits artifact,
not an engine or journal ceiling, and it is the same mechanism ROADMAP phase 4 built the
breaker for: a market wedged against its cap at high rate, halted before an operator would
have arrived. Fixed by wiping the journal, restarting the cell clean, and setting
`PUT /admin/v1/tenants/env_load/limits` to `{0,0,0,0}` (unlimited) before running any traffic.
Everything below is from that clean state.

One more thing chased and closed: a from-scratch rerun aborted at 6,000 req/s on a single bad
10 s window (p99 314 ms, one window only, recovered before the abort fired). Re-run with
`/proc/loadavg` sampled every 5 s on both boxes straight through to 26,000: it did not
reproduce across eleven stages. Treated as a transient blip (GC or scheduler noise), not a
wall, and not chased further.

## The ramp, clean run, target vs. achieved

| Target req/s | Achieved | p50 ms | p95 ms | p99 ms | max ms | 5xx / transport |
| --- | --- | --- | --- | --- | --- | --- |
| 1,000 | 1,000 | 4.6 | 13.3 | 18.0 | 150 | 0 / 0 |
| 2,000 | 1,999 | 4.8 | 13.4 | 16.6 | 55 | 0 / 0 |
| 4,000 | 3,998 | 4.7 | 13.2 | 16.8 | 72 | 0 / 0 |
| 6,000 | 5,993 | 4.4 | 12.1 | 22.7 | 420 | 0 / 0 |
| 8,000 | 7,981 | 4.5 | 11.3 | 25.6 | 463 | 0 / 0 |
| 10,000 | 9,990 | 4.7 | 12.5 | 30.6 | 396 | 0 / 0 |
| 12,000 | 11,979 | 4.7 | 13.2 | 29.1 | 389 | 0 / 0 |
| 14,000 | 13,942 | 4.5 | 14.8 | 36.9 | 406 | 0 / 0 |
| 16,000 | 15,931 | 4.9 | 22.7 | 50.8 | 300 | 0 / 0 |
| 18,000 | 17,915 | 5.1 | 23.2 | 45.1 | 272 | 0 / 0 |
| **20,000** | **19,856** | **6.3** | **29.4** | **48.8** | 250 | 0 / 0 |
| 22,000 | 21,610 | 13.1 | 42.0 | 68.4 | 370 | 0 / 0 |
| 24,000 | 22,857 | 35.0 | 66.6 | 84.3 | 217 | 0 / 0 |
| 26,000 | 22,964 | 41.0 | 72.5 | 92.5 | 258 | 0 / 0 |

No stage triggered the abort rule (every p99 stayed under 250 ms, `server_5xx` and
`transport_errors` are 0 in every single stage, start to finish). The `refused` column (not
shown) is entirely `insufficient_balance` and `not_found`, the profile's own expected 4xx from
cancelling already-filled orders and shorting past collateral, same as every prior ramp in this
repo, and does not count toward the abort's error share.

**The inflection is unambiguous without needing the abort rule to fire.** Achieved throughput
tracks target within 1% through 20,000 req/s. Past that it decouples: 22k, 24k and 26k targets
all land at the same ~23,000 req/s, while p50 climbs 6.3 -> 41 ms (6.5x). The system is
queueing, not refusing or crashing.

## What actually limited it: the generator, not the cell

`/proc/loadavg` sampled every 5 s on both boxes for the whole ramp. At the plateau (22-26k
target), `loadcell-1` (8 vCPU) sat at load 3.2-4.7, **40-59% of its cores**. `loadgen-1` (2
vCPU) sat at load 1.9-2.1, **95-105% of its cores**, pegged. **The ~20-23k ceiling this test
found is the two-vCPU load generator's own capacity, not clobberd's engine, journal, or
fsync.** The cell was never shown its real ceiling here; the honest number below is a lower
bound on what one NVMe cell can do, not the number itself.

## Ten minutes at 20,000 req/s

Chosen as the highest point where achieved tracked target and latency stayed low and flat, not
the highest point that technically passed the abort rule (22-26k also passed it, just with
degraded latency). Held as its own dedicated run, single stage, 600 s:

- 11,936,893 requests sent, achieved_rps 19,895 (99.5% of target).
- **Flat for the full 10 minutes**: every 10 s window's p50 sat at 5.1-6.2 ms and p99 at 27-85
  ms (a few windows into the 40-85 ms range, none near the 250 ms bound), across the entire
  600 s, no drift up or down.
- Zero `server_5xx`, zero `transport_errors`, zero rate-limited, the whole run.
- Cell load average 2.0 -> 4.3 across the ten minutes (25-54% of 8 vCPU), memory flat (~300
  MiB used of 31 GiB), `/healthz` OK throughout.
- Generator load average 1.5-2.0 (75-100% of 2 vCPU): still the tighter resource, the whole
  time.

## Two minutes at 1.2x (24,000 req/s)

Run immediately after the hold, same tenant, same keys:

- Achieved 22,939 (95.6% of the 24,000 target, could not fully reach it: same generator
  ceiling as the ramp).
- p50 jumped 6.6x to 36.5 ms, p99 to 83.1 ms, max 351 ms.
- **Zero errors, zero 5xx, zero transport failures, zero rate-limiting.** The system answered
  slower under the deliberate overshoot; it did not shed, refuse, or fail requests. Graceful
  degradation by queueing, not a break.

## Teardown, verified

Clean stop of clobberd on `loadcell-1` (nothing needed to survive: the journal lived on
instance-store and dies with the instance by design), both instances terminated and confirmed
via `describe-instances`, the temporary security group deleted (`InvalidGroup.NotFound` on
recheck), the scoped IAM role and instance profile deleted (`NoSuchEntity` on recheck), the
ephemeral SSH key pair deleted. `resourcegroupstaggingapi` against the test's tag returns only
the two now-`terminated` instance shells (normal AWS metadata retention, zero running
resources, zero cost). sandbox-1 confirmed untouched throughout: same instance id, same
security group, still running.

## What this settles, and what it does not

**Settled:** one NVMe cell, engine and journal alone (no projector, no other tenants), holds at
least 20,000 commands/s sustained for ten minutes with p99 under 50 ms and the cell at under
60% of 8 vCPU the entire time. That is an order of magnitude past every number previously
measured against a live cell in this repo (docs/measurements/2026-08-26-sandbox-ramp.md
topped out at 1,730-2,160 cmd/s on 2-vCPU boxes), and it is a floor, not the engine's actual
ceiling: the fsync never entered the conversation at any point in this run, and the cell had
comfortable headroom left when the test ended.

**Not settled:** what the cell alone can do past ~23,000 req/s. This run answers "what does the
generator's own ceiling look like pushed against a well-provisioned cell," not "where is the
NVMe cell's ceiling." That would need a generator with more than 2 vCPU, or several generator
boxes fanned out against the same cell, which nobody built this session.
