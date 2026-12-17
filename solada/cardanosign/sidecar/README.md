# Solada Cardano payout sidecar

One ADA payout per invocation, then exit. Spawned by `solada/cardanosign`'s
`Executor` through `os/exec`; never left resident. On the 1 GiB demo box a
resident signer is not affordable: loading the CML wasm module peaks around
220 MiB of RSS and takes about 1.1 s (measured 2026-08-23, node v22, macOS
arm64), which is fine for the few seconds a payout takes and not fine all day.

## Contract

Input, one JSON object on stdin:

| field | required | notes |
| --- | --- | --- |
| `network` | yes | `preprod`, `preview` or `mainnet` |
| `blockfrost_key` | yes | project key for that network, stdin only, never argv or env |
| `vault_key_file` | one of | path to a CIP-5 `ed25519_sk1...` bech32 key, the format `cardanosign.KeyStore` writes |
| `vault_mnemonic_file` | one of | path to a BIP-39 mnemonic, derived as an Enterprise address |
| `to_address` | yes | bech32 payment address on `network` |
| `amount_lovelace` | yes | positive integer, or a decimal string for amounts past 2^53-1 |
| `withdrawal_id` | yes | at most 64 bytes, stamped into the transaction metadata |
| `blockfrost_url` | no | overrides the network default, for tests |
| `metadata_label` | no | decimal string, defaults to the label below |

Output, one JSON object on stdout:

- `{"tx_id":"..."}` and exit 0 on success.
- `{"error":"...","phase":"..."}` and exit 1 on failure.

The Go wrapper reads the JSON, not the exit code: a well formed result is the
truth about the payout regardless of how the process exited.

## The phase field, and why it exists

`phase` is one of `input`, `load`, `connect`, `wallet`, `build`, `sign`,
`submit`. Everything before `submit` proves the transaction never reached the
network, so the caller may retry immediately. Once the phase is `submit` the
outcome is unknowable from inside this process, so the caller must go through
metadata recovery instead of signing again. An unexpected throw is reported as
`submit` for that reason: the conservative reading is the safe one.

## Metadata label

`1397507137` (`0x534C4441`, the big endian ASCII of "SLDA"). The value is

```json
{ "v": 1, "wid": "<withdrawal id>" }
```

It is not in the CIP-10 registry and effectively nothing else on preprod uses
it, which is what makes `GET /metadata/txs/labels/1397507137` a usable recovery
index for the executor. A popular label (674, the CIP-20 message label, is the
tempting one) would bury our transactions under everyone else's. Keep the value
in step with `DefaultMetadataLabel` in `../executor.go`; a Go test asserts they
match.

## Dependency

`@lucid-evolution/lucid` 0.6.2 (Anastasia Labs), with the built in Blockfrost
provider. Chosen over the original `lucid-cardano`, which last published in
February 2026: lucid-evolution is the maintained successor, published 0.6.2 ten
days before this was written, and it ships the Blockfrost provider, CIP-5 key
selection and metadata attachment this sidecar needs with no extra packages.
`package-lock.json` pins the whole tree, hashes included: this process signs
transactions, so the install has to be reproducible.

If lucid ever disappoints, the documented fallback (docs/solada-demo-plan.md)
is `cardano-cli` in exactly this per-invocation role. The Go side would not
change: the contract above is the seam.

## Install and run

```sh
npm ci            # in this directory, on the box, once per deploy
npm test          # node --test, no network, no node_modules needed
echo '{"network":"preprod", ...}' | node index.js
```

`npm test` and the Go test that wraps it (`TestSidecarJS`) run without
`node_modules` and without network: `input.js` has no dependencies and
`index.js` only reaches the lazy `require` of lucid after the input is valid
and the vault key file has been read.
