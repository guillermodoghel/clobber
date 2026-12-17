# Splitting the gateway from the engine: the decision material

Written 2026-09-02 for CLO-98, which is a decision card and not a build card. It exists because
the idea deserved more than the paragraph it had in DECISIONS ("El journal ya es el borde",
2026-09-02) and less than a branch. Read that entry and its sibling ("El deploy sin downtime: la
memoria dejo de ser la restriccion, y el fence no existe") first: this file assumes both.

Plan names here are the pre-2026-09-06 ones (Production shared, Dedicated, io2 passed through).
The ladder is Sandbox, Basic, Pro and Enterprise since, the shared paid tier retired, and Pro runs
on local NVMe. None of the reasoning below moves with the labels.

The question CLO-98 asks is whether `clobberd` stops being one process. The question behind it,
which is the one that matters, is how a deploy stops costing a tenant anything, on sandbox, on
production and on dedicated, without three mechanisms.

**Built, 2026-09-03 (CLO-133), against the recommendation below and for the reason DECISIONS
"El split se construye" gives.** What landed differs from the sketch in three places worth
knowing before reading on: the fanout lives on the boundary client's reader goroutine (not on the
engine goroutine), which is where the stream is seen in order and where a subscriber registers at
the position of its own anchor read; the engine keeps a ring of its last 4,096 answers so a
resent seq is answered rather than refused, which is what makes an engine restart lose no ack;
and the no-drop hazard turned out to be avoided by construction, since the goroutine that writes
to the socket is the boundary's per-connection loop and the engine goroutine only ever hands it
a buffered reply. The rest, one ordered pipe each way and the ack in line with the events, is as
sketched.

## The recommendation, first

**Do not build the split yet, and do not build CLO-96 either. Measure one number first, because
it decides both.**

The number is **how long a cell restart takes when nobody is waiting on its HTTP listener.** Every
argument for the split, and every argument for standby promotion, rests on the belief that a cell
restart is too long to hide behind a hold. That belief comes from one observed figure, "about ten
seconds", and that figure was measured on a restart that had to drain live clients, flush a
shipper and start a whole process. The deploy does not have to look like that. If the router holds
the tenants first, there is nothing to drain, and what is left is a shutdown snapshot, a process
start and a restore that has been measured at 55 to 149 ms.

If that floor turns out to be one or two seconds, then **the cheapest zero-downtime deploy is the
one already in the repository**: the router holds, the cell restarts in place, the router releases.
No split, no fence, no standby, no ephemeral box, no per-tenant migration, no O(n) in tenants, and
the same mechanism serves all three tiers. If the floor turns out to be ten seconds and refuses to
come down, the split is the right answer and this document is its design.

That measurement is CLO-101. It is hours of work. The split is weeks.

## Where we actually stand

Four things separate today's deploy from the goal, and it is worth being exact about which of them
the split touches.

| | today | does the split fix it |
| --- | --- | --- |
| 1. The claim "latency, not errors" has never been observed through the router | `clobbersim` talks to `127.0.0.1:8080`, so no real client has crossed a held window (CLO-99) | no, and nothing does except pointing the bots at the router |
| 2. The cuts are serial and do not scale with tenants | two held windows per tenant, dominated by the source projection catching up: 501 ms idle, 4,007 ms busy | **yes, completely**: an engine swap is O(1) in tenants because no tenant state moves |
| 3. The hold has a ceiling nobody measured | 15 s in the deploy; past it the request goes through and meets a stopped cell | no, but it shrinks what has to fit under it |
| 4. There is no production cell | `sandbox-1` is the only one; every number above comes from three toy tenants | no |

Item 2 is the one the card undersells. The current zero-downtime path is the round trip through an
ephemeral cell: provision a box, move every tenant to it one at a time, restart the permanent cell,
move every tenant back, terminate the box. It works, it ran end to end on 2026-09-02, and it is
the most expensive mechanism in the repository. Its cost is linear in tenants and its per-tenant
term is not the tenant, it is waiting for the source cell's projection. **A hundred tenants is a
deploy that walks a hundred migrations to swap one binary.**

## The commit history says which releases this would protect

Classifying every commit that touches Go under `engine/`, `gateway/`, `feed/` or `router/`, by
which side of the proposed boundary it lands on:

| window | gateway side only | engine only | both |
| --- | --- | --- | --- |
| since 2026-08-01 | 70 | 25 | 21 |
| since 2026-08-17 (post M3) | 51 | 10 | 4 |

And `engine.BehaviourVersion` has been bumped eleven times, **nine of them on 2026-08-16**, the day
the whole M3 surface landed in one run. Once since: 2026-08-28.

Two conclusions, and they point in opposite directions.

The first supports the instinct that the engine core is done and the work is on top of it: in
the last two weeks, 78% of the commits that cross this boundary at all are on the gateway side, and
behaviour changes have essentially stopped. **The split protects the process nobody is changing and
restarts the process everybody is changing.** By itself it covers about a fifth of releases.

The second is that this cuts the other way once you look at what a gateway restart costs with the
split in place. Today a gateway-only fix means restarting the whole cell: stop, snapshot, start,
restore, replay. With the split, the state stays up and the door restarts. That is a much cheaper
restart even though it is the one that touches connections, and combined with the router's existing
hold it is covered. So the honest claim is not "the split makes 22% of deploys free", it is **"the
split makes every deploy a restart of something small"**. That is a better claim, and it is not the
one the card makes.

## The return path, sketched

This is what the card asked for and it is the part that decides whether the split is a rewrite.

**Make it one pipe, not three.** The reason acks, events and replays look like an ordering problem
is that they are being imagined as three channels. They are not three things today either: today
they are one goroutine doing three things in a fixed order. `gateway/cell.go`, `Cell.loop`:

```
events, err := st.Apply(w.cmd)
c.watchKeys(w.cmd)
c.watchMerge(st, w.cmd, events)
c.fan.publish(events)     // the feed and the projector see it here
w.reply <- Result{...}    // the submitter sees it here, after
```

The feed always observes a command's events before the submitter's ack returns, and that is not an
accident, it is what makes "the ack already reflects the fills" and "the feed's seq has no gaps"
true at the same time. Preserve it by giving the engine process exactly one ordered output stream
and letting the gateway demultiplex it:

```
gateway ---> engine   one ordered stream: journaled commands (with their seq), and queries
gateway <--- engine   one ordered stream: per command, its events, then its ack;
                      and, in line, each query's response
```

A stream socket is an ordered byte channel, which is the same property `c.work` provides today. If
the ack is a record **in** the event stream rather than a separate reply, then "events before ack"
holds by construction rather than by discipline, and the gateway can hand the events to the fanout
and the ack to the waiting handler in that order without knowing anything about timing. The
ordering problem the card was worried about disappears if the boundary is drawn once instead of
three times.

The three pieces, specifically:

* **Acks.** A tagged record on the downstream, carrying the command's seq, its events and its
  refusal if any. The gateway keys it back to the waiting `Submit`. The cost is one round trip:
  measured, 20 to 30 us against a 3.0 ms ack that is 2.9 ms of fsync, so under 1%.
* **Emitted events.** Already have a wire format. `engine.EncodeEvent` and `DecodeEvent` are
  exported, field by field, no reflection, and they carry an explicit compatibility rule at the top
  of `engine/eventcodec.go`: fields are appended and never reordered, event kinds keep their numbers
  forever, a decoder that meets an unknown kind refuses to guess. That file was written for the
  snapshot and the projection. It is already the protocol this boundary needs.
* **Idempotency replays.** These no longer cross the boundary at all, and that stopped being true
  on 2026-09-02. The engine keeps the window's keys and answers a hot replay (five minutes) on the
  ack path like any other command; a cold replay is served from the projection's `idem_replays`
  table by `gateway/replays.go`, which is already a gateway-side read that never touches engine
  state. The card lists this as one of the three hard things and it was solved by a change made for
  another reason.
* **Subscribe.** `Cell.Subscribe(s *Sub, prime func(*engine.State))` is the feed's atomic
  "snapshot the book, then start receiving deltas with no gap and no duplicate". Across the
  boundary that becomes: ask for a market's state as of seq N, then receive everything after N.
  That is the WS protocol the product already implements for its own clients, and the M2 gate
  already proves it converges over 100K events and across a forced resync. **The mechanism for
  surviving an engine restart is the resync path that exists and is tested.** It just gets used
  internally.

So the write path and the event path are close to free. That is the good news, and it is real.

## The cost the card does not mention: the read path

There are **50 `Cell.Read(func(*engine.State))` call sites** outside tests. Nine are internal to
`gateway/cell.go` and `gateway/fanout.go`. The other **41 are handlers**: 36 in the gateway (market
reads, the book snapshot, order reads, positions, ledger pages, history, webhooks, admin, the
capacity gauges), 4 in `feed/`, one in `cmd/clobberd`.

Each one is arbitrary Go running on the engine goroutine, serialized between commands, over the
live `*engine.State`. A closure does not cross a process boundary. Every one of them becomes a
typed request and a typed response, or it stops being consistent.

There is no cheap way out of this and it is worth saying why the obvious ones fail:

* **Keep a read replica in the gateway.** That is a second full copy of engine state in the process
  that was supposed to not have one. The memory doubling comes back and takes the TLS buffers with
  it.
* **Send reads to the projection.** It lags the journal by design. `GET /v1/orders/{id}` right
  after the `POST` that created it would be allowed to 404, and the contract does not allow that.
* **Ship the closure.** No.

So the read path is roughly 40 request/response pairs plus their codecs. It is mechanical, the
encoder infrastructure (`internal/wire`) exists, and it is not engine work: `engine/` stays at zero
lines changed, exactly as the fanout did. But it is the bulk of the split, it is a few thousand
lines, and **it is invisible in the card, which describes the return path as acks, events and
replays.** The return path is mostly reads.

## Determinism and BehaviourVersion

**Determinism is untouched, and the split does not even come close to it.** The engine stays a
single goroutine consuming a totally ordered log, with the timestamp on the command and no clock of
its own. A process boundary at the journal changes which address space that goroutine lives in and
nothing else. Replay still produces byte-identical state, because replay never involved the gateway
in the first place.

**BehaviourVersion is untouched too, and that means less than it sounds like.** The card says so and
it is right: a new engine still cannot replay a log written by a different behaviour, and
`journal.ErrBehaviourMismatch` is still correct to refuse. The snapshot stays the version boundary.
What the card does not draw out is that this is already handled without any split: since 2026-08-16
the ordinary restart handles a behaviour bump by itself. The new binary meets the old behaviour's
segments, checks that the shutdown snapshot covers them, seals them into `sealed-bv<N>/` and
continues from the snapshot's position. **A behaviour bump is a restart, not a migration.** That is
already true and it is load-bearing for the recommendation above.

There is, however, **a new version surface the card does not mention**, and it is the ABI objection
coming back one level up. The whole point of the split is that the gateway survives while the engine
is replaced, which means that during the deploy window an old gateway is talking to a new engine.
The gateway-to-engine protocol is therefore a compatibility contract with exactly the property the
card rejected a Go ABI for having: every change to what the engine can be asked becomes a change to
a binary contract.

It is much cheaper than a Go ABI, for three reasons that are worth writing down rather than
assuming: the layout is explicit rather than the compiler's, the append-only rule already exists in
`engine/eventcodec.go` and has been lived with, and there is an escape hatch (a version handshake at
connect: if the gateway is older than the engine understands, deploy both, which is the 4-out-of-65
"both" case anyway). But it is not free, and "why not an ABI" in DECISIONS should not be read as
"there is no wire contract".

## What it does to `deploy/` and the runbook

Smaller than it looks, because `make deploy-fleet` was built for exactly this shape four days ago.

* **`fleet.toml` gains a row and `artifacts.json` gains a unit.** The per-binary closure hash
  (`deploy/artifact-hash.sh`) already computes what each binary depends on rather than what
  directory changed, so "which of the two moved" is answered mechanically the day the second binary
  exists. This is the piece that would have been painful and is not.
* **The strategy table in `docs/deploying.md` gains a row per unit.** Today `clobberd` costs
  "trading" and therefore pays for the round trip. Split, `clobber-engine` costs trading and
  `clobber-gateway` costs the door, which is the same cost `clobber-router` already carries and the
  same procedure: restart in place with a drain.
* **The fixed order gains a sub-order.** Control plane, then cell, then router, then background.
  Inside the cell: engine first, gateway second, on the same rule that puts the router last. The
  door is never newer than what is behind it.
* **Two healthz.** The gateway's `/healthz` already reports `build.artifact_hash`; the engine needs
  its own, and the gateway's has to report whether it currently has an engine.
* **Two failure modes, and they are asymmetric.** The gateway losing its engine must refuse writes
  and hold or 503, and resubscribe on reconnect: that is the deploy path itself, so it is exercised
  every time. The engine losing its gateway keeps its state and waits, which is safe because it is
  not the writer. Neither is a new coupling: today a hung gateway hangs the engine because they are
  the same process.
* **One genuinely new hazard, and it is worth the runbook line.** Today `fanout.publish` may never
  block the engine goroutine, by rule, and a slow subscriber is dropped. With the split the gateway
  is a subscriber that carries the acks and therefore cannot be dropped. If its socket buffer fills,
  the engine goroutine blocks on a write. The answer is a bounded queue with a dedicated writer and
  a cell-level failure when it overflows, not a drop, but it has to be designed rather than
  inherited.
* **Snapshots.** The engine process writes them (it holds the state and the invariant proof runs
  inside `Cell.snapshot`), the gateway writes segments. Same directory, different files. During a
  handover two engines exist and only the active one may snapshot.

## What the split would actually buy, stated honestly

An engine release becomes: the gateway stops draining its queue, the old engine finishes its
command and takes its shutdown snapshot, the new engine restores it, the gateway resumes. No second
box, no control plane, no per-tenant work, no half a cent, O(1) in tenants. And if the new engine is
started early and tails the journal to catch up before the handover, the hold is milliseconds rather
than the restore time, which is standby promotion with the hard part deleted: **the standby is a
pure reader, on the same box, of a journal neither engine writes.** No lease, no CAS, no epoch, no
timeout that promotes. That is why the split subsumes CLO-96 rather than following it.

That is a genuinely good deploy. The question is whether it is enough better than a restart behind
a hold to be worth 40 typed queries and a wire contract.

## The cheaper thing, which is why the recommendation is "measure first"

The router is already a separate process, already in front, already holding requests. `MigrationHold`
parks a tenant's REST, GET and POST alike, while the routing table carries a `Migrating` entry for
it, and releases on the publish that clears it. The announce shape `Migrating{From: cell, To: ""}`
already exists (CLO-71) and already means "hold, no target yet".

So there is a deploy that needs no new architecture at all:

1. The control plane announces a hold for every tenant on the cell.
2. The cell restarts in place. Nothing is draining, because the router is holding.
3. The cell comes up, restores its shutdown snapshot, seals old segments if the behaviour bumped.
4. The control plane clears the hold. Held requests run as if nothing happened.

**Built for the gateway restart as of CLO-144 (2026-09-04):** `POST` and `DELETE
/cp/v1/cells/{id}/hold` in the control plane (controlplane/hold.go, one publish each, an
in-flight migration's entry left alone, a hold nobody releases expired at twice its deadline on
the migration scheduler's tick), called by `deploy/sandbox/stage-unit.sh` from the box around
`clobber-gateway`'s restart. The engine's restart needs no hold in front: the gateway holds a
submit itself (CLO-133).

WebSockets close 4040 and resync, which is explicitly acceptable ("no me importan los WS, lo que no
quiero es rechazar post orders") and is gate-tested. What is new is small: a control plane operation
that holds and releases a cell's tenants, and a hold deadline sized to the restart. `MigrationHold`
itself needs nothing.

The whole thing rests on step 2's duration, and on the 1,024-deep per-tenant queue bound being
enough for it. At the measured write path of 1,730 commands/s, a two second restart is about 3,500
held requests spread across the cell's tenants; the bound is per tenant, so it holds for a sandbox
with four and needs sizing for a production cell with one busy one.

**Step 2 is measured now (CLO-101, 2026-09-03): 1.811 s worst of three, external, with nothing to
drain and about 40 MB of tenant state on the cell.** The ten seconds in `docs/deploying.md` was a
full restart with live clients to drain (`drainTimeout` alone is 10 s), a shipper to flush and
crash recovery in the one observed case; that case does not apply once the router holds the
tenants first, which is exactly step 2's premise. A fourth run left `clobbersim` running unheld
against the restart (no migration announced, so nothing paused it) and landed at the same 1.837 s
with 6 self-recovering transport errors, confirming the number itself does not move, only whether
clients see it. Phase by phase: `docs/measurements/2026-09-03-restart-floor.md`.

The floor is a second or two: this is the answer for every tier today, and the split is optional on
this number. Whatever argument keeps the split alive from here is architectural (one process, one
log, no lease), not the downtime it saves.

## The three tiers, which is the question underneath

One mechanism, sized three ways, is available either way. That is the part worth holding onto: the
current situation, where sandbox uses the round trip, production would use provision-migrate-once,
and a large dedicated cell would want standby promotion, is three mechanisms for one problem, and it
is the thing that makes this feel harder than it is.

* **Sandbox.** Restart in place, no hold. Nobody pays for uptime. This is already true and should
  stop being done the expensive way: the round trip is currently the default for `clobberd` and it
  costs a provisioned box and four minutes to avoid a restart nobody is watching.
* **Production, shared.** The hold plus restart in place. O(1) in tenants, no second box, no control
  plane migration, and the same procedure as sandbox with the hold turned on.
* **Dedicated.** The same again. The tier's difference is the disk (io2, passed through) and the
  blast radius, not the deploy. If a dedicated customer's contract cannot absorb the hold, that is
  when the split plus a warm follower earns its keep, and by then the number that decides it will
  have been measured on a cell with a real customer on it rather than on three toy tenants.

The round trip through an ephemeral cell does not go away, it gets demoted from "the default deploy"
to "what you do when a restart genuinely cannot be hidden": a format version change, an AMI update,
a box that has to be replaced. It stays built and it stays tested.

## Order against the roadmap

**After the first paying customer.** Three reasons, in order of weight.

1. The split is justified by a cost that is currently unmeasured (the restart floor) and by a scale
   that does not exist (one cell, three toy tenants). Both of the corrections in the 2026-09-02
   entries were of the same shape: a decision resting on a number that had gone stale or had never
   been taken. Building this now would be a third.
2. Nothing about the split is cheaper later. The read path is 41 handlers today; every M3 endpoint
   that already exists is already counted, and the surface is complete. It does not rot.
3. The thing that does have a deadline is item 1 of the gap list: the central claim of
   `docs/deploying.md` has never been observed with a real client through the router. That is
   CLO-99, it is hours, and every argument here is partly built on it.

So the order is CLO-99 (observe the hold), then CLO-101 (measure the restart floor), then decide
CLO-98 with two numbers instead of zero. CLO-96 waits behind CLO-98 in either case, because if the
split happens the fence it wanted is never built, and if the split does not happen the restart is
cheap enough that promotion is not the mechanism the deploy needs.

## What would change this conclusion

Written down so it is a position and not a hedge. The split becomes the right thing to build next
if any of these turns out to be true:

* The restart floor does not come down under a few seconds even with nothing to drain, and the
  reason is process start or state, not something fixable.
* A dedicated customer's contract puts a number on maximum added latency during maintenance that a
  restart cannot meet.
* Behaviour versions start moving again at the M3-era rate, which would make engine-only releases
  the common case rather than a fifth of them.
* The per-tenant hold turns out to be unreliable in practice once CLO-99 puts real traffic through
  it, in which case the router's hold is not a foundation to build the cheap answer on.
