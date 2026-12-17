// Package feed is the WebSocket server: subscriptions, per market seq fanout and resync.
//
// Consumers get a snapshot and then deltas anchored on the same per market seq the engine
// assigned. A slow consumer is disconnected (close code 4009); it never applies backpressure to
// the engine.
//
// Not implemented yet: M2.
package feed
