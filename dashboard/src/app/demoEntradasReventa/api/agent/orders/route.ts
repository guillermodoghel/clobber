import { NextResponse } from "next/server";
import { describeApiError } from "@/lib/api";
import { sectionOfSymbol, SECTION } from "@/lib/entradas";
import { visitorAct, visitorView, type VisitorAction } from "@/lib/entradasStore";
import { agentGate } from "../auth";

// POST one of:
//   { "action": "buy",    "symbol": "...", "qty": 2, "max_price": 300 }  buy now, at or under max_price
//   { "action": "bid",    "symbol": "...", "qty": 2, "price": 250 }      rest a bid on the book
//   { "action": "resell", "symbol": "...", "qty": 2, "price": 400 }      list tickets you hold
//   { "action": "cancel_order", "symbol": "...", "order_id": "ord_..." }
export const dynamic = "force-dynamic";

function parse(b: Record<string, unknown> | null): VisitorAction | string {
  if (!b || typeof b.symbol !== "string") return "symbol is required.";
  // Prices are whole dollars on the section's tick ($1, or $50 for a suite);
  // an agent's number is rounded down onto it rather than refused.
  const section = sectionOfSymbol(b.symbol);
  const step = section ? SECTION[section].tick : 1;
  const n = (v: unknown) => Math.floor((typeof v === "number" ? v : Number(v)) / step) * step;
  const qty = b.qty === undefined ? 1 : Number(b.qty);
  switch (b.action) {
    case "buy": {
      const p = n(b.max_price);
      return Number.isFinite(p) && p > 0 ? { action: "buy", symbol: b.symbol, qty, price: p } : "buy needs max_price.";
    }
    case "bid": {
      const p = n(b.price);
      return Number.isFinite(p) && p > 0 ? { action: "bid", symbol: b.symbol, qty, price: p } : "bid needs price.";
    }
    case "resell": {
      const p = n(b.price);
      return Number.isFinite(p) && p > 0 ? { action: "sell", symbol: b.symbol, qty, price: p } : "resell needs price.";
    }
    case "cancel_order":
      return typeof b.order_id === "string" ? { action: "cancel", symbol: b.symbol, orderId: b.order_id } : "cancel_order needs order_id.";
    default:
      return "action is buy, bid, resell or cancel_order.";
  }
}

export async function POST(req: Request): Promise<NextResponse> {
  const g = await agentGate(req);
  if (g instanceof NextResponse) return g;
  const act = parse((await req.json().catch(() => null)) as Record<string, unknown> | null);
  if (typeof act === "string") return NextResponse.json({ error: act }, { status: 400 });
  try {
    const now = Date.now();
    const r = await visitorAct(g.key, g.agent.account, act, now, { name: g.agent.name, kind: "agent" });
    const me = await visitorView(g.key, g.agent.account, now);
    const body = {
      ok: !r.error,
      error: r.error,
      filled: r.filled.map((f) => ({ price: f.price, qty: f.qty, from: f.counter || null })),
      resting: r.rested ? { order_id: r.order?.id ?? null, qty: r.rested } : null,
      balance: me.cash,
    };
    return NextResponse.json(body, { status: r.error ? 422 : 200 });
  } catch (err) {
    return NextResponse.json({ error: describeApiError(err) }, { status: 502 });
  }
}
