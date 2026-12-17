//// The escrow state (thread) token minting policy. Logic lives in
//// lib/solada/thread_token.ak; this is the thin on-chain wrapper.
////
//// Parameters (applied at compile/instantiation time):
////   genesis_ref: the output reference the genesis transaction must spend
////   state_name:  the asset name to mint (a single token, quantity one)
////
//// Applying a fresh genesis_ref yields a fresh policy id, so each escrow gets
//// its own one-shot token.

use cardano/assets.{PolicyId}
use cardano/transaction.{OutputReference, Transaction}
use solada/thread_token.{validate_mint} as thread_token_lib

validator thread_token(genesis_ref: OutputReference, state_name: ByteArray) {
  mint(_redeemer: Data, policy_id: PolicyId, self: Transaction) {
    validate_mint(genesis_ref, state_name, policy_id, self)
  }

  else(_) {
    fail
  }
}
