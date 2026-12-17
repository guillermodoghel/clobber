import { NextResponse } from "next/server";
import { describeApiError } from "@/lib/api";
import { visitorAct, visitorView, type VisitorAction } from "@/lib/reservasStore";
import { agentGate } from "../auth";

// POST one of:
//   { "action": "reserve", "symbol": "...", "max_price": 300 }  buy now, at or under max_price
//   { "action": "bid",     "symbol": "...", "price": 250 }      rest a bid on the book
//   { "action": "resell",  "symbol": "...", "price": 400 }      list a reservation you hold
//   { "action": "refund",  "symbol": "..." }                    sell it back to the house
//   { "action": "cancel_order", "symbol": "...", "order_id": "ord_..." }
export const dynamic = "force-dynamic";

function parse(b: Record<string, unknown> | null): VisitorAction | string {
  if (!b || typeof b.symbol !== "string") return "symbol is required.";
  // Prices are whole dollars on the table's tick ($5, or $100 for the private
  // room); an agent's number is rounded down onto it rather than refused.
  const step = b.symbol.endsWith("-P50") ? 100 : 5;
  const n = (v: unknown) => Math.floor((typeof v === "number" ? v : Number(v)) / step) * step;
  switch (b.action) {
    case "reserve": {
      const p = n(b.max_price);
      return Number.isFinite(p) && p > 0 ? { action: "buy", symbol: b.symbol, price: p } : "reserve needs max_price.";
    }
    case "bid": {
      const p = n(b.price);
      return Number.isFinite(p) && p > 0 ? { action: "bid", symbol: b.symbol, price: p } : "bid needs price.";
    }
    case "resell": {
      const p = n(b.price);
      return Number.isFinite(p) && p > 0 ? { action: "sell", symbol: b.symbol, price: p } : "resell needs price.";
    }
    case "refund":
      return { action: "return", symbol: b.symbol };
    case "cancel_order":
      return typeof b.order_id === "string" ? { action: "cancel", symbol: b.symbol, orderId: b.order_id } : "cancel_order needs order_id.";
    default:
      return "action is reserve, bid, resell, refund or cancel_order.";
  }
}

export async function POST(req: Request): Promise<NextResponse> {
  const g = await agentGate(req);
  if (g instanceof NextResponse) return g;
  const act = parse((await req.json().catch(() => null)) as Record<string, unknown> | null);
  if (typeof act === "string") return NextResponse.json({ error: act }, { status: 400 });
  try {
    const now = Date.now();
    const r = await visitorAct(g.key, g.agent.account, act, now, { name: g.agent.name, kind: "agente" });
    const me = await visitorView(g.key, g.agent.account, now);
    const body = {
      ok: !r.error,
      error: r.error,
      filled: r.filled.map((f) => ({ price: f.price, from: f.counter || null })),
      resting: r.rested ? { order_id: r.order?.id ?? null } : null,
      balance: me.cash,
    };
    return NextResponse.json(body, { status: r.error ? 422 : 200 });
  } catch (err) {
    return NextResponse.json({ error: describeApiError(err) }, { status: 502 });
  }
}
