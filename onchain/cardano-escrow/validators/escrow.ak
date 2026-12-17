//// The escrow spending validator. All logic lives in lib/solada/escrow.ak so
//// it can be unit tested directly; this is the thin on-chain wrapper.
////
//// Parameters (applied at compile/instantiation time):
////   state_policy: the policy id of the escrow thread token
////   state_name:   the asset name of the escrow thread token
////   network_id:   0 for testnet (preprod), 1 for mainnet
////
//// The datum is the EscrowDatum; a UTxO at this address with no datum, or a
//// datum of another shape, is not spendable through this validator.

use cardano/assets.{AssetName, PolicyId}
use cardano/transaction.{OutputReference, Transaction}
use solada/escrow.{EscrowDatum, EscrowRedeemer, validate_spend} as escrow_lib

validator escrow(
  state_policy: PolicyId,
  state_name: AssetName,
  network_id: Int,
) {
  spend(
    datum: Option<EscrowDatum>,
    redeemer: EscrowRedeemer,
    own_ref: OutputReference,
    self: Transaction,
  ) {
    expect Some(d) = datum
    validate_spend(
      state_policy,
      state_name,
      network_id,
      d,
      redeemer,
      own_ref,
      self,
    )
  }

  else(_) {
    fail
  }
}
