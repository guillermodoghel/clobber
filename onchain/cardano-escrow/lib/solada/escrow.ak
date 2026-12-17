//// The Solada v2 Cardano escrow: a spending validator that holds swept funds
//// at a script address and releases a payout only when shown an attestation
//// signed by the cell's key. See README.md for the redeemed-set design and its
//// trust model.
////
//// Redeemed-set mechanism: a single escrow UTxO, made unique by a state
//// (thread) token minted exactly once (validators/thread_token.ak). The datum
//// carries the cell verification key and the list of swap ids already paid.
//// Every payout spends that one UTxO, checks the swap id is not in the list,
//// and re-creates the UTxO with the swap id appended and the token preserved.
//// Because the token is unique and every spend must continue it, there is
//// exactly one escrow UTxO ever and its redeemed set is authoritative: a swap
//// id pays at most once. The cost is throughput (payouts serialize through one
//// UTxO, one per transaction) and a datum that grows with the redeemed set.

use aiken/collection/list
use aiken/interval.{Finite}
use aiken/primitive/bytearray
use cardano/address.{Address, VerificationKey}
use cardano/assets.{AssetName, PolicyId, lovelace_of, quantity_of}
use cardano/transaction.{InlineDatum, Output, OutputReference, Transaction}
use solada/attestation.{Attestation, chain_cardano, format_version, verify}

/// The escrow's on-chain state. cell_vk is the ed25519 key the escrow was
/// initialized with; redeemed is the set of swap ids already paid.
pub type EscrowDatum {
  cell_vk: ByteArray,
  redeemed: List<ByteArray>,
}

/// Two ways to spend the escrow UTxO. Fund tops it up (anyone may add funds,
/// nothing leaves). Payout releases the attested amount to the attested
/// recipient.
pub type EscrowRedeemer {
  Fund
  Payout { attestation: Attestation, signature: ByteArray }
}

/// The enterprise (payment-key-only, no stake) address bytes for a key hash on
/// a given network: a one-byte CIP-19 header (0x60 testnet, 0x61 mainnet)
/// concatenated with the 28-byte key hash. This is exactly the recipient
/// encoding the cell signs, so reconstructing it from a transaction output and
/// comparing to the attestation ties the paid output to the signed recipient.
pub fn enterprise_address_bytes(
  network_id: Int,
  key_hash: ByteArray,
) -> ByteArray {
  bytearray.from_int_big_endian(96 + network_id, 1)
    |> bytearray.concat(key_hash)
}

fn recipient_matches(
  addr: Address,
  network_id: Int,
  recipient: ByteArray,
) -> Bool {
  when addr.payment_credential is {
    VerificationKey(key_hash) ->
      addr.stake_credential == None && enterprise_address_bytes(
        network_id,
        key_hash,
      ) == recipient
    _ -> False
  }
}

/// paid_to_recipient sums the lovelace across every output that goes to the
/// attestation's recipient and reports whether it is at least `amount`.
fn paid_to_recipient(
  tx: Transaction,
  network_id: Int,
  recipient: ByteArray,
  amount: Int,
) -> Bool {
  let paid =
    list.foldl(
      tx.outputs,
      0,
      fn(output, acc) {
        if recipient_matches(output.address, network_id, recipient) {
          acc + lovelace_of(output.value)
        } else {
          acc
        }
      },
    )
  paid >= amount
}

/// upper_bound_before enforces expiry with the transaction's validity interval:
/// a script cannot read a wall clock, so the escrow instead requires the
/// transaction to declare a finite upper validity bound no later than expiry.
/// The bound is Plutus POSIX time in milliseconds; expiry is unix seconds, so
/// the comparison scales by 1000. An open-ended (infinite) upper bound is
/// refused: without it the transaction could settle at any future time.
fn upper_bound_before(tx: Transaction, expiry_seconds: Int) -> Bool {
  when tx.validity_range.upper_bound.bound_type is {
    Finite(upper_millis) -> upper_millis <= expiry_seconds * 1000
    _ -> False
  }
}

fn validate_payout(
  network_id: Int,
  datum: EscrowDatum,
  continuing: EscrowDatum,
  escrow_in: Output,
  escrow_out: Output,
  att: Attestation,
  signature: ByteArray,
  tx: Transaction,
) -> Bool {
  // 1. The signature verifies over the canonical message under the datum's key.
  let signature_ok = verify(att, datum.cell_vk, signature)
  // 2. Version is 1 and the chain is this escrow's (domain is folded into the
  //    signed message, so a wrong domain fails the signature check above).
  let fields_ok = att.version == format_version && att.chain == chain_cardano
  // 3. The swap id has not been paid before (anti-replay).
  let fresh = !list.has(datum.redeemed, att.swap_id)
  // 4. The continuing datum keeps the key and appends exactly this swap id.
  let datum_ok = continuing.cell_vk == datum.cell_vk && continuing.redeemed == [
    att.swap_id,
    ..datum.redeemed
  ]
  // 5. The escrow gives up at most amount_minor lovelace.
  let escrow_retained =
    lovelace_of(escrow_out.value) >= lovelace_of(escrow_in.value) - att.amount_minor
  // 6. The recipient is paid at least amount_minor lovelace.
  let recipient_paid =
    paid_to_recipient(tx, network_id, att.recipient, att.amount_minor)
  // 7. The transaction cannot settle after expiry.
  let not_expired = upper_bound_before(tx, att.expiry)
  signature_ok && fields_ok && fresh && datum_ok && escrow_retained && recipient_paid && not_expired
}

/// validate_spend is the whole spending rule, factored out of the validator so
/// it can be unit tested directly. state_policy and state_name identify the
/// unique escrow thread token; network_id is 0 for testnet, 1 for mainnet.
pub fn validate_spend(
  state_policy: PolicyId,
  state_name: AssetName,
  network_id: Int,
  datum: EscrowDatum,
  redeemer: EscrowRedeemer,
  own_ref: OutputReference,
  tx: Transaction,
) -> Bool {
  // The escrow input being spent.
  expect Some(own_input) =
    list.find(tx.inputs, fn(input) { input.output_reference == own_ref })
  let escrow_in = own_input.output

  // The spent input must carry the thread token: only the one canonical escrow
  // UTxO can ever be spent through this path.
  let input_has_token =
    quantity_of(escrow_in.value, state_policy, state_name) == 1

  // Exactly one continuing output at the same script address carries the token
  // forward. The token is unique, so this both finds the escrow output and
  // forbids splitting or dropping the escrow.
  expect [escrow_out] =
    list.filter(
      tx.outputs,
      fn(output) {
        output.address == escrow_in.address && quantity_of(
          output.value,
          state_policy,
          state_name,
        ) == 1
      },
    )
  expect InlineDatum(continuing_data) = escrow_out.datum
  expect continuing: EscrowDatum = continuing_data

  input_has_token && when redeemer is {
    Fund ->
      // A top-up: the datum is untouched and no funds leave.
      continuing == datum && lovelace_of(escrow_out.value) >= lovelace_of(
        escrow_in.value,
      )
    Payout { attestation, signature } ->
      validate_payout(
        network_id,
        datum,
        continuing,
        escrow_in,
        escrow_out,
        attestation,
        signature,
        tx,
      )
  }
}
