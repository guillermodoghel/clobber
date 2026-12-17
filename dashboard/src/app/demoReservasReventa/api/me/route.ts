import { NextResponse } from "next/server";
import { cookies } from "next/headers";
import { describeApiError } from "@/lib/api";
import { VISITOR_COOKIE, adminKey, visitorFromCookie, visitorView } from "@/lib/reservasStore";

// GET: the visitor's own reservations, offers and play money, read from the
// cell with the environment's key and the account the signed cookie names.
// No cookie is not an error: a visitor who has not reserved yet has nothing.
export const dynamic = "force-dynamic";

export async function GET(): Promise<NextResponse> {
  const account = visitorFromCookie(cookies().get(VISITOR_COOKIE)?.value);
  if (!account) return NextResponse.json({ account: null });
  const key = await adminKey();
  if (!key) return NextResponse.json({ error: "The demo is still being set up." }, { status: 503 });
  try {
    return NextResponse.json(await visitorView(key, account, Date.now()), { headers: { "Cache-Control": "no-store" } });
  } catch (err) {
    return NextResponse.json({ error: describeApiError(err) }, { status: 502 });
  }
}
