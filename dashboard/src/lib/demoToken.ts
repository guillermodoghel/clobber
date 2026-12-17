import crypto from "node:crypto";

// The demo session's transport, and the only place that knows how the signed
// value is shaped.
//
// Two carriers, one value. A browser gets it as an httpOnly cookie and the
// visitor never handles it; a caller that is not a browser asks POST
// /demo/api/token and gets the same string back to send as a bearer. Both
// resolve through verifySessionCookie into the same session row, so there is
// exactly one demo identity and not a second one wearing a different name.
//
// This file imports nothing but node:crypto on purpose. demo.ts is
// "server-only" and therefore unreachable from `node --test`, and the rules
// worth checking (a tampered token is refused, a header and a cookie carrying
// the same value agree, the mint cap counts) are exactly the ones that drift
// when nothing tests them. Same arrangement quota.ts already has with
// provision.ts, and members.ts with its migration SQL.

export const DEMO_COOKIE = "clobber_demo_session";

function sign(value: string, secret: string): string {
  return crypto.createHmac("sha256", secret).update(value).digest("base64url");
}

// sessionCookieValue is the signed value in either carrier. The name is the
// one it had when the cookie was the only one.
export function sessionCookieValue(sessionId: string, secret: string): string {
  return `${sessionId}.${sign(sessionId, secret)}`;
}

export function verifySessionCookie(
  raw: string | undefined,
  secret: string,
): string | null {
  if (!raw) return null;
  const dot = raw.lastIndexOf(".");
  if (dot < 0) return null;
  const id = raw.slice(0, dot);
  const mac = raw.slice(dot + 1);
  const want = sign(id, secret);
  if (
    mac.length !== want.length ||
    !crypto.timingSafeEqual(Buffer.from(mac), Buffer.from(want))
  ) {
    return null;
  }
  return id;
}

// bearerToken reads the credential out of an Authorization header, and is
// strict about the shape: one scheme, one token, nothing else. A header it
// does not understand is no credential at all, never a partial one.
export function bearerToken(
  header: string | null | undefined,
): string | undefined {
  if (!header) return undefined;
  const parts = header.trim().split(/\s+/);
  if (parts.length !== 2) return undefined;
  if (parts[0].toLowerCase() !== "bearer") return undefined;
  return parts[1] || undefined;
}

// sessionIdFrom answers "whose session is this request" for both carriers.
// The header wins when both are present: a caller that went to the trouble of
// sending one means it, and a stale cookie on the same connection must not
// silently answer for somebody else's token.
export function sessionIdFrom(
  carriers: { header?: string | null; cookie?: string },
  secret: string,
): string | null {
  const token = bearerToken(carriers.header);
  if (token) return verifySessionCookie(token, secret);
  return verifySessionCookie(carriers.cookie, secret);
}

// clientIp is the caller as the edge saw it. x-forwarded-for is a list with
// the client first; the rest are proxies. Unknown is its own bucket rather
// than a free pass, because the caller that arrives with no forwarding header
// at all is the one worth counting.
export function clientIp(headers: {
  get(name: string): string | null;
}): string {
  const forwarded = headers.get("x-forwarded-for");
  if (forwarded) {
    const first = forwarded.split(",")[0]?.trim();
    if (first) return first;
  }
  const real = headers.get("x-real-ip")?.trim();
  if (real) return real;
  return "unknown";
}

// MINTS_PER_HOUR bounds how many NEW demo sessions one address can open in an
// hour. Each session carries its own faucet and its own 30 orders a minute
// against a tenant every visitor shares, so without this a loop multiplies its
// own budget by minting identities.
//
// It counts new sessions only: a returning caller, browser or agent, resolves
// its existing session by anchor and never reaches the counter. Thirty is
// chosen from the other side, the honest one: a demo visitor mints one
// identity ever, so thirty an hour is an office behind one address, while a
// scripted loop hits it in seconds.
export const MINTS_PER_HOUR = 30;

// demoSessionMintsMigrationSQL is the table the cap counts, kept here rather
// than in schema.ts so the test can read the same statements the database
// gets.
export function demoSessionMintsMigrationSQL(): string[] {
  return [
    `create table if not exists demo_session_mints (
      ip text not null,
      at timestamptz not null default now()
    )`,
    `create index if not exists demo_session_mints_by_ip
      on demo_session_mints (ip, at desc)`,
  ];
}

// overMintCap is the rule itself, apart from the query that feeds it.
export function overMintCap(mintsInWindow: number): boolean {
  return mintsInWindow >= MINTS_PER_HOUR;
}
