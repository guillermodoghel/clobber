// Package engine is the pure, single-threaded, deterministic state machine at the centre of
// Clobber: markets, the order book, matching and the double-entry ledger.
//
// The rules that make this package what it is, from CLAUDE.md:
//
//   - No IO, no clock reads, no randomness, no floats, no goroutines. Every input arrives as a
//     Command from a totally ordered log, and the current time is a field on the Command, put
//     there by the gateway before journaling.
//   - Integer arithmetic only. Prices, quantities and amounts are int64 in scaled units.
//   - Replaying the same command log produces byte identical state and the same event stream.
//     That property is the failover story, the audit story and the test oracle at once, so
//     nothing in this package may trade it away for convenience.
package engine
