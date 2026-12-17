import { NextResponse } from "next/server";
import { describeApiError } from "@/lib/api";
import { adminKey, ownerOpen } from "@/lib/reservasStore";

// POST: the owner opens one night and time, with an opening price per party
// size: { day: "2026-09-26", time: "21:30", prices: { "2": 20000, "4": 36000 } }.
// Bounded by the calendar's window, so playing the owner cannot mint markets
// past it.
export const dynamic = "force-dynamic";
export const maxDuration = 60;

const DAY = /^\d{4}-\d{2}-\d{2}$/;
const TIME = /^\d{2}:\d{2}$/;

export async function POST(req: Request): Promise<NextResponse> {
  const b = (await req.json().catch(() => null)) as { day?: unknown; time?: unknown; prices?: unknown } | null;
  if (!b || typeof b.day !== "string" || !DAY.test(b.day) || typeof b.time !== "string" || !TIME.test(b.time) || !b.prices || typeof b.prices !== "object") {
    return NextResponse.json({ error: "Bad request." }, { status: 400 });
  }
  const prices: Record<string, number> = {};
  for (const [k, v] of Object.entries(b.prices as Record<string, unknown>)) {
    const n = Number(v);
    if (!Number.isFinite(n)) return NextResponse.json({ error: "A price is not a number." }, { status: 400 });
    prices[k] = n;
  }
  const key = await adminKey();
  if (!key) return NextResponse.json({ error: "The demo is still being set up." }, { status: 503 });
  try {
    const r = await ownerOpen(key, b.day, b.time, prices, Date.now());
    return NextResponse.json(r, { status: r.opened.length || !r.errors.length ? 200 : 422 });
  } catch (err) {
    return NextResponse.json({ error: describeApiError(err) }, { status: 502 });
  }
}
