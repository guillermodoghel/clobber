//// Unit tests for the one-shot state (thread) token policy: it mints exactly
//// one token when the genesis output is consumed, and refuses everything else
//// (missing genesis input, wrong quantity, extra assets, a burn).

use cardano/address.{from_script}
use cardano/assets.{add, from_asset, from_lovelace}
use cardano/transaction.{
  Input, NoDatum, Output, OutputReference, Transaction, placeholder,
}
use solada/thread_token.{validate_mint}

const policy_id: ByteArray =
  #"44444444444444444444444444444444444444444444444444444444"

const state_name: ByteArray = "solada-escrow"

const genesis_ref: OutputReference =
  OutputReference {
    transaction_id: #"5555555555555555555555555555555555555555555555555555555555555555",
    output_index: 1,
  }

fn genesis_input() -> Input {
  Input {
    output_reference: genesis_ref,
    output: Output {
      address: from_script(#"6666666666666666666666666666666666666666666666666666666666"),
      value: from_lovelace(2_000_000),
      datum: NoDatum,
      reference_script: None,
    },
  }
}

fn other_input() -> Input {
  Input {
    output_reference: OutputReference {
      transaction_id: #"7777777777777777777777777777777777777777777777777777777777777777",
      output_index: 0,
    },
    output: Output {
      address: from_script(#"6666666666666666666666666666666666666666666666666666666666"),
      value: from_lovelace(2_000_000),
      datum: NoDatum,
      reference_script: None,
    },
  }
}

test mint_accepts_one_shot() {
  let tx =
    Transaction {
      ..placeholder,
      inputs: [genesis_input()],
      mint: from_asset(policy_id, state_name, 1),
    }
  validate_mint(genesis_ref, state_name, policy_id, tx)
}

test mint_rejects_without_genesis_input() {
  let tx =
    Transaction {
      ..placeholder,
      inputs: [other_input()],
      mint: from_asset(policy_id, state_name, 1),
    }
  !validate_mint(genesis_ref, state_name, policy_id, tx)
}

test mint_rejects_quantity_two() {
  let tx =
    Transaction {
      ..placeholder,
      inputs: [genesis_input()],
      mint: from_asset(policy_id, state_name, 2),
    }
  !validate_mint(genesis_ref, state_name, policy_id, tx)
}

test mint_rejects_burn() {
  let tx =
    Transaction {
      ..placeholder,
      inputs: [genesis_input()],
      mint: from_asset(policy_id, state_name, -1),
    }
  !validate_mint(genesis_ref, state_name, policy_id, tx)
}

test mint_rejects_extra_asset() {
  // Two asset names minted under this policy: only the state token is allowed.
  let minted =
    from_asset(policy_id, state_name, 1)
      |> add(policy_id, "sneaky", 1)
  let tx =
    Transaction { ..placeholder, inputs: [genesis_input()], mint: minted }
  !validate_mint(genesis_ref, state_name, policy_id, tx)
}

test mint_rejects_wrong_name() {
  let tx =
    Transaction {
      ..placeholder,
      inputs: [genesis_input()],
      mint: from_asset(policy_id, "not-the-token", 1),
    }
  !validate_mint(genesis_ref, state_name, policy_id, tx)
}
