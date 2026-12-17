# Test power campaigns, 2026-08-02

Moved verbatim from docs/DECISIONS.md on 2026-08-03. Same rule as the engine cost file:
stubs with these headings remain in DECISIONS.md, nothing here was edited in the move.

## The differential generator was testing an empty book, 2026-08-02

Measuring detection power turned up that the property harness kept 0.12 to 0.23 orders resting per
side. The book was empty almost all of the time, so the harness that exists to compare two order
books was mostly comparing two empty ones.

Three loss channels, measured before changing anything, in the order of what they cost: the action
mix (a quarter of actions were places, a quarter of those market orders, a third of the rest GTC),
a halt action drawn on a fair coin that left the market shut about half the time and refused 21.8%
of all placements, and only last the mechanism everyone would have guessed, orders crossing on
arrival instead of resting, which cost 26.4% of the orders that could rest at all.

Changed: entry split into passive quotes and aggressive takes so entry is 40% of the stream, quotes
priced one or two ticks off a fixed mid, half of them two sided, halts resuming three times in four,
cancels aimed at a pruned live list four times in five. Takes keep the full TIF mix on purpose,
because detection of an intra-level ordering bug needs a level consumed strictly partially, and a
book that only grows is as blind as an empty one.

	resting orders per side          0.146 -> 0.68
	actions leaving something rest    4.4% -> 23.9%
	cancel hit rate                   9.8% -> 66.2%
	detection of an injected inversion  76/100 -> 100/100
	per check detection probability  0.0154 -> 0.1238
	control arm false positives       0/100 -> 0/100
	property test runtime                    +3.5%

**Two things worth keeping from this.**

The n^2 law holds only while collisions are the scarce ingredient. From the shipped generator to the
mix change, n rose 1.96x and power rose 3.43x, an exponent of 1.83 against a predicted 2. Adding two
sided quoting, n rose another 2.37x and power rose 2.35x, an exponent of 0.99. The measured
mechanism: contested touches rose 12.9x while power rose 8.1x, because detection needs a taker to
arrive at a contested level while it is still contested, and two sided quoting raises the stock of
contested levels without raising the flow of takers. Raising the taker rate is the next lever and
is untested.

The cancel hit rate is the number nobody was looking at. 9.8% of cancels were accepted, so nine in
ten were refused and the cancel path, which is where book bookkeeping is most likely to be wrong,
was barely exercised. This project had already written that exact lesson down after a flow generator
whose first version refused 97% of its cancels, and the same disease was sitting untreated in a
different generator in the same package. A lesson written down is not a lesson applied; the only
thing that tells the two apart is a number, and nobody had taken this one.

Cost of the change, recorded so it is not discovered later: market orders down 10%, IOC and FOK down
about 9%, and the mid tick itself is no longer generated. W_eff on the pair market got slightly
worse (2.97 to 3.98) while the binary market improved (4.87 to 3.99).

## The regression corpus froze nothing, 2026-08-02

CLAUDE.md's testing philosophy asks that "every bug found by difftest or fuzzing becomes a frozen
regression case with its seed". `difftest/regression_test.go` claimed to do that for six bugs and
did not, in three independent ways, all three verified rather than argued.

**The seed was never applied.** `rapid.Check` takes its seed from `baseSeed()`, which reads the
`-rapid.seed` flag; it accepts no seed argument. So each of the six cases ran a hundred fresh random
ones and the `seed` field was a comment. The file's own header claimed a pinned seed was "the only
thing standing between a fixed bug and its quiet return".

**A seed cannot be a stable reproducer anyway.** It pins a bitstream, not a case: the generator
translates bits into commands, so any change to the generator makes the same bits decode into a
different test. Today's change to the generator turned every stored fail file invalid, which rapid
announced on every run. The reproducer breaks exactly when it is most needed, which is when somebody
touches the generator.

**And the seeds were already dead before that.** With bug 1 reintroduced by hand, all six recorded
seeds pass, while the unseeded generator finds it in about 1,300 checks. Same for bugs 2 and 3. The
seeds had stopped reproducing their own bugs at some earlier point that nobody could have noticed,
because a regression suite that cannot fail looks exactly like one that passes.

Fixed with both halves, on purpose, because a disagreement between them is information:

- Each of the six is now a written out command sequence with the assertion that states the rule.
  A written sequence is invariant under generator changes, which is the whole point.
- **Every scenario was proven to bite**: the defect was reintroduced by hand, the scenario was
  confirmed to fail with the described symptom, and the code was restored. The failure messages are
  recorded in the test comments. One exception, marked in the test itself: the reference engine's
  hold leak was fixed while that package was being written and never reached a commit, so its
  injection is a defect of the same class rather than the original.
- The seed mechanism is kept and made real (`withRapidSeed` sets the flag rapid reads and restores
  it). Verified empirically, not by reading: two runs of one case under `-rapid.v` produce byte
  identical output across 12,740 lines of generated draws. It is documented as what it is, a cheap
  second net over today's generator, not a frozen case. It earns the half second: the three oracle
  body seeds caught four of the six injections, two of them within ten checks, by covering a strict
  comparison rather than by being the original seed.

The general lesson is the one this project keeps rediscovering in new places: a test that passes
tells you nothing until you have made it fail on purpose. It applies to regression suites too, and a
regression suite is the last place anyone thinks to check, because its whole job is to be quiet.

