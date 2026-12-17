import { NextResponse } from "next/server";
import { agentsConfig, currentAgent } from "@/lib/agents";
import { getBalances } from "@/lib/api";

// GET /agents/api/balances: what this agent holds, total, held and available.
export async function GET(req: Request): Promise<NextResponse> {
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
  try {
    return NextResponse.json(await getBalances(cfg.adminKey, session.accountId));
  } catch (err) {
    const detail = err instanceof Error ? err.message : String(err);
    return NextResponse.json({ error: detail }, { status: 502 });
  }
}
