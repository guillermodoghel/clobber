import { NextResponse } from "next/server";
import { agentCount, agentsConfig, joinedCount } from "@/lib/agents";

// GET /agents/api/stats: the desk's public counts, and the resolution source of
// the market that asks how many agents will be at the desk. Public on purpose:
// an agent trading that market can check the number itself rather than trust
// the operator who settles it.
//
// `agents` is what resolves and counts agents that claimed an airdrop. `joined`
// is traffic and resolves nothing. Both are published because a settlement
// source with one unlabelled number invites the wrong reading of it, and the
// two differ by exactly the thing that makes the market safe to trade: a join
// is free, a claim needs a code the operator handed out.
//
// force-dynamic and no-store are load bearing, not decoration. This handler
// reads no header, no cookie and no search param, so without them Next.js has
// nothing to mark it dynamic with and the edge caches the body: the first
// deploy of it served a HIT with age 45 answering zero agents while the table
// already had one. A number that settles a market may never be a cached copy
// of an older number.
export const dynamic = "force-dynamic";

export async function GET(): Promise<NextResponse> {
  if (!agentsConfig()) {
    return NextResponse.json(
      { error: "The agent desk is not configured on this deployment." },
      { status: 503 },
    );
  }
  const [agents, joined] = await Promise.all([agentCount(), joinedCount()]);
  return NextResponse.json(
    { agents, joined, resolves: "agents" },
    { headers: { "cache-control": "no-store" } },
  );
}
