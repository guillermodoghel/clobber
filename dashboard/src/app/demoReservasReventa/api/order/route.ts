import { NextResponse } from "next/server";
import { cookies } from "next/headers";
import { describeApiError } from "@/lib/api";
import {
  VISITOR_COOKIE,
  adminKey,
  createVisitor,
  visitorAct,
  visitorCookieValue,
  visitorFromCookie,
  visitorView,
  type VisitorAction,
} from "@/lib/reservasStore";

// POST: a visitor reserves, bids, resells or withdraws. The first action
// creates the visitor's account (with play pesos) and signs it into a cookie;
// the browser never holds a Clobber credential.
export const dynamic = "force-dynamic";

function parse(body: unknown): VisitorAction | null {
  if (!body || typeof body !== "object") return null;
  const b = body as Record<string, unknown>;
  if (typeof b.symbol !== "string") return null;
  if (b.action === "return") return { action: "return", symbol: b.symbol };
  if (b.action === "cancel") {
    return typeof b.orderId === "string" ? { action: "cancel", symbol: b.symbol, orderId: b.orderId } : null;
  }
  if (b.action === "buy" || b.action === "bid" || b.action === "sell") {
    const price = Number(b.price);
    return Number.isFinite(price) ? { action: b.action, symbol: b.symbol, price } : null;
  }
  return null;
}

export async function POST(req: Request): Promise<NextResponse> {
  const act = parse(await req.json().catch(() => null));
  if (!act) return NextResponse.json({ error: "Bad request." }, { status: 400 });
  const key = await adminKey();
  if (!key) return NextResponse.json({ error: "The demo is still being set up." }, { status: 503 });
  let account = visitorFromCookie(cookies().get(VISITOR_COOKIE)?.value);
  let fresh = false;
  try {
    if (!account) {
      if (act.action === "cancel" || act.action === "return") {
        return NextResponse.json({ error: "You have no reservations yet." }, { status: 400 });
      }
      account = await createVisitor(key);
      fresh = true;
    }
    const now = Date.now();
    const outcome = await visitorAct(key, account, act, now);
    const me = await visitorView(key, account, now);
    const res = NextResponse.json(
      { error: outcome.error, filled: outcome.filled, rested: outcome.rested, fresh, me },
      { status: outcome.error ? 422 : 200 },
    );
    if (fresh) {
      res.cookies.set(VISITOR_COOKIE, visitorCookieValue(account), {
        httpOnly: true,
        sameSite: "lax",
        secure: true,
        path: "/demoReservasReventa",
        maxAge: 60 * 60 * 24 * 180,
      });
    }
    return res;
  } catch (err) {
    return NextResponse.json({ error: describeApiError(err) }, { status: 502 });
  }
}
