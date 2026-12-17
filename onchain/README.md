# onchain

The on-chain settlement contracts for Solada v2 non-custodial settlement. This directory holds
the escrow program (Solana) and the escrow validator (Cardano) that replace Solada's raw
custodial vaults with rule-enforced escrows: a payout leaves an escrow only when the escrow is
shown a valid attestation signed by the cell's key.

This is the **testnet reference build**. Everything here targets Solana **devnet** and Cardano
**preprod**. No mainnet, no real funds. Shipping any of this to mainnet is a separate, gated
decision (see the mainnet gate in `docs/solada-v2-integration-draft.md` and
`docs/solada-noncustodial-plan.md`).

## Why this exists

In v1 (today) each Solada vault is a raw ed25519 key that soladad holds on the box. soladad can
move every lamport or lovelace in it, unilaterally. That is full custody: the user trusts the
operator not to take the funds and not to get hacked in the minutes the value sits in the vault.

v2 removes "trust the operator not to take it" from that list. The vault becomes an escrow that
holds funds and releases a payout **only** when presented a valid, cell-signed attestation naming
`(market, swap_id, recipient, amount, chain, ...)`. The operator can no longer pay an arbitrary
address or amount, and can no longer pay the same swap twice: the contract refuses anything the
cell did not attest, and refuses a `swap_id` it already paid. This is the Polymarket shape:
off-chain matching, on-chain settlement. It is **not** an atomic swap; see the honest limits in
the integration draft.

## The keystone: one attestation, verified identically on every chain

Everything in this directory composes only because every verifier reproduces the same bytes and
the same checks. The canonical attestation format is pinned in two places and is not edited here:

- `docs/solada-v2-build-spec.md` (the human-readable field table and encoding rules)
- `solada/attest/attest.go` (the Go reference: the 12-field type, `Encode`, `Sign`, `Verify`,
  and the frozen cross-language test vectors)

The message a cell signs is `Encode(attestation)`; the signature is ed25519 over those bytes.
Solana verifies with its ed25519 program or syscall; Cardano Plutus verifies with the
`verifyEd25519Signature` builtin. Both verify a signature over the **same** message bytes. The
test vectors shipped by `solada/attest` are the oracle: each contract must accept exactly the
vectors the Go reference produces and reject a flipped bit.

Escrow verification, the behavior every contract implements identically:

1. Recompute the message bytes from the presented attestation fields and verify the ed25519
   signature against the cell public key the escrow was initialized with. Reject on mismatch.
2. Check `domain` equals the constant, `version` is 1, and `chain` is this escrow's chain.
3. Check `swap_id` is not in the on-chain redeemed set. Reject if it is. This is the
   pay-at-most-once guarantee, and it lives on chain, not in soladad.
4. Check `now < expiry`.
5. On all checks passing: mark `swap_id` redeemed and transfer `amount_minor` to `recipient` from
   the escrow's held funds, atomically (both the mark and the transfer happen, or neither does).

## Layout

Each subdirectory is owned by its own work package. This README is the shared entry point; the
subdirectories carry their own build instructions, toolchains, and tests.

| Path | What | Owner |
| --- | --- | --- |
| `onchain/solana-escrow/` | The Solana escrow program (Anchor/Rust): init with a cell pubkey, a fund instruction, a payout instruction that verifies the attestation via the ed25519 program, enforces the redeemed-set (a PDA per `swap_id`) and expiry, and transfers. Anchor tests on a local validator, plus a Go client for devnet that implements the `Escrow` interface. | P3 |
| `onchain/cardano-escrow/` | The Cardano escrow validator (Aiken or PlutusTx): a spending validator holding funds at a script address whose redeemer is the attestation, verifying the ed25519 signature, enforcing a redeemed-set (a state token / datum) and expiry via the transaction validity interval. Property tests, plus a Go client (through the sidecar) for preprod. | P4 |

The chain-agnostic Go seam lives outside this directory, in `solada/escrow/` (P2): the `Escrow`
interface (`Fund`, `Payout(attestation)`, `IsRedeemed`, `Balance`) that soladad drives, plus a
fake in-memory escrow that enforces the same verification rules for tests. The Solana and Cardano
Go clients here implement that interface; soladad (P6) develops against the fake and swaps in the
real clients at integration. The cell attestation signer is `gateway/` (P5), in the core repo: it
holds the cell's ed25519 signing key and, off the ack path and admin-key only, returns a signed
attestation for a fill it can confirm in the journal or projection. soladad never holds that key:
it relays attestations, it cannot forge them.

## Toolchains

Anchor (Solana) and Aiken (Cardano) are new to this repo. They are not in the Go module and do
not touch the hot path. The orchestrator sequences their installation; until then, each
subdirectory documents its own toolchain versions and how to run its tests on a local validator
or emulator.

## What replaces the old custodial payout

In v1 the executor signs a plain transfer from the raw vault key and broadcasts it. The v1 vault
addresses on `sandbox-1` are the Solana devnet address `CZrzAeyxpzNcQtvVRbEvnpaQarorBdnaPpybwJ94NxP2`
and the Cardano preprod address `addr_test1vrng8gw0m6az3zef5nvxrnc32jwl8xg02nczy2vnec8920q8emgqd`
(see `deploy/INVENTORY.md`). In v2 those raw-key vaults are replaced by the escrow program and the
escrow validator deployed from this directory, funded by the deposit sweeper and drained only by
valid attestations. The executor stops sending a plain transfer and starts submitting an
attestation to the escrow through the `Escrow` interface. The engine never changes: settlement is
a projection off the event stream, the seam recorded in `docs/DECISIONS.md`
("On-chain settlement is a seam, not a milestone").

## Non-negotiables

- Never the em dash character, anywhere: code, comments, tests, docs, commit messages.
- Testnet only. No agent touches live infrastructure, deploys, or handles mainnet funds.
- The attestation wire format is canonical. Reproduce it; do not edit it without going back to
  `docs/solada-v2-build-spec.md`.
