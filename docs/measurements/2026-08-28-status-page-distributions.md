# 2026-08-28: the distributions under the status page's six numbers

Nothing was generated for this. It is a read of what sandbox-1 was already doing, out of
Datadog, prompted by a question that the page itself invites: the tiles publish a p50, a p99,
a count of commands the off-site copy is behind and a projection lag, and none of them say how
wide the underlying distribution is or how often it moves. Two of the six turned out to have
something behind them worth writing down, and one of them was broken.

Traffic was flat across the whole window: `clobber.commands.count` sat at 29,000 per 30 minutes
for 24 hours, 16.1 commands/s, so nothing below is a load effect. Readings taken 2026-08-28
between 18:00 and 18:15 UTC.

## The three latencies on the page are three different layers

The page's own copy is right but compressed, and the compression is what makes the numbers look
contradictory: if every command is on disk before it is answered, why is anything behind?

| Layer | Metric | In the ack path? | What it costs if it is late |
| --- | --- | --- | --- |
| journal fsync | `clobber_fsync_seconds` | yes, always | the ack waits |
| off-site shipping | `clobber_journal_seq` minus `clobber_shipped_seq` | no | the RPO: what a dead disk or a dead zone costs, never a dead machine (DECISIONS 2026-08-30) |
| query side | `clobber_projection_lag_seconds` | no | how stale a read is, never a lost write |

The fsync is the durability. The other two are copies of something already durable, and both are
asynchronous on purpose: an ack that waited for S3 and for Postgres would be a p99 in the hundreds
of milliseconds instead of 11.

## fsync: 630,562 group commits over 12 hours

From `clobber.fsync_seconds.bucket` by `upper_bound`, cumulative buckets differenced.

| Bucket | Commits | Share | Cumulative |
| --- | --- | --- | --- |
| up to 1 ms | 1 | 0.0002% | 0.0002% |
| 1 to 2.5 ms | 4,421 | 0.70% | 0.70% |
| 2.5 to 5 ms | 621,504 | 98.56% | 99.26% |
| 5 to 10 ms | 3,177 | 0.50% | 99.76% |
| 10 to 25 ms | 1,314 | 0.21% | 99.97% |
| 25 to 50 ms | 98 | 0.016% | 99.99% |
| 50 to 100 ms | 34 | 0.005% | 99.99% |
| 100 to 250 ms | 12 | 0.002% | 100.00% |
| 250 ms to 1 s | 1 | | |
| over 1 s | 0 | | |

Mean 2.9 ms (`clobber.fsync_seconds.avg`, hourly readings 2.84 to 3.20 ms). The exporter's p99,
which is the upper bound of the bucket covering 99% and so reads coarse by construction, sat at
5.2 to 6.8 ms every hour except the last two of the window (13.6 and 19.7 ms).

This distribution does not oscillate. It is one bucket wide 98.56% of the time, all day, which is
the point: the disk sets it. It is also why the old "p50 5.0 ms" tile published the same number
every day (see the DECISIONS entry of this date): 5.0 ms was the ceiling of the bucket the median
falls in, not the median.

## ack: 692,968 commands over the same 12 hours

From `clobber.ack_seconds.bucket`. Request in through the engine's answer out, fsync included.

| Bucket | Commands | Share | Cumulative |
| --- | --- | --- | --- |
| 1 to 2.5 ms | 2,921 | 0.42% | 0.42% |
| 2.5 to 5 ms | 263,660 | 38.05% | 38.47% |
| 5 to 10 ms | 418,422 | 60.38% | 98.85% |
| 10 to 25 ms | 6,855 | 0.99% | 99.84% |
| 25 to 50 ms | 767 | 0.11% | 99.95% |
| 50 to 100 ms | 250 | 0.036% | 99.99% |
| 100 to 250 ms | 81 | 0.012% | 100.00% |
| 250 ms to 1 s | 12 | | |
| over 1 s | 0 | | |

98.85% under 10 ms. The status page's "19 ms p99" is the average of the p99 gauge over 24 hours,
which includes the noisier hours around two restarts; the histogram over the quiet 12 puts the
p99 at 11 to 12 ms. Both are honest, they answer different questions, and the histogram is the
one to quote from now on.

The p99 gauge alternates on a one hour period between roughly 11 ms and 19 ms. That is the same
hour as the sweep below, and it is the only trace the sweep leaves outside the projection.

## projection lag: a flat 0.4 s with one spike an hour

`clobber.projection_lag_seconds`, 24 hours, 144 buckets of 10 minutes.

| Reading | min | p50 | p90 | p95 | p99 | max |
| --- | --- | --- | --- | --- | --- | --- |
| average within the bucket | 0.105 s | 0.460 s | 0.616 s | 0.678 s | 1.986 s | 2.698 s |
| maximum within the bucket | 0.105 s | 1.440 s | 7.758 s | 10.829 s | 31.442 s | 42.324 s |

83% of the ten minute buckets never go above 3 s. The other 17% are 25 spikes of 4.2 to 42.3 s,
and the gaps between them are 60 minutes, exactly, with no exceptions outside the two restarts in
the window. In commands (`clobber.projection_lag_seq`) the resting state is 4 to 6, which at
16.1 commands/s is the same 0.3 to 0.4 s.

**The cause is confirmed, not inferred.** `retention: trimmed` logs at :52 past every hour with
`duration_ms` between 3,859 and 4,171 and `rows` between 177,556 and 187,126. `Retention.Sweep`
(store/retention.go) runs six `DELETE ... LIMIT 10000` statements in a loop until a batch comes
back short, so roughly 18 full batches land on projection-db-1 (a t4g.micro) back to back with no
pause between them, and the projector, which shares the pool, queues behind them. The spike phase
moved from :30 to :50 past the hour at the 00:30 UTC restart, which is what a ticker started at
process boot does. Tracked as BACKLOG T18.

Nothing else moves across the spike: fsync is flat, the engine never sees it (the projection is
query side and the ack does not wait for it), and the only visible neighbour is the ack p99
alternation noted above.

Over 7 days there is one outlier that is not the sweep: 1,012 s (17 minutes) on 2026-08-26 around
15:30 UTC, which is the projection's move off Supabase plus that day's load ramps
(docs/measurements/2026-08-26-sandbox-ramp.md).

## off-site shipping: one cadence, as designed

`clobber_journal_seq` minus `clobber_shipped_seq` sat flat at 75 to 82 commands for the last 22
hours of the window. At 16.1 commands/s that is 5.0 s, which is exactly `ship.DefaultCadence`.
The RPO is one shipping cadence of traffic, which is what the design says it should be, and the
number on the page moves with the command rate rather than with anything about the shipper.

Before the 2026-08-27 20:30 UTC restart the same difference read 0.2 to 0.75 commands. No 5 s
cadence can produce that at this rate, so the earlier reading is the one that needs explaining,
not the current one. Not chased here.

## the two numbers with nothing behind them

`clobber.invariant_violations` was 0 in all 48 half hour buckets, and
`clobber.invariant_last_check_duration_seconds` ran 0.19 to 0.54 ms per check (20 ms in the last
90 minutes of the window). The ledger proof costs nothing measurable and finds nothing, which is
the intended result.

## What broke, and how it was found

The fsync tile was reading two series that had stopped existing. T10 turned the journal's fsync
into a real histogram and reached the cell in the 2026-08-28 00:30 UTC deploy; the
`clobber_fsync_seconds_p50` and `_p99` gauges stopped at the same minute, and
`clobber.fsync_seconds.bucket/.count/.avg/.p99` started. The page kept asking for the old names,
which Datadog answers with an empty series rather than an error, so for 18 hours the tile
averaged a 24 hour window over the 7 hours of stale points still inside it, and would have gone
blank on its own a few hours later.

It was found by a question about what the numbers mean, not by a check, which is the actual
finding: no check verifies that the series the public status page reads are alive. Tracked as
BACKLOG T19.

## Queries

```
sum:clobber.fsync_seconds.bucket{*} by {upper_bound}.as_count()     scalar, 12h
sum:clobber.ack_seconds.bucket{*} by {upper_bound}.as_count()       scalar, 12h
avg:clobber.fsync_seconds.avg{*} / avg:clobber.fsync_seconds.p99{*} hourly, 18h
avg:clobber.projection_lag_seconds{*}.rollup(avg,600)               24h
max:clobber.projection_lag_seconds{*}.rollup(max,600)               24h
max:clobber.projection_lag_seconds{*}.rollup(max,1800)              7d
avg:clobber.journal_seq{*} minus avg:clobber.shipped_seq{*}         24h
sum:clobber.commands.count{*}.as_count().rollup(sum,1800)           24h
max:clobber.invariant_last_check_duration_seconds{*}                24h
service:clobberd "retention"                                        logs, 6h
```
