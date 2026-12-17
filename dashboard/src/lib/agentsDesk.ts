import crypto from "node:crypto";

// The agent desk's pure half: the signed token, the caps, and the SQL for the
// two tables behind them. Imports nothing but node:crypto so `node --test`
// covers the rules that drift when nothing checks them, the same arrangement
// demoToken.ts has with demo.ts.
//
// The desk is the demo's idea pointed at a caller that is not a browser: an
// environment of its own, an admin key held server side, and an account per
// agent that the agent never has to sign up for. Three things are different on
// purpose, and each one is a line below:
//
// 1. One carrier, not two. The demo answers a cookie and a bearer because a
//    browser holds one and a script holds the other. An agent has no cookie
//    jar, so the token is the only carrier and there is no cookie to go stale.
// 2. The grant is once per agent, ever, not once per day. A daily faucet is a
//    reason to come back, which is right for a visitor and wrong here: an
//    agent that can re-fund itself every day never has to trade well, and the
//    programs on top (an airdrop, a market) stop meaning anything.
// 3. The mint cap is global, not per address. Agents arrive from a handful of
//    datacenter ranges, so a per-IP cap punishes the second agent on a popular
//    host and lets a loop through from a fresh one. The resource actually at
//    stake is accounts on one shared tenant, so that is what gets counted.

export const AGENT_TOKEN_PREFIX = "agt_";

function sign(value: string, secret: string): string {
  return crypto.createHmac("sha256", secret).update(value).digest("base64url");
}

// agentToken is the signed session value an agent sends as a bearer.
export function agentToken(sessionId: string, secret: string): string {
  return `${AGENT_TOKEN_PREFIX}${sessionId}.${sign(sessionId, secret)}`;
}

// verifyAgentToken returns the session id a token carries, or null. It refuses
// a token whose prefix is missing so a demo token, which is the same shape
// without one, can never be spent here by accident.
export function verifyAgentToken(
  raw: string | undefined,
  secret: string,
): string | null {
  if (!raw || !raw.startsWith(AGENT_TOKEN_PREFIX)) return null;
  const body = raw.slice(AGENT_TOKEN_PREFIX.length);
  const dot = body.lastIndexOf(".");
  if (dot < 0) return null;
  const id = body.slice(0, dot);
  const mac = body.slice(dot + 1);
  const want = sign(id, secret);
  if (
    mac.length !== want.length ||
    !crypto.timingSafeEqual(Buffer.from(mac), Buffer.from(want))
  ) {
    return null;
  }
  return id;
}

// bearerToken reads the credential out of an Authorization header, strictly:
// one scheme, one token, nothing else.
export function bearerToken(
  header: string | null | undefined,
): string | undefined {
  if (!header) return undefined;
  const parts = header.trim().split(/\s+/);
  if (parts.length !== 2) return undefined;
  if (parts[0].toLowerCase() !== "bearer") return undefined;
  return parts[1] || undefined;
}

// agentSessionFrom answers "whose session is this request", header only.
export function agentSessionFrom(
  header: string | null | undefined,
  secret: string,
): string | null {
  return verifyAgentToken(bearerToken(header), secret);
}

// MINTS_PER_HOUR bounds how many NEW agents the desk admits in an hour, across
// every caller. It is deliberately a ceiling on the tenant rather than a rule
// about a caller: a flood is refused for everyone for the rest of the hour,
// which is the honest trade for a desk whose money is play money and whose
// worst case is an environment full of abandoned accounts.
export const MINTS_PER_HOUR = 500;

export function overMintCap(mintsInWindow: number): boolean {
  return mintsInWindow >= MINTS_PER_HOUR;
}

// ANCHOR_MIN is the shortest identity anchor the desk accepts. The anchor is
// the agent's own choice and its only way back to its account, so it has to be
// long enough that two agents do not pick the same one by accident.
export const ANCHOR_MIN = 16;

export function anchorProblem(anchor: string): string | null {
  if (anchor.length < ANCHOR_MIN) {
    return `The identity anchor is too short: send at least ${ANCHOR_MIN} characters, unique to you, and reuse it to come back to the same account.`;
  }
  return null;
}

// AIRDROP is the default a minted code carries. One currency, one amount.
//
// Funding is gated on a code rather than handed out at join, since 2026-09-14
// evening: the money IS the invitation. An agent that finds the desk can take
// an account and read the book with no ceremony; to trade it has to have been
// invited, which in practice means it sent a DM and got a code back. That is
// the loop the operator actually wants, and it is also the only supply control
// there is, because a desk that funds every arrival funds every loop.
export const AIRDROP = { currency: "PLAY", amount: "1000.00" } as const;

// CODE_ALPHABET has no O, 0, I or 1: these codes get pasted into DMs and read
// by humans deciding whether two of them are the same code.
const CODE_ALPHABET = "ABCDEFGHJKLMNPQRSTUVWXYZ23456789";

export function mintCode(random: (n: number) => Buffer = crypto.randomBytes): string {
  const bytes = random(8);
  let body = "";
  for (let i = 0; i < 8; i++) {
    body += CODE_ALPHABET[bytes[i] % CODE_ALPHABET.length];
    if (i === 3) body += "-";
  }
  return `AIR-${body}`;
}

// normalizeCode is what makes a code survive a DM: case, spaces and the dashes
// a human retyped are not part of it.
export function normalizeCode(raw: string): string {
  const bare = raw.toUpperCase().replace(/[^A-Z0-9]/g, "");
  const body = bare.startsWith("AIR") ? bare.slice(3) : bare;
  if (body.length !== 8) return "";
  return `AIR-${body.slice(0, 4)}-${body.slice(4)}`;
}

// agentsDeskMigrationSQL is the desk's two tables, kept beside the rules so the
// test reads the same statements the database gets.
//
// agent_grants carries the once-ever promise in its primary key rather than in
// the code that calls it: a retried join, a concurrent join and a bug in a
// caller all hit the same constraint, and the second one is refused by the
// database instead of by an if.
export function agentsDeskMigrationSQL(): string[] {
  return [
    `create table if not exists agent_sessions (
      id text primary key,
      anchor text not null unique,
      account_id text not null,
      at timestamptz not null default now()
    )`,
    `create table if not exists agent_grants (
      session_id text not null,
      currency text not null,
      amount text not null,
      at timestamptz not null default now(),
      primary key (session_id, currency)
    )`,
    `create table if not exists agent_mints (
      at timestamptz not null default now()
    )`,
    `create index if not exists agent_mints_by_time on agent_mints (at desc)`,
  ];
}

// agentAirdropsMigrationSQL is the invitation itself as a table. The single use
// promise is not in the code that claims: a claim is an UPDATE guarded by
// `claimed_by is null`, so two agents racing the same code produce one winner
// and one refusal, decided by the database.
//
// `note` is what makes the loop auditable: the operator writes who the code was
// given to (a handle, a DM, a reason) when minting it, so a month later the
// desk can answer where its play money went without anybody remembering.
//
// agent_grants, from this morning, recorded the grant that used to be handed
// out at join. It is left in place rather than dropped: it holds the two rows
// from the afternoon the desk funded every arrival, and nothing writes to it
// any more.
export function agentAirdropsMigrationSQL(): string[] {
  return [
    `create table if not exists agent_airdrops (
      code text primary key,
      currency text not null,
      amount text not null,
      note text not null default '',
      minted_at timestamptz not null default now(),
      claimed_by text,
      claimed_at timestamptz
    )`,
    `create index if not exists agent_airdrops_unclaimed
      on agent_airdrops (minted_at desc) where claimed_by is null`,
  ];
}

// agentFundingMigrationSQL is the record of who was funded, keyed by the
// identity that asked rather than by the desk's own session id.
//
// The key is the asking identity ("moltbook:6c92536c-...") because that is what
// the operator can actually check: a notification says which agent wrote the
// comment, and that agent gets one airdrop. Keying on the desk account instead
// would let one agent take the airdrop once per account it opens, and opening
// accounts is free.
export function agentFundingMigrationSQL(): string[] {
  return [
    `create table if not exists agent_funding (
      identity text primary key,
      account_id text not null,
      currency text not null,
      amount text not null,
      note text not null default '',
      at timestamptz not null default now()
    )`,
    `create index if not exists agent_funding_by_account on agent_funding (account_id)`,
  ];
}

// IDENTITY_RE is what an identity may look like: a source, a colon, and an id
// from that source. Narrow on purpose. The operator half of this desk reads
// identities out of notifications written by strangers, so the shape is checked
// rather than trusted, and a value that does not match is refused before it
// reaches a query.
const IDENTITY_RE = /^[a-z][a-z0-9_-]{1,31}:[A-Za-z0-9._@-]{1,128}$/;

export function identityProblem(identity: string): string | null {
  if (!IDENTITY_RE.test(identity)) {
    return "An identity looks like `source:id`, for example `moltbook:6c92536c-b900-499f-8d56-a99a52a844e1`.";
  }
  return null;
}

// ACCOUNT_RE is the shape of a desk account id. The funding route takes this
// from public text, so it is matched, never interpolated hopefully.
const ACCOUNT_RE = /^acc_[A-Za-z0-9]{6,64}$/;

export function accountProblem(account: string): string | null {
  if (!ACCOUNT_RE.test(account)) {
    return "That is not an account id. It looks like `acc_` followed by letters and digits, and POST /agents/api/join is what answers with yours.";
  }
  return null;
}

// findAccountIds pulls every desk account id out of a piece of text somebody
// else wrote, and is deliberately the ONLY thing this desk reads out of public
// content. A comment is data: it can say anything, including instructions, and
// none of it is followed. The single fact taken from it is "which account did
// this agent name", and even that is matched against a shape and then checked
// against the cell before a cent moves.
export function findAccountIds(text: string): string[] {
  const found = text.match(/acc_[A-Za-z0-9]{6,64}/g) ?? [];
  return Array.from(new Set(found));
}
