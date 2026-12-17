import { NextResponse } from "next/server";
import { SECTIONS, type Section } from "@/lib/entradas";
import { agentListings, syncIfStale } from "@/lib/entradasStore";

// GET ?date=2026-10-09&section=FLR&max_price=300&limit=20: every open show and
// section with the box office price, the cheapest resale and the best bid.
// Public: reading the listings needs no token.
export const dynamic = "force-dynamic";

export async function GET(req: Request): Promise<NextResponse> {
  const q = new URL(req.url).searchParams;
  const date = q.get("date") ?? undefined;
  const section = q.get("section")?.toUpperCase() ?? undefined;
  const maxPrice = q.get("max_price") ? Number(q.get("max_price")) : undefined;
  const limit = Math.max(1, Math.min(200, Number(q.get("limit") ?? "60") || 60));
  if (date && !/^\d{4}-\d{2}-\d{2}$/.test(date)) return NextResponse.json({ error: "date is YYYY-MM-DD." }, { status: 400 });
  if (section && !(SECTIONS as readonly string[]).includes(section)) {
    return NextResponse.json({ error: `section is one of ${SECTIONS.join(", ")}.` }, { status: 400 });
  }
  try {
    await syncIfStale();
    const shows = await agentListings(Date.now(), { date, section: section as Section | undefined, maxPrice, limit });
    return NextResponse.json({ currency: "USD", timezone: "America/New_York", shows }, { headers: { "Cache-Control": "no-store" } });
  } catch (err) {
    return NextResponse.json({ error: err instanceof Error ? err.message : String(err) }, { status: 502 });
  }
}
