import { NextResponse } from "next/server";
import { describeApiError } from "@/lib/api";
import { visitorView } from "@/lib/entradasStore";
import { agentGate } from "../auth";

// GET: the agent's balance, tickets (with each section's live numbers) and
// open orders.
export const dynamic = "force-dynamic";

export async function GET(req: Request): Promise<NextResponse> {
  const g = await agentGate(req);
  if (g instanceof NextResponse) return g;
  try {
    const me = await visitorView(g.key, g.agent.account, Date.now());
    return NextResponse.json({
      name: g.agent.name,
      balance: me.cash,
      tickets: me.holdings.map((h) => ({ ...h, paid_avg: me.paid[h.symbol] ?? null, market: me.tickets[h.symbol] ?? null })),
      orders: me.orders,
    }, { headers: { "Cache-Control": "no-store" } });
  } catch (err) {
    return NextResponse.json({ error: describeApiError(err) }, { status: 502 });
  }
}
