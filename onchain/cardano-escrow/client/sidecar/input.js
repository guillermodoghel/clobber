"use strict";

// Input parsing and validation for the escrow sidecar. Kept in its own module
// with ZERO dependencies on purpose: index.js validates before it loads lucid,
// so the whole input contract can be tested (and misuse rejected) on a box
// where node_modules has not been installed and no network is reachable. This
// is the layer the automated tests cover; the lucid transaction building in
// index.js is exercised only against preprod.

// This is the testnet reference build: mainnet is refused outright.
const NETWORKS = {
  preprod: {
    lucid: "Preprod",
    blockfrostUrl: "https://cardano-preprod.blockfrost.io/api/v0",
  },
  preview: {
    lucid: "Preview",
    blockfrostUrl: "https://cardano-preview.blockfrost.io/api/v0",
  },
};

// The Cardano wire value for the chain field; the escrow only ever pays out
// Cardano attestations.
const CHAIN_CARDANO = 2;

// A swap id must fit the same 64-byte identifier bound the rest of the corridor
// uses.
const MAX_SWAP_ID_BYTES = 64;

function isHex(s, { evenOnly = true } = {}) {
  if (typeof s !== "string" || s === "") return false;
  if (!/^[0-9a-fA-F]+$/.test(s)) return false;
  if (evenOnly && s.length % 2 !== 0) return false;
  return true;
}

function requireString(obj, field, { optional = false } = {}) {
  const value = obj[field];
  if (value === undefined || value === null || value === "") {
    if (optional) return "";
    throw new Error(`${field} is required`);
  }
  if (typeof value !== "string") {
    throw new Error(`${field} must be a string`);
  }
  return value;
}

function requireHex(obj, field, { length } = {}) {
  const value = requireString(obj, field);
  if (!isHex(value)) {
    throw new Error(`${field} must be hex`);
  }
  if (length !== undefined && value.length !== length) {
    throw new Error(`${field} must be ${length} hex characters`);
  }
  return value.toLowerCase();
}

// parseBigInt accepts a JSON number or a decimal string and returns a BigInt.
// The string form is how the Go side sends amounts past 2^53 without a lossy
// double.
function parseBigInt(value, field) {
  if (typeof value === "number") {
    if (!Number.isSafeInteger(value)) {
      throw new Error(`${field} exceeds the exact integer range of a JSON number, send it as a decimal string`);
    }
    return BigInt(value);
  }
  if (typeof value === "string") {
    if (!/^[0-9]+$/.test(value)) {
      throw new Error(`${field} string must be decimal digits`);
    }
    return BigInt(value);
  }
  throw new Error(`${field} is required`);
}

function parseInt64(value, field) {
  if (typeof value === "number" && Number.isSafeInteger(value)) {
    return value;
  }
  if (typeof value === "string" && /^-?[0-9]+$/.test(value)) {
    return Number(value);
  }
  throw new Error(`${field} must be a whole number`);
}

function parseCommon(obj) {
  const op = requireString(obj, "op");
  if (op !== "fund" && op !== "payout") {
    throw new Error(`op must be "fund" or "payout", got ${JSON.stringify(op)}`);
  }

  const networkName = requireString(obj, "network");
  const network = NETWORKS[networkName];
  if (!network) {
    throw new Error(
      `unknown or non-testnet network ${JSON.stringify(networkName)}, want one of ${Object.keys(NETWORKS).join(", ")}`,
    );
  }

  const blockfrostKey = requireString(obj, "blockfrost_key");
  const blockfrostUrl =
    requireString(obj, "blockfrost_url", { optional: true }) || network.blockfrostUrl;

  const operatorKeyFile = requireString(obj, "operator_key_file", { optional: true });
  const operatorMnemonicFile = requireString(obj, "operator_mnemonic_file", { optional: true });
  if (!operatorKeyFile && !operatorMnemonicFile) {
    throw new Error("one of operator_key_file and operator_mnemonic_file is required");
  }
  if (operatorKeyFile && operatorMnemonicFile) {
    throw new Error("operator_key_file and operator_mnemonic_file are mutually exclusive");
  }

  const scriptAddress = requireString(obj, "script_address");
  if (!scriptAddress.startsWith("addr_test1")) {
    throw new Error("script_address must be a testnet address starting with addr_test1");
  }

  const spendScriptCbor = requireHex(obj, "spend_script_cbor");
  const statePolicy = requireHex(obj, "state_policy", { length: 56 });
  const stateNameHex = requireHex(obj, "state_name_hex");

  return {
    op,
    network: networkName,
    lucidNetwork: network.lucid,
    blockfrostUrl,
    blockfrostKey,
    operatorKeyFile,
    operatorMnemonicFile,
    scriptAddress,
    spendScriptCbor,
    statePolicy,
    stateNameHex,
    unit: statePolicy + stateNameHex,
  };
}

function parseFund(obj, common) {
  const amountLovelace = parseBigInt(obj.amount_lovelace, "amount_lovelace");
  if (amountLovelace <= 0n) {
    throw new Error("amount_lovelace must be positive");
  }
  const genesis = obj.genesis === true;
  const out = { ...common, amountLovelace, genesis };
  if (genesis) {
    out.mintScriptCbor = requireHex(obj, "mint_script_cbor");
    out.genesisTxHash = requireHex(obj, "genesis_tx_hash", { length: 64 });
    out.genesisIndex = parseInt64(obj.genesis_index ?? 0, "genesis_index");
    if (out.genesisIndex < 0) {
      throw new Error("genesis_index must not be negative");
    }
    out.cellVkHex = requireHex(obj, "cell_vk_hex", { length: 64 });
  }
  return out;
}

function parsePayout(obj, common) {
  const chain = parseInt64(obj.chain, "chain");
  if (chain !== CHAIN_CARDANO) {
    throw new Error(`chain must be ${CHAIN_CARDANO} (Cardano), got ${chain}`);
  }

  const swapId = requireString(obj, "swap_id");
  if (Buffer.byteLength(swapId, "utf8") > MAX_SWAP_ID_BYTES) {
    throw new Error(`swap_id is longer than ${MAX_SWAP_ID_BYTES} bytes`);
  }

  const recipientHex = requireHex(obj, "recipient_hex", { length: 58 });
  if (!recipientHex.startsWith("60")) {
    // 0x60 is the CIP-19 header for a testnet enterprise (payment-key-only)
    // address, which is the recipient shape the validator reconstructs.
    throw new Error("recipient_hex must be a testnet enterprise address (29 bytes, header 0x60)");
  }

  const amountMinor = parseBigInt(obj.amount_minor, "amount_minor");
  if (amountMinor <= 0n) {
    throw new Error("amount_minor must be positive");
  }
  const settleSeq = parseBigInt(obj.settle_seq ?? "0", "settle_seq");

  const issuedAt = parseInt64(obj.issued_at ?? 0, "issued_at");
  const expiry = parseInt64(obj.expiry, "expiry");
  if (expiry <= 0) {
    throw new Error("expiry must be a positive unix timestamp");
  }

  const signatureHex = requireHex(obj, "signature_hex", { length: 128 });
  const cellPubkeyHex = requireHex(obj, "cell_pubkey_hex", { length: 64 });

  return {
    ...common,
    chain,
    cellId: requireString(obj, "cell_id", { optional: true }),
    market: requireString(obj, "market", { optional: true }),
    swapId,
    recipientHex,
    currency: requireString(obj, "currency", { optional: true }),
    amountMinor,
    settleSeq,
    issuedAt,
    expiry,
    signatureHex,
    cellPubkeyHex,
  };
}

// parseInput turns raw stdin text into a validated request. Its Error messages
// are safe to hand back on stdout: they never echo the blockfrost key or a key
// file's contents.
function parseInput(raw) {
  if (typeof raw !== "string" || raw.trim() === "") {
    throw new Error("empty stdin, expected one JSON object");
  }
  let obj;
  try {
    obj = JSON.parse(raw);
  } catch (err) {
    throw new Error(`stdin is not valid JSON: ${err.message}`);
  }
  if (obj === null || typeof obj !== "object" || Array.isArray(obj)) {
    throw new Error("stdin must be a JSON object");
  }
  const common = parseCommon(obj);
  return common.op === "fund" ? parseFund(obj, common) : parsePayout(obj, common);
}

module.exports = {
  NETWORKS,
  CHAIN_CARDANO,
  MAX_SWAP_ID_BYTES,
  isHex,
  parseInput,
};
