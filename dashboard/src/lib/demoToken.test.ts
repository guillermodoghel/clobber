// Run with: npm test (node --test, type stripping, no runner to install).

import assert from "node:assert/strict";
import { test } from "node:test";
import {
  MINTS_PER_HOUR,
  bearerToken,
  clientIp,
  demoSessionMintsMigrationSQL,
  overMintCap,
  sessionCookieValue,
  sessionIdFrom,
  verifySessionCookie,
} from "./demoToken.ts";

const SECRET = "test-secret-not-a-real-one";

test("a signed value round trips to its session id", () => {
  const value = sessionCookieValue("abc123", SECRET);
  assert.equal(verifySessionCookie(value, SECRET), "abc123");
});

test("a tampered value verifies as nothing", () => {
  const value = sessionCookieValue("abc123", SECRET);
  const dot = value.lastIndexOf(".");
  const id = value.slice(0, dot);
  const mac = value.slice(dot + 1);

  // Another session's id under this one's signature.
  assert.equal(verifySessionCookie(`someone-else.${mac}`, SECRET), null);
  // The right id under a signature one character off.
  const flipped = (mac[0] === "A" ? "B" : "A") + mac.slice(1);
  assert.equal(verifySessionCookie(`${id}.${flipped}`, SECRET), null);
  // A truncated signature: the length check refuses it before timingSafeEqual,
  // which throws on mismatched lengths.
  assert.equal(verifySessionCookie(`${id}.${mac.slice(0, -3)}`, SECRET), null);
  // The same value under another deployment's secret.
  assert.equal(verifySessionCookie(value, "another-secret"), null);
  // Nothing at all.
  assert.equal(verifySessionCookie(undefined, SECRET), null);
  assert.equal(verifySessionCookie("no-dot-here", SECRET), null);
});

test("bearerToken accepts one scheme and one token, and nothing else", () => {
  assert.equal(bearerToken("Bearer tok"), "tok");
  assert.equal(bearerToken("bearer tok"), "tok");
  assert.equal(bearerToken("  Bearer   tok  "), "tok");
  assert.equal(bearerToken("Basic tok"), undefined);
  assert.equal(bearerToken("tok"), undefined);
  assert.equal(bearerToken("Bearer tok extra"), undefined);
  assert.equal(bearerToken(""), undefined);
  assert.equal(bearerToken(null), undefined);
  assert.equal(bearerToken(undefined), undefined);
});

test("the header and the cookie carrying the same value are the same session", () => {
  const value = sessionCookieValue("session-1", SECRET);
  const fromHeader = sessionIdFrom({ header: `Bearer ${value}` }, SECRET);
  const fromCookie = sessionIdFrom({ cookie: value }, SECRET);
  assert.equal(fromHeader, "session-1");
  assert.equal(fromCookie, "session-1");
  assert.equal(fromHeader, fromCookie);
});

test("a bearer header wins over a cookie, and a bad one does not fall back to it", () => {
  const mine = sessionCookieValue("mine", SECRET);
  const theirs = sessionCookieValue("theirs", SECRET);

  // Both present: the one the caller deliberately sent is the answer.
  assert.equal(
    sessionIdFrom({ header: `Bearer ${mine}`, cookie: theirs }, SECRET),
    "mine",
  );
  // A header that carries a token and fails to verify resolves to nothing.
  // Falling back to the cookie here would answer a rejected credential with
  // somebody else's session.
  assert.equal(
    sessionIdFrom({ header: "Bearer forged.forged", cookie: theirs }, SECRET),
    null,
  );
  // A header that is not a bearer at all is not a credential, so the cookie
  // still answers.
  assert.equal(
    sessionIdFrom({ header: "Basic abc", cookie: theirs }, SECRET),
    "theirs",
  );
  // Neither.
  assert.equal(sessionIdFrom({}, SECRET), null);
});

test("clientIp takes the client, not the proxies", () => {
  const headers = (map: Record<string, string>) => ({
    get: (name: string) => map[name] ?? null,
  });
  assert.equal(
    clientIp(headers({ "x-forwarded-for": "203.0.113.7, 70.41.3.18" })),
    "203.0.113.7",
  );
  assert.equal(
    clientIp(headers({ "x-forwarded-for": "  203.0.113.7  " })),
    "203.0.113.7",
  );
  assert.equal(clientIp(headers({ "x-real-ip": "203.0.113.9" })), "203.0.113.9");
  assert.equal(
    clientIp(headers({ "x-forwarded-for": "", "x-real-ip": "203.0.113.9" })),
    "203.0.113.9",
  );
  // No forwarding header at all is its own bucket, not a free pass.
  assert.equal(clientIp(headers({})), "unknown");
});

test("the mint cap refuses the one past the ceiling", () => {
  for (let minted = 0; minted < MINTS_PER_HOUR; minted++) {
    assert.equal(overMintCap(minted), false, `after ${minted} mints`);
  }
  assert.equal(overMintCap(MINTS_PER_HOUR), true);
  assert.equal(overMintCap(MINTS_PER_HOUR + 1), true);
});

test("the mints table is safe to create on every process start", () => {
  const statements = demoSessionMintsMigrationSQL();
  assert.ok(statements.length > 0);
  for (const sql of statements) {
    assert.match(sql, /if not exists/i, sql);
  }
});
