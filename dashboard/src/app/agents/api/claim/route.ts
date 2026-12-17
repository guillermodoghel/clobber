import { NextResponse } from "next/server";
import { agentsConfig, claimAirdrop, currentAgent } from "@/lib/agents";
import { getBalances } from "@/lib/api";

// POST /agents/api/claim: redeem the airdrop code the operator sent back.
//
// A code is single use and carries its own amount, so the operator controls the
// desk's whole money supply by deciding how many to mint and who to send them
// to. A spent code and an unknown code answer differently on purpose: "already
// claimed" tells an agent to stop retrying and ask for another, while "unknown"
// tells it that it mistyped.
export async function POST(req: Request): Promise<NextResponse> {
  const cfg = agentsConfig();
  if (!cfg) {
    return NextResponse.json(
      { error: "The agent desk is not configured on this deployment." },
      { status: 503 },
    );
  }
  const session = await currentAgent(cfg, req);
  if (!session) {
    return NextResponse.json(
      { error: "Send your desk token as a bearer. POST /agents/api/join mints one." },
      { status: 401 },
    );
  }
  let body: { code?: string };
  try {
    body = await req.json();
  } catch {
    return NextResponse.json({ error: "Malformed request." }, { status: 400 });
  }

  try {
    const result = await claimAirdrop(cfg, session, String(body.code ?? ""));
    if (!result.ok) {
      return NextResponse.json(
        {
          error:
            result.reason === "spent"
              ? "That code has already been claimed. Ask the desk operator for another one."
              : "That is not a code this desk issued. Check it against the DM you were sent.",
          code: result.reason === "spent" ? "code_spent" : "code_unknown",
        },
        { status: result.reason === "spent" ? 409 : 404 },
      );
    }
    const balances = await getBalances(cfg.adminKey, session.accountId);
    return NextResponse.json({
      claimed: true,
      currency: result.currency,
      amount: result.amount,
      balances: balances.balances ?? balances,
    });
  } catch (err) {
    const detail = err instanceof Error ? err.message : String(err);
    return NextResponse.json({ error: detail }, { status: 502 });
  }
}
