// Package cardano implements solada.Watcher for Cardano preprod on top of the
// Blockfrost REST API.
//
// Three properties define this package:
//
// Finality is a depth policy, not a flag. Cardano settlement is probabilistic,
// so a deposit counts only once its containing block sits at least Depth
// blocks behind the tip (default DefaultDepth). That number is the solvency
// dial: it is the deepest rollback the demo is willing to pay out through. A
// rollback shallower than Depth never reaches the caller because a transaction
// shallower than Depth is never returned, on any code path.
//
// Politeness is part of correctness here. The demo runs on a Blockfrost free
// tier, so the client backs off on 429 (honoring Retry-After) and the watcher
// refuses to poll faster than MinPollInterval. One Poll covers every watched
// address, and the transaction bodies it needs are fetched once per
// transaction even when several watched addresses share one.
//
// The cursor is opaque to the caller and cheap to distrust. It records, per
// address, the next (block height, transaction index) to scan, so re-polling
// with a stale cursor costs a rescan and returns duplicates the caller already
// dedupes by TxID plus OutIndex, never a missed deposit.
package cardano
