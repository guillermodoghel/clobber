"use strict";

const { test } = require("node:test");
const assert = require("node:assert");

const { parseInput, isHex, CHAIN_CARDANO } = require("../input");

const HEX56 = "11111111111111111111111111111111111111111111111111111111";
const HEX64 = "79b5562e8fe654f94078b112e8a98ba7901f853ae695bed7e0e3910bad049664";
const SIG128 =
  "a3301991b8940e415fca87b3271765f8a69b0d9db22db78c973cbec5acca1fa19565963532d39391b7769a4e12479c40885742e03e3c70661da171dc3f1fbe0d";
const RECIPIENT58 = "600c6d5d405d2e9a2122624963ea3ffeeb6570b31a790db08d6e3cd38d";

function base(op) {
  return {
    op,
    network: "preprod",
    blockfrost_key: "preprodTESTKEY",
    operator_key_file: "/tmp/operator.skey",
    script_address: "addr_test1wqescrowplaceholder",
    spend_script_cbor: "590abc",
    state_policy: HEX56,
    state_name_hex: "736f6c6164612d657363726f77",
  };
}

function fundGenesis(extra = {}) {
  return {
    ...base("fund"),
    amount_lovelace: "10000000",
    genesis: true,
    mint_script_cbor: "590def",
    genesis_tx_hash: "aa".repeat(32),
    genesis_index: 0,
    cell_vk_hex: HEX64,
    ...extra,
  };
}

function payout(extra = {}) {
  return {
    ...base("payout"),
    cell_id: "sandbox-1",
    market: "SOL-ADA",
    swap_id: "swap-0001",
    chain: CHAIN_CARDANO,
    recipient_hex: RECIPIENT58,
    currency: "ADA",
    amount_minor: "2500000",
    settle_seq: "4242",
    issued_at: 1724000000,
    expiry: 1724003600,
    signature_hex: SIG128,
    cell_pubkey_hex: HEX64,
    ...extra,
  };
}

test("isHex enforces even-length hex", () => {
  assert.ok(isHex("00ff"));
  assert.ok(!isHex("0"));
  assert.ok(!isHex("zz"));
  assert.ok(!isHex(""));
});

test("fund genesis parses", () => {
  const p = parseInput(JSON.stringify(fundGenesis()));
  assert.equal(p.op, "fund");
  assert.equal(p.genesis, true);
  assert.equal(p.amountLovelace, 10000000n);
  assert.equal(p.unit, HEX56 + "736f6c6164612d657363726f77");
});

test("fund topup does not require mint fields", () => {
  const p = parseInput(
    JSON.stringify({ ...base("fund"), amount_lovelace: 5000000, genesis: false }),
  );
  assert.equal(p.genesis, false);
  assert.equal(p.amountLovelace, 5000000n);
});

test("fund genesis without mint script is rejected", () => {
  const req = fundGenesis();
  delete req.mint_script_cbor;
  assert.throws(() => parseInput(JSON.stringify(req)), /mint_script_cbor/);
});

test("fund rejects non positive amount", () => {
  assert.throws(
    () => parseInput(JSON.stringify({ ...base("fund"), amount_lovelace: 0 })),
    /amount_lovelace must be positive/,
  );
});

test("payout parses and keeps big integers exact", () => {
  const p = parseInput(JSON.stringify(payout({ amount_minor: "9007199254740993" })));
  assert.equal(p.op, "payout");
  assert.equal(p.amountMinor, 9007199254740993n);
  assert.equal(p.swapId, "swap-0001");
  assert.equal(p.expiry, 1724003600);
});

test("payout rejects a non-Cardano chain", () => {
  assert.throws(() => parseInput(JSON.stringify(payout({ chain: 1 }))), /chain must be 2/);
});

test("payout rejects a non-enterprise recipient", () => {
  // Header 0x61 is mainnet enterprise, not a testnet address.
  const bad = "61" + RECIPIENT58.slice(2);
  assert.throws(() => parseInput(JSON.stringify(payout({ recipient_hex: bad }))), /enterprise/);
});

test("payout rejects a short signature", () => {
  assert.throws(
    () => parseInput(JSON.stringify(payout({ signature_hex: "abcd" }))),
    /signature_hex must be 128/,
  );
});

test("mainnet is refused outright", () => {
  assert.throws(
    () => parseInput(JSON.stringify({ ...base("payout"), network: "mainnet" })),
    /non-testnet network/,
  );
});

test("both operator key and mnemonic is rejected", () => {
  assert.throws(
    () =>
      parseInput(
        JSON.stringify({ ...fundGenesis(), operator_mnemonic_file: "/tmp/m.txt" }),
      ),
    /mutually exclusive/,
  );
});

test("an unknown op is rejected", () => {
  assert.throws(() => parseInput(JSON.stringify(base("drain"))), /op must be/);
});

test("empty stdin is rejected", () => {
  assert.throws(() => parseInput("   "), /empty stdin/);
});
