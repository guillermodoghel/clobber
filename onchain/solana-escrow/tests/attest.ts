// TypeScript mirror of the canonical Solada v2 attestation encoding
// (solada/attest/attest.go and the message-codec crate), plus the helpers the
// Anchor tests need: the Ed25519 native-program verify instruction, an ed25519
// signer, and the escrow PDA derivations. The byte format is pinned in
// docs/solada-v2-build-spec.md; this file reproduces it, it does not redefine it.

import * as anchor from "@coral-xyz/anchor";
import { PublicKey, TransactionInstruction, Ed25519Program } from "@solana/web3.js";
import * as crypto from "crypto";
import * as fs from "fs";
import * as path from "path";
import * as nacl from "tweetnacl";

export const VERSION = 1;
export const CHAIN_SOLANA = 1;
export const CHAIN_CARDANO = 2;

// SHA-256("solada-attestation-v1"), the domain separator, as a constant.
export const DOMAIN = Buffer.from(
  "1e0b1c09d14943c6a164ace974c3c0a4ecb6b6a40822a79e6807fb51aff178c1",
  "hex"
);

export interface Fields {
  cellId: string;
  market: string;
  swapId: string;
  chain: number;
  recipient: Buffer; // chain-native address bytes; on Solana the 32-byte pubkey
  currency: string;
  amountMinor: bigint;
  settleSeq: bigint;
  issuedAt: bigint;
  expiry: bigint;
}

function putVar(parts: Buffer[], b: Buffer) {
  const len = Buffer.alloc(2);
  len.writeUInt16BE(b.length, 0);
  parts.push(len, b);
}

function u64be(v: bigint): Buffer {
  const x = Buffer.alloc(8);
  // asUintN(64) turns an i64 into its two's-complement bit pattern, matching
  // Go's uint64(i64) for issued_at / expiry.
  x.writeBigUInt64BE(BigInt.asUintN(64, v), 0);
  return x;
}

// encodeMessage reproduces attest.Encode byte for byte.
export function encodeMessage(f: Fields): Buffer {
  const parts: Buffer[] = [];
  parts.push(Buffer.from([VERSION]));
  parts.push(DOMAIN);
  putVar(parts, Buffer.from(f.cellId, "utf8"));
  putVar(parts, Buffer.from(f.market, "utf8"));
  putVar(parts, Buffer.from(f.swapId, "utf8"));
  parts.push(Buffer.from([f.chain]));
  putVar(parts, f.recipient);
  putVar(parts, Buffer.from(f.currency, "utf8"));
  parts.push(u64be(f.amountMinor));
  parts.push(u64be(f.settleSeq));
  parts.push(u64be(f.issuedAt));
  parts.push(u64be(f.expiry));
  return Buffer.concat(parts);
}

// payoutArgs shapes Fields into the PayoutArgs the program expects (recipient is
// not included: the program takes it from the recipient account).
export function payoutArgs(f: Fields) {
  return {
    cellId: f.cellId,
    market: f.market,
    swapId: f.swapId,
    chain: f.chain,
    currency: f.currency,
    amountMinor: new anchor.BN(f.amountMinor.toString()),
    settleSeq: new anchor.BN(f.settleSeq.toString()),
    issuedAt: new anchor.BN(f.issuedAt.toString()),
    expiry: new anchor.BN(f.expiry.toString()),
  };
}

// ed25519VerifyIx builds the Ed25519 native program instruction that verifies
// `signature` over `message` under `publicKey`. web3.js emits the self-contained
// single-signature layout the program's parser expects.
export function ed25519VerifyIx(
  publicKey: Buffer,
  message: Buffer,
  signature: Buffer
): TransactionInstruction {
  return Ed25519Program.createInstructionWithPublicKey({
    publicKey: Uint8Array.from(publicKey),
    message: Uint8Array.from(message),
    signature: Uint8Array.from(signature),
  });
}

// signWithSeed signs `message` with the ed25519 key derived from `seed` (the
// 32-byte seed form), returning the public key and 64-byte signature.
export function signWithSeed(
  seed: Buffer,
  message: Buffer
): { publicKey: Buffer; signature: Buffer } {
  const kp = nacl.sign.keyPair.fromSeed(Uint8Array.from(seed));
  const signature = nacl.sign.detached(Uint8Array.from(message), kp.secretKey);
  return { publicKey: Buffer.from(kp.publicKey), signature: Buffer.from(signature) };
}

export function escrowPda(programId: PublicKey, authority: PublicKey): [PublicKey, number] {
  return PublicKey.findProgramAddressSync(
    [Buffer.from("escrow"), authority.toBuffer()],
    programId
  );
}

export function vaultPda(programId: PublicKey, escrow: PublicKey): [PublicKey, number] {
  return PublicKey.findProgramAddressSync([Buffer.from("vault"), escrow.toBuffer()], programId);
}

export function redeemedPda(
  programId: PublicKey,
  escrow: PublicKey,
  swapId: string
): [PublicKey, number] {
  const swapHash = crypto.createHash("sha256").update(Buffer.from(swapId, "utf8")).digest();
  return PublicKey.findProgramAddressSync(
    [Buffer.from("redeemed"), escrow.toBuffer(), swapHash],
    programId
  );
}

// VECTOR is the frozen Go vector: attestation fields plus the message and
// signature produced by solada/attest.Encode + ed25519.Sign, read straight out
// of the cross-language oracle at solada/attest/testdata/vectors.json (the same
// file solada/attest/vectors_test.go generates and checks). This is the single
// source; no copy is embedded here.
interface VectorCase {
  name: string;
  cell_id: string;
  market: string;
  swap_id: string;
  chain: number;
  recipient_hex: string;
  currency: string;
  amount_minor: string;
  settle_seq: string;
  issued_at: string;
  expiry: string;
  privkey_seed_hex: string;
  pubkey_hex: string;
  message_hex: string;
  signature_hex: string;
}

interface VectorFile {
  cases: VectorCase[];
}

const vectorsPath = path.join(
  __dirname,
  "..",
  "..",
  "..",
  "solada",
  "attest",
  "testdata",
  "vectors.json"
);
const vectorFile: VectorFile = JSON.parse(fs.readFileSync(vectorsPath, "utf8"));

function findCase(name: string): VectorCase {
  const c = vectorFile.cases.find((c) => c.name === name);
  if (!c) {
    throw new Error(`no vector case named ${name} in ${vectorsPath}`);
  }
  return c;
}

// sol_payout_normal: a normal Solana payout, 32-byte pubkey-shaped recipient,
// so it doubles as a valid PublicKey for the base58 fields below.
const solCase = findCase("sol_payout_normal");

export const VECTOR = {
  cellSeedHex: solCase.privkey_seed_hex,
  cellPubHex: solCase.pubkey_hex,
  cellPubBase58: new PublicKey(Buffer.from(solCase.pubkey_hex, "hex")).toBase58(),
  recipientHex: solCase.recipient_hex,
  recipientBase58: new PublicKey(Buffer.from(solCase.recipient_hex, "hex")).toBase58(),
  messageHex: solCase.message_hex,
  signatureHex: solCase.signature_hex,
  cellId: solCase.cell_id,
  market: solCase.market,
  swapId: solCase.swap_id,
  currency: solCase.currency,
  amountMinor: BigInt(solCase.amount_minor),
  settleSeq: BigInt(solCase.settle_seq),
  issuedAt: BigInt(solCase.issued_at),
  expiry: BigInt(solCase.expiry),
};
