// Derive the Solada Cardano escrow instance parameters with the SAME
// lucid-evolution the sidecar runs (pinned in package.json), so the script
// address we fund is byte-for-byte the one lucid will hash the spend script to
// at payout time. Cross-checked against `aiken blueprint policy` / `address`,
// which agree exactly.
//
// Run after `npm ci` here, from a chosen, still-unspent vault output ref:
//   node derive.mjs ../../plutus.json <genesisTxHash> <genesisIndex> <stateNameText> <Preprod|Preview>
//
// It prints the JSON block that feeds the escrow-admin genesis fund and, minus
// the genesis-only fields, soladad's -cardano-escrow-* payout config. The
// genesis ref must still be unspent when the genesis mint runs; pick a stable
// vault UTxO and fund promptly.
import fs from "node:fs";
import {
  applyParamsToScript,
  validatorToAddress,
  mintingPolicyToId,
  fromText,
  Constr,
} from "@lucid-evolution/lucid";

const [plutusPath, genesisTxHash, genesisIndexStr, stateNameText, network] =
  process.argv.slice(2);
if (!plutusPath || !genesisTxHash || genesisIndexStr === undefined || !stateNameText || !network) {
  console.error(
    "args: <plutus.json> <genesisTxHash> <genesisIndex> <stateNameText> <Preprod|Preview>",
  );
  process.exit(2);
}
const genesisIndex = Number(genesisIndexStr);
const blueprint = JSON.parse(fs.readFileSync(plutusPath, "utf8"));
const compiledOf = (title) => {
  const v = blueprint.validators.find((x) => x.title === title);
  if (!v) throw new Error("validator not found in blueprint: " + title);
  return v.compiledCode;
};

const stateNameHex = fromText(stateNameText);

// mint params: [genesis_ref: OutputReference, state_name: ByteArray].
// OutputReference = Constr(0, [transaction_id: bytes, output_index: int]).
const genesisRef = new Constr(0, [genesisTxHash, BigInt(genesisIndex)]);
const mintApplied = applyParamsToScript(compiledOf("thread_token.thread_token.mint"), [
  genesisRef,
  stateNameHex,
]);
const policyId = mintingPolicyToId({ type: "PlutusV3", script: mintApplied });

// spend params: [state_policy: PolicyId, state_name: ByteArray, network_id: Int].
const networkId = network === "Mainnet" ? 1n : 0n;
const spendApplied = applyParamsToScript(compiledOf("escrow.escrow.spend"), [
  policyId,
  stateNameHex,
  networkId,
]);
const scriptAddress = validatorToAddress(network, { type: "PlutusV3", script: spendApplied });

console.log(
  JSON.stringify(
    {
      network,
      genesis_tx_hash: genesisTxHash,
      genesis_index: genesisIndex,
      state_name_text: stateNameText,
      state_name_hex: stateNameHex,
      state_policy_id: policyId,
      unit: policyId + stateNameHex,
      script_address: scriptAddress,
      mint_script_cbor: mintApplied,
      spend_script_cbor: spendApplied,
    },
    null,
    2,
  ),
);
