package engine

// BehaviourVersion is what this build of the engine does with a command, as opposed to how it
// writes it down.
//
// Determinism is only ever guaranteed for a given binary. Replay the same log twice on the same
// build and the state is byte identical, which is what failover, audit and migration all rest on.
// Replay it on a build whose matching or ledger behaviour has changed and the state is different,
// correctly and silently, and nothing on disk records that the two runs were not the same
// question. That was docs/KNOWN-ISSUES.md issue 9: latent, because it cannot bite until there is a
// second version, and therefore worth fixing before there is one.
//
// This is deliberately NOT the format version. The two answer different questions and they move
// independently:
//
//   - A format version (journal.formatVersion, snapshotVersion) says the bytes are laid out
//     differently. An old reader cannot parse them at all, and it says so.
//   - A behaviour version says the same bytes now mean something different: an engine that reads
//     the record perfectly and then does something else with it. Nothing catches that, because
//     there is nothing wrong with the file.
//
// ## When to bump it
//
// Bump it when replaying an existing log on the new build would produce a different state or a
// different event stream than the build that acknowledged those commands. In practice:
//
//   - matching order, price time priority, self trade prevention, how a partial fill is split
//   - fee rounding, hold sizing, collateral or settlement arithmetic
//   - which events are emitted, in what order, or how a sequence number is assigned
//   - validation that starts accepting or refusing a command it used to refuse or accept
//   - anything about the retirement window, which decides what state a replay ends up holding
//
// Do NOT bump it for a change that cannot alter the outcome of a command: a faster data structure
// with the same ordering, a comment, a log line, a test, a new field that nothing reads yet.
//
// ## What bumping it costs
//
// A journal written by another behaviour version is refused at replay, loudly, rather than
// producing a plausible wrong answer. The deploy procedure is what makes that a non event: take a
// snapshot with the old binary, start the new one from it with nothing left to replay, and the new
// binary writes its own segments from there. That is why the snapshot records this version and
// does not refuse on it, while the journal refuses: state is a position and carries forward, a
// command log is a set of questions and only the engine that answered them can answer them the
// same way.
//
// A standby is the same rule seen from the other end. It follows its primary by consuming that
// primary's journal, so a standby on a different behaviour version diverges silently, with the
// failover hash comparison as the only and very late warning. Refusing the replay is what turns
// that into an error at the moment it becomes true.
// Version 2, 2026-08-16: idempotency records expire. Records strictly older than 24 hours,
// measured against the IssuedAt of the command being applied, are dropped on every successful
// command. Replaying a pre-expiry log on this build would end with fewer records than the build
// that answered it, hence the bump. The change exists because the window without expiry was
// unbounded state, and the sandbox bots proved it the hard way (2026-08-11: OOM in 15 hours).
//
// Version 3, 2026-08-16: the trading causes join the balances stream. Holds, releases, the cash
// legs of fills and fees now emit BalanceChanged on the market's sequence, which the contract's
// balances channel has published since M2 and the engine never produced. New events consume
// sequence numbers, so every seq after the first hold differs from version 2; and the
// cancel_taker self trade refusal is decided before the hold is placed, so an order that can
// neither fund itself nor avoid itself keeps its insufficient_balance answer while a funded one
// is refused without consuming state. Ledger arithmetic is untouched: only the event stream and
// that one refusal's position moved.
//
// Version 4, 2026-08-16: time is handled. Tick commands close markets whose closes_at passed
// and expire resting orders whose expires_at arrived; day orders expire when their market
// closes, manual PATCH close included; expires_at and day stop answering not_implemented, and
// expires_at is refused off gtc or in the past. Replaying a version 3 log would answer those
// refusals differently, hence the bump.
//
// Version 5, 2026-08-16: the order modifiers. post_only rejects (would_take_liquidity) instead
// of answering not_implemented; reduce_only trims to the position instead of refusing;
// max_slippage_bps turns a market order's edge price into a top-of-book bound. All three were
// refusals before, so a version 4 log replays into different answers.
//
// Version 6, 2026-08-16: cancel_all executes and client_order_id is unique per account within
// the retention window. Both were acceptances or refusals a version 5 build answered
// differently (cancel_all said not_implemented, a duplicate client_order_id was accepted).
//
// Version 7, 2026-08-16: markets carry their last trade price and a per account position basis
// (entry-price notional, released proportionally on reduction, re-opened on a flip), the state
// the positions endpoint reads. Events and the ledger are untouched, but the state a replay
// rebuilds now holds more than a version 6 build's did.
//
// Version 8, 2026-08-16: webhook registrations are tenant state. create_webhook and
// delete_webhook execute (they did not exist to a version 7 build), snapshot version 12
// carries them.
//
// Version 9, 2026-08-16: a draft market's configuration is editable, as the contract's
// lifecycle table always said: symbol, kind, currencies, grids and bounds may change while the
// status is draft, re-judged whole by the creation validator, and are refused with the reason
// once the market opens (they answered a bare invalid_request before).
//
// Version 10, 2026-08-16: tenant migration is a pair of commands. merge_tenant splices a
// one-tenant snapshot into the cell (the snapshot rides the command, so a replay reproduces
// the merge) and evict_tenant removes a migrated-away tenant, state and ledger together. Both
// answered not_implemented to a version 9 build.
//
// Version 11, 2026-08-28: an evicted tenant stays evicted. State.Apply's post-dispatch
// idempotency bookkeeping used the get-or-create tenant lookup after every command, evict_tenant
// included, so a version 10 build resurrected an empty tenant shell (default limits, no ledger)
// under the id it had just deleted. Found by the live migration gate (W8-G3): the source cell
// kept listing the migrated tenant. A version 10 log with an evict replays into a state that
// holds the shell; this build's does not, hence the bump.
const BehaviourVersion uint32 = 11
