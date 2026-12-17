//go:build !debug

package engine

// InvariantChecksEnabled is false in release builds: walking every balance after every command
// would put an O(balances) pass on the hot path. Production still verifies, through CheckState,
// immediately before every snapshot is encoded, which bounds how far a corrupted state could
// travel while keeping the ack path flat. The call site is gateway.Cell.Snapshot; the engine
// itself only supplies the proof and never decides what a failed one means.
const InvariantChecksEnabled = false
