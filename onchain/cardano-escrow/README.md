# Solada v2 Cardano escrow (P4)

The Cardano half of Solada v2 non-custodial settlement: a spending validator that
holds swept funds at a script address and releases a payout ONLY when shown an
attestation signed by the cell's ed25519 key, plus a Go client that drives it.
This is work package P4 of `docs/solada-v2-build-spec.md`; the pinned attestation
format is the contract, and `solada/attest/attest.go` is its Go reference.

This is the testnet reference build. It targets Cardano **preprod** only. It is
unaudited, never touches mainnet, and its automated tests never touch the
network. The mainnet gates (a security audit of the contract, the regulatory
read, customer funding) stand and are not waived here.

## Layout

```
onchain/cardano-escrow/
  aiken.toml                       project (Aiken v1.1.23, Plutus V3, stdlib v3.1.0)
  plutus.json                      compiled blueprint (aiken build)
  lib/solada/attestation.ak        the pinned attestation: canonical bytes + ed25519 verify
  lib/solada/escrow.ak             the escrow spend logic (Fund + Payout)
  lib/solada/thread_token.ak       the one-shot state (thread) token mint logic
  lib/solada/*.test.ak             unit + property tests for the above
  validators/escrow.ak             the spend validator (thin wrapper over lib)
  validators/thread_token.ak       the mint policy (thin wrapper over lib)
  client/                          the Go client (implements the P2 Escrow interface)
  client/sidecar/                  the Node (lucid) sidecar that builds/submits txs
```

## Build and test

```sh
aiken build     # compiles the validators, writes plutus.json
aiken check     # type checks and runs all tests
```

`aiken check` runs 28 tests green under **Aiken v1.1.23** (stdlib v3.1.0, Plutus
V3): the attestation encoding oracle, the escrow accept path and every reject,
the Fund path, and the one-shot mint. `aiken build` and `aiken check` fetch the
stdlib package from GitHub at build time (like `go mod download`); that is the
only network they touch.

The Go client:

```sh
cd client
go vet ./...
go test ./...   # mocks the sidecar and Blockfrost; no network
```

The sidecar's input layer:

```sh
cd client/sidecar
node --test     # dependency-free input validation; no node_modules, no network
```

## The pinned attestation (the contract)

An attestation is 12 fields serialized to canonical bytes and signed by the
cell's ed25519 key. The wire format is pinned in the build spec and reproduced
byte for byte in `lib/solada/attestation.ak`:

- `version` (u8 = 1), then a 32-byte `domain` = SHA-256("solada-attestation-v1"),
- then the length-prefixed and big-endian fields in the pinned order: `cell_id`,
  `market`, `swap_id`, `chain` (u8), `recipient`, `currency`, `amount_minor`
  (u64), `settle_seq` (u64), `issued_at` (i64), `expiry` (i64).
- A variable field is a 2-byte big-endian length prefix followed by its bytes.

`message_matches_frozen_vector` and `verify_accepts_frozen_vector` assert the
Aiken encoder reproduces the exact bytes and signature that the Go
`attest.Encode`/`attest.Sign` produce. The frozen vector is hardcoded in
`attestation.ak` because P1's `solada/attest/testdata/vectors.json` is not
present in this worktree; a `TODO(orchestrator)` marks where to wire that file in
so a change to the frozen vectors fails this module rather than drifting.

The escrow verifies, in order (`validate_spend` / `validate_payout`):

1. the ed25519 signature over the recomputed message, against the cell key in
   the datum (`verify_ed25519_signature`),
2. `version == 1` and `chain == 2` (Cardano); the domain is folded into the
   signed bytes, so a wrong domain fails the signature check,
3. `swap_id` is not in the on-chain redeemed set (anti-replay),
4. the transaction cannot settle after `expiry` (validity interval, below),
5. the paid output goes to the attestation's recipient for at least
   `amount_minor` lovelace, and the escrow gives up at most `amount_minor`.

## The redeemed-set design and its trust model

On a UTxO ledger there is no global mutable "set", so pay-at-most-once is the
interesting part. This is the chosen mechanism; it favors conservative
correctness over throughput.

**A single escrow UTxO, made unique by a one-shot state (thread) token.**

- The escrow is one UTxO at the validator's script address. Its inline datum is
  `EscrowDatum { cell_vk, redeemed }`: the cell verification key the escrow was
  initialized with, and the list of swap ids already paid.
- A state token (an NFT) marks that one UTxO. Its minting policy
  (`thread_token`) is a one-shot: it mints exactly one token, and only in a
  transaction that spends a chosen genesis output reference. Because an output
  can be spent once, the policy can fire once, so the token, and therefore the
  canonical escrow UTxO, is unique for all time. Burning is refused too, so the
  token is permanent.
- Every spend of the escrow must continue the token into exactly one output at
  the same script address (`expect [escrow_out] = filter(token == 1)`), and the
  spent input must itself carry the token. So the one escrow UTxO is the only
  thing this validator will ever release funds from, and it always survives.
- A `Payout` appends the swap id to `redeemed` in the continuing datum and
  refuses a swap id already there. Because the set lives in the one UTxO and the
  UTxO is unique, the set is authoritative: a swap id pays at most once, even
  against a malicious operator, who cannot fork a second escrow with an empty
  set (they cannot mint a second token).
- A `Fund` top-up spends the escrow and re-creates it with the same datum and no
  less lovelace, so funding can never move funds out or rewrite the redeemed
  set.

**Assumptions and costs, stated plainly:**

- *Throughput is bounded.* All funds and payouts serialize through one UTxO:
  one operation per transaction, and a fresh payout cannot be built until the
  previous one settles (it changes the UTxO being spent). At Solada's testnet
  volumes this is ample; a high-throughput escrow would need sharding
  (several escrows, funds split across them) or a different anti-replay design.
- *The datum grows with the redeemed set.* Each payout adds a swap id to an
  on-chain list, and a Plutus datum is bounded (~16 KiB). After a few hundred
  payouts the escrow must be rotated (drained to a fresh escrow with an empty
  set). This is a known limit of the datum-list design, not a bug.
- *Funds sent to the script address WITHOUT the token are unrecoverable.* The
  validator refuses any spend whose input lacks the token, so a raw transfer to
  the escrow address (bypassing the client's Fund) is stuck forever. Only fund
  through the client.
- *Fund is permissionless.* Anyone may top up (it can only add funds), which is
  a minor griefing surface: a spammer could keep changing the escrow's UTxO ref
  and force in-flight payouts to be rebuilt. A production version would gate
  Fund behind the operator's signature. It is not a safety issue.
- *Recipients are testnet enterprise addresses.* The validator reconstructs the
  recipient as a CIP-19 enterprise address (a one-byte header plus the 28-byte
  payment key hash, no stake part) and compares it to the signed `recipient`
  bytes. The cell must attest enterprise addresses; a staked or script recipient
  will not match. `network_id` (0 testnet, 1 mainnet) is a validator parameter.

**Separation of duties.** Two keys, never the same box in production:

- The *cell key* signs attestations (gateway side, P5). It authorizes WHAT gets
  paid (recipient, amount, swap id) and is the only thing that can release
  escrow funds. It never lives in soladad.
- The *operator key* (the sidecar's `operator_key_file`) pays the transaction
  fee and signs the transaction envelope. It can build and submit a payout but
  cannot change the recipient or amount, cannot pay a swap id the cell did not
  attest, and cannot replay one. On its own it moves nothing. This is what makes
  v2 non-custodial: compromising the operator does not drain the escrow.

## Expiry via the transaction validity interval

A script cannot read a wall clock, so expiry is enforced against the
transaction's validity interval. `validate_payout` requires the interval's upper
bound to be `Finite(t)` with `t <= expiry * 1000`. The attestation's `expiry` is
unix **seconds**; a Plutus validity bound is POSIX **milliseconds**, hence the
`* 1000`. An open-ended (infinite) upper bound is refused: without a declared
ttl the transaction could settle at any future time, past expiry. The sidecar
sets `validTo(expiry * 1000)` on the payout transaction.

## The sidecar contract

`client/sidecar` is a Node script driven by the Go client through `os/exec`, one
transaction per invocation, then exit, mirroring `solada/cardanosign/sidecar`.
The CML wasm module is expensive to hold resident, so the process is never left
running.

- **stdin**: one JSON object. `op` is `"fund"` or `"payout"`. Common fields:
  `network` (preprod/preview only), `blockfrost_key` (on stdin, never argv or
  env), `operator_key_file` or `operator_mnemonic_file`, `script_address`,
  `spend_script_cbor`, `state_policy`, `state_name_hex`. Fund adds
  `amount_lovelace`, `genesis`, and on genesis `mint_script_cbor`,
  `genesis_tx_hash`, `genesis_index`, `cell_vk_hex`. Payout adds the attestation
  fields (`swap_id`, `recipient_hex`, `amount_minor` and `settle_seq` as decimal
  strings, `expiry`, ...) and `signature_hex`. The full schema and its
  validation are in `input.js`.
- **stdout**: `{"tx_id":"..."}` on success (exit 0), or
  `{"error":"...","phase":"..."}` on failure (exit 1). The `phase` is the
  idempotency signal: any phase before `submit` (input, load, connect, build,
  sign) proves nothing was broadcast and a retry is free; at `submit` the
  outcome is unknowable and the caller reconciles from chain state before acting
  again.

`input.js` is dependency-free and unit tested with `node --test`; that is the
layer the offline bar covers. `index.js` builds the fund and payout transactions
with lucid-evolution (mint + inline datum for genesis, spend-with-redeemer for
top-up and payout, `validTo` for expiry). The lucid transaction building is
exercised only against preprod (the P4 smoke, gated and out of scope for the
offline bar); treat `index.js` as the reference to run and verify on preprod.

## The Go client

`client` implements the chain-agnostic `Escrow` interface from build spec P2:

```go
Fund(ctx, amountMinor int64) (txID string, err error)
Payout(ctx, signed attest.Signed) (txID string, err error)
IsRedeemed(ctx, swapID string) (bool, error)
Balance(ctx) (int64, error)
```

- `Fund` creates the escrow on first call (genesis: mint the token, create the
  UTxO with an empty datum) and tops it up afterward, deciding which by looking
  for the token UTxO on chain.
- `Payout` verifies the signature locally and checks the chain (a fast reject
  that never leaves the box), then relays the attestation to the sidecar. It
  never holds the cell key; the on-chain validator is the authority that
  releases funds and enforces pay-at-most-once.
- `IsRedeemed` reads the authoritative on-chain datum (the same redeemed list
  the validator checks) via Blockfrost.
- `Balance` reads the escrow UTxO's lovelace via Blockfrost.

Writes go through the sidecar; reads go through Blockfrost, both mirroring
`solada/cardanosign`. Tests mock the sidecar (a `/bin/sh` stub through the real
`exec` runner, plus an in-process fake) and Blockfrost (`httptest`), so
`go test` needs no network.

P2's package `solada/escrow` is not present in this worktree, so the `Escrow`
interface is restated in `client/escrow.go` and the client is asserted against
it (`var _ Escrow = (*Client)(nil)`). When P2 lands, the orchestrator reconciles
the two; the method set is the contract.

The escrow instance's parameters (script address, applied validator CBOR, the
state token policy id and name, the cell key in the datum) come from
`aiken build` plus a one-time address derivation, supplied to the client through
`Config`.

## Deriving and deploying a preprod escrow

The one-time derivation and the genesis fund, run for real on preprod. Every
step that touches the vault key or the chain runs on the box.

1. **Build the validators.** `aiken build` writes `plutus.json`. The mint policy
   is parameterized by `(genesis_ref, state_name)` and the spend validator by
   `(state_policy, state_name, network_id)`.

2. **Install the escrow sidecar.** It is a SEPARATE `npm ci` from cardanosign's
   (same lucid-evolution, its own `node_modules`). Deploy `client/sidecar` to
   the box (for the corridor, `/opt/solada/escrow-sidecar`) and `npm ci` there.

3. **Pick a genesis output ref.** Any still-unspent vault UTxO with enough ada
   to fund the escrow plus fees. Note its `txhash#index`. It must still be
   unspent when the genesis mint runs, so pick a stable one and fund promptly.

4. **Derive the instance.** From the sidecar dir (its `node_modules` pins the
   lucid the sidecar runs, so the address is exactly the one it will hash the
   spend script to at payout):

   ```sh
   node derive.mjs ../../plutus.json <genesisTxHash> <genesisIndex> solada Preprod
   ```

   It prints `state_policy_id`, `state_name_hex`, `script_address`,
   `mint_script_cbor` and `spend_script_cbor`. Cross-checked against
   `aiken blueprint policy` / `aiken blueprint address`, which agree exactly.

5. **Genesis fund.** Fetch the cell verification key from the gateway
   (`GET /admin/v1/attestation_key`, hex, 32 bytes: it goes in the escrow
   datum), then, on the box, with the vault key and the escrow sidecar:

   ```sh
   escrow-admin -action genesis \
     -network preprod \
     -script-address <script_address> \
     -spend-script-cbor <spend_script_cbor> \
     -state-policy-id <state_policy_id> -state-name-hex <state_name_hex> \
     -mint-script-cbor <mint_script_cbor> \
     -genesis-txhash <genesisTxHash> -genesis-index <genesisIndex> \
     -cell-vk-hex <cell_vk_hex> \
     -operator-key-file /data/solada/cardano-vault/vault.skey \
     -sidecar /opt/solada/escrow-sidecar/index.js \
     -amount-lovelace <fund_amount>
   ```

   This mints the one-shot thread token and creates the single escrow UTxO with
   datum `(cell_vk, [])`. `escrow-admin -action show ...` reads its balance;
   `-action fund` tops it up later.

6. **Wire soladad.** Set `SOLADA_CARDANO_PAYOUT_MODE=escrow` and the
   `SOLADA_CARDANO_ESCROW_*` payout params (script address, spend cbor, policy
   id, state name, sidecar path) from the derive output. The cell key, mint cbor
   and genesis ref are genesis-only and are NOT needed by a payout-only soladad.
   Restart and smoke a SOL to ADA swap: the winner's ada is released by the
   validator against the cell attestation, not by the vault key.
