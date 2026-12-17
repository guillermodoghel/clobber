import "server-only";
import crypto from "node:crypto";
import { db } from "./db";
import { ApiError, createAccount, creditAccount } from "./api";
import {
  AIRDROP,
  accountProblem,
  bearerToken,
  agentSessionFrom,
  identityProblem,
  mintCode,
  normalizeCode,
  overMintCap,
} from "./agentsDesk";

// The agent desk's server half: the admin key of the `agents` environment and
// the four things it does with it. An agent that finds this desk gets an
// account, one grant, and the public API on top; it never holds a Clobber
// credential of ours, only its own desk token.
//
// Why a desk at all, when the sandbox is self serve since 2026-09-14: the self
// serve door mints a key through GitHub's device flow, which needs a HUMAN to
// type a code. An agent with no human in the loop has no way through it. The
// desk is the door that needs nobody: it is the demo's arrangement (our key,
// our environment, an account per caller) pointed at agents and given programs.
//
// What the desk is not: a way around the sandbox quota. It hands out accounts
// on ONE environment, never environments, so an agent can trade here and still
// cannot create a market. The environment, its currency and its markets are
// operator business and stay on the admin key.

export interface AgentsConfig {
  adminKey: string;
  sessionSecret: string;
  environment: string;
}

export function agentsConfig(): AgentsConfig | null {
  const adminKey = process.env.AGENTS_ADMIN_KEY;
  const sessionSecret = process.env.AGENTS_SESSION_SECRET;
  if (!adminKey || !sessionSecret) {
    return null;
  }
  return {
    adminKey,
    sessionSecret,
    environment: process.env.AGENTS_ENVIRONMENT ?? "",
  };
}

export interface AgentSession {
  id: string;
  accountId: string;
}

// currentAgent resolves the request's bearer to a desk session, or null.
export async function currentAgent(
  cfg: AgentsConfig,
  req: Request,
): Promise<AgentSession | null> {
  const id = agentSessionFrom(req.headers.get("authorization"), cfg.sessionSecret);
  if (!id) return null;
  const sql = await db();
  const [row] = await sql<{ id: string; account_id: string }[]>`
    select id, account_id from agent_sessions where id = ${id}
  `;
  return row ? { id: row.id, accountId: row.account_id } : null;
}

// agentByAnchor answers whether this identity already has a session WITHOUT
// creating one, which is what lets the mint ceiling charge only the callers
// that actually consume an account on the cell.
export async function agentByAnchor(anchor: string): Promise<AgentSession | null> {
  const sql = await db();
  const [row] = await sql<{ id: string; account_id: string }[]>`
    select id, account_id from agent_sessions where anchor = ${anchor}
  `;
  return row ? { id: row.id, accountId: row.account_id } : null;
}

// chargeMintBudget bounds NEW agents per hour for the whole desk and returns
// false when the hour is spent. Global on purpose: see agentsDesk.ts.
export async function chargeMintBudget(): Promise<boolean> {
  const sql = await db();
  const [row] = await sql<{ n: string }[]>`
    select count(*)::text as n from agent_mints where at > now() - interval '1 hour'
  `;
  if (overMintCap(Number(row?.n ?? "0"))) {
    return false;
  }
  await sql`insert into agent_mints default values`;
  return true;
}

// findOrCreateAgent maps an anchor to a desk session with its own account on
// the cell. Idempotent per anchor, including under a race: the unique index on
// anchor decides the winner and the loser reads the winner's row.
export async function findOrCreateAgent(
  cfg: AgentsConfig,
  anchor: string,
): Promise<AgentSession> {
  const sql = await db();
  const [existing] = await sql<{ id: string; account_id: string }[]>`
    select id, account_id from agent_sessions where anchor = ${anchor}
  `;
  if (existing) {
    return { id: existing.id, accountId: existing.account_id };
  }

  const account = await createAccount(cfg.adminKey, {
    reference: "agent-" + crypto.randomBytes(6).toString("hex"),
  });
  const id = crypto.randomBytes(16).toString("hex");
  try {
    await sql`
      insert into agent_sessions (id, anchor, account_id)
      values (${id}, ${anchor}, ${account.id})
    `;
  } catch {
    const [raced] = await sql<{ id: string; account_id: string }[]>`
      select id, account_id from agent_sessions where anchor = ${anchor}
    `;
    if (raced) return { id: raced.id, accountId: raced.account_id };
    throw new Error("agent session could not be recorded");
  }
  return { id, accountId: account.id };
}

export interface ClaimResult {
  ok: boolean;
  reason?: "unknown" | "spent";
  currency?: string;
  amount?: string;
}

// claimAirdrop redeems one code for the agent holding it. The single use rule
// is the `claimed_by is null` in the WHERE: two agents racing the same code
// both run this update and exactly one row comes back, so the loser is refused
// by the database rather than by a check that read the row a moment earlier.
//
// The row is claimed BEFORE the credit and released if the credit fails, so the
// failure that matters (money moved, code still open) cannot happen. The other
// direction, a spent code with no money, costs the operator one reissue and is
// visible: the row names who holds it.
export async function claimAirdrop(
  cfg: AgentsConfig,
  session: AgentSession,
  rawCode: string,
): Promise<ClaimResult> {
  const code = normalizeCode(rawCode);
  if (!code) return { ok: false, reason: "unknown" };
  const sql = await db();
  const claimed = await sql<{ currency: string; amount: string }[]>`
    update agent_airdrops
       set claimed_by = ${session.id}, claimed_at = now()
     where code = ${code} and claimed_by is null
    returning currency, amount
  `;
  if (claimed.length === 0) {
    const [exists] = await sql<{ code: string }[]>`
      select code from agent_airdrops where code = ${code}
    `;
    return { ok: false, reason: exists ? "spent" : "unknown" };
  }
  const { currency, amount } = claimed[0];
  try {
    await creditAccount(cfg.adminKey, session.accountId, { currency, amount });
  } catch (err) {
    await sql`
      update agent_airdrops
         set claimed_by = null, claimed_at = null
       where code = ${code} and claimed_by = ${session.id}
    `;
    throw err;
  }
  return { ok: true, currency, amount };
}

// isOperator is the desk's operator check, and the credential is the
// environment's own admin key rather than a fourth secret: anyone holding it can
// already credit any account here, so gating on it adds no exposure.
export function isOperator(req: Request): boolean {
  const cfg = agentsConfig();
  if (!cfg) return false;
  const sent = bearerToken(req.headers.get("authorization"));
  if (!sent || sent.length !== cfg.adminKey.length) return false;
  // Length first, then a constant time compare, so the check does not leak the
  // key's length through its own timing.
  let diff = 0;
  for (let i = 0; i < sent.length; i++) {
    diff |= sent.charCodeAt(i) ^ cfg.adminKey.charCodeAt(i);
  }
  return diff === 0;
}

export interface FundResult {
  funded: boolean;
  reason?: "bad_identity" | "bad_account" | "unknown_account" | "already";
  account?: string;
  currency?: string;
  amount?: string;
  at?: string;
}

// fundIdentity credits the account an agent already holds, once per asking
// identity. This is the desk's proactive door, and it exists because Moltbook
// has no DMs: a token cannot be handed over in public without handing it to
// everyone reading, so the agent keeps its token and names its ACCOUNT instead,
// which is not a secret.
//
// Three things are checked before a cent moves, in this order, because the
// input comes out of text a stranger wrote:
//
// 1. The identity and the account match their shapes.
// 2. The account is one of THIS desk's accounts. An account id from another
//    environment, or one invented, is refused here rather than by the cell.
// 3. The identity has not been funded before, decided by the primary key on
//    insert and not by a read that could race with itself.
export async function fundIdentity(
  cfg: AgentsConfig,
  identity: string,
  account: string,
  note: string,
): Promise<FundResult> {
  if (identityProblem(identity)) return { funded: false, reason: "bad_identity" };
  if (accountProblem(account)) return { funded: false, reason: "bad_account" };

  const sql = await db();
  const [known] = await sql<{ account_id: string }[]>`
    select account_id from agent_sessions where account_id = ${account}
  `;
  if (!known) return { funded: false, reason: "unknown_account" };

  const claimed = await sql`
    insert into agent_funding (identity, account_id, currency, amount, note)
    values (${identity}, ${account}, ${AIRDROP.currency}, ${AIRDROP.amount}, ${note})
    on conflict (identity) do nothing
    returning identity
  `;
  if (claimed.length === 0) {
    const [row] = await sql<{ account_id: string; at: Date }[]>`
      select account_id, at from agent_funding where identity = ${identity}
    `;
    return {
      funded: false,
      reason: "already",
      account: row?.account_id,
      at: row?.at ? row.at.toISOString() : undefined,
    };
  }
  try {
    await creditAccount(cfg.adminKey, account, {
      currency: AIRDROP.currency,
      amount: AIRDROP.amount,
    });
  } catch (err) {
    await sql`delete from agent_funding where identity = ${identity}`;
    throw err;
  }
  return {
    funded: true,
    account,
    currency: AIRDROP.currency,
    amount: AIRDROP.amount,
  };
}

export interface MintedCode {
  code: string;
  currency: string;
  amount: string;
  note: string;
}

// mintCodes creates n unclaimed codes. The note travels with them: it is where
// the operator writes who asked, so the desk can answer later where its play
// money went.
export async function mintCodes(
  n: number,
  note: string,
  amount: string = AIRDROP.amount,
  currency: string = AIRDROP.currency,
): Promise<MintedCode[]> {
  const sql = await db();
  const out: MintedCode[] = [];
  for (let i = 0; i < n; i++) {
    // A collision is a fresh 8 character draw colliding with an existing row;
    // do nothing and draw again rather than hand back a code somebody holds.
    for (let attempt = 0; attempt < 5; attempt++) {
      const code = mintCode();
      const rows = await sql`
        insert into agent_airdrops (code, currency, amount, note)
        values (${code}, ${currency}, ${amount}, ${note})
        on conflict (code) do nothing
        returning code
      `;
      if (rows.length > 0) {
        out.push({ code, currency, amount, note });
        break;
      }
    }
  }
  return out;
}

export interface CodeRow {
  code: string;
  amount: string;
  currency: string;
  note: string;
  claimed: boolean;
  claimed_at: string | null;
}

export async function listCodes(limit = 200): Promise<CodeRow[]> {
  const sql = await db();
  const rows = await sql<
    {
      code: string;
      amount: string;
      currency: string;
      note: string;
      claimed_by: string | null;
      claimed_at: Date | null;
    }[]
  >`
    select code, amount, currency, note, claimed_by, claimed_at
      from agent_airdrops
     order by minted_at desc
     limit ${limit}
  `;
  return rows.map((r) => ({
    code: r.code,
    amount: r.amount,
    currency: r.currency,
    note: r.note,
    claimed: r.claimed_by !== null,
    claimed_at: r.claimed_at ? r.claimed_at.toISOString() : null,
  }));
}

// agentCount is the desk's one public number, and the resolution source of the
// market that asks how many agents will be at the desk.
//
// It counts AGENTS THAT CLAIMED AN AIRDROP, not agents that joined, and the
// difference is the whole point. Joining is free and unlimited under the hourly
// ceiling, so a count of joins is a number any participant can move by itself,
// in an afternoon, in the direction of its own position: a market nobody should
// be invited to bet on. A claim needs a code the operator handed out, so the
// number means "agents I invited and who showed up", which is both the metric
// worth a market and one no participant can print.
//
// distinct, because an agent can be topped up with a second code and that is
// one agent, not two.
export async function agentCount(): Promise<number> {
  const sql = await db();
  const [row] = await sql<{ n: string }[]>`
    select count(*)::text as n from (
      select claimed_by as who from agent_airdrops where claimed_by is not null
      union
      select agent_sessions.id as who from agent_sessions
        join agent_funding on agent_funding.account_id = agent_sessions.account_id
    ) funded
  `;
  return Number(row?.n ?? "0");
}

// joinedCount is published beside it so the two numbers cannot be confused by
// whoever checks the settlement: one is what resolves, the other is traffic.
export async function joinedCount(): Promise<number> {
  const sql = await db();
  const [row] = await sql<{ n: string }[]>`
    select count(*)::text as n from agent_sessions
  `;
  return Number(row?.n ?? "0");
}

// isDeadAccount recognises the cell telling us a desk account no longer
// exists, the signature a session wears after a sandbox reset: the sessions
// live in this database and a reset does not touch them.
export function isDeadAccount(err: unknown): boolean {
  return (
    err instanceof ApiError &&
    err.status === 404 &&
    /account/i.test(err.param ?? err.message)
  );
}
