// Package cardanosign is the Cardano write side of the Solada corridor: it
// mints per-swap deposit addresses and sends ADA payouts on preprod.
//
// It is split in two layers on purpose.
//
// The address layer is pure Go and has no dependencies beyond blake2b: it
// generates one ed25519 payment key per swap, persists it 0600 under a
// keystore directory, and derives the CIP-19 enterprise address for it. No
// process is spawned, nothing is read from the network, and the derivation has
// known-answer tests against the published CIP-19 vectors.
//
// The payout layer wraps a SHORT-LIVED Node sidecar (solada/cardanosign/sidecar)
// invoked once per payout through os/exec, which exits when the payout is done.
// It is never a resident process: the demo box has 1 GiB of RAM and the sidecar
// peaks around 220 MiB while it holds the CML wasm module. Everything the Go
// side needs for idempotency (the intent record, the Blockfrost queries, the
// metadata recovery search) lives on this side, so the sidecar stays a dumb
// one-shot signer.
//
// Nothing here imports a Clobber core package: Solada is a plain API client,
// per docs/solada-demo-plan.md.
package cardanosign
