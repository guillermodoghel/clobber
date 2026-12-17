//// The escrow's state (thread) token: a one-shot minting policy that mints
//// exactly one token, exactly once. Uniqueness comes from tying the mint to a
//// specific genesis output reference: an output can be spent only once, so a
//// policy that requires that output to be consumed can fire only once. This is
//// what makes the escrow a single, well-defined UTxO whose redeemed set is
//// authoritative. Burning is refused too (the genesis output is long gone by
//// then), so the token, and therefore the escrow, is permanent.

use aiken/collection/dict
use aiken/collection/list
use cardano/assets.{AssetName, PolicyId, tokens}
use cardano/transaction.{OutputReference, Transaction}

/// validate_mint permits exactly the genesis mint of one token named
/// state_name under this policy, and nothing else.
pub fn validate_mint(
  genesis_ref: OutputReference,
  state_name: AssetName,
  policy_id: PolicyId,
  tx: Transaction,
) -> Bool {
  // The genesis output must be consumed by this transaction. Because a UTxO is
  // spendable only once, this bounds the whole policy to a single firing.
  let spends_genesis =
    list.any(tx.inputs, fn(input) { input.output_reference == genesis_ref })
  // This policy mints one asset name at quantity one, and nothing else. A burn
  // (negative quantity) or an extra asset fails the equality.
  let minted = tokens(tx.mint, policy_id) |> dict.to_pairs()
  spends_genesis && minted == [Pair(state_name, 1)]
}
