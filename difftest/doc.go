// Package difftest holds the property, differential and crash test harnesses.
//
// Unit tests live next to the code they cover. What lives here is the slow, adversarial kind:
// property tests over random command sequences, the differential harness that replays the same
// sequence against exchange-core as an oracle, and the crash and replay tests. These run nightly
// in CI and on demand.
//
// Every bug found here becomes a frozen regression case with its seed.
package difftest
