# QUIRKS.md

Differences between Clobber and exchange-core, the engine the differential harness uses as its
oracle.

The rule from CLAUDE.md: **a divergence is a bug in our engine until it is proven to be a quirk of
the oracle.** Everything on this page has been through that test. Each entry says what the two
engines do, which one this project follows, and why.

Oracle: `exchange.core2:exchange-core:0.5.3` from Maven Central, driven by the adapter in
`difftest/oracle/`. The ported corpus in `difftest/corpus_test.go` comes from `OrderBookBaseTest.java`
at commit 1177733 (2022-05-14). Both are Apache 2.0.

## Differences in the product, not in the matching

These are why the comparable subset is what it is. None of them is a defect on either side.

| Subject | exchange-core | Clobber |
| --- | --- | --- |
| Market kinds | currency pairs and futures with margin | binary, scalar and pair. Only pair is comparable: the other two mint contracts against escrow, which exchange-core has no notion of. |
| Fill or kill | budget based. A bid fills if the whole size can be bought for at most price times size in total, so some of it may fill above the limit price. | quantity based. Every fill has to be at the limit or better, and the whole quantity has to be available. Different question, so fok is out of the compared subset. Six of their tests exercise it. |
| Self trade prevention | none. An account can match its own resting order. | always applied, in the three modes the contract documents. The generator gives each account one side so the two never disagree about a case only one of them has. |
| Fees | per lot, in the settlement currency | basis points on the notional, maker and taker separately, rebates allowed. Zeroed in the harness so the comparison measures matching. |
| Order modification | `ApiMoveOrder` and `ApiReduceOrder` change a resting order's price or size | neither exists. The published contract has no modification endpoint: an order is cancelled and replaced. Six of their tests exercise it. |
| Repeated order id | ignored silently | refused with `already_exists` (409). Quietly ignoring a duplicate is how a client comes to believe an order exists when it does not. Ours is the documented behaviour. |
| Another account's order | refused, and says so | refused as `not_found`. Answering "that order exists but is not yours" confirms the existence of another account's object, which is the same leak the tenant boundary exists to prevent. |
| Reserve price | a bid carries a `reservePrice` above its limit, so it can be moved up later without re-reserving | no such field, since there is no move. The adapter sets the reserve price to the limit price, which makes the reservation exactly what our engine holds. |
| Balances in reports | what the account can still spend | our `available`. The harness compares against available, not total. |

## Divergences that turned out to be our bugs

None yet. This section is the one that matters: an entry here is a bug the oracle found that our own
tests did not, and it should name the fix.

## Divergences that turned out to be oracle quirks

None yet. Nothing has been dismissed as an oracle quirk, and nothing should be until it has been
looked at properly. An empty section here is a good sign; a full one would mean either the oracle is
a poor choice or we have been explaining away real differences.

## What the harness does not compare, and why

- **Fees.** Zeroed on both sides, see above.
- **Event streams.** Their matcher events and our event stream have different shapes and different
  sequencing rules. The book, the trades and the balances are the observable outcomes, and those are
  compared exactly.
- **Latency and throughput.** exchange-core is built around the LMAX Disruptor and is much faster on
  raw matching. That is a different question from correctness, and our own numbers live in
  docs/DECISIONS.md.

## Running it

	make oracle-build      builds the adapter jar, needs Maven and a Java 11 runtime
	make difftest-oracle   runs the differential harness
	make difftest-naive    runs the in-repo reference oracle, no Java needed

The harness skips itself when the jar or the Java 11 runtime is missing, so the ordinary test run
never needs a JVM. `CLOBBER_ORACLE_JAVA` points it at a different runtime.

Why Java 11 and not something current: exchange-core reaches into JDK internals through Chronicle
2.19, which stopped working at JDK 17. Recorded in docs/DECISIONS.md.
