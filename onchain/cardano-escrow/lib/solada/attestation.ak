//// The pinned Solada attestation, reproduced on Cardano exactly as the Go
//// reference (solada/attest/attest.go) and the build spec
//// (docs/solada-v2-build-spec.md) pin it. The canonical message bytes are the
//// cross-language contract: this module recomputes them and verifies the
//// cell's ed25519 signature over them with the Plutus `verifyEd25519Signature`
//// builtin. Nobody edits the wire format here without going back to the spec.

use aiken/crypto.{sha2_256, verify_ed25519_signature}
use aiken/primitive/bytearray

/// The only format version.
pub const format_version: Int = 1

/// The Cardano wire value for the `chain` field (1 = solana, 2 = cardano).
pub const chain_cardano: Int = 2

/// A constant mixed into every message so a Solada attestation signature can
/// never be replayed as some other protocol's message. It is
/// SHA-256("solada-attestation-v1"), computed once; the `domain_is_pinned`
/// test proves this literal is that digest.
pub const domain: ByteArray =
  #"1e0b1c09d14943c6a164ace974c3c0a4ecb6b6a40822a79e6807fb51aff178c1"

/// The cell's signed statement that a swap owes a specific payout on a specific
/// chain. Field order and widths are the wire format; see the build spec.
pub type Attestation {
  version: Int,
  cell_id: ByteArray,
  market: ByteArray,
  swap_id: ByteArray,
  chain: Int,
  recipient: ByteArray,
  currency: ByteArray,
  amount_minor: Int,
  settle_seq: Int,
  issued_at: Int,
  expiry: Int,
}

/// put_var prepends a 2-byte big-endian length prefix to a variable field,
/// exactly as `attest.Encode` does in Go. A field longer than the prefix can
/// hold makes `from_int_big_endian` fail, which mirrors the Go encoder's cap.
fn put_var(field: ByteArray) -> ByteArray {
  bytearray.from_int_big_endian(bytearray.length(field), 2)
    |> bytearray.concat(field)
}

/// message returns the canonical bytes the cell signs: version, the 32-byte
/// domain, then the length-prefixed and big-endian fields in the pinned order.
/// It is byte-identical to `attest.Encode` in Go for every attestation whose
/// integer fields are non-negative and fit their fixed widths (all realistic
/// amounts, sequence numbers and timestamps do).
pub fn message(att: Attestation) -> ByteArray {
  bytearray.from_int_big_endian(att.version, 1)
    |> bytearray.concat(domain)
    |> bytearray.concat(put_var(att.cell_id))
    |> bytearray.concat(put_var(att.market))
    |> bytearray.concat(put_var(att.swap_id))
    |> bytearray.concat(bytearray.from_int_big_endian(att.chain, 1))
    |> bytearray.concat(put_var(att.recipient))
    |> bytearray.concat(put_var(att.currency))
    |> bytearray.concat(bytearray.from_int_big_endian(att.amount_minor, 8))
    |> bytearray.concat(bytearray.from_int_big_endian(att.settle_seq, 8))
    |> bytearray.concat(bytearray.from_int_big_endian(att.issued_at, 8))
    |> bytearray.concat(bytearray.from_int_big_endian(att.expiry, 8))
}

/// verify recomputes the message and checks the ed25519 signature under the
/// cell verification key. It is the on-chain mirror of `attest.Verify` in Go.
/// The redeemed-set, expiry and chain checks live in the escrow, not here.
pub fn verify(
  att: Attestation,
  cell_vk: ByteArray,
  signature: ByteArray,
) -> Bool {
  verify_ed25519_signature(cell_vk, message(att), signature)
}

// ## Frozen cross-language vectors
//
// These bytes come from the canonical Go encoder (solada/attest.Encode) and
// ed25519.Sign, run over the attestation in sample() below and the same fixed
// demo seed solada/attest/testdata/vectors.json uses
// (0102030405060708090a0b0c0d0e0f101112131415161718191a1b1c1d1e1f20): the two
// share their key material, not a JSON case, since this module has no file IO
// to load one and the recipient here is a realistic 29-byte enterprise address
// the escrow tests decompose, not the JSON file's illustrative 57-byte one.
//
// Regenerate with `make gen-cardano-attest-vectors` (solada/attest/cmd/gencardanovectors)
// after changing sample(), sample_solana() or the wire format; that command
// recomputes these constants from the Go reference so a drift fails loudly
// instead of silently.

// gen:cardano-attest-vectors:begin
const vector_cell_vk: ByteArray =
  #"79b5562e8fe654f94078b112e8a98ba7901f853ae695bed7e0e3910bad049664"

const vector_signature: ByteArray =
  #"a3301991b8940e415fca87b3271765f8a69b0d9db22db78c973cbec5acca1fa19565963532d39391b7769a4e12479c40885742e03e3c70661da171dc3f1fbe0d"

const vector_message: ByteArray =
  #"011e0b1c09d14943c6a164ace974c3c0a4ecb6b6a40822a79e6807fb51aff178c1000973616e64626f782d310007534f4c2d4144410009737761702d3030303102001d600c6d5d405d2e9a2122624963ea3ffeeb6570b31a790db08d6e3cd38d000341444100000000002625a000000000000010920000000066c227000000000066c23510"
// gen:cardano-attest-vectors:end

/// The 28-byte payment key hash inside the vector's 29-byte recipient
/// (recipient = enterprise header 0x60 concatenated with this hash).
pub const vector_recipient_key_hash: ByteArray =
  #"0c6d5d405d2e9a2122624963ea3ffeeb6570b31a790db08d6e3cd38d"

/// sample is the attestation those frozen bytes encode.
pub fn sample() -> Attestation {
  Attestation {
    version: 1,
    cell_id: "sandbox-1",
    market: "SOL-ADA",
    swap_id: "swap-0001",
    chain: chain_cardano,
    recipient: #"600c6d5d405d2e9a2122624963ea3ffeeb6570b31a790db08d6e3cd38d",
    currency: "ADA",
    amount_minor: 2_500_000,
    settle_seq: 4242,
    issued_at: 1_724_000_000,
    expiry: 1_724_003_600,
  }
}

pub fn sample_cell_vk() -> ByteArray {
  vector_cell_vk
}

pub fn sample_signature() -> ByteArray {
  vector_signature
}

// A second frozen vector: the same fields but chain = 1 (Solana), validly
// signed by the same cell key. It lets the escrow tests prove the chain check
// rejects a genuinely signed attestation meant for another chain. Also
// regenerated by `make gen-cardano-attest-vectors`.
// gen:cardano-attest-solana-signature:begin
const vector_solana_signature: ByteArray =
  #"0313d424525476fb6c83ac6599de291f7e83a5118a577f6f05852fab86dd62281136cff3603eb924cfe18b8955ad723ab459da0680651f807aee6ddbefa5670b"
// gen:cardano-attest-solana-signature:end

/// sample_solana is the sample attestation with chain set to Solana (1).
pub fn sample_solana() -> Attestation {
  Attestation { ..sample(), chain: 1 }
}

pub fn sample_solana_signature() -> ByteArray {
  vector_solana_signature
}

test verify_accepts_solana_vector() {
  // The Solana attestation is validly signed; only the escrow's chain check,
  // not the signature, should reject it.
  verify(sample_solana(), vector_cell_vk, vector_solana_signature)
}

test domain_is_pinned() {
  sha2_256("solada-attestation-v1") == domain
}

test message_matches_frozen_vector() {
  message(sample()) == vector_message
}

test verify_accepts_frozen_vector() {
  verify(sample(), vector_cell_vk, vector_signature)
}

test verify_rejects_flipped_signature_bit() {
  // Flip the last byte of the signature: 0x0d -> 0x0c.
  let bad =
    #"a3301991b8940e415fca87b3271765f8a69b0d9db22db78c973cbec5acca1fa19565963532d39391b7769a4e12479c40885742e03e3c70661da171dc3f1fbe0c"
  !verify(sample(), vector_cell_vk, bad)
}

test verify_rejects_tampered_amount() {
  // A different amount than the one signed must not verify.
  let tampered = Attestation { ..sample(), amount_minor: 9_999_999 }
  !verify(tampered, vector_cell_vk, vector_signature)
}
