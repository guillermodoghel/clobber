// Package gateway is the REST edge: routing, auth, idempotency, rate limits and the decimal
// boundary.
//
// This is where the outside world's decimal strings ("0.61") become the engine's scaled integers,
// exactly once, and where an engine error becomes an HTTP status plus a machine readable code
// from the errors package. It is also where the wall clock is read: the timestamp travels on the
// command so the engine never has to look at a clock.
//
// Not implemented yet: M1.
package gateway
