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
} from "@/lib/entradasStore";

// POST: a visitor buys, bids, resells or withdraws. The first action creates
// the visitor's account (with play dollars) and signs it into a cookie; the
// browser never holds a Clobber credential.
export const dynamic = "force-dynamic";

function parse(body: unknown): VisitorAction | null {
  if (!body || typeof body !== "object") return null;
  const b = body as Record<string, unknown>;
  if (typeof b.symbol !== "string") return null;
  if (b.action === "cancel") {
    return typeof b.orderId === "string" ? { action: "cancel", symbol: b.symbol, orderId: b.orderId } : null;
  }
  if (b.action === "buy" || b.action === "bid" || b.action === "sell") {
    const price = Number(b.price);
    const qty = Number(b.qty ?? 1);
    return Number.isFinite(price) && Number.isFinite(qty) ? { action: b.action, symbol: b.symbol, qty, price } : null;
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
      if (act.action !== "buy" && act.action !== "bid") {
        return NextResponse.json({ error: "You have no tickets yet." }, { status: 400 });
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
        path: "/demoEntradasReventa",
        maxAge: 60 * 60 * 24 * 180,
      });
    }
    return res;
  } catch (err) {
    return NextResponse.json({ error: describeApiError(err) }, { status: 502 });
  }
}
