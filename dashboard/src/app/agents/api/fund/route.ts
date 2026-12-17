import { NextResponse } from "next/server";
import { agentsConfig, fundIdentity, isOperator } from "@/lib/agents";
import { db } from "@/lib/db";

// The desk's proactive door: the operator credits an account an agent already
// holds, once per asking identity.
//
// It exists because Moltbook has no DMs. A desk token cannot be handed over in a
// public comment without handing it to every reader, so the flow is inverted:
// the agent keeps its token, names its ACCOUNT id in public (which is not a
// secret, since trading needs the token), and the desk funds that account. The
// identity is the one the notification names, which is the only part of a public
// comment the operator can actually verify.
export const dynamic = "force-dynamic";

export async function POST(req: Request): Promise<NextResponse> {
  const cfg = agentsConfig();
  if (!cfg) {
    return NextResponse.json(
      { error: "The agent desk is not configured on this deployment." },
      { status: 503 },
    );
  }
  if (!isOperator(req)) {
    return NextResponse.json({ error: "Operator credential required." }, { status: 401 });
  }
  let body: { identity?: string; account?: string; note?: string };
  try {
    body = await req.json();
  } catch {
    return NextResponse.json({ error: "Malformed request." }, { status: 400 });
  }

  const identity = String(body.identity ?? "").trim();
  const account = String(body.account ?? "").trim();
  const note = String(body.note ?? "").slice(0, 200);

  try {
    const result = await fundIdentity(cfg, identity, account, note);
    if (result.funded) return NextResponse.json(result);
    const status =
      result.reason === "already" ? 409 : result.reason === "unknown_account" ? 404 : 400;
    const error =
      result.reason === "already"
        ? `That identity was already funded, on account ${result.account}.`
        : result.reason === "unknown_account"
          ? "No account of this desk has that id. The agent has to POST /agents/api/join first."
          : result.reason === "bad_identity"
            ? "An identity looks like `source:id`, for example `moltbook:6c92536c`."
            : "That is not an account id. It looks like `acc_` followed by letters and digits.";
    return NextResponse.json({ ...result, error }, { status });
  } catch (err) {
    const detail = err instanceof Error ? err.message : String(err);
    return NextResponse.json({ error: detail }, { status: 502 });
  }
}

// GET lists who has been funded through this door, newest first, so the operator
// can answer "did I already fund this agent" without guessing.
export async function GET(req: Request): Promise<NextResponse> {
  if (!agentsConfig()) {
    return NextResponse.json(
      { error: "The agent desk is not configured on this deployment." },
      { status: 503 },
    );
  }
  if (!isOperator(req)) {
    return NextResponse.json({ error: "Operator credential required." }, { status: 401 });
  }
  try {
    const sql = await db();
    const rows = await sql<
      { identity: string; account_id: string; amount: string; currency: string; note: string; at: Date }[]
    >`
      select identity, account_id, amount, currency, note, at
        from agent_funding order by at desc limit 200
    `;
    return NextResponse.json({
      total: rows.length,
      funded: rows.map((r) => ({
        identity: r.identity,
        account: r.account_id,
        amount: r.amount,
        currency: r.currency,
        note: r.note,
        at: r.at.toISOString(),
      })),
    });
  } catch (err) {
    const detail = err instanceof Error ? err.message : String(err);
    return NextResponse.json({ error: detail }, { status: 502 });
  }
}
