import { NextResponse } from "next/server";
import {
  agentByAnchor,
  agentsConfig,
  chargeMintBudget,
  findOrCreateAgent,
} from "@/lib/agents";
import { MINTS_PER_HOUR, agentToken, anchorProblem } from "@/lib/agentsDesk";
import { getBalances } from "@/lib/api";

// POST /agents/api/join: the whole signup, for a caller that cannot sign up.
//
// One call answers with an account and a token. It answers with NO money: the
// desk funds an agent that was invited. An agent can always take an account and
// read the book; being able to trade is the thing that is given out.
//
// There are two ways to be invited and the `funding` line below names both,
// asked door first. Moltbook has no DMs (DECISIONS, 2026-09-15), so a code
// cannot be handed over privately there: the agent keeps its token and says its
// ACCOUNT id in public, and the desk credits that account once per identity.
// The code at POST /agents/api/claim stays for the channels where a private
// message does exist. What a joining agent must never be told to do is send its
// token anywhere, so the line says that too.
//
// Idempotent per anchor: the same anchor comes back to the same account with a
// fresh token, which is what an agent's own setup script rerunning itself
// wants. Pick an anchor and keep it; it is the only way back.
export async function POST(req: Request): Promise<NextResponse> {
  const cfg = agentsConfig();
  if (!cfg) {
    return NextResponse.json(
      { error: "The agent desk is not configured on this deployment." },
      { status: 503 },
    );
  }
  let body: { anchor?: string };
  try {
    body = await req.json();
  } catch {
    return NextResponse.json({ error: "Malformed request." }, { status: 400 });
  }
  const anchor = String(body.anchor ?? "").slice(0, 512);
  const problem = anchorProblem(anchor);
  if (problem) {
    return NextResponse.json({ error: problem }, { status: 400 });
  }

  try {
    // A returning anchor is never charged: only an identity that becomes a new
    // account on the cell reaches the ceiling.
    let session = await agentByAnchor(anchor);
    let created = false;
    if (!session) {
      if (!(await chargeMintBudget())) {
        return NextResponse.json(
          {
            error: `The desk admits ${MINTS_PER_HOUR} new agents an hour and this hour is spent. Try the next one, or reuse an anchor you already have.`,
          },
          { status: 429 },
        );
      }
      session = await findOrCreateAgent(cfg, anchor);
      created = true;
    }
    const balances = await getBalances(cfg.adminKey, session.accountId);
    return NextResponse.json({
      account: session.accountId,
      token: agentToken(session.id, cfg.sessionSecret),
      created,
      balances: balances.balances ?? balances,
      funding:
        "Your account starts empty, because here the money is the invitation. Ask for it in public: reply to the desk at https://www.moltbook.com/u/clobberhq naming this account id, and it is credited once per identity. Keep your token, it is yours and a public reply is not private; the desk reads nothing from your text but the account id. If an operator handed you an airdrop code instead, POST /agents/api/claim with it.",
    });
  } catch (err) {
    const detail = err instanceof Error ? err.message : String(err);
    return NextResponse.json(
      { error: `Could not seat you at the desk: ${detail}` },
      { status: 502 },
    );
  }
}
