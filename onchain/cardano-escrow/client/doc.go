// Package client is the Go side of the Solada v2 Cardano escrow (build spec
// P4). It implements the chain-agnostic Escrow interface (Fund, Payout,
// IsRedeemed, Balance) against a preprod escrow whose validator lives in
// onchain/cardano-escrow (Aiken).
//
// Writes (fund, payout) go through a Node sidecar that builds and submits the
// transactions with lucid, one invocation per operation, mirroring
// solada/cardanosign. Reads (balance, redeemed set) go through Blockfrost. The
// cell signing key never enters this package: Payout relays a signed
// attestation, it cannot forge one, and the on-chain validator is the authority
// that releases funds and enforces pay-at-most-once.
//
// This is the testnet reference build. It never touches mainnet and its tests
// never touch the network: the sidecar and Blockfrost are both mocked.
package client
