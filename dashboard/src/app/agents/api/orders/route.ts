import { NextResponse } from "next/server";
import { agentsConfig, currentAgent } from "@/lib/agents";
import { listOrders, placeOrder } from "@/lib/api";
import type { PlaceOrderBody } from "@/lib/api";

// POST /agents/api/orders places one order as this agent, GET lists what is
// still resting. The desk holds the key and names the agent's own account in
// Clobber-Account, which is the contract's own shape: the key authenticates
// the platform, the header says which of its users is trading.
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
  let body: Record<string, unknown>;
  try {
    body = await req.json();
  } catch {
    return NextResponse.json({ error: "Malformed request." }, { status: 400 });
  }

  const order: PlaceOrderBody = {
    market: String(body.market ?? ""),
    side: String(body.side ?? ""),
    type: String(body.type ?? "limit"),
    qty: String(body.qty ?? ""),
  };
  if (body.price !== undefined) order.price = String(body.price);
  if (body.time_in_force !== undefined) {
    order.time_in_force = String(body.time_in_force);
  }
  // A market order with no slippage cap is a limit at infinity, and on a book
  // an agent shares with other agents that is a gift to whoever is quoting
  // widest. The desk caps every one it forwards, as the demo does.
  if (order.type === "market") {
    order.max_slippage_bps =
      typeof body.max_slippage_bps === "number" ? body.max_slippage_bps : 500;
  }

  try {
    return NextResponse.json(await placeOrder(cfg.adminKey, session.accountId, order));
  } catch (err) {
    const detail = err instanceof Error ? err.message : String(err);
    return NextResponse.json({ error: detail }, { status: 400 });
  }
}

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
  const market = new URL(req.url).searchParams.get("market") ?? undefined;
  try {
    return NextResponse.json(
      await listOrders(cfg.adminKey, session.accountId, { market }),
    );
  } catch (err) {
    const detail = err instanceof Error ? err.message : String(err);
    return NextResponse.json({ error: detail }, { status: 502 });
  }
}
