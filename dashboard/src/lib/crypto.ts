import "server-only";
import crypto from "node:crypto";

// The dashboard holds one management API key per environment (CLAUDE.md M5.1:
// dashboard management actions go through documented API keys the backend holds
// per environment). That secret is the only secret this dashboard stores, and it
// is stored encrypted: AES-256-GCM under DASHBOARD_KEK, a 32 byte key supplied
// as 64 hex characters in the environment. Missing or malformed fails loudly.
//
// The environment id rides along as additional authenticated data, so a
// ciphertext copied onto another environment's row fails to decrypt instead of
// quietly handing one environment the other's key.

const KEK_HELP =
  "Generate one with `openssl rand -hex 32` and set it in the environment (Vercel: Settings, Environment Variables).";

export class KekError extends Error {
  constructor(message: string) {
    super(message);
    this.name = "KekError";
  }
}

function kek(): Buffer {
  const raw = process.env.DASHBOARD_KEK?.trim();
  if (!raw) {
    throw new KekError(
      `DASHBOARD_KEK is not set, so the dashboard cannot encrypt or decrypt environment management keys. ${KEK_HELP}`,
    );
  }
  if (!/^[0-9a-fA-F]{64}$/.test(raw)) {
    throw new KekError(
      `DASHBOARD_KEK must be exactly 64 hexadecimal characters (32 bytes). ${KEK_HELP}`,
    );
  }
  return Buffer.from(raw, "hex");
}

// assertKek fails before anything is created, so a half-provisioned environment
// cannot exist because of a missing key.
export function assertKek(): void {
  kek();
}

export function encryptSecret(plaintext: string, aad: string): string {
  const iv = crypto.randomBytes(12);
  const cipher = crypto.createCipheriv("aes-256-gcm", kek(), iv);
  cipher.setAAD(Buffer.from(aad, "utf8"));
  const ciphertext = Buffer.concat([
    cipher.update(plaintext, "utf8"),
    cipher.final(),
  ]);
  return [
    "v1",
    iv.toString("base64url"),
    cipher.getAuthTag().toString("base64url"),
    ciphertext.toString("base64url"),
  ].join(".");
}

export function decryptSecret(packed: string, aad: string): string {
  const parts = packed.split(".");
  if (parts.length !== 4 || parts[0] !== "v1") {
    throw new KekError(
      "The stored management key is not in the expected format; recreate the environment.",
    );
  }
  const decipher = crypto.createDecipheriv(
    "aes-256-gcm",
    kek(),
    Buffer.from(parts[1], "base64url"),
  );
  decipher.setAAD(Buffer.from(aad, "utf8"));
  decipher.setAuthTag(Buffer.from(parts[2], "base64url"));
  try {
    return Buffer.concat([
      decipher.update(Buffer.from(parts[3], "base64url")),
      decipher.final(),
    ]).toString("utf8");
  } catch {
    throw new KekError(
      "The stored management key does not decrypt under the current DASHBOARD_KEK. If the key was rotated, recreate the environment.",
    );
  }
}
