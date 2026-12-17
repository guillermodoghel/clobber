#!/usr/bin/env node
"use strict";

// Solada Cardano payout sidecar.
//
// One payout per invocation, then exit. It is spawned by
// solada/cardanosign's Executor through os/exec and is NEVER left resident:
// the demo box has 1 GiB of RAM and holding the CML wasm module costs about
// 220 MiB, which is affordable for the ~4 seconds a payout takes and not
// affordable all day.
//
// Contract:
//   stdin   {"network","blockfrost_key","vault_key_file" | "vault_mnemonic_file",
//            "to_address","amount_lovelace","withdrawal_id",
//            optional "blockfrost_url","metadata_label"}
//   stdout  {"tx_id":"..."}                on success, exit 0
//           {"error":"...","phase":"..."}  on failure, exit 1
//
// The phase is what keeps the payout idempotent. Every phase before "submit"
// proves the transaction never reached the network, so the Go side may retry
// freely. Once the phase is "submit" the outcome is unknowable from here, and
// the Go side must recover through the metadata stamp instead of paying again.
// That is why each step below is wrapped separately: a coarse try/catch would
// throw away exactly the information the idempotency rests on.

const fs = require("node:fs");
const { parseInput, metadataBody } = require("./input");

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

// step runs one phase and converts a throw into the sidecar's error contract.
// It returns a sentinel so main can stop without an extra exception layer.
const FAILED = Symbol("failed");

async function step(phase, fn) {
  try {
    return await fn();
  } catch (err) {
    fail(phase, err);
    return FAILED;
  }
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

  const secret = await step("input", () => {
    const path = input.vaultKeyFile || input.vaultMnemonicFile;
    const contents = fs.readFileSync(path, "utf8").trim();
    if (contents === "") {
      throw new Error("vault key file is empty");
    }
    return contents;
  });
  if (secret === FAILED) return;

  // Loaded lazily so every failure above is reachable without node_modules.
  const lucidModule = await step("load", () => require("@lucid-evolution/lucid"));
  if (lucidModule === FAILED) return;
  const { Lucid, Blockfrost } = lucidModule;

  const lucid = await step("connect", () =>
    Lucid(
      new Blockfrost(input.blockfrostUrl, input.blockfrostKey),
      input.lucidNetwork,
    ),
  );
  if (lucid === FAILED) return;

  const selected = await step("wallet", () => {
    if (input.vaultKeyFile) {
      // A CIP-5 ed25519_sk bech32 key, the format cardanosign's KeyStore
      // writes, so vault and per swap keys are interchangeable here.
      lucid.selectWallet.fromPrivateKey(secret);
    } else {
      // Enterprise to match the addresses cardanosign derives: header 0x60,
      // key hash payment part, no staking part.
      lucid.selectWallet.fromSeed(secret, { addressType: "Enterprise" });
    }
    return true;
  });
  if (selected === FAILED) return;

  const signBuilder = await step("build", () => {
    const tx = lucid
      .newTx()
      .attachMetadata(input.metadataLabel, metadataBody(input.withdrawalId));
    if (input.sweep) {
      // Drain the source wallet: no explicit output, so the whole balance minus
      // the fee lands at the vault as the single change output. That empties the
      // deposit address, which is the point of a sweep, and needs the balance to
      // clear one min-ada plus the fee (the Go side's SweepMinLovelace floor).
      return tx.complete({ changeAddress: input.toAddress });
    }
    return tx.pay
      .ToAddress(input.toAddress, { lovelace: input.amountLovelace })
      .complete();
  });
  if (signBuilder === FAILED) return;

  const signed = await step("sign", () => signBuilder.sign.withWallet().complete());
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
