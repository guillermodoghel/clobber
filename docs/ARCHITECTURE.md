# ARCHITECTURE.md

Where everything lives: a tenant, the engine, memory, disk, the binary, the machine.

This is the map you want when somebody asks "so where does the customer's money actually sit" or
"what happens when that box dies". It describes what is built today, and says so when it describes
something that is not.

Last full pass: 2026-08-03, after the pre-M1 decisions (regional projection database, the group
commit window, the storage re-measurement plan). The build-status claims in it (sections 2, 2b, 3,
6, 9 and 10) were re-checked against the code on 2026-08-30, because most of them had been wrong
for weeks: the file said the gateway did not exist while the gateway was serving. Where this
document and DECISIONS.md disagree, DECISIONS.md is right and this file has a bug.

---

## The one paragraph version

One tenant is one environment. It lives entirely inside one cell. A cell is one machine running one
process running one goroutine that owns all the state in memory, writing every command to a log on
a local disk before acting on it. Nothing on the write path is shared between cells; the one shared
thing per region is the read side, a regional Postgres that cells project history into, off the ack
path. When the machine dies, another one replays the log and is in the same state, because the
engine is deterministic.

Everything below is that sentence with the details filled in.

---

## 1. The nesting: organisation to order

```
Organisation            the billing and team entity, one Stripe customer
  Project               a customer product, "my prediction app"
    Environment         EXACTLY ONE TENANT. sandbox | production | staging
      Market            a book, with its own sequence of events
        Order           one instruction from one account
```

The line that matters is **Environment**. It is the unit of everything operational: API keys,
limits, migration, billing meters, and isolation. A tenant is an environment and an environment is
a tenant; the two words mean the same thing and the code says `tenant`.

Accounts hang off the environment rather than the market, because one end user usually trades in
several markets and has one balance per currency across all of them.

Organisations, projects and the dashboard roles are the control plane's business (M5). The engine
knows nothing about them: it sees a `tenant_id` and takes it as given.

## 2. How a tenant is isolated

**Tenant is the first field of every key.** Balances are keyed
`(tenant, account, asset)`. Markets, accounts and orders are all inside a per tenant map. A lookup
starts from the tenant, so a command carrying an identifier that belongs to somebody else does not
fail a check, it simply does not resolve.

That distinction is the whole design. A check can be forgotten in one code path out of thirty. A
key structure cannot be forgotten, because there is no way to express the lookup without it.

Cross tenant access answers `not_found`, never `forbidden`. Telling a caller that an object exists
but is not theirs confirms its existence, which is the leak the boundary exists to prevent.

**Resource isolation is built as of 2026-08-02, with one named residual.** Commands enter per
tenant queues drained by weighted fair queueing under a plan rate budget (`gateway.Scheduler`),
and per plan admission caps bound what a tenant can hold: markets, accounts, open orders, open
orders per market. What one tenant can still do to another is drive the process's allocation
rate, because one heap means collection pauses are shared; the measured size of that residual is
in section 2b. The circuit breaker that halts a pathological market (M5.3, built 2026-08-16,
`gateway/breaker.go`) and the capacity gauge that notices a cell filling up (M5.4, built
2026-08-28, published on `/healthz` and scraped by the control plane) are **both built**.

## 2b. Isolation, honestly: four kinds, all four built, one residual

"Does one customer affect another" has four separate answers, and conflating them is how a shared
cell gets sold as something it is not.

| Kind | Question it answers | Today |
| --- | --- | --- |
| **Data** | can one tenant read or move another's value? | **built**: no |
| **Physical** | can one tenant be alone on a machine? | **built**: every paid environment is alone on its cell |
| **CPU and latency** | does one tenant's traffic slow another down? | **built** 2026-08-02: per tenant queues; a GC residual remains, measured below |
| **Memory** | can one tenant exhaust another's memory? | **built** 2026-08-02: per plan admission caps |

**Data isolation is structural and it is done.** Tenant is the first field of every key, so a lookup
cannot reach outside its tenant even by mistake. Nothing on this page weakens that: no measurement
below involves one tenant seeing another's balances, only one tenant delaying another.

**Physical isolation exists and it is the product.** A paid cell holds one tenant: since 2026-09-06
every paid plan is one environment on its own box. That is the ladder's whole proposition, and it
needs no new mechanism: it is the same binary with one tenant routed to it.

**CPU isolation was the bad number, fixed 2026-08-02.** Commands used to enter one queue drained
in arrival order, so a flooding tenant put its commands in front of everyone else's, and what a
neighbour felt was the wait, not the matching. Fixed by `gateway.Scheduler`: one queue per tenant, drained by deficit round robin, with
a plan rate budget deciding precedence between them. The engine stays a single goroutine consuming
one totally ordered stream, because that is what the book and the journal rest on. What changed is
who gets to enter it.

| quiet tenant's p99 | shared queue | per tenant queues |
| --- | --- | --- |
| Alone on the cell | 6.6 us | 7.4 us |
| Neighbour at 20x its plan rate | 6.6 us | 7.5 us |
| Neighbour flooding unpaced | 4.0 ms | 72 us |

The middle row is the M5.3 gate, and it is green at +2% against an allowance of 10%. It also shows
something the gate's authors did not intend: **the shared queue passes it too**, because 20x of a
500 orders/sec plan is around one percent of an engine that matches 849,000 commands a second on
a real matching flow. The bottom row is the one that separates them, and it is a flood no plan
permits and no network could deliver.

The residual in that bottom row, 885% above a quiet cell, is not queue position. It is garbage
collection: the neighbour's command rate drives the engine's allocation rate, and a pause does not
care whose command caused it. What bounds it is the per plan admission caps (built 2026-08-02)
and the journal, which in a real cell limits a neighbour to thousands of commands a second rather
than the million a second this harness allows.

`difftest/fairness_test.go` holds the measurement and asserts both halves: the gate as written, and
a requirement that per tenant queues be at least ten times better than the shared queue under the
unpaced flood. The comparison is kept as a ratio rather than a threshold, and the shared queue is
kept in the test as a control, so that the test can still fail if the mechanism is removed.

**Memory is bounded per tenant, not per cell.** One heap, and until 2026-08-02 no caps at all: a
single tenant created 5,000 markets and 5,000 accounts unopposed. There are now per plan caps
checked at admission, so no one tenant can take the cell.

	                          Sandbox        Basic              Pro
	markets                        20        1,000    per environment
	accounts                    1,000      250,000    per environment
	open orders                 5,000      500,000    per environment
	open orders in one market   2,000      250,000    per environment

The presets live in `engine/limits.go`; an environment enforces its own `limits` object, which the
admin API and the dashboard expose, and that object is the only place a current number is true. Which
this table proved on 2026-09-14: Basic's column still held the pre 2026-09-06 numbers (200 /
100,000 / 50,000), here and in KNOWN-ISSUES.md and in the dashboard's own copy.
Pro's column carries no published figure and never the word unlimited (2026-09-08, CLO-207): the
caps are the ceiling that keeps one runaway market from taking the box, and the circuit breaker
fires on the open-order one, so they are sized to the machine rather than sold by the unit.

What that buys is a knowable worst case per tenant. It does not make the cell's total equal to
tenants times cap: a shared cell is oversubscribed on the expectation that tenants look like the
measured profile (6.5 MiB) rather than like the ceiling. Catching that expectation being violated
is the capacity gauge in M5.4, built 2026-08-28: the cell publishes ingress queue depth, fsync
batch saturation, memory headroom and the quiet tenants' p99 ack latency on `/healthz`, and the
control plane scrapes every registered cell every 5 seconds.

### What follows from this

The honest description of a shared cell today: **tenants cannot touch each other's money, and they
can no longer take each other's latency by queueing ahead.** What one tenant can still do is make
the process allocate, and collection pauses are shared.

The fix was never to make the engine concurrent, which would destroy the total ordering everything
else depends on. It is to be fair about who gets into the queue, and to bound what a tenant can
hold. Of the four parts CLAUDE.md M5.3 specifies, the ingress queues, the per tenant rate budget
and the admission caps are built. The circuit breaker is not, and neither is the capacity gauge
that would tell an operator a cell is filling up.

## 3. The cell: one process, one machine

A **cell** is the unit of deployment and the unit of blast radius:

```
   one EC2 instance
   └── one clobberd process
       ├── gateway      HTTP in, decimal strings to integers, auth   [M1, built 2026-08-05]
       ├── journal      append only log, group commit, fsync
       ├── engine       ONE goroutine, all state in memory
       ├── feed         WebSocket fan out                            [M2, built 2026-08-07]
       └── store        the PROJECTOR: tails the journal, writes     [built 2026-08-07]
                        the regional Postgres (section 7b)
```

Postgres itself is not in the cell. What lives in the process is the projector; the database it
writes is regional and shared by the region's cells, decided 2026-08-03 (section 7b).

One binary, `clobberd`. Not microservices: the engine has to be a single writer to keep total
ordering, and putting a network hop between it and the log would add latency to the one path where
latency is the product.

**Cells are shared nothing on the write path.** No cell talks to another. No shared cache, no
distributed lock, and nothing any other cell does can touch this cell's journal, engine or acks.
Capacity is added by adding cells, so the blast radius of a write path failure stays the size of
one cell no matter how large the fleet gets. The one deliberate exception is the read side: cells
in a region project history into one regional Postgres (section 7b), which can delay or lose
**reads** for the region and can never touch trading.

A tenant lives on exactly one cell at a time. It can move (section 8), but it is never in two
places.

## 4. Inside the process: what is in memory

The engine is one goroutine and everything it owns is plain Go maps and slices. No mutexes, no
atomics, no concurrent access, because there is only ever one thing touching it.

```
State
├── ledger                       every balance, keyed (tenant, account, asset)
│                                {Total, Held}; Available is computed, never stored
└── tenants[tenant]
    ├── accounts                 id, customer reference, created at
    ├── markets[id]
    │   ├── parameters           tick, lot, scale, price range, fees
    │   ├── seq                  this market's event sequence
    │   └── book                 two sides, sorted price levels, FIFO queue per level
    ├── orders                   every order ever placed, terminal ones included
    └── seq                      sequence for events that belong to no market
```

Three things about this are worth knowing:

**Positions are ledger balances, not a table.** A position is an asset like a currency is, so
settlement is an ordinary double entry transfer rather than a special case, and one conservation
rule covers money and contracts together.

**The escrow account is where collateral sits.** Every market has one, `sys:escrow:<market>`, and
it holds exactly the full contract value per open contract. Customer money that has been committed
to a trade lives there rather than in the buyer's or the seller's balance, which is what makes
"the venue can always pay the winners" a checkable statement rather than a policy.

**`Available` is computed as `Total - Held`, never stored.** A stored available is a number that
can drift from the two that define it.

### The measured numbers

| | |
| --- | --- |
| Memory per resting order | 242 bytes of live heap, about 410 resident, so roughly 390 MiB per million |
| Memory per funded account | 294 bytes |
| Finished order window, per tenant | 10,000 orders, about 2.4 MiB |
| Growth per command in steady state | zero |
| Snapshot of 100,000 resting orders | 5.6 MiB |

The fourth row used to read 207 bytes and was the most expensive defect in the system: the engine
kept every order it had ever seen, so memory grew with traffic rather than with the book, which put
a clock on every cell.

Finished orders now live in a bounded window and the oldest are evicted. **Eviction is part of
deterministic state**, driven by how many orders have finished rather than by elapsed time or
memory pressure, and the queue is carried in snapshots, because a restored cell that evicted
different orders than the one it replaced would diverge silently. What it costs is that a finished
order stops being answerable once ten thousand more have finished, which the gateway covers by
reading from the projection instead.

## 5. Disk: the log is the truth

```
<journal dir>/                        -journal; /data/clobber/journal on sandbox-1
├── 00000000000000000001.jrnl         one segment per 64 MiB
├── 00000000000000104857.jrnl         named for its first sequence
├── ...
├── snapshots/
│   └── 00000000000000104857.snap     state as of that sequence
└── sealed-bv<N>/                     the previous behaviour version's segments, after an upgrade
```

The bytes, the write path and the failure cases are walked end to end in `docs/journal-lifecycle.md`.

**Every command is written and fsynced before the engine acts on it.** An acknowledgement means the
command is durable, full stop. That is what lets recovery be simple: the last acknowledged command
is the last one in the log, so there is never a question of what the customer was told versus what
survived.

Each record carries its length and a CRC32C. Each snapshot carries a CRC over its body **and** the
ledger hash it was written at, which catch different things: the checksum catches a bad disk, and
the hash catches a bug in our own encoder, because a field written one way and read back another
produces a perfectly intact file that decodes into different money.

**The fsync is the entire performance story, so the storage choice is the sizing decision.**
Measured here: fsync p50 of 3.93 ms on the development laptop, and 4,715 commands a second through
the journal with sixty four writers in flight (`make perf`, rebuilt harness). Those agree with
`throughput = batch / fsync latency` at a batch of about twenty, which makes the model useful for
sizing: pick the storage, divide.

All three AWS options are measured now (2026-08-03, 2 vCPU boxes, full tables in
`docs/measurements/2026-08-03-aws-journal.md` and `2026-08-03-aws-io2.md`):

| storage | fsync serial | 64 writers | 64-writer p99 | survives the instance |
| --- | --- | --- | --- | --- |
| laptop, APFS | 3.9 ms | 4,715/s | 32 ms | n/a |
| EBS gp3 | 2.3 ms | 2,434/s | 69 ms | yes |
| EBS io2 Block Express | 0.88 ms | 6,942/s | 24 ms | yes, and p999 1.45 ms at 1 writer |
| local NVMe (im4gn) | 0.29 ms | 22,351/s | 19 ms | **no**, and a ~17 ms stall at p999 |

The last column is the reliability story and the composition is the point: no single disk is
fast, survives the instance, and reaches exchange-scale throughput at once. What resolves it is
the assignment in DECISIONS.md ("Storage per tier is a founder cost call", 2026-08-03), whose
rule is that no storage-derived promise is published unless measured on the tier's own disk.

The assignment itself is the 2026-09-06 ladder, with the 2026-09-08 founder call keeping Pro on
NVMe after evaluating io2 and rejecting it:

- **Sandbox and Basic: gp3**, on the t4g.medium box. Plan rates (50/s and 250/s) sit far under
  the 2,434/s ceiling, the volume survives the instance (RPO 0), and both plans sell uptime and
  correctness, never a latency number: gp3's p99 at load is tens of milliseconds and no sentence
  anywhere may pretend otherwise.
- **Pro: local NVMe on an im4gn.2xlarge**, whose 22,351/s comes inside the instance price, which
  is why the plan's 5,000/s cap has room for snapshots, shipping and a deploy. NVMe dies with its
  machine, so a Pro cell keeps a journal shadow on an EBS volume of the same box (CLO-190/191),
  and **no latency number is published on NVMe** until the ~17 ms p999 stall is explained.
- **io2 is Pro's option on request, not the default.** It is where the single digit ms p99 was
  measured (1.43 ms at 500/s, 4.5 ms at 3,880/s) and it carries a 2,000/s cap. The reason it is
  not the default is arithmetic: 6,942/s at 10,000 provisioned IOPS, about $650/month on top of
  the box, against 22,351/s already paid for.

APFS is the outlier at the slow end because it performs a full barrier on fsync, which is the
safest possible behaviour and the most expensive. That makes the laptop a useful worst case: a
number measured here is a number that gets better everywhere else.

**Group commit, with no timer.** A writer appends its bytes, then queues behind whoever is
currently syncing; that writer flushes everything buffered and everyone behind finds their bytes
already on disk:

```
writer 1  append──fsync━━━━━━━━━━━┓ (flushes itself)
writer 2      append──wait........┃━━ done   } arrived during writer 1's fsync,
writer 3         append──wait.....┃━━ done   } flushed together by whoever is
writer 4            append──wait..┃━━ done   } first onto the sync lock
                                  ▲
                    one fsync covers the whole batch
```

There is no window constant and no flush goroutine: the batch is whatever arrived during the
in-flight fsync, so the effective window is one fsync latency, set by the storage. At low load a
lone writer syncs immediately (zero added delay); at high load the window is the smallest one
that can exist, because a device flush in flight cannot be preempted. CLAUDE.md used to specify
"max 5ms window"; the contract wording was corrected to this, not the code (DECISIONS 2026-08-03).

Measured on the laptop, the sweep to 128 writers: 3.97 ms per command serial, 0.93 at eight,
0.29 at thirty two, 0.21 at sixty four, 0.16 at 128, where it saturates. One caveat the sweep
exposed: the effective batch grows sublinearly and its exponent falls from 0.85 to 0.42 above 32
writers, and whether that is the device or our own append mutex is an open question worth ten
minutes of profiling on real hardware (DECISIONS, "The group commit ceiling is not the device").

**Recovery.** On start, the last segment is scanned; a record that fails its length or checksum is
a torn write from the crash, so the file is truncated there and the log continues from the last
intact record. A failure anywhere earlier is a bad disk rather than a crash, and replay refuses
outright: delivering the commands either side of a hole and reporting success would bring a cell
back with somebody's orders missing and nobody told.

**Startup path:** load the newest snapshot, replay every command after its sequence, start serving.
Replay runs at about 693,000 commands a second on real matching flow, with the restored state
verified against the original by ledger hash, so a log of ten million commands comes back in
about fifteen seconds. (The 2.2 million figure this document used to quote was measured against a
log that reconstructed nothing; see DECISIONS, "The harness rebuilt".)

**Snapshot cadence** (decided 2026-08-04): every 10 million commands, or every hour if any
commands arrived since the last snapshot, whichever comes first. 10M commands replay in about 26
seconds on 2 vCPU, which is what keeps every RTO in section 7c arithmetic rather than hope; a Pro cell at its 5,000/s plan rate reaches 10M in about 33 minutes, so the two
triggers converge under maximum load by construction.

**Shipping to object storage** (designed 2026-08-04, built at M4): the disk survives the
instance, S3 survives the AZ, and the replicated bucket survives the region. Three flows, all
off the ack path:

- A rotated segment is immutable and ships the moment it closes.
- The active segment ships as tail chunks: every 5 seconds, only if new bytes exist, the delta
  since the last chunk is uploaded, cut at the last complete record boundary (the length prefix
  and CRC32C make the cut exact). Restore concatenates chunks into a valid journal prefix and
  the torn-tail scanner above handles the result with zero new logic.
- A snapshot ships the moment it is written.

Everything is SSE plus object lock; retention is 30 days or until covered by two shipped
snapshots, whichever is longer. The bucket stays in one region: universal cross-region
replication was designed on 2026-08-04 and dropped on 2026-08-30, so region death is total loss
until a contract buys the cross-region add-on (DECISIONS, 2026-09-08). The arithmetic that matters:
everything acked more than one cadence plus one upload ago is in S3, so the AZ-death RPO target
is 10 seconds, twice the cadence as margin. The number is published only after M4 measures
ack-to-S3-durable lag on each tier's disk. Full decisions: DECISIONS.md, "the meteorite
session", 2026-08-04.

## 6. The executable

One static Go binary, `clobberd`. No runtime dependencies beyond the standard library in the engine
and the journal.

```
clobberd                     a cell: gateway, journal, engine, feed
clobberd -all-in-one         router + cell + control plane in one       [M5, built 2026-08-28]
                             process, for local development and the
                             self hosted demo
clobberd -mode controlplane  the control plane alone (controlplane/)    [M5, built 2026-08-28]
clobber-router               stateless TLS and routing tier             [M5, built 2026-08-28]
```

The `-all-in-one` flag matters for a reason that is not obvious: the demo is a flag, not a fork.
The same binaries run in both topologies, so there is no second code path that only the demo
exercises and nobody tests.

Build tags:

- **release** (default): the invariant checker runs after each snapshot. That bounds how far a
  corrupt state can travel without putting an O(balances) walk on the acknowledgement path.
- **debug**: the invariant checker runs after **every command**. This is how every test runs, and
  it is the single most valuable thing in the suite.

## 7. The machine

```
                          clients
                             │  TLS
                    ┌────────▼────────┐
                    │ clobber-router  │  stateless, any router serves any tenant   [M5]
                    │  key -> tenant  │
                    │  tenant -> cell │
                    └────────┬────────┘
                             │  mTLS, private network
        ┌────────────────────┼────────────────────┐
        ▼                    ▼                    ▼
   ┌─────────┐          ┌─────────┐          ┌─────────┐
   │ cell A  │          │ cell B  │          │ cell C  │
   │ shared  │          │ shared  │          │  paid   │
   │ many    │          │ many    │          │ ONE     │
   │ tenants │          │ tenants │          │ tenant  │
   └────┬────┘          └────┬────┘          └────┬────┘
        │ data volume         │ data volume        │ data volume
        ▼                    ▼                    ▼
    journal+snapshots    journal+snapshots    journal+snapshots
        │        │           │        │           │        │
        │        └───────────┼──► S3, encrypted, object lock (one region)  [M4]
        │                    │                    │
        │ projector          │ projector          │ projector      [M1]
        ▼                    ▼                    ▼
   ┌──────────────────────────────────────────────────────┐
   │ regional Postgres: orders, fills, ledger history     │
   │ one per region, async, never on the ack path         │
   └──────────────────────────────────────────────────────┘
```

**The instance.** ARM (Graviton) is the intended family: this workload is single core bound on the
engine goroutine and Graviton has good single core performance per dollar. **The storage is
decided per plan** (2026-08-03 and 2026-09-06, measured, see the table in section 5): the sandbox
cell and Basic cells run a gp3 data volume, Pro cells local NVMe, with io2 as Pro's option on request. Every EBS volume is
separate from the root volume and never deleted on termination, so the cell is disposable and its
disk is not, and the ASG re-attaches it on replacement. A Pro cell is the one shape where the data
disk dies with the machine, which is why it keeps a journal shadow on an EBS volume of the same
box: there the disposable thing is the whole box, and what an acked command survives on is the
shadow and the shipped copy behind it.

Autoscaling group with min and max both one, which sounds pointless and is not: it makes the
instance self healing without ever running two, and running two would be catastrophic, since two
processes appending to one log destroy the total ordering everything else depends on.

**A paid cell** runs one tenant, which is what every paid plan sells: isolation is physical rather
than logical, so noisy neighbours cannot exist and the blast radius is one customer.

**The standby** (not built) follows the primary by consuming its journal and replaying, so it is
in the same state by construction rather than by reconciliation. The one thing it must never do
is write, because two writers on one log is the failure that cannot be recovered from. The plan
of record makes that structural instead of a lock: the gateway/engine split (CLO-98,
docs/gateway-engine-split.md, decided 2026-09-03) leaves the gateway as the journal's only writer
and every engine a pure reader, so a warm follower is a second engine on the same box tailing the
same directory read-only, and handover is the gateway switching its socket once the follower has
reached the exact seq the old engine stopped at. No fence exists and none is needed. Across boxes
the standby waits for the journal hub, and whatever that failover looks like, the 2026-09-01 rule
holds: the old writer releases, or the deploy aborts, never a timeout that promotes (DECISIONS.md,
"Un deploy sin downtime es la migracion, y lo que falta es retener en el router"). An earlier
version of this paragraph described a lease renewed every 15 seconds and a challenger promoting
after 60 seconds of silence: nothing of it was built (verified 2026-09-02: no lock file, no
renewal loop, no TTL in `journal/` or `cmd/clobberd/`), and it was exactly the timeout the rule
forbids. What does exist is the epoch in the shipping bucket (`journal/ship`, `claimEpoch`): a
process claims the next epoch once, at startup, with a conditional write (decided 2026-08-04,
replacing the DynamoDB lock: same primitive on every cloud, one less service), and ships under
that prefix, so a superseded process's late uploads land in a dead epoch and restore ignores them
by construction. That fences the bucket, not the directory. The lease records the holder and the
engine behaviour version.
On EBS tiers (gp3, io2) the standby's job is RTO: the volume already survives the
instance, so the standby buys recovery time, not durability. On an NVMe cell it would be the
durability story itself: the local disk dies with the instance, so the stream to the standby
(async, RPO 0-2s) or its sync variant (RPO 0, one cross-AZ round trip added to the ack) is what
an acked command survives on.

**Postgres** holds the query side projections, rebuilt from the event stream. It is never
authoritative. Any drift between a projection and engine state is a bug in the projector, fixed by
rebuilding, never by patching a row. Where it lives and why is section 7b.

## 7b. The query side: one projection database per region

Decided 2026-08-03, before `store/` exists, because it is cheap to decide now and expensive to
reverse later. Full failure-mode comparison in DECISIONS.md, "The projection database is
regional"; this is the map version.

```
                        region us-east-1
   ┌───────────┐      ┌───────────┐      ┌───────────┐
   │  cell A   │      │  cell B   │      │  cell C   │
   │  journal  │      │  journal  │      │  journal  │   the write path:
   │  engine   │      │  engine   │      │  engine   │   still shared nothing
   └─────┬─────┘      └─────┬─────┘      └─────┬─────┘
         │ projector        │ projector        │ projector
         │ (tails its OWN journal segments, never the
         │  engine's channel; can lag or die, engine
         │  cannot notice)
         ▼                  ▼                  ▼
   ┌─────────────────────────────────────────────────┐
   │        regional Postgres (managed, HA)          │
   │  every key leads with tenant_id                 │
   │  every write: idempotent upsert keyed by        │
   │  (tenant_id, market, seq) or (tenant_id, tseq)  │
   └─────────────────────────────────────────────────┘
         ▲
         │ GET /orders, /fills, /ledger, history      [M1]
```

**Why regional and not per cell, in one number.** Engine state migrates in a snapshot (5.6 MiB,
about 100ms per 100,000 resting orders). A tenant's history does not: rebuilding it on a target
cell means re-projecting every event the tenant ever produced, estimated at 10 to 15 minutes for
a year-old paying tenant, growing with age, against a 60 second halt budget. With a regional
database an intra-region move changes nothing on the read path, which is the entire caseload of
the rebalancer.

**What each failure does:**

| Failure | Write path | Read path |
| --- | --- | --- |
| Cell loses the database | unaffected, keeps acking | that cell's history reads go stale, visibly |
| Projector down or behind | unaffected, by construction | stale; catches up from its own journal segments |
| Regional database down | every cell keeps trading | **every cell in the region** loses history reads |
| Cell dies | standby replays the journal | nothing: history was never on the cell |

The third row is the price, named: "shared nothing between cells" is true of the write path and
false of the read path, deliberately. The failure it buys out of (a migration that loses the
customer's history) is worse than the one it accepts (a regional read outage with trading
unaffected).

**Why several writers cannot corrupt it.** In steady state exactly one cell emits a given
tenant's events (single home), and those events carry a total order (per market seq, per tenant
seq for events with no market). The only real overlap is during a migration, when the source
projector drains its tail while the target starts; idempotent seq-keyed upserts make the
interleaving harmless without any cross-cell coordination.

**The projector's contract**, fixed before the code exists: journal-anchored (never the engine's
event channel, so backpressure cannot reach the engine and its backlog is a disk that already
exists), idempotent by seq, schema partitioned by tenant_id first, lag exported as a metric whose
SLO gates migrations, and rebuild-from-segments built and drilled anyway because it is the
database-loss recovery path.

The all-in-one demo runs the degenerate case: a one-cell region with Postgres beside the process.
Same binaries, same projector, per the packaging rule.

**Feed relays, the shape** (documented 2026-08-04; built when metrics demand it, Phase 5). The
live-feed equivalent of the projector: a relay is a stateless process that consumes a cell's WS
feed exactly as any client does (snapshot, then deltas, resync on gap, the M2 protocol with the
M2 test client as the reference implementation) and fans it out to its own connections. Because
a relay is a client, it can never backpressure the engine, relays can stack per region behind
anycast, and the ceiling is horizontal. Plan connection caps (5/50/500) apply at the cell;
capacity beyond them is relays, already priced as a Pro add-on.

## 7c. What survives what, and where it runs

The complete failure-domain ladder, decided 2026-08-04 (DECISIONS, "the meteorite session").
This table is the canonical grid: the pricing page and the public reliability page render from
it, and it is staged honestly between what exists today and what M4 delivers. One physical fact
frames it: io2's 99.999% durability is an intra-AZ figure. The disk survives its instance; it
does not survive the datacenter. What survives the datacenter is the shipped copy. Nothing
survives the region by default: the bucket is not replicated, and cross-region is an add-on a
contract buys, not a floor.

**Today.** Re-verified against AWS and the code on 2026-08-30, because the grid below had drifted
into naming two mechanisms that are not running and omitting the one that is. The heading used to
say "pre-M4"; M4's shipping half has been live since 2026-08-16, so the split is no longer clean.

| Domain | Mechanism | RPO | RTO | Tiers |
| --- | --- | --- | --- | --- |
| Process death | journal + replay (built, crash-tested) | 0 | seconds | all |
| Instance death | EBS survives the instance and reattaches, then replay. By hand today: **there is no ASG** (checked 2026-08-30, zero auto scaling groups), so the reattach is a runbook step, not an automatic one | 0 | minutes, by hand | all |
| Disk or AZ death | **S3 shipping, live since 2026-08-16**, snapshot plus tail chunks on a 5 s cadence, restore drilled from a scratch machine the same day. **DLM is not on** (checked 2026-08-30, zero lifecycle policies), so the hourly volume snapshot this row used to name does not exist | measured 105 commands, about 4 s at sandbox rate (2026-08-26); the series is `clobber.journal_seq` minus `clobber.shipped_seq` | hours, runbook | all |
| Region death | nothing. **Verified 2026-08-30: the shipping bucket has no cross region replication**, no versioning, and no Object Lock; its lifecycle expires everything at 30 days | total loss | n/a | none |

Three of those four rows were wrong before this pass, and in the direction that flatters: the doc
credited durability to a DLM schedule and an ASG that were never created, while the mechanism that
does protect the cell, the shipped copy, appeared only in the M4 column. The bucket's missing
Object Lock is a promise this file makes two tables down and KNOWN-ISSUES 7 makes as well; it is
open, not done, and it is tracked in Linear rather than here.

**At M4 (shipping and standby built and drilled):**

| Domain | Mechanism | RPO | RTO | Tiers |
| --- | --- | --- | --- | --- |
| Process death | journal + replay | 0 | under 1 min | all |
| Instance death | EBS reattach on Basic; on Pro the NVMe dies with the box, so the journal shadow on an EBS volume of the same box (CLO-190/191) is what a fresh machine restores from; the standby add-on takes over instead | Basic 0; Pro at most one shadow cadence, 2 s target (5 s from the shipped copy until the shadow is drilled); 0 with the standby add-on | Basic minutes; Pro minutes, 2 min with the standby add-on | all |
| Disk or AZ death | S3 shipping; the Pro standby add-on in a second AZ | Basic <= 10 s target; Pro <= 10 s target, 0-2 s async with the standby add-on, 0 with sync replicas | Basic under 60 min runbook; Pro under 60 min, 2 min with the standby add-on | all |
| Region death | nothing by default: the shipping bucket stays in one region (decided 2026-08-30, and it stays that way until a customer's contract asks). The cross-region backup add-on buys the replication and the drilled restore for that customer | total loss by default; <= 15 min contractual (S3 RTC SLA) with the add-on | n/a by default; drilled <= 4 h with the add-on | add-on only, on Pro and Enterprise |

The SLA arithmetic that belongs next to the grid wherever it is published: 99.9% monthly is a
43 minute budget, so an AZ loss on shared probably burns the month's credit and the credit is
paid; that is the Basic deal, stated plainly. 99.99% is 4.4 minutes and is only survivable
with the standby, which is why Pro contracts that include the standby add-on before it is built carry
its RPO and RTO numbers as "effective on delivery, drill-verified".

**Cloud portability.** Every provider-shaped dependency has a 1:1 equivalent on the clouds a
Pro or Enterprise customer could demand, and since the fencing lease replaced DynamoDB there is no
AWS-only component left in the design:

| Concept | AWS | GCP | Azure | Alibaba |
| --- | --- | --- | --- | --- |
| Surviving volume + reattach | EBS + ASG min=max=1 | Persistent Disk + MIG size 1 | Managed Disk + VMSS capacity 1 | Cloud Disk + ESS group of 1 |
| Object store + WORM | S3 + Object Lock | GCS + Bucket Lock | Blob + immutable policy | OSS + WORM |
| Fencing lease | S3 conditional write | GCS generation match | Blob lease / If-Match | OSS conditional headers |
| Scheduled volume snapshots | DLM | snapshot schedules | Backup policies | auto snapshot policy |
| Cross-region copy | S3 CRR + RTC | dual-region / turbo replication | GRS / object replication | OSS cross-region replication |
| Managed Postgres | RDS | Cloud SQL | Flexible Server | RDS |

The posture is a documented seam, not an abstraction layer: that thin blob interface
(Put, Get, List, Delete, PutIfAbsent, PutIfMatch, SetRetention) is written, in `blob/`, with
exactly one driver, S3, plus an in-memory one for tests;
every other cloud is an engagement-sized driver, gated on a per-cloud measurement campaign
before any number is contracted (DECISIONS 2026-08-04).

## 8. Moving a tenant between cells

Because a tenant is single homed, growing a cell means moving tenants off it, and that has to be
safe enough to do routinely rather than as an incident.

```
halt the tenant's markets       no new orders; cancels still accepted
quiesce                         let in flight commands drain
snapshot at a known sequence    state plus the sequence it reflects
transfer to the target cell
replay on the target            snapshot, then any commands after it
compare state hashes            ── mismatch? abort, resume on the source, nothing moved
flip the routing table          routers drain to the old cell for 10s, then send to the new
resume                          market.opened webhook per market
```

The hash comparison is why this is safe: the target proves it is the source before anything is
switched, and the abort path leaves the tenant exactly where it was. Target is under sixty seconds
of halt for a tenant with fewer than a million open orders. **Not built** (M5.5).

Three things the procedure leans on, settled 2026-08-03 or flagged for M1:

- **The read path does not move.** The projection database is regional (section 7b), so history
  was never on the cell and the move cannot lose it. What the flip waits for is the source
  projector draining through the snapshot seq, sub-second at steady state and bounded by the
  projector lag SLO, which postpones a migration rather than letting it race.
- **A cross-region move is the one case where the query side travels**, by backfill from shipped
  journal segments with the old region serving reads until the new one catches up. It is a
  region change, operator-triggered, and was never inside the sixty second budget. The backfill
  reads the shipping bucket across regions, since the bucket is not replicated (section 7c);
  a customer who bought the cross-region add-on already has the segments in the destination
  region before the move begins.
- **The idempotency window must travel with the tenant** from the day the gateway exists: the
  contract promises 24 hours of replay, so a client retrying across the flip must get the
  recorded response, not a second order. Designed into the migration payload at M1, not
  retrofitted.

The measured pieces (snapshot, restore, replay, hash) say the halt is dominated by the ten second
router drain, not by state transfer: a million open orders is about 56 MiB and roughly a second
of snapshot plus restore.

## 8b. Sizing a cell, and the question of one enormous market

The obvious worry about single homing a tenant is what happens when one of its markets grows far
beyond the others: does the whole environment have to move to a machine sized for its largest book,
and is there a size where that stops working?

Measured, one market with everything resting:

| | |
| --- | --- |
| 2,000,000 resting orders | 496 MiB, so about 260 bytes each |
| 2 GiB holds | 8.3 million resting orders |
| 16 GiB holds | 66 million |
| 190 GiB holds | 785 million |

**A book is not what makes a cell large.** Two gigabytes already holds more resting orders than any
real venue carries; the busiest prediction markets run in the tens of thousands. Sizing a cell
around the book is sizing it around the wrong number.

**What used to make a cell large was the retained order defect, fixed 2026-08-01.** The engine
kept every order it had ever seen, 207 bytes per command forever, which put a clock on every cell
proportional to its memory divided by its traffic. Finished orders now live in a bounded window
of 10,000 per tenant (section 4), eviction is deterministic state carried in snapshots, and
steady-state growth per command is zero, so a cell's size is once again a function of what is
resting rather than of how long it has been trading. What the window costs is that a finished
order stops being answerable by the engine once ten thousand more finish, which is exactly what
the Postgres projection exists to cover (M1).

### Why one market cannot move on its own

Markets do not share a matching thread out of necessity, they share a **ledger**. An account holds
one balance per currency across the whole environment, so an account trading in two markets touches
the same balance from both. Splitting those markets across two cells would put one balance on two
machines, and keeping it correct would need a distributed transaction on the hot path, which is the
thing this architecture refuses in order to keep total ordering.

So the unit of migration is the tenant, and it will stay that way until there is a reason strong
enough to pay for the alternative.

### The escape hatch that already exists

If a customer genuinely has one market that deserves a machine of its own, it goes in **its own
environment**. An environment is a tenant, a tenant gets its own cell, and that cell can be any size
required. This needs no new engineering, because environments are already fully isolated.

The cost is real and worth stating: environments do not share accounts or balances, so the
customer's backend funds that environment separately and reconciles across the two. For a market
big enough to justify dedicated hardware, that is a small price. For anything smaller, the numbers
above say it will not come up.

### Many markets, which is the more common shape

The opposite worry is a customer with thousands of markets rather than one big one: a sports
platform with a market per game per outcome, or a venue that opens and resolves markets daily.
Measured:

| | |
| --- | --- |
| An empty market | about 500 bytes |
| 50,000 empty markets | 24 MiB |
| 10,000 markets holding 20 orders each | 61 MiB |
| Order latency at 100 markets | p50 1.2us |
| Order latency at 50,000 markets | p50 0.6us |

**Markets are close to free and they do not slow anything down.** Latency does not degrade with
market count at all, because finding a market is a map lookup: the numbers above move in the wrong
direction only because of measurement noise. The cost of a venue is in its orders, not in its
markets.

That is worth saying because the pricing ladder already took this position on instinct, refusing to
make markets the scarce resource and letting order volume do the work instead. The measurement says
the instinct was right.

One caveat with a number on it: **a resolved market is never dropped**, so it keeps its own few
hundred bytes plus its orders. Creating and resolving a thousand markets a day costs about 2.3 MiB
a day, 0.8 GiB a year. It is the retention class terminal orders were in before the bounded
window, fixable the same way when it matters, at a thousandth of the rate, so it is a note rather
than an alarm.

### A coupling that had to go

Looking for the limit turned one up, and it was not where expected. Settlement used to find the
positions in a market by walking the ledger, which meant sorting every balance of **every tenant on
the cell** on each settlement. One customer's settlement got slower as another customer's account
count grew.

Since the engine is a single goroutine, that time is charged to everybody, and settling one two
order market took 4.6 milliseconds once ten thousand accounts existed. No data crossed the tenant
boundary, but performance did, which makes it a real coupling in a design whose whole argument is
that a cell's tenants do not affect each other.

Fixed by walking the tenant's own accounts instead: 986 microseconds in the same conditions, and
independent of what any other tenant is doing. There is a test that pins the property rather than
the timing, because the timing will change and the scope must not.

What remains is proportional to the settling tenant's own account count, which is the right shape.
If that ever becomes the constraint, the next step is an index of positions per market, and the
reason not to build it yet is that it is incremental state, which is the category of thing this
engine has already been bitten by twice.

### The ambitious version, and why it is not built

CLAUDE.md describes a stage two design: a treasury shard owning balances, market shards owning
books, funds moving between them through the holds interface. It is a real design and it is
deliberately not built, because the measurements say vertical scaling covers the realistic range by
a wide margin now that the leak is gone.

The discipline that keeps it possible is enforced today: matching handlers never read global
balances, and every access to funds goes through the holds interface. That is what would let the
treasury move behind an interface later without rewriting the matching path.

## 9. Where a request goes

Every step below is built and serving: steps 2 to 9 since M1 and M2 (2026-08-05 and 2026-08-07),
step 1 since the router and the control plane landed on 2026-08-28. It is here because the rest of
the document only makes sense with the shape of the write path in view.

```
1  router      TLS, validate the API key against a signed cache, find the cell
2  gateway     authenticate, check the role, check idempotency
3  gateway     read the clock ONCE and stamp the command with it
4  gateway     parse decimal strings into scaled integers, ONCE
5  journal     append, fsync (group commit)      ← durable from here
6  engine      apply, produce events             ← state changes here
7  gateway     respond, so the ack already reflects fills from entry
8  feed        fan the events out to subscribers
9  store       projector tails the journal into the regional Postgres, async
```

Steps 3 and 4 are the reason the engine can be pure. The clock is read at the edge and travels **on**
the command, so the engine never reads time and a replay produces the same expiries as the original
run. Decimal conversion happens once at the same boundary, so no rounding decision is ever made
twice.

Step 5 before step 6 is the durability promise: nothing is acknowledged that is not already on
disk.

Step 9 is off the numbered path on purpose: the projector reads the journal, not the engine, so
steps 1 through 7 complete identically whether the query side is healthy, behind, or down
(section 7b).

## 10. What is built today

| | |
| --- | --- |
| Engine: markets, book, matching, ledger, settlement | **built** |
| Journal: append, group commit, rotation, recovery | **built** |
| Snapshots and replay | **built** |
| Ingress fairness: per tenant queues, plan rate budget | **built** (M5.3, pulled forward 2026-08-02) |
| Per plan admission caps, journaled `SetLimits` | **built** (M5.3, pulled forward 2026-08-02) |
| Gateway: HTTP, auth, idempotency, rate limits | **built** (M1, 2026-08-05) |
| WebSocket feed | **built** (M2, 2026-08-07) |
| Postgres projections | **built** (2026-08-07); regional placement, section 7b |
| Metrics, healthz, S3 journal shipping | **built** (M4: healthz 2026-08-06, Prometheus and shipping 2026-08-16) |
| Standby and failover | **not built** (M4); shipping cadence and snapshot cadence designed, sections 5 and 7c; cross-region is a paid add-on and not a universal floor (2026-08-30); the same-box warm follower is CLO-98, docs/gateway-engine-split.md |
| Router, control plane, dashboard | **built** (M5: dashboard since 2026-08-06, router and control plane 2026-08-28) |
| Circuit breaker, capacity gauge | **built** (M5.3 2026-08-16, M5.4 2026-08-28) |
| Rebalancer | **built in shadow mode** (M5.5, 2026-08-28): it writes proposals, and executes one only under `-cp-rebalance execute`, which is off |

Until 2026-08-30 this section said the opposite, long after the code had moved: it stated plainly
that there was no listening socket in the repository. There are several. The cell serves the public API,
the admin surface and the WebSocket feed, and the router terminates TLS in front of them, so the
security properties a reviewer asks about now belong to code that can be read and tested rather
than to a layer that does not exist. `docs/KNOWN-ISSUES.md` is the honest list of what is still
wrong, and what remains inside M5 is drill work rather than code (the sandbox migration drill and
the restore drill as a scheduled job), tracked in Linear.

## 11. Glossary

**Tenant / environment** the unit of isolation, keys, limits and billing. One environment is one
tenant.
**Cell** one machine, one process, one engine goroutine, one log. The unit of blast radius.
**Journal** the append only command log. The source of truth.
**Snapshot** engine state at a known sequence, so recovery does not replay from the beginning.
**Command** the only way state changes. Journaled before it is applied.
**Event** what the engine emits. Feeds the WebSocket, the projections and the webhooks.
**Seq** per market, monotonic, no gaps. Shared by book deltas, trades and private events.
**Escrow account** where collateral sits, one per market, holding exactly the open interest's worth.
**Projection** a read only view in Postgres, rebuilt from events. Never authoritative.
**Projector** the `store/` worker inside each cell that tails its own journal segments and writes
the regional Postgres with idempotent, seq keyed upserts. Can lag or die with zero effect on the
engine; its lag SLO gates migrations.
**Regional projection database** one managed Postgres per region, written by that region's cells,
read by the gateway for history. The only thing cells share, and only on the read path.
