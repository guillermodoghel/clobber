# Solada v2 Solana escrow

The Solana leg of Solada v2 non-custodial settlement (P3). A tenant's vault stops
being a raw key soladad can drain and becomes this Anchor program: it holds
native SOL and releases a payout ONLY when shown a valid attestation signed by
the cell's ed25519 key, and it refuses a swap id it has already paid. The bytes
the cell signs are the canonical attestation encoding pinned in
`docs/solada-v2-build-spec.md` and reproduced, in one place, by the
`message-codec` crate.

## Layout

```
onchain/solana-escrow/
  programs/solada_escrow/   the Anchor program (Rust)
  message-codec/            dependency-free byte-format crate (its own workspace)
  tests/                    Anchor mocha tests (TypeScript)
  client/                   Go client implementing P2's Escrow interface (own go.mod)
  Anchor.toml, Cargo.toml, package.json, tsconfig.json
```

## Toolchain versions

The program is written against, and should be built and tested with:

- Anchor `0.30.1` (`avm install 0.30.1 && avm use 0.30.1`)
- Solana CLI `1.18.26` (agave)
- Rust `1.86.0` (the host toolchain; `cargo build-sbf` uses Solana's pinned
  platform-tools rust)
- Node `>= 18`, Yarn `1.x`

These are pinned in `Anchor.toml` (`[toolchain]`) and `package.json`.

## Build and test

```
# The on-chain program:
anchor build            # cargo build-sbf on programs/solada_escrow
anchor test             # spins a local validator, runs tests/*.ts

# After the first build, sync the declared program id to the local keypair:
anchor keys sync        # updates declare_id! and Anchor.toml, then rebuild
```

The two pieces that run WITHOUT the Solana toolchain or a network, and that are
the byte-format oracle:

```
# The byte format, cross-checked against the frozen Go vector:
cd message-codec && cargo test

# The Go client, against a fake RPC (no network):
cd client && go vet ./... && go test ./...
```

The `client` live-devnet smoke test is skipped unless `SOLADA_SOLANA_DEVNET_ESCROW`
is set; see `client/devnet_test.go` for the env vars. It is read only.

> Build-sandbox note: the environment this was authored in had no `anchor` or
> `solana` CLI and no network access to `release.solana.com` or `crates.io`, so
> `anchor build` / `anchor test` could not be executed here. The
> `message-codec` host tests (6, incl. byte-parity with the Go vector) and the
> Go client tests (10) DID run and pass offline. Run `anchor test` on a machine
> with the toolchain above to exercise the on-chain path.

## Trust model

The program trusts exactly one thing: the cell ed25519 public key it was
initialized with. On `initialize(cell_pubkey, chain_tag)` that key is written
into the escrow state PDA and never changes. From then on:

- A payout releases funds only against a signature that verifies, under that
  cell key, over the exact attestation bytes naming (market, swap id, recipient,
  amount, seq, expiry). The operator cannot pay an address or an amount the cell
  did not attest: the recipient account key and the amount are folded into the
  signed message, so swapping either breaks the signature match.
- A swap id is paid at most once. The first payout creates a per-swap-id PDA;
  the second attempt to create it fails, on chain, before any transfer.
- `chain_tag` must be the Solana wire value `1`; the escrow refuses an
  attestation minted for another chain.

The key that signs and submits the transactions (the operator / soladad key) is
NOT trusted for correctness: it pays fees and relays, nothing more. Forging a
payout requires the cell signing key, which lives in the cell (gateway), never
in soladad. That separation is what makes v2 non-custodial.

## How ed25519 verification is wired (and why the transaction has two instructions)

Solana has no cheap in-program syscall to verify an arbitrary ed25519 signature.
The standard, audited pattern is instruction introspection:

1. The transaction carries an instruction to the Ed25519 native program
   (`Ed25519SigVerify111111111111111111111111111`). The runtime executes it as
   part of processing the transaction and fails the whole transaction if the
   signature does not verify.
2. The escrow's `payout` instruction reads that sibling instruction back through
   the Instructions sysvar and binds it: it asserts the Ed25519 instruction
   verified OUR cell public key over OUR reconstructed message with the
   signature we were handed. A match means a verified cell signature over our
   exact bytes, with no syscall of our own.

This is a design choice the pinned spec did not spell out but anticipated: the
attestation is split across two instructions (the Ed25519 verify plus the
payout). It changes the transaction SHAPE, not the signed bytes. The message the
cell signs is still exactly `attest.Encode` (12 fields, version, 32-byte domain
= `SHA-256("solada-attestation-v1")`, length-prefixed and big-endian, in order).
The Cardano side and the cell signer stay consistent because they sign and check
the identical bytes; only the on-chain plumbing to reach a verified signature
differs per chain. The Go client (`client/`) and the Anchor tests both compose
the Ed25519 instruction with the same self-contained, single-signature layout
(`message-codec::build_ed25519_instruction_data`), which the program's parser
enforces (num_signatures == 1, every instruction-index == 0xFFFF, so the pubkey,
signature and message all live in that one instruction and cannot be pointed at
another instruction's bytes).

## The redeemed-set PDA (anti-replay)

Each paid swap id gets a `Redeemed` marker account at the PDA

```
seeds = [b"redeemed", escrow_state, sha256(swap_id)]
```

created with Anchor `init` inside `payout`. Creating the same PDA twice fails at
the account-init step, so a replayed attestation is refused on chain before any
transfer. `swap_id` is hashed into the seed (rather than used raw) so a swap id
of any length maps to a fixed 32-byte seed component. A payout that fails a later
check (bad signature, expiry, wrong chain) rolls the whole transaction back,
including the marker, so only a fully successful payout marks a swap redeemed.

## Instructions

- `initialize(cell_pubkey: [u8;32], chain_tag: u8)`: create the escrow state PDA
  and the vault PDA binding, pinning the cell key and chain tag (must be 1).
- `fund(amount: u64)`: move `amount` lamports from the funder (the sweeper) into
  the vault PDA. Anyone may add funds; none of them can take funds out.
- `payout(args, signature)`: verify the attestation (see above), check the chain
  and expiry, mark the swap redeemed, and transfer `amount_minor` lamports from
  the vault to the recipient. `args` carries every attestation field except the
  two constants (version, domain) the program supplies and the recipient, which
  is taken from the recipient account so the signature binds the destination.

## Go client (P2 Escrow)

`client/` implements the chain-agnostic `Escrow` interface the spec pins for P2
(`solada/escrow`): `Fund`, `Payout(signed attestation)`, `IsRedeemed`, `Balance`,
plus an `Initialize` setup helper. It builds and signs the transactions with
`gagliardetto/solana-go` (the same library the corridor uses) and composes the
Ed25519 instruction alongside the payout. It depends on `solada/attest` for the
attestation types and canonical `Encode`. The exact P2 method signatures are
reconciled by the orchestrator at merge; the interface mirror in `client/escrow.go`
is the shape the spec describes.
