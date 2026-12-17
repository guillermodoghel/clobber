//go:build debug

package engine

// InvariantChecksEnabled is true in debug builds, where the ledger is verified after every single
// command. Tests, CI and local development run this way, so a broken invariant is found on the
// command that broke it rather than a million commands later. The snapshot time check that
// production relies on (CheckState, called from gateway.Cell.Snapshot) runs here too: it is the
// same proof, and running both costs a debug build nothing that matters.
const InvariantChecksEnabled = true
