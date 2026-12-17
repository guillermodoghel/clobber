# 2026-08-26: the sandbox ramp, 30 to 960 requests per second on the live cell

The first load test against a live cell from the outside: sandbox-1 (t4g.medium, 4 GiB, 2 vCPU,
gp3), serving its usual demo bots and the Solada corridor, with a dedicated load tenant
(`env_load`, 12 admin keys, one funded account each) driven by `cmd/clobberload` from the box
itself over the loopback. Stages of two minutes at 30, 60, 120, 240, 480 and 960 requests per
second, paced per key under the edge budget (100 req/s per key), mix 55% place limit / 35%
cancel / 10% book read, no Idempotency-Key. Box guards every 5 s (memory available under 600 MB,
swap growth over 256 MB, /healthz, clobberd restarts, soladad /healthz, a remote stop flag);
client guards every 10 s (error share over 2%, p99 over 250 ms). Decision and reading in
DECISIONS.md, "La rampa del sandbox: el primer techo es el margen del GC, no el engine".

Baseline, the 15 minutes before: 15 commands/s, ack avg 5.2 ms, fsync p99 in the 25 ms bucket,
RSS 1,673 MB, available 1,858 MB, swap 366 MB (left from before the resize), CPU 3%, load 0.16.

## What the client saw (clobberload, one line per stage)

| Stage | Target req/s | Achieved | Sent | OK | 4xx | 429 | 5xx | Transport | p50 ms | p95 ms | p99 ms | max ms |
| --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- |
| 1 | 30 | 29.9 | 3,588 | 3,519 | 69 | 0 | 0 | 0 | 6.55 | 7.32 | 9.04 | 29.2 |
| 2 | 60 | 59.9 | 7,188 | 7,013 | 175 | 0 | 0 | 0 | 6.53 | 7.32 | 11.62 | 42.0 |
| 3 | 120 | 119.9 | 14,388 | 14,107 | 281 | 0 | 0 | 0 | 6.54 | 9.14 | 18.69 | 76.8 |
| 4 | 240 | 239.9 | 28,788 | 28,514 | 274 | 0 | 0 | 0 | 6.51 | 7.55 | 11.66 | 103.0 |
| 5 | 480 | 479.9 | 57,588 | 57,058 | 530 | 0 | 0 | 0 | 6.47 | 7.95 | 13.89 | 314.2 |
| 6 | 960 | 959.4 (48 s) | 46,133 | 45,901 | 232 | 0 | 0 | 0 | 6.47 | 8.07 | 13.19 | 35.5 |

157,673 requests in eleven minutes, about 142,000 of them journaled commands. Every 4xx was
`insufficient_balance` (the binary market's short rule against the account's own resting
sells, about 1% of requests, the client's problem by design). Not one 429, 5xx or transport
error, and the p50 did not move: 6.5 ms at 30 req/s and 6.5 ms at 960.

## What the cell saw (Datadog, 15 s series, sampled every minute)

| Stage | cmd/s journaled | ack avg ms | ack p99 bucket ms | fsync p99 bucket ms | cmds per fsync | CPU % of a core | load1 | RSS MB (start to end) | available MB | projection lag s | trace drops |
| --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- |
| 1 | 16 | 5.7 | 25 | 10 | 1.5 | 2 | 0.11 | 1,676 | 1,802 | 0.2 | 0 |
| 2 | 54 | 5.3 | 10 | 10 | 1.9 | 3 | 0.40 | 1,676 | 1,801 | 0.3 | 0 |
| 3 | 110 | 5.5 | 25 | 10 | 2.1 | 4 | 0.38 | 1,718 to 1,863 | 1,756 to 1,610 | 0.6 | 0 |
| 4 | 216 | 5.5 | 10 to 25 | 10 | 2.3 | 7 | 0.5 | 1,863 to 2,149 | 1,610 to 1,313 | 0.3 to 0.7 | 0 |
| 5 | 431 | 5.4 | 10 to 25 | 10 | 3.3 | 12 | 1.0 | 2,149 to 2,698 | 1,313 to 749 | 0.4 | 0 |
| 6 | 867 | 5.6 | 25 | 10 | 3.7 | 22 | 1.2 | 2,698 to 2,979 | 807 to 543 (guard) | 0.4 | 0 |

Engine time on the engine goroutine: 1.9 ms of work per second at 100 commands/s, about 19
microseconds per command including the fanout. The Solada corridor's solvency margin stayed
positive throughout (ADA 8,453, SOL 4.4) and soladad answered every guard check. The trace
exporter shipped every span at 960 req/s (about 3,500 spans/s, seven posts a second) with zero
drops and zero failures. The projection never fell more than 0.8 s behind.

## The reading

**The first warning was memory, and it was the garbage collector's headroom, not the engine's
state.** The heap climbed monotonically inside each stage (1.83 to 2.74 GB in 75 s at 431
cmd/s, 12 MB/s) and fell back to about 1.6 GB at every collection: the live state barely moved,
the allocation rate did. Go's default GOGC=100 lets the heap reach twice the live size before
collecting, so at 1.6 GB live the runtime aims for 3.2 GB, the RSS follows it up (the scavenger
returns pages minutes later), and on a 4 GiB box shared with the bots, the corridor and the
projector that crosses the 600 MB guard before the collector runs. The box guard did exactly
what it was for; nothing the cell reported (latency, fsync, refusals, projection, traces) was
anywhere near a limit.

**Where the real ceilings were, in order of distance:** CPU at 22% of one core at 867 cmd/s
(the engine, the projector, the feed and the exporter together), load 1.2 on 2 vCPU with the
generator on the same box, fsync p99 flat at the 10 ms bucket with the group commit batch
growing from 1.5 to 3.7 commands per fsync as designed. Extrapolating linearly, CPU would bind
around 4,000 commands/s on this box and the fsync would not.

**The stop was the right stop, and it is a knob, not a ceiling.** `GOMEMLIMIT` (the $0 knob
noted in DECISIONS "La sandbox vuelve a medium") makes the collector run before the box runs
out instead of at twice the live size; with it set to about 2.5 GiB this ramp would have
finished its sixth stage and the question would have moved to CPU. A second run with the limit
in the unit is the next measurement, not a guess.

**Two things seen on the way, not chased:** (1) the client saw no 4xx for cancels of orders
that had already filled while the engine counted them as `order_not_cancellable` refusals
(781 in stage 1 alone): the edge answers a cancel of a filled order in a way the client reads as
success, worth a look against the contract's cancel semantics; (2) a single 314 ms maximum in
stage 5, one request in 57,588, uncorrelated with anything the cell reported.

## After the stop

Five minutes after the guard tripped, with no restart: RSS 2,979 to 1,808 MB, available 548 to
1,684 MB, heap 1,683 MB, swap unchanged at 361 MB, CPU back to 2%. The runtime's scavenger
returned the headroom on its own; the box needed nothing from an operator.

## The second run: GOMEMLIMIT=2560MiB, 480 to 1,920 req/s

Same box, same tenant with 24 keys (80 req/s per key at the top stage), the Go soft memory limit
set as a systemd drop-in (`clobberd.service.d/gomemlimit.conf`) and a clean restart before the
run. Stages of two minutes at 480, 960, 1,440 and 1,920 requests per second.

| Stage | Target req/s | Achieved | Sent | 4xx | 429 / 5xx / transport | p50 ms | p95 ms | p99 ms | max ms |
| --- | --- | --- | --- | --- | --- | --- | --- | --- | --- |
| 1 | 480 | 479.8 | 57,576 | 736 | 0 / 0 / 0 | 6.95 | 10.05 | 23.5 | 76.7 |
| 2 | 960 | 959.8 | 115,176 | 1,315 | 0 / 0 / 0 | 6.95 | 10.67 | 25.8 | 121.0 |
| 3 | 1,440 | 1,438.9 | 172,672 | 1,784 | 0 / 0 / 0 | 7.00 | 14.29 | 37.8 | 161.8 |
| 4 | 1,920 | 1,612.2 (50 s) | 80,616 | 726 | 0 / 0 / 0 | 7.10 | 136.8 | 259.7 | 931.7 |

426,040 requests in eight and a half minutes, again without one 429, 5xx or transport error.
The client aborted stage 4 on its own rule: a 10 s window with p99 445.8 ms over the 250 ms
bound (that window: 6,296 requests at p50 152 ms, after windows at p50 7.0 ms and p99 20 to
85 ms).

| Stage | cmd/s journaled | ack avg ms | ack p99 bucket ms | fsync p99 bucket ms | cmds per fsync | CPU % of a core | load1 (2 vCPU) | RSS MB | available MB | projection lag s | trace drops |
| --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- |
| 1 | 433 | 5.7 to 5.9 | 10 to 50 | 10 | 8.7 | 10 to 18 | 0.5 | 2,425 flat | 1,050 | 0.9 | 0 |
| 2 | 865 | 5.7 to 6.2 | 10 to 25 | 10 | 9.1 | 18 to 25 | 1.2 | 2,425 to 2,448 | 1,030 to 1,080 | 1.6 | 0 |
| 3 | 1,300 | 5.8 to 6.7 | 25 to 50 | 10 | 9.5 | 27 to 35 | 1.3 to 1.6 | 2,427 flat | 1,060 | 3.0 peak | 0 |
| 4 | 1,713 peak, then collapse | 7 to 19 to 93 | 250 then 1,000 | 10 | 9.3 | 41, 69, 100 | 2.25 | 2,484 | 1,004 | 7 then 22 | 2 |

**The memory limit did what it was for.** Where run 1 climbed 12 MB/s and hit the box guard at
867 cmd/s, run 2 held RSS at 2.43 GB and 1.05 GB available through 1,300 cmd/s and beyond: the
collector now runs every ~30 s against the limit (visible as CPU peaks of 16 to 25%) instead of
letting the heap reach twice the live size. The heap sawtooth sits between 1.6 and 2.2 GB.

**The ceiling is CPU, and it is the box's, not the engine's.** At about 1,700 commands/s
clobberd reached 100% of one core and the box's load hit 2.25 on 2 vCPU with the generator
running on the same machine; from there ack latency rose from 7 to 93 ms in twenty seconds, the
projector fell 22 s behind, the trace exporter dropped its first two spans, and the client's
p99 rule ended the run. The engine goroutine itself was at 19 to 29 ms of work per second, 2 to
3% of a core, the whole way: what saturated was everything around it (HTTP, JSON, the journal
writer, the feed fanout, the projector's writes, the exporter, the collector) plus the load
generator's own share of the two vCPUs. The fsync p99 stayed in the 10 ms bucket to the end.

So the honest number for this box: **about 1,300 commands/s sustained with p99 under 40 ms
and every subsystem healthy, and the knee between 1,400 and 1,700**, with the generator
sharing the CPUs. A generator on another machine, or a box with more cores, moves the knee;
the fsync never entered the picture, and the memory limit belongs in the unit for good.

## The error that did arrive: the projection's database went read-only

At 15:31:23 UTC, inside the second run's fourth stage, Supabase put the projection database in
read-only mode (`SQLSTATE 25006, cannot execute INSERT in a read-only transaction`), the same
signature as the 2026-08-18 incident: the free tier's 500 MB database quota, reached by the
rows the two ramps wrote (about 570,000 commands, most of them trades, fills and ledger
entries). The projector did what its 2026-08-26 hardening says: it reported the refusal once
("this does not clear by retrying, the projection is frozen at seq 12,526,116 until an
operator acts"), kept retrying its rebuild with a doubling backoff, and published it
(`clobber_projection_db_writable` 0, lag climbing past 120 s, `projection_write_refusals` 6).
The engine, the journal, the feed, the corridor and the traces were unaffected: the read side
froze, the write side did not notice.

Two lessons for the next ramp. The guard that was missing was the projection database's size
(a query before each stage, or the `db_writable` gauge in the watch list from the start), and
the tenant of a load test should be excluded from the projection or trimmed by the sweep
right after the run instead of sitting there until the 24 h window drains. Remedy, in the
order the 2026-08-21 incident taught, executed 15:40 to 15:48 UTC: the load tenant's rows
(203,445 trades, 406,890 fills, 318,954 orders, 655,736 ledger entries) deleted under the
session override Supabase allows; a first VACUUM FULL failed on a full disk (`could not extend
file: No space left on device`, the 18th's signature); the five secondary indexes dropped for
headroom (1,097 to 683 MB without needing any); VACUUM FULL table by table (to 257 MB); the
indexes recreated exactly as store.go defines them (351 MB final). The read-only flag read
`off` on the next fresh session and the projector's next retry went through: "the database is
accepting writes again, projection at seq 12,552,593 (1s behind the journal, 27 failed passes
since start)". Seventeen minutes frozen, zero commands lost, no restart of anything.

## The third run: the generator on another machine, every endpoint, the feed under load

Same afternoon, after two changes: the projection moved from Supabase to its own box
(`projection-db-1`, t4g.micro, PostgreSQL 16, same subnet) and the projector learned to skip the
load tenant (`CLOBBER_PROJECTION_SKIP_TENANTS=env_load`). The generator ran on `loadbox-1`
(t4g.medium, same subnet, terminated afterwards) against the cell's private address, profile
`api` (eleven endpoints by weight: 40% place, 24% cancel, then book, orders list, order get,
balances, fills, trades, markets, market get, cancel_all), 24 keys, plus 8 WebSocket feed
connections through the public hostname (`wss://feed-sandbox.clobberhq.com`, so the feed
figures include Cloudflare). Stages of 90 s at 480 and 960 req/s; the third stage never ran.

| Stage | Target req/s | Achieved | Sent | 4xx | 429 / 5xx / transport | p50 ms | p95 ms | p99 ms | max ms |
| --- | --- | --- | --- | --- | --- | --- | --- | --- | --- |
| 1 | 480 | 480 | 43,176 | 6 | 0 / 0 / 0 | 8.0 | 19.7 | 34.9 | 130.6 |
| 2 | 960 | 948 (80 s) | 75,874 | 93 | 0 / 0 / 0 | 9.1 | 86.6 | 177.0 | 424.0 |

Per endpoint (client side, p50 / p99 in ms):

| Endpoint | stage 1 n | p50 | p99 | stage 2 n | p50 | p99 |
| --- | --- | --- | --- | --- | --- | --- |
| POST /v1/orders | 18,657 | 8.3 | 34.8 | 32,796 | 9.6 | 174.5 |
| DELETE /v1/orders/{id} | 9,157 | 8.9 | 33.0 | 16,045 | 9.8 | 169.7 |
| POST /v1/orders/cancel_all | 453 | 8.4 | 26.4 | 761 | 9.5 | 160.2 |
| GET /v1/markets/{symbol}/book | 3,501 | 1.7 | 21.0 | 6,109 | 2.1 | 109.9 |
| GET /v1/accounts/{id}/balances | 2,162 | 2.0 | 23.3 | 3,816 | 2.4 | 109.0 |
| GET /v1/orders/{id} | 1,892 | 2.6 | 26.0 | 3,438 | 3.5 | 127.2 |
| GET /v1/markets/{symbol}/trades | 1,770 | 3.0 | 27.3 | 3,067 | 4.2 | 131.8 |
| GET /v1/markets | 848 | 1.8 | 14.8 | 1,537 | 2.2 | 104.9 |
| GET /v1/markets/{symbol} | 452 | 2.9 | 23.9 | 754 | 4.0 | 119.2 |
| GET /v1/fills | 2,136 | 8.9 | 44.0 | 3,829 | 9.8 | 257.8 |
| GET /v1/orders | 2,148 | 14.9 | 77.0 | 3,722 | 16.7 | 265.8 |

The feed, 8 connections on the load market: stage 1 at 2,974 frames/s and stage 2 at 5,859
frames/s, **zero sequence gaps and zero resyncs** in both (the slow consumer close never
fired). Fill to feed, measured from an order's acknowledgement to its fill frame on the
private connection: **p50 23.7 ms in stage 1 and 18.4 in stage 2, p99 2.8 s and 2.2 s, max
4.2 s and 7.0 s**.

The cell during stage 2 (Datadog): 620 commands/s journaled, ack avg 8 to 10 ms, ack p99 in
the 100 ms bucket most of the time and 250 ms at the end, fsync p99 still 10 ms, CPU 58 to 65%
of a core, load 1.8 to 2.3 on 2 vCPU, projection lag under 1.1 s on the new database, memory
flat (RSS 2.42 GB, 1.05 GB available), trace exporter zero drops, engine 11 ms of work per
second. The generator's 10 s windows alternated p99 25 to 55 ms with p99 180 to 250 ms about
every 30 s, which is the collector's cadence under GOMEMLIMIT: the p99 rule tripped on one of
those peaks (253.1 ms), the cell reported no error of any kind.

**Reading.** With the generator off the box, the read-heavy profile and the projection on its
own machine, the cell holds 480 req/s with every endpoint under 80 ms at p99 and starts to
strain at 960: the reads that touch the projection (`GET /v1/orders`, `GET /v1/fills`) are the
slowest by a wide margin (15 ms p50 against 2 ms for in-memory reads), and the CPU cost of
serving them plus the projector's own writes is what saturates the 2 vCPU box earlier than the
write-only ramp did (620 commands/s here against 1,300 there). Two follow-ups earn their
place: the projection's list queries deserve an index and a plan check, and the feed's fill
latency tail needs a run against the feed on the private network to tell Cloudflare's share
from the cell's.

## The fourth and fifth runs: write-only from another machine, and a bigger box

Two questions were left open by the second and third runs: how much of the 1,700 commands/s
knee was the box's own generator, and what a bigger box buys. Both ran at once at 17:28 UTC
with the ramp profile (55% place, 35% cancel, 10% book; nine in ten requests become a
command), 24 keys, 90 s stages, from ephemeral t4g.medium generators on the private subnet,
no feed connections.

**Test A: sandbox-1 (t4g.medium, live, bots and projector running) from `loadbox-2`, stages
480 to 1,920 req/s.**

| Stage | Target req/s | Achieved | Sent | 4xx | 429 / 5xx / transport | p50 ms | p95 ms | p99 ms | max ms |
| --- | --- | --- | --- | --- | --- | --- | --- | --- | --- |
| 1 | 480 | 480 | 43,176 | 138 | 0 / 0 / 0 | 6.48 | 7.32 | 14.1 | 236.6 |
| 2 | 960 | 960 | 86,376 | 489 | 0 / 0 / 0 | 6.45 | 7.74 | 19.6 | 248.4 |
| 3 | 1,440 | 1,440 | 129,576 | 1,468 | 0 / 0 / 0 | 6.46 | 8.33 | 24.4 | 240.4 |
| 4 | 1,920 | 1,919 | 172,704 | 2,089 | 0 / 0 / 0 | 6.49 | 10.88 | 35.5 | 235.8 |

431,832 requests, every stage completed, no 429, 5xx or transport error, no client abort. The
4xx are the profile's own refusals (`insufficient_balance` when an account's bankroll is held
in resting orders, `not_found` when a cancel targets an order that already filled).

| Stage | cmd/s journaled | ack avg ms | ack p99 bucket ms | fsync p99 bucket ms | CPU % of a core | load1 (2 vCPU) | RSS MB | engine ms/s | projection lag s | trace drops |
| --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- |
| 1 | 432 | 5.5 to 5.8 | 10 to 25 | 10 | 10 to 16 | 0.4 to 0.5 | 2,074 to 2,412 | 5 to 7 | 0.2 | 0 |
| 2 | 865 | 5.5 to 5.9 | 10 to 25 | 10 | 17 to 23 | 0.7 to 0.9 | 2,434 to 2,453 | 11 to 12 | 0.3 | 0 |
| 3 | 1,298 | 5.6 to 5.9 | 10 to 25 | 10 | 24 to 31 | 1.0 to 1.1 | 2,418 to 2,454 | 15 to 16 | 0.3 | 0 |
| 4 | 1,730 | 5.6 to 6.2 | 25 | 10 | 30 to 38 | 1.0 to 1.3 | 2,418 to 2,440 | 17 to 23 | 1.5 peak | 0 |

**Test B: a scratch cell on a t4g.large (2 vCPU like the medium, 8 GB instead of 4,
`GOMEMLIMIT=5GiB`), restored from the bucket in 30.6 s (13.1 M commands) and run alone: no
bots, no projector, no shipping, no feed consumers, no tunnel. From `loadbox-3`, stages 480 to
2,880 req/s.**

| Stage | Target req/s | Achieved | Sent | 4xx | 429 / 5xx / transport | p50 ms | p95 ms | p99 ms | max ms |
| --- | --- | --- | --- | --- | --- | --- | --- | --- | --- |
| 1 | 480 | 480 | 43,176 | 145 | 0 / 0 / 0 | 4.70 | 5.46 | 11.8 | 46.0 |
| 2 | 960 | 960 | 86,376 | 585 | 0 / 0 / 0 | 4.89 | 5.56 | 9.5 | 66.5 |
| 3 | 1,440 | 1,440 | 129,576 | 1,488 | 0 / 0 / 0 | 4.86 | 5.56 | 10.4 | 81.3 |
| 4 | 1,920 | 1,919 | 172,758 | 2,239 | 0 / 0 / 0 | 4.86 | 5.51 | 8.9 | 87.7 |
| 5 | 2,400 | 2,395 | 215,598 | 2,679 | 0 / 0 / 0 | 4.86 | 5.65 | 13.5 | 188.3 |
| 6 | 2,880 | 2,878 | 259,028 | 1,702 | 38,276 / 0 / 0 | 4.83 | 5.65 | 11.3 | 85.1 |

906,512 requests, every stage completed. The 429s in stage 6 are the edge budget doing its
job: 24 keys at 100 req/s each is 2,400 req/s, and the client asked for 2,880, so 425 req/s
came back `rate_limited` at the edge without touching the cell (the latency figures exclude
them). The cell saw 2,450 req/s in stage 6, which is the ceiling this key set can express.

| Stage | cmd/s journaled | ack avg ms | ack p99 bucket ms | fsync p99 bucket ms | cmds per fsync | CPU % of a core | load1 (2 vCPU) | RSS MB | engine ms/s |
| --- | --- | --- | --- | --- | --- | --- | --- | --- | --- |
| 1 | 431 | 2.3 rising to 3.9 | 5 to 10 | 2.5 | 7.2 to 10.4 | 6 | 0.05 to 0.1 | 1,198 | 4 to 5 |
| 2 | 862 | 3.9 to 4.1 | 10 to 25 | 5 | 10.5 | 11 to 15 | 0.15 to 0.4 | 1,285 to 1,318 | 9 |
| 3 | 1,298 | 3.9 | 5 to 10 | 5 | 10.6 | 14 to 20 | 0.3 to 1.0 | 1,376 to 1,498 | 12 to 14 |
| 4 | 1,728 | 3.9 to 4.0 | 5 to 10 | 5 | 10.6 | 22 to 26 | 0.7 to 0.95 | 1,560 | 18 to 20 |
| 5 | 2,160 | 3.8 to 4.2 | 5 to 25 | 5 | 10.6 | 27 to 32 | 0.2 to 0.45 | 1,715 | 23 to 24 |
| 6 | 2,160 | 3.9 to 4.1 | 10 to 25 | 5 | 10.6 | 27 to 35 | 0.3 to 0.7 | 1,725 | 22 to 24 |

**Reading.** Neither run found a knee. The medium, which collapsed at 1,713 commands/s in the
morning with clobberd at 100% of a core and the box at load 2.25, took 1,730 commands/s in the
afternoon at 30 to 38% of a core and load 1.1, with ack latency flat at 5.6 to 6.2 ms from the
first stage to the last. Two things changed between those runs, and the process CPU says which
one mattered more: the generator moved off the box (that is the box's load, 2.25 against 1.1),
and the projector stopped writing the load tenant's rows (that is clobberd's own CPU, 100%
against 38%; the generator never counted inside it). In the morning the projector was
encoding and shipping about 1,700 rows per second to a remote Postgres over TLS and falling 22
s behind; that work, plus the garbage it made, was most of the core. So the honest correction
to the morning's number: **the write path of this box is good for at least 1,730 commands/s
with p99 under 40 ms, the knee is above what 24 keys can ask for, and the cost that saturated
it was the projection, not the engine, the journal or the HTTP layer.** The engine goroutine
was at 23 ms of work per second, 2% of a core, at the top stage.

The large did the same work 2 ms faster per request (ack 3.9 ms against 5.8, fsync p99 in the
5 ms bucket against 10) and reached 2,160 commands/s at 35% of a core with p99 under 14 ms,
again without a knee. Its edge over the medium is not cores (both have two): it is 8 GB
against 4 (the collector runs against a 5 GiB limit instead of 2.5 GiB, RSS never passed 1.73
GB), a box that runs nothing else, and a disk whose fsync sits a bucket lower. To find either
box's real knee the next ramp needs 48 keys or more so the edge budget stops at 4,800 req/s
rather than 2,400, and the medium's next number to watch is the one the capacity monitors
alert on: 50% of a core sustained (warning) and 70% (critical), on
`clobber.process_cpu_percent{cell:sandbox-1}`, with the command-rate pair at 650 and 910
commands/s set from the third run's API mix (the write-only figure is far higher; the mix is
what the demo actually serves).

Cost of the two runs: two t4g.medium generators for about 20 minutes each and one t4g.large
with a 40 GB gp3 volume for about 25 minutes, all three terminated, well under $0.10 together.
The scratch cell never shipped (no `-ship-bucket`), so the live cell's epoch lease was never
contested.

**Closed the same evening (18:05 UTC).** `env_load` evicted from sandbox-1 through the admin
API (journaled, so the state and the next snapshot no longer carry its 24 accounts and their
orders; the journal segments keep the history, as they must), the keys file and the generator
binary removed from the box, the two `clobberload-*` binaries and every flag, log and secret
removed from the bucket (`ops/` empty), projection-db-1 checked for rows of the load tenant
(zero in all six tables, 78 MB total), generators and the scratch cell terminated with no
orphan volume. Note for the record: clobberd on sandbox-1 restarted twice at 17:37 and 17:38
UTC with a `dev` build from another session, a minute after test A finished; the runs were
not affected, the rule "one box, one session deploying at a time" was.

## How to repeat

```
# on the box, by the operator (scripts in the session scratchpad on 2026-08-26; the tool is in the repo):
load-setup.sh     creates env_load and 12 admin keys into /etc/clobber/clobberload.env (0600)
load-run.sh       fetches clobberload-<rev> from the deploy prefix, runs it as a transient unit, guards the box
load-evict.sh     evicts env_load and removes the keys file
clobberload -url http://127.0.0.1:8080 -stages 30,60,120,240,480,960 -stage 2m   # CLOBBERLOAD_KEYS in the env
```

The remote stop flag is `s3://clobber-cells-us-east-1/deploy/clobberload.stop`; the guard loop
checks it every 5 s.
