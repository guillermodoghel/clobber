import "server-only";
import crypto from "node:crypto";
import { cookies } from "next/headers";
import { db } from "./db";
import { ApiError, createAccount, creditAccount } from "./api";
import { DEMO_COOKIE, overMintCap, sessionIdFrom } from "./demoToken";

// The /demo backend's shared plumbing. The credential model, fixed by DECISIONS
// ("the /demo credential model"): the browser NEVER sees a Clobber credential
// other than the publishable key. Reads go straight to the feed with the demo
// tenant's pk_; writes go through these routes, which hold the demo admin key
// server-side and speak the public API with the session's own account in
// Clobber-Account.
//
// Identity is deliberately lightweight: a passkey gives the visitor a stable,
// no-signup identity anchor (its credential id), with an opaque token in
// localStorage as the fallback. The signed cookie is the actual session; the
// passkey signature is not verified server-side, because the only thing at
// stake is play money that the faucet hands out for free. Recorded in
// DECISIONS so nobody mistakes this for an auth pattern to copy.

export interface DemoConfig {
  adminKey: string;
  tradingKey: string;
  publishableKey: string;
  feedUrl: string;
  sessionSecret: string;
  resetToken: string;
  // tenantId is the demo environment's id on the cell, what the tape proxy
  // pins its reads to. The cell's own name for it, not the dashboard's.
  tenantId: string;
}

export function demoConfig(): DemoConfig | null {
  const adminKey = process.env.DEMO_ADMIN_KEY;
  const publishableKey = process.env.DEMO_PUBLISHABLE_KEY;
  const sessionSecret = process.env.DEMO_SESSION_SECRET;
  if (!adminKey || !publishableKey || !sessionSecret) {
    return null;
  }
  return {
    adminKey,
    tradingKey: process.env.DEMO_TRADING_KEY ?? adminKey,
    publishableKey,
    feedUrl:
      process.env.CELL_FEED_URL ?? "wss://feed-sandbox.clobberhq.com",
    sessionSecret,
    resetToken: process.env.DEMO_RESET_TOKEN ?? "",
    tenantId: process.env.DEMO_TENANT_ID ?? "env_demo",
  };
}

// The demo's currencies and the faucet's daily amounts. PLAY settles every
// market; GEMS is the pair market's base asset. The amounts are small on
// purpose: the unique constraint makes them per day, and a visitor who wants
// more comes back tomorrow, which is the point.
export const DEMO_CURRENCIES: { code: string; scale: number; faucet: string }[] = [
  { code: "PLAY", scale: 2, faucet: "100" },
  { code: "GEMS", scale: 0, faucet: "100" },
];

// The signed value and the two carriers it travels in live in ./demoToken,
// which imports nothing but node:crypto so `node --test` can cover them.
// Re-exported here because this is where every caller already looks for them.
export {
  DEMO_COOKIE,
  sessionCookieValue,
  verifySessionCookie,
} from "./demoToken";

export interface DemoSession {
  id: string;
  accountId: string;
}

// currentSession resolves the request's credential to a session row, or null.
// Pass the request and a caller that is not a browser can hold its session as
// a bearer token instead of a cookie (POST /demo/api/token); omit it and only
// the cookie answers, which is what every browser call does.
export async function currentSession(
  cfg: DemoConfig,
  req?: Request,
): Promise<DemoSession | null> {
  const id = sessionIdFrom(
    {
      header: req?.headers.get("authorization"),
      cookie: cookies().get(DEMO_COOKIE)?.value,
    },
    cfg.sessionSecret,
  );
  if (!id) return null;
  const sql = await db();
  const [row] = await sql<{ id: string; account_id: string }[]>`
    select id, account_id from demo_sessions where id = ${id}
  `;
  if (!row) return null;
  return { id: row.id, accountId: row.account_id };
}

// sessionByAnchor is findOrCreateSession's first half on its own: it answers
// whether this identity already has a session WITHOUT creating one, which is
// what lets the mint cap charge only the callers that actually consume an
// account on the cell.
export async function sessionByAnchor(
  anchor: string,
): Promise<DemoSession | null> {
  const sql = await db();
  const [row] = await sql<{ id: string; account_id: string }[]>`
    select id, account_id from demo_sessions where credential_id = ${anchor}
  `;
  return row ? { id: row.id, accountId: row.account_id } : null;
}

// chargeSessionMintBudget bounds NEW demo identities per address per hour, and
// returns false when this one is over. The rule and the number are in
// ./demoToken; this is the query behind them. Both doors that can mint call
// it, because the resource being spent (an account on a tenant every visitor
// shares) is the same whichever door it came through.
export async function chargeSessionMintBudget(ip: string): Promise<boolean> {
  const sql = await db();
  const [row] = await sql<{ n: string }[]>`
    select count(*)::text as n from demo_session_mints
    where ip = ${ip} and at > now() - interval '1 hour'
  `;
  if (overMintCap(Number(row?.n ?? "0"))) {
    return false;
  }
  await sql`insert into demo_session_mints (ip) values (${ip})`;
  return true;
}

// findOrCreateSession maps a browser identity to a session with its own demo
// account on the cell. anchor is the passkey credential id, or the opaque
// fallback token; either way it is unique and the mapping is stable.
export async function findOrCreateSession(
  cfg: DemoConfig,
  anchor: string,
): Promise<DemoSession> {
  const sql = await db();
  const [existing] = await sql<{ id: string; account_id: string }[]>`
    select id, account_id from demo_sessions where credential_id = ${anchor}
  `;
  if (existing) {
    return { id: existing.id, accountId: existing.account_id };
  }

  const account = await createAccount(cfg.adminKey, {
    reference: "demo-" + crypto.randomBytes(6).toString("hex"),
  });
  const id = crypto.randomBytes(16).toString("hex");
  try {
    await sql`
      insert into demo_sessions (id, credential_id, account_id)
      values (${id}, ${anchor}, ${account.id})
    `;
  } catch {
    // A concurrent create with the same anchor won; use theirs.
    const [raced] = await sql<{ id: string; account_id: string }[]>`
      select id, account_id from demo_sessions where credential_id = ${anchor}
    `;
    if (raced) return { id: raced.id, accountId: raced.account_id };
    throw new Error("demo session could not be recorded");
  }
  return { id, accountId: account.id };
}

// isDeadAccount recognises the cell telling us the session's account no longer exists: the
// signature a demo session wears after a cell reset (the sandbox is published as resettable,
// and sessions live in the dashboard's database, which a reset does not touch).
export function isDeadAccount(err: unknown): boolean {
  return (
    err instanceof ApiError &&
    err.status === 404 &&
    /account/i.test(err.param ?? err.message)
  );
}

// healSession remaps a session whose account died with a cell reset onto a fresh account, and
// returns the session's faucet grants: whatever was granted belonged to the dead account's era,
// and a visitor must never be told "already claimed" for money that no longer exists.
export async function healSession(
  cfg: DemoConfig,
  session: DemoSession,
): Promise<DemoSession> {
  const account = await createAccount(cfg.adminKey, {
    reference: "demo-" + crypto.randomBytes(6).toString("hex"),
  });
  const sql = await db();
  await sql`
    update demo_sessions set account_id = ${account.id} where id = ${session.id}
  `;
  await sql`delete from demo_faucet_grants where session_id = ${session.id}`;
  return { ...session, accountId: account.id };
}

// claimFaucet grants today's credits, once: the primary key on (session,
// currency, day) refuses the second claim no matter how the client retries,
// which is the whole rate limit. A credit that fails hands its grant row back,
// so a failed payout never burns the day.
export async function claimFaucet(
  cfg: DemoConfig,
  session: DemoSession,
): Promise<{ granted: boolean }> {
  const sql = await db();
  let granted = false;
  for (const cur of DEMO_CURRENCIES) {
    const rows = await sql`
      insert into demo_faucet_grants (session_id, currency, day)
      values (${session.id}, ${cur.code}, (now() at time zone 'utc')::date)
      on conflict do nothing
      returning session_id
    `;
    if (rows.length === 0) continue; // already claimed today
    try {
      await creditAccount(cfg.adminKey, session.accountId, {
        currency: cur.code,
        amount: cur.faucet,
        reason: "demo faucet",
      });
    } catch (err) {
      await sql`
        delete from demo_faucet_grants
        where session_id = ${session.id} and currency = ${cur.code}
          and day = (now() at time zone 'utc')::date
      `;
      throw err;
    }
    granted = true;
  }
  return { granted };
}

// orderBudget enforces the per-session order throughput: the shared demo key
// has one rate bucket on the cell, so the per-visitor bound lives here.
const ORDERS_PER_MINUTE = 30;

export async function chargeOrderBudget(
  session: DemoSession,
): Promise<boolean> {
  const sql = await db();
  const [row] = await sql<{ n: string }[]>`
    select count(*)::text as n from demo_orders
    where session_id = ${session.id} and at > now() - interval '60 seconds'
  `;
  if (Number(row?.n ?? "0") >= ORDERS_PER_MINUTE) {
    return false;
  }
  await sql`insert into demo_orders (session_id) values (${session.id})`;
  return true;
}
