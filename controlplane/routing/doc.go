// Package routing defines the routing table wire format shared by the control plane and the
// routers.
//
// The control plane is the single writer: it owns cell placement, the tenant to cell map and the
// API key index, and it publishes a Table every time one of those changes. A router is a reader
// only: it holds the newest Table it has verified and uses it to send each request to the right
// cell. Nothing in this package performs IO; encoding, signing and diffing are pure functions over
// in-memory values, so the control plane (the writer) and every router (a reader) link the exact
// same code and can never disagree about what a byte sequence means.
//
// A Table carries its own Version, a strictly increasing counter the control plane bumps on every
// publish. A router that already holds version N refuses a Table whose Version is <= N: an older
// or replayed table can never move a router backwards, even if it arrives with a valid signature
// (a stale signed table is still validly signed, just stale). IsStale reports exactly that
// condition so a router can apply it before Verify's cost, or right after.
//
// Encode produces the canonical bytes a Table signs and verifies over: JSON, with every map
// rendered as a slice sorted by its key, and every non-string map key (an API key hash) rendered
// as its lowercase hex encoding. The same Table always encodes to the same bytes regardless of the
// order its maps were built in, which is what makes Sign and Verify agree and what makes Diff able
// to compare two tables field by field.
package routing
