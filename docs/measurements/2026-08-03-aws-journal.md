# The journal on target hardware, measured: gp3 fails the gate, NVMe clears it with an asterisk

2026-08-03. Executes the plan in DECISIONS.md "Re-measuring the journal on target hardware". Both
invocations from the plan, run unmodified, on the two instance shapes the plan names. Raw outputs
in `raw/` beside this file.

Boxes: us-east-1, Amazon Linux 2023, kernel 6.12.94, ext4 with defaults, Go 1.24.1, both 2 vCPU
to match the M1 gate wording.

1. **m7g.large + separate 25 GiB gp3 data volume** (3000 IOPS, 125 MB/s, the defaults): the
   hosting ladder's stated shared-cell shape, the pass/fail case.
2. **im4gn.large, local NVMe instance store** (Graviton2, 937 GB): the headroom case.

All writes landed on the data disk (TMPDIR on the mounted volume). Total cost: both instances ran
about 20 minutes, roughly $0.10 to 0.15; every resource was deleted the same hour, verification at
the end of this file.

## BenchmarkAppend: per-command cost and the batching curve

Milliseconds per command at k concurrent writers, with b(k) = c(1)/c(k) the effective batching:

| k | laptop APFS | m7g + gp3 | im4gn NVMe | b laptop | b gp3 | b NVMe |
| --- | --- | --- | --- | --- | --- | --- |
| 1 | 3.974 | 2.331 | 0.285 | 1 | 1 | 1 |
| 2 | 2.743 | 2.221 | 0.258 | 1.4 | 1.0 | 1.1 |
| 8 | 0.928 | 0.665 | 0.164 | 4.3 | 3.5 | 1.7 |
| 32 | 0.286 | 0.324 | 0.076 | 13.9 | 7.2 | 3.8 |
| 64 | 0.212 | 0.359 | 0.047 | 18.7 | 6.5 | 6.1 |
| 128 | 0.160 | 0.336 | 0.033 | 24.8 | 6.9 | 8.6 |

The laptop column is the 2026-08-02 sweep from the fundamentals work, for reference.

## TestPerfReport, journal section (end to end through the journal)

| | laptop APFS | m7g + gp3 | im4gn NVMe |
| --- | --- | --- | --- |
| 1 writer, throughput | 290/s | 378/s | 4,427/s |
| 1 writer, p50 / p99 | 3.07ms / 6.07ms | 2.65ms / 2.92ms | 0.129ms / 0.288ms |
| 1 writer, p999 | | 3.84ms | 16.97ms |
| 8 writers, throughput | 1,192/s | 1,542/s | 6,061/s |
| 64 writers, throughput | 4,715/s | 2,434/s | 22,351/s |
| 64 writers, p99 | 32.0ms | 69.3ms | 18.9ms |

Recovery (snapshot + verified replay), which is CPU rather than disk:

| | m7g (Graviton3) | im4gn (Graviton2) |
| --- | --- | --- |
| snapshot write, 100k resting | 69.6ms | 112.3ms |
| snapshot restore | 85.6ms | 149.0ms |
| replay, matching flow | 389,433/s | 233,215/s |

Replay at 389k/s on 2 vCPU puts ten million commands of real flow at about 26 seconds, still well
inside the Dedicated two minute RTO.

## Verdicts, in the plan's own terms

**1. gp3 fails the M1 gate, and worse than predicted.** The plan's pass condition was fsync at or
under 1.0ms optimistically, 0.36ms conservatively. Measured serial fsync on gp3 is 2.3ms, more
than double the vendor figure the storage table used, and batching STOPS at about 7x past 32
writers, so the end-to-end journal tops out near 2,434 commands/s with a p99 of 69ms. That is a
quarter of the gate's 10,000/s with fourteen times its latency budget. Not close, not tunable
from here. Consequences, per the plan: the hosting ladder's latency-bearing cells need NVMe, the
ROADMAP storage table's gp3 row is corrected to the measured number, and "ordinary EBS is about
one and a half times a national exchange" comes out of the scaling ladder.

**2. NVMe clears the gate's throughput with 2.2x headroom, and single-writer durable acks are
sub-millisecond.** 22,351 commands/s at 64 writers against a 10,000/s gate; one writer sees p50
0.13ms, p99 0.29ms for a durable ack, which makes the contract's "single digit milliseconds"
an undersell at low concurrency, in the permitted direction.

**3. The asterisk: a periodic stall of about 17ms, visible on NVMe, that lands exactly where the
gate looks.** Single-writer p999 on NVMe is 16.97ms against a p50 of 0.13ms: roughly one append
in a thousand pays a hundredfold penalty, and at 8-plus writers that stall surfaces as the p99
(18ms). If it stood, the gate's p99 under 5ms at 10,000/s would fail on latency while passing
on throughput. Suspects, none confirmed: ext4 journal commit behaviour, the device's cache flush
under accumulated dirty data, or our own segment rotation (a fresh segment plus directory fsync).
The gp3 box does not show it at one writer (its every fsync is already milliseconds, which would
hide it). Next measurement, cheap: rerun with XFS, and instrument the journal's rotation path.
Until then the gate on NVMe is throughput-proven, latency-unproven.

**4. The falling batching exponent was not an APFS artifact.** The fundamentals left open whether
the exponent collapse near k=64 was the filesystem or our append mutex. gp3 answers half: its
batching saturates harder and earlier (7x at k=32, flat after) on a completely different storage
stack, so the mechanism is not APFS-specific. NVMe keeps gaining through k=128 (8.6x) but from a
fsync so fast that batches stay small. The mutex question from "The group commit ceiling is not
the device, or not only" is still open and now has a box shape where it can be separated: on NVMe
the device does not saturate first.

**5. What was NOT measured.** The closed-loop harness saturates its writers, so latency at k=64
includes queueing the gate's open-loop arrival would not see; the gate must be measured as 10,000/s
arrivals against the full gateway path when M1 exists. One run per box, one AZ, defaults ext4;
io2 was not measured (the plan did not ask), and the profiler pass on the NVMe box was skipped to
keep the boxes short-lived.

## Teardown verification

All resources were tagged Project=clobber-perf and destroyed the same hour. Verification output,
pasted from the teardown run:

    -- non-terminated instances tagged clobber-perf (must be empty):
    (empty)
    -- volumes tagged clobber-perf (must be empty):
    (empty)
    -- security group clobber-perf-20260803 (must error NotFound):
    InvalidGroup.NotFound
    -- key pair clobber-perf-20260803 (must error NotFound):
    InvalidKeyPair.NotFound

**All resources deleted, verified.** One permanent, free change: us-east-1 had no default VPC (the
account's only VPC had no subnets), so the standard default VPC was recreated
(vpc-0e0c2a45052285e0f) and kept; it costs nothing and the sandbox cell will want it.
