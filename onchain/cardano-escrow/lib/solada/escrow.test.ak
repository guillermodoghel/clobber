//// Unit tests for the escrow spending rule: the accept path and every reject
//// the build spec names (bad signature, wrong chain, replay, expired, wrong
//// recipient, wrong amount), plus the Fund top-up path and the thread-token
//// continuity guard. Fixtures are hand-built transactions; the attestation and
//// its signatures are the frozen cross-language vectors from
//// solada/attestation.

use aiken/interval.{Interval, IntervalBound, Finite, NegativeInfinity}
use cardano/address.{Address, VerificationKey, from_script}
use cardano/assets.{Value, add, from_lovelace}
use cardano/transaction.{
  InlineDatum, Input, NoDatum, Output, OutputReference, Transaction, placeholder,
}
use solada/attestation.{
  sample, sample_cell_vk, sample_signature, sample_solana,
  sample_solana_signature, vector_recipient_key_hash,
}
use solada/escrow.{EscrowDatum, Fund, Payout, validate_spend}

const state_policy: ByteArray =
  #"11111111111111111111111111111111111111111111111111111111"

const state_name: ByteArray = "solada-escrow"

const escrow_script: ByteArray =
  #"22222222222222222222222222222222222222222222222222222222"

const escrow_ref: OutputReference =
  OutputReference {
    transaction_id: #"3333333333333333333333333333333333333333333333333333333333333333",
    output_index: 0,
  }

// The sample attestation's expiry, in unix seconds. The valid range's upper
// bound must be no later than expiry * 1000 milliseconds.
const sample_expiry: Int = 1_724_003_600

fn escrow_addr() -> Address {
  from_script(escrow_script)
}

fn with_token(lovelace: Int) -> Value {
  from_lovelace(lovelace) |> add(state_policy, state_name, 1)
}

fn escrow_input(datum: EscrowDatum, lovelace: Int) -> Input {
  Input {
    output_reference: escrow_ref,
    output: Output {
      address: escrow_addr(),
      value: with_token(lovelace),
      datum: InlineDatum(datum),
      reference_script: None,
    },
  }
}

fn escrow_output(datum: EscrowDatum, lovelace: Int, token: Bool) -> Output {
  let value =
    if token {
      with_token(lovelace)
    } else {
      from_lovelace(lovelace)
    }
  Output {
    address: escrow_addr(),
    value,
    datum: InlineDatum(datum),
    reference_script: None,
  }
}

fn recipient_output(key_hash: ByteArray, lovelace: Int) -> Output {
  Output {
    address: Address {
      payment_credential: VerificationKey(key_hash),
      stake_credential: None,
    },
    value: from_lovelace(lovelace),
    datum: NoDatum,
    reference_script: None,
  }
}

fn before(upper_millis: Int) -> Interval {
  Interval {
    lower_bound: IntervalBound {
      bound_type: NegativeInfinity,
      is_inclusive: True,
    },
    upper_bound: IntervalBound {
      bound_type: Finite(upper_millis),
      is_inclusive: True,
    },
  }
}

fn fresh_datum() -> EscrowDatum {
  EscrowDatum { cell_vk: sample_cell_vk(), redeemed: [] }
}

fn paid_datum() -> EscrowDatum {
  EscrowDatum { cell_vk: sample_cell_vk(), redeemed: ["swap-0001"] }
}

// A transaction that pays the sample attestation: spends the escrow, continues
// it with the swap id appended, and pays the recipient. Individual tests tweak
// the amounts, the datum, the recipient and the validity range.
fn payout_tx(
  in_datum: EscrowDatum,
  out_datum: EscrowDatum,
  escrow_in_lovelace: Int,
  escrow_out_lovelace: Int,
  escrow_out_token: Bool,
  recipient_key_hash: ByteArray,
  recipient_lovelace: Int,
  validity: Interval,
) -> Transaction {
  Transaction {
    ..placeholder,
    inputs: [escrow_input(in_datum, escrow_in_lovelace)],
    outputs: [
      escrow_output(out_datum, escrow_out_lovelace, escrow_out_token),
      recipient_output(recipient_key_hash, recipient_lovelace),
    ],
    validity_range: validity,
  }
}

fn run(
  datum: EscrowDatum,
  redeemer: escrow.EscrowRedeemer,
  tx: Transaction,
) -> Bool {
  validate_spend(state_policy, state_name, 0, datum, redeemer, escrow_ref, tx)
}

fn payout(signature: ByteArray) -> escrow.EscrowRedeemer {
  Payout { attestation: sample(), signature }
}

// ## Accept path

test payout_accepts_valid() {
  let tx =
    payout_tx(
      fresh_datum(),
      paid_datum(),
      10_000_000,
      7_500_000,
      True,
      vector_recipient_key_hash,
      2_500_000,
      before(sample_expiry * 1000),
    )
  run(fresh_datum(), payout(sample_signature()), tx)
}

test payout_accepts_when_recipient_overpaid() {
  // Paying more than attested only costs the operator; still valid.
  let tx =
    payout_tx(
      fresh_datum(),
      paid_datum(),
      10_000_000,
      7_500_000,
      True,
      vector_recipient_key_hash,
      3_000_000,
      before(sample_expiry * 1000),
    )
  run(fresh_datum(), payout(sample_signature()), tx)
}

// ## Rejects that return False

test payout_rejects_bad_signature() {
  // Flip the last byte of the frozen signature.
  let bad =
    #"a3301991b8940e415fca87b3271765f8a69b0d9db22db78c973cbec5acca1fa19565963532d39391b7769a4e12479c40885742e03e3c70661da171dc3f1fbe0c"
  let tx =
    payout_tx(
      fresh_datum(),
      paid_datum(),
      10_000_000,
      7_500_000,
      True,
      vector_recipient_key_hash,
      2_500_000,
      before(sample_expiry * 1000),
    )
  !run(fresh_datum(), payout(bad), tx)
}

test payout_rejects_wrong_chain() {
  // A validly signed attestation, but for Solana (chain 1).
  let tx =
    payout_tx(
      fresh_datum(),
      paid_datum(),
      10_000_000,
      7_500_000,
      True,
      vector_recipient_key_hash,
      2_500_000,
      before(sample_expiry * 1000),
    )
  let redeemer =
    Payout {
      attestation: sample_solana(),
      signature: sample_solana_signature(),
    }
  !run(fresh_datum(), redeemer, tx)
}

test payout_rejects_replay() {
  // The swap id is already in the redeemed set.
  let already = EscrowDatum { cell_vk: sample_cell_vk(), redeemed: ["swap-0001"] }
  let continuing =
    EscrowDatum { cell_vk: sample_cell_vk(), redeemed: ["swap-0001", "swap-0001"] }
  let tx =
    payout_tx(
      already,
      continuing,
      10_000_000,
      7_500_000,
      True,
      vector_recipient_key_hash,
      2_500_000,
      before(sample_expiry * 1000),
    )
  !run(already, payout(sample_signature()), tx)
}

test payout_rejects_expired() {
  // The validity upper bound is one millisecond past expiry.
  let tx =
    payout_tx(
      fresh_datum(),
      paid_datum(),
      10_000_000,
      7_500_000,
      True,
      vector_recipient_key_hash,
      2_500_000,
      before(sample_expiry * 1000 + 1),
    )
  !run(fresh_datum(), payout(sample_signature()), tx)
}

test payout_rejects_open_ended_validity() {
  // No finite upper bound means the transaction could settle any time; refuse.
  let tx =
    payout_tx(
      fresh_datum(),
      paid_datum(),
      10_000_000,
      7_500_000,
      True,
      vector_recipient_key_hash,
      2_500_000,
      interval.everything,
    )
  !run(fresh_datum(), payout(sample_signature()), tx)
}

test payout_rejects_wrong_recipient() {
  // Pay a different key hash than the one signed.
  let other = #"00000000000000000000000000000000000000000000000000000000"
  let tx =
    payout_tx(
      fresh_datum(),
      paid_datum(),
      10_000_000,
      7_500_000,
      True,
      other,
      2_500_000,
      before(sample_expiry * 1000),
    )
  !run(fresh_datum(), payout(sample_signature()), tx)
}

test payout_rejects_underpaid_recipient() {
  // Recipient gets less than the attested amount.
  let tx =
    payout_tx(
      fresh_datum(),
      paid_datum(),
      10_000_000,
      8_000_000,
      True,
      vector_recipient_key_hash,
      2_000_000,
      before(sample_expiry * 1000),
    )
  !run(fresh_datum(), payout(sample_signature()), tx)
}

test payout_rejects_escrow_overdrained() {
  // The escrow gives up more than amount_minor (retains only 5 ADA of 10).
  let tx =
    payout_tx(
      fresh_datum(),
      paid_datum(),
      10_000_000,
      5_000_000,
      True,
      vector_recipient_key_hash,
      2_500_000,
      before(sample_expiry * 1000),
    )
  !run(fresh_datum(), payout(sample_signature()), tx)
}

test payout_rejects_redeemed_set_not_extended() {
  // The continuing datum fails to record the swap id.
  let tx =
    payout_tx(
      fresh_datum(),
      fresh_datum(),
      10_000_000,
      7_500_000,
      True,
      vector_recipient_key_hash,
      2_500_000,
      before(sample_expiry * 1000),
    )
  !run(fresh_datum(), payout(sample_signature()), tx)
}

test payout_rejects_cell_key_swapped() {
  // The continuing datum tries to install a different cell key.
  let continuing =
    EscrowDatum {
      cell_vk: #"0000000000000000000000000000000000000000000000000000000000000000",
      redeemed: ["swap-0001"],
    }
  let tx =
    payout_tx(
      fresh_datum(),
      continuing,
      10_000_000,
      7_500_000,
      True,
      vector_recipient_key_hash,
      2_500_000,
      before(sample_expiry * 1000),
    )
  !run(fresh_datum(), payout(sample_signature()), tx)
}

// ## Rejects that fail (the thread-token continuity guard)

test payout_fails_without_continuing_token() fail {
  // The continuing escrow output does not carry the state token: there is no
  // valid continuing output, so the validator aborts.
  let tx =
    payout_tx(
      fresh_datum(),
      paid_datum(),
      10_000_000,
      7_500_000,
      False,
      vector_recipient_key_hash,
      2_500_000,
      before(sample_expiry * 1000),
    )
  run(fresh_datum(), payout(sample_signature()), tx)
}

// ## Fund path

test fund_accepts_topup() {
  // Same datum, more lovelace: a valid top-up.
  let tx =
    Transaction {
      ..placeholder,
      inputs: [escrow_input(fresh_datum(), 10_000_000)],
      outputs: [escrow_output(fresh_datum(), 15_000_000, True)],
    }
  run(fresh_datum(), Fund, tx)
}

test fund_rejects_fund_withdrawal() {
  // Fund must never let funds leave.
  let tx =
    Transaction {
      ..placeholder,
      inputs: [escrow_input(fresh_datum(), 10_000_000)],
      outputs: [escrow_output(fresh_datum(), 9_000_000, True)],
    }
  !run(fresh_datum(), Fund, tx)
}

test fund_rejects_datum_change() {
  // Fund must not rewrite the datum (it could clear the redeemed set).
  let tx =
    Transaction {
      ..placeholder,
      inputs: [escrow_input(paid_datum(), 10_000_000)],
      outputs: [escrow_output(fresh_datum(), 12_000_000, True)],
    }
  !run(paid_datum(), Fund, tx)
}
