"use strict";

// Smoke tests for the sidecar's input contract. They use only node builtins,
// so they run on a checkout where `npm install` has never been executed and on
// a box with no network: nothing here reaches lucid or Blockfrost.
//
// Run with: node --test test/     (or `npm test`, or `go test` in the parent
// package, which shells out to the same runner and skips when node is absent).

const test = require("node:test");
const assert = require("node:assert");
const { execFileSync } = require("node:child_process");
const path = require("node:path");
const os = require("node:os");
const fs = require("node:fs");

const { parseInput, metadataBody, DEFAULT_METADATA_LABEL } = require("../input");

const VALID = {
  network: "preprod",
  blockfrost_key: "preprodTESTKEY",
  vault_key_file: "/tmp/vault.skey",
  to_address:
    "addr_test1vz2fxv2umyhttkxyxp8x0dlpdt3k6cwng5pxj3jhsydzerspjrlsz",
  amount_lovelace: 2500000,
  withdrawal_id: "wd-001",
};

function withField(patch) {
  return JSON.stringify({ ...VALID, ...patch });
}

test("parseInput accepts a well formed request", () => {
  const got = parseInput(withField({}));
  assert.equal(got.network, "preprod");
  assert.equal(got.lucidNetwork, "Preprod");
  assert.equal(
    got.blockfrostUrl,
    "https://cardano-preprod.blockfrost.io/api/v0",
  );
  assert.equal(got.vaultKeyFile, "/tmp/vault.skey");
  assert.equal(got.vaultMnemonicFile, "");
  assert.equal(got.amountLovelace, 2500000n);
  assert.equal(got.withdrawalId, "wd-001");
  assert.equal(got.metadataLabel, Number(DEFAULT_METADATA_LABEL));
});

test("parseInput takes an explicit blockfrost url and metadata label", () => {
  const got = parseInput(
    withField({
      blockfrost_url: "http://127.0.0.1:9999/api/v0",
      metadata_label: "1234",
    }),
  );
  assert.equal(got.blockfrostUrl, "http://127.0.0.1:9999/api/v0");
  assert.equal(got.metadataLabel, 1234);
});

test("parseInput takes a mnemonic file instead of a key file", () => {
  const got = parseInput(
    withField({ vault_key_file: undefined, vault_mnemonic_file: "/tmp/v.mnemonic" }),
  );
  assert.equal(got.vaultMnemonicFile, "/tmp/v.mnemonic");
  assert.equal(got.vaultKeyFile, "");
});

test("parseInput accepts an amount as a decimal string", () => {
  const got = parseInput(withField({ amount_lovelace: "9007199254740991" }));
  assert.equal(got.amountLovelace, 9007199254740991n);
});

test("parseInput defaults sweep to false", () => {
  const got = parseInput(withField({}));
  assert.equal(got.sweep, false);
});

test("parseInput accepts a sweep with no amount: a drain ignores the amount", () => {
  const got = parseInput(
    withField({ sweep: true, amount_lovelace: undefined }),
  );
  assert.equal(got.sweep, true);
  assert.equal(got.amountLovelace, 0n);
});

test("parseInput rejects a non boolean sweep", () => {
  assert.throws(() => parseInput(withField({ sweep: "yes" })), /sweep must be a boolean/);
});

const rejections = [
  ["empty stdin", "", /empty stdin/],
  ["not json", "not json at all", /not valid JSON/],
  ["a json array", "[]", /must be a JSON object/],
  ["a missing network", withField({ network: undefined }), /network is required/],
  ["an unknown network", withField({ network: "regtest" }), /unknown network/],
  [
    "a missing blockfrost key",
    withField({ blockfrost_key: undefined }),
    /blockfrost_key is required/,
  ],
  [
    "no vault secret at all",
    withField({ vault_key_file: undefined }),
    /one of vault_key_file and vault_mnemonic_file/,
  ],
  [
    "both vault secrets",
    withField({ vault_mnemonic_file: "/tmp/v.mnemonic" }),
    /mutually exclusive/,
  ],
  [
    "a mainnet address on preprod",
    withField({
      to_address: "addr1vx2fxv2umyhttkxyxp8x0dlpdt3k6cwng5pxj3jhsydzers66hrl8",
    }),
    /must be a preprod payment address/,
  ],
  ["a zero amount", withField({ amount_lovelace: 0 }), /must be positive/],
  ["a negative amount", withField({ amount_lovelace: -1 }), /must be positive/],
  [
    "a fractional amount",
    withField({ amount_lovelace: 1.5 }),
    /whole number of lovelace/,
  ],
  [
    "an amount past the exact integer range",
    withField({ amount_lovelace: 9007199254740993 }),
    /exact integer range/,
  ],
  [
    "a non numeric amount string",
    withField({ amount_lovelace: "12.5" }),
    /decimal digits/,
  ],
  [
    "a missing withdrawal id",
    withField({ withdrawal_id: undefined }),
    /withdrawal_id is required/,
  ],
  [
    "an oversized withdrawal id",
    withField({ withdrawal_id: "w".repeat(65) }),
    /longer than 64 bytes/,
  ],
  [
    "a non numeric metadata label",
    withField({ metadata_label: "SLDA" }),
    /decimal digits/,
  ],
];

for (const [name, raw, want] of rejections) {
  test(`parseInput rejects ${name}`, () => {
    assert.throws(() => parseInput(raw), want);
  });
}

test("metadataBody is the shape Status searches for", () => {
  assert.deepEqual(metadataBody("wd-001"), { v: 1, wid: "wd-001" });
});

test("the default label is the ASCII of SLDA", () => {
  assert.equal(Number(DEFAULT_METADATA_LABEL), 0x534c4441);
});

// End to end over the real process boundary: bad input must come back as the
// documented {error, phase} object on stdout. This reaches index.js but stops
// before the lazy require of lucid, so it needs no node_modules and no network.
test("index.js reports invalid input on stdout as {error, phase}", () => {
  const script = path.join(__dirname, "..", "index.js");
  let out;
  try {
    out = execFileSync(process.execPath, [script], {
      input: '{"network":"preprod"}',
      encoding: "utf8",
    });
  } catch (err) {
    // Exit code 1 is the contract for a failed payout; the payload is still
    // on stdout.
    out = err.stdout;
    assert.equal(err.status, 1, "sidecar should exit 1 on a failed payout");
  }
  const parsed = JSON.parse(out.trim().split("\n").pop());
  assert.equal(parsed.phase, "input");
  assert.match(parsed.error, /blockfrost_key is required/);
  assert.equal(parsed.tx_id, undefined);
});

test("index.js reports an unreadable vault key file in the input phase", () => {
  const script = path.join(__dirname, "..", "index.js");
  const missing = path.join(
    fs.mkdtempSync(path.join(os.tmpdir(), "solada-sidecar-")),
    "absent.skey",
  );
  let out;
  try {
    out = execFileSync(process.execPath, [script], {
      input: withField({ vault_key_file: missing }),
      encoding: "utf8",
    });
  } catch (err) {
    out = err.stdout;
    assert.equal(err.status, 1);
  }
  const parsed = JSON.parse(out.trim().split("\n").pop());
  assert.equal(parsed.phase, "input");
  assert.match(parsed.error, /ENOENT/);
});
