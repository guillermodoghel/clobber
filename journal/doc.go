// Package journal is the append only command log, its snapshots and the replay path.
//
// The gateway writes a command here before submitting it to the engine, so an acked command is a
// durable command. Replay feeds the engine the same commands in the same order and must reproduce
// the same state, byte for byte: that property is the failover story, the audit story and the test
// oracle at once.
//
// Three things share the name "journal" and confusing them is the usual first mistake:
//
//   - This package, the code that writes and reads the log.
//   - A *Journal, one open log, the writer's handle on it. Exactly one process may hold it.
//   - The journal directory, what -journal points at. It holds the log AND the snapshots
//     (snapshots/) AND the sealed logs of older engine behaviours (sealed-bvN/), so it is a
//     superset of the log rather than another word for it.
//
// Durability is group commit with no timer and no background goroutine: a writer buffers its bytes
// under the append lock, then queues for the fsync, and the batch is whatever else arrived while
// the fsync already in flight was running. The effective window is one fsync latency, set by the
// storage under the cell, not by a constant in this file (DECISIONS 2026-08-03).
//
// Two watermarks, and they are not the same number. LastSeq is what has been appended and may
// include a command that is not on disk yet; DurableSeq is what is on disk. Nothing may leave the
// process on the strength of a sequence above DurableSeq, whose comment carries the log fork that
// rule exists to prevent.
//
// Uploading any of this to an object store is journal/ship, not this package.
package journal
