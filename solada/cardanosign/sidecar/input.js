"use strict";

// Input parsing and validation for the payout sidecar. Kept in its own module
// with ZERO dependencies on purpose: index.js validates before it loads lucid,
// so the whole input contract can be tested (and misuse rejected) on a box
// where node_modules has not been installed and no network is reachable.

// The Cardano metadata label the withdrawal id is stamped under. 1397507137 is
// 0x534C4441, the big endian ASCII of "SLDA" (Solada). Unregistered in CIP-10
// and effectively unused on preprod, which is what makes
// GET /metadata/txs/labels/1397507137 a usable recovery index. Keep in step
// with DefaultMetadataLabel in executor.go.
const DEFAULT_METADATA_LABEL = "1397507137";

// The metadata body version. Bump it if the shape under the label changes.
const METADATA_VERSION = 1;

// Cardano caps a metadata string at 64 bytes; the Go side caps identifiers at
// 64 characters, so this is belt and braces on the same limit.
const MAX_WITHDRAWAL_ID_BYTES = 64;

// JSON numbers are IEEE doubles. Anything above 2^53-1 would round silently,
// so it is refused. The Go side refuses the same amounts before we get here.
const MAX_SAFE_LOVELACE = BigInt(Number.MAX_SAFE_INTEGER);

const NETWORKS = {
  preprod: {
    lucid: "Preprod",
    blockfrostUrl: "https://cardano-preprod.blockfrost.io/api/v0",
  },
  preview: {
    lucid: "Preview",
    blockfrostUrl: "https://cardano-preview.blockfrost.io/api/v0",
  },
  mainnet: {
    lucid: "Mainnet",
    blockfrostUrl: "https://cardano-mainnet.blockfrost.io/api/v0",
  },
};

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

// parseAmount accepts a JSON number or a decimal string and returns a BigInt.
// The string form exists so a caller with amounts past 2^53 has a way through
// that does not involve a lossy double.
function parseAmount(value) {
  if (typeof value === "number") {
    if (!Number.isInteger(value)) {
      throw new Error("amount_lovelace must be a whole number of lovelace");
    }
    if (!Number.isSafeInteger(value)) {
      throw new Error(
        "amount_lovelace exceeds the exact integer range of a JSON number, send it as a decimal string",
      );
    }
    return BigInt(value);
  }
  if (typeof value === "string") {
    if (!/^[0-9]+$/.test(value)) {
      throw new Error("amount_lovelace string must be decimal digits");
    }
    return BigInt(value);
  }
  throw new Error("amount_lovelace is required");
}

function parseLabel(value) {
  const raw = value === undefined || value === null || value === ""
    ? DEFAULT_METADATA_LABEL
    : String(value);
  if (!/^[0-9]+$/.test(raw)) {
    throw new Error("metadata_label must be decimal digits");
  }
  const label = Number(raw);
  if (!Number.isSafeInteger(label)) {
    throw new Error("metadata_label is out of the exact integer range");
  }
  return label;
}

// parseInput turns the raw stdin text into a validated request. It throws an
// Error whose message is safe to hand back on stdout: it never echoes the
// blockfrost key or the contents of a key file.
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

  const networkName = requireString(obj, "network");
  const network = NETWORKS[networkName];
  if (!network) {
    throw new Error(
      `unknown network ${JSON.stringify(networkName)}, want one of ${Object.keys(NETWORKS).join(", ")}`,
    );
  }

  const blockfrostKey = requireString(obj, "blockfrost_key");
  const blockfrostUrl =
    requireString(obj, "blockfrost_url", { optional: true }) || network.blockfrostUrl;

  const vaultKeyFile = requireString(obj, "vault_key_file", { optional: true });
  const vaultMnemonicFile = requireString(obj, "vault_mnemonic_file", { optional: true });
  if (!vaultKeyFile && !vaultMnemonicFile) {
    throw new Error("one of vault_key_file and vault_mnemonic_file is required");
  }
  if (vaultKeyFile && vaultMnemonicFile) {
    throw new Error("vault_key_file and vault_mnemonic_file are mutually exclusive");
  }

  const toAddress = requireString(obj, "to_address");
  const expectedPrefix = networkName === "mainnet" ? "addr1" : "addr_test1";
  if (!toAddress.startsWith(expectedPrefix)) {
    throw new Error(
      `to_address must be a ${networkName} payment address starting with ${expectedPrefix}`,
    );
  }

  // sweep drains the source wallet (the swap's deposit key) into to_address,
  // everything minus the fee, so amount_lovelace is not a payment size and is
  // ignored. A plain payout leaves sweep absent or false and names an amount.
  if (obj.sweep !== undefined && typeof obj.sweep !== "boolean") {
    throw new Error("sweep must be a boolean");
  }
  const sweep = obj.sweep === true;

  let amountLovelace = 0n;
  if (!sweep) {
    amountLovelace = parseAmount(obj.amount_lovelace);
    if (amountLovelace <= 0n) {
      throw new Error("amount_lovelace must be positive");
    }
    if (amountLovelace > MAX_SAFE_LOVELACE) {
      throw new Error("amount_lovelace is larger than this sidecar will send");
    }
  }

  const withdrawalId = requireString(obj, "withdrawal_id");
  if (Buffer.byteLength(withdrawalId, "utf8") > MAX_WITHDRAWAL_ID_BYTES) {
    throw new Error(
      `withdrawal_id is longer than ${MAX_WITHDRAWAL_ID_BYTES} bytes, which cannot fit in a Cardano metadata string`,
    );
  }

  return {
    network: networkName,
    lucidNetwork: network.lucid,
    blockfrostUrl,
    blockfrostKey,
    vaultKeyFile,
    vaultMnemonicFile,
    toAddress,
    amountLovelace,
    sweep,
    withdrawalId,
    metadataLabel: parseLabel(obj.metadata_label),
  };
}

// metadataBody is the value stamped under the label. Status recovers a payout
// by matching wid here, so the shape is part of the contract.
function metadataBody(withdrawalId) {
  return { v: METADATA_VERSION, wid: withdrawalId };
}

module.exports = {
  DEFAULT_METADATA_LABEL,
  METADATA_VERSION,
  MAX_WITHDRAWAL_ID_BYTES,
  NETWORKS,
  parseInput,
  metadataBody,
};
