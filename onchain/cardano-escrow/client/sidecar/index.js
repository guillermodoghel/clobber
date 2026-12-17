#!/usr/bin/env node
"use strict";

// Solada v2 Cardano escrow sidecar.
//
// One escrow transaction per invocation, then exit. It is spawned by the Go
// client (onchain/cardano-escrow/client) through os/exec and is NEVER left
// resident, exactly like solada/cardanosign's payout sidecar: holding the CML
// wasm module resident is expensive and a transaction takes only seconds.
//
// Contract:
//   stdin   a JSON object; see input.js for the full schema. op is "fund" or
//           "payout".
//   stdout  {"tx_id":"..."}                on success, exit 0
//           {"error":"...","phase":"..."}  on failure, exit 1
//
// The phase keeps the operation idempotent for the Go side. Every phase before
// "submit" proves the transaction never reached the network, so a retry is
// free; once the phase is "submit" the outcome is unknowable from here and the
// Go side must reconcile from chain state (Balance / IsRedeemed) before it acts
// again. Each step below is wrapped separately so a coarse try/catch never
// throws away the phase the idempotency rests on.
//
// IMPORTANT: the input layer (input.js) is unit tested with `node --test` and
// needs no node_modules or network. The lucid transaction building below is
// exercised only against Cardano preprod (the P4 smoke, out of scope for the
// offline test bar). Treat it as the reference to run and verify on preprod,
// not as tested code.

const fs = require("node:fs");
const { parseInput } = require("./input");

function emit(obj) {
  process.stdout.write(JSON.stringify(obj) + "\n");
}

function fail(phase, err) {
  const message = err && err.message ? err.message : String(err);
  emit({ error: message, phase });
  process.exitCode = 1;
}

function readStdin() {
  return new Promise((resolve, reject) => {
    let data = "";
    process.stdin.setEncoding("utf8");
    process.stdin.on("data", (chunk) => {
      data += chunk;
      if (data.length > 1 << 20) {
        reject(new Error("stdin is too large"));
      }
    });
    process.stdin.on("end", () => resolve(data));
    process.stdin.on("error", reject);
  });
}

const FAILED = Symbol("failed");

async function step(phase, fn) {
  try {
    return await fn();
  } catch (err) {
    fail(phase, err);
    return FAILED;
  }
}

// The escrow datum: Constr(0, [cell_vk bytes, [swap-id bytes ...]]), matching
// EscrowDatum in lib/solada/escrow.ak. Redeemed ids are prepended, exactly as
// the validator checks: continuing.redeemed == [swap_id, ..old].
function buildDatum(Data, Constr, cellVkHex, redeemedHexList) {
  return Data.to(new Constr(0, [cellVkHex, redeemedHexList]));
}

// The Payout redeemer: Constr(1, [attestation, signature]); the attestation is
// Constr(0, [...11 fields in the pinned order...]). Fund is Constr(0, []).
function buildPayoutRedeemer(Data, Constr, fromText, input) {
  const attestation = new Constr(0, [
    1n, // version
    fromText(input.cellId),
    fromText(input.market),
    fromText(input.swapId),
    BigInt(input.chain),
    input.recipientHex,
    fromText(input.currency),
    input.amountMinor,
    input.settleSeq,
    BigInt(input.issuedAt),
    BigInt(input.expiry),
  ]);
  return Data.to(new Constr(1, [attestation, input.signatureHex]));
}

async function loadLucid() {
  const mod = require("@lucid-evolution/lucid");
  return mod;
}

async function connect(lucidModule, input) {
  const { Lucid, Blockfrost } = lucidModule;
  const lucid = await Lucid(
    new Blockfrost(input.blockfrostUrl, input.blockfrostKey),
    input.lucidNetwork,
  );
  const secret = fs.readFileSync(input.operatorKeyFile || input.operatorMnemonicFile, "utf8").trim();
  if (secret === "") {
    throw new Error("operator key file is empty");
  }
  if (input.operatorKeyFile) {
    lucid.selectWallet.fromPrivateKey(secret);
  } else {
    lucid.selectWallet.fromSeed(secret);
  }
  return lucid;
}

async function findEscrowUtxo(lucid, input) {
  // The one escrow UTxO is the one carrying the state token.
  const utxos = await lucid.utxosAtWithUnit(input.scriptAddress, input.unit);
  if (utxos.length === 0) return null;
  if (utxos.length > 1) {
    throw new Error(`found ${utxos.length} escrow UTxOs, the state token must be unique`);
  }
  return utxos[0];
}

async function runFund(lucidModule, lucid, input) {
  const { Data, Constr, fromText } = lucidModule;
  const bech32Recipient = null; // fund has no recipient
  void bech32Recipient;
  void fromText;

  if (input.genesis) {
    // Genesis: consume the genesis output ref, mint exactly one state token,
    // and create the escrow UTxO with an empty redeemed set.
    const [genesisUtxo] = await lucid.utxosByOutRef([
      { txHash: input.genesisTxHash, outputIndex: input.genesisIndex },
    ]);
    if (!genesisUtxo) {
      throw new Error("genesis output reference is not spendable");
    }
    const mintPolicy = { type: "PlutusV3", script: input.mintScriptCbor };
    const datum = buildDatum(Data, Constr, input.cellVkHex, []);
    const tx = await lucid
      .newTx()
      .collectFrom([genesisUtxo])
      .mintAssets({ [input.unit]: 1n }, Data.void())
      .attach.MintingPolicy(mintPolicy)
      .pay.ToContract(
        input.scriptAddress,
        { kind: "inline", value: datum },
        { lovelace: input.amountLovelace, [input.unit]: 1n },
      )
      .complete();
    return tx;
  }

  // Top-up: spend the escrow with the Fund redeemer, keep the datum, add funds.
  const escrow = await findEscrowUtxo(lucid, input);
  if (!escrow) {
    throw new Error("no escrow UTxO to top up; a genesis fund must run first");
  }
  const spendValidator = { type: "PlutusV3", script: input.spendScriptCbor };
  const fundRedeemer = Data.to(new Constr(0, []));
  const inLovelace = BigInt(escrow.assets.lovelace);
  const tx = await lucid
    .newTx()
    .collectFrom([escrow], fundRedeemer)
    .attach.SpendingValidator(spendValidator)
    .pay.ToContract(
      input.scriptAddress,
      { kind: "inline", value: escrow.datum },
      { lovelace: inLovelace + input.amountLovelace, [input.unit]: 1n },
    )
    .complete();
  return tx;
}

async function runPayout(lucidModule, lucid, input) {
  const { Data, Constr, fromText, CML } = lucidModule;

  const escrow = await findEscrowUtxo(lucid, input);
  if (!escrow) {
    throw new Error("no escrow UTxO to pay from");
  }

  // Read the current datum to preserve the cell key and extend the redeemed
  // set. The datum is Constr(0, [cell_vk, redeemed]).
  const current = Data.from(escrow.datum);
  const cellVk = current.fields[0];
  const redeemed = current.fields[1];
  const swapIdHex = fromText(input.swapId);
  const newDatum = buildDatum(Data, Constr, cellVk, [swapIdHex, ...redeemed]);

  const redeemer = buildPayoutRedeemer(Data, Constr, fromText, input);
  const spendValidator = { type: "PlutusV3", script: input.spendScriptCbor };

  // The attestation's recipient is the raw CIP-19 address bytes; turn them into
  // a bech32 address for the payment output.
  const recipient = CML.Address.from_hex(input.recipientHex).to_bech32(undefined);

  const inLovelace = BigInt(escrow.assets.lovelace);
  const retained = inLovelace - input.amountMinor;
  if (retained < 0n) {
    throw new Error("escrow does not hold enough lovelace for this payout");
  }

  const tx = await lucid
    .newTx()
    .collectFrom([escrow], redeemer)
    .attach.SpendingValidator(spendValidator)
    .pay.ToContract(
      input.scriptAddress,
      { kind: "inline", value: newDatum },
      { lovelace: retained, [input.unit]: 1n },
    )
    .pay.ToAddress(recipient, { lovelace: input.amountMinor })
    // Expiry is enforced by the validity interval: the upper bound (POSIX ms)
    // must be no later than expiry seconds. validTo takes POSIX milliseconds.
    .validTo(input.expiry * 1000)
    .complete();
  return tx;
}

async function main() {
  let raw;
  try {
    raw = await readStdin();
  } catch (err) {
    return fail("input", err);
  }

  const input = await step("input", () => parseInput(raw));
  if (input === FAILED) return;

  const lucidModule = await step("load", () => loadLucid());
  if (lucidModule === FAILED) return;

  const lucid = await step("connect", () => connect(lucidModule, input));
  if (lucid === FAILED) return;

  const tx = await step("build", () =>
    input.op === "fund" ? runFund(lucidModule, lucid, input) : runPayout(lucidModule, lucid, input),
  );
  if (tx === FAILED) return;

  const signed = await step("sign", () => tx.sign.withWallet().complete());
  if (signed === FAILED) return;

  // Everything past this line may have reached the network.
  const txId = await step("submit", () => signed.submit());
  if (txId === FAILED) return;

  emit({ tx_id: txId });
}

main().catch((err) => {
  // Nothing above should escape, but an unresolved outcome must never be
  // reported as a settled failure.
  fail("submit", err);
});
