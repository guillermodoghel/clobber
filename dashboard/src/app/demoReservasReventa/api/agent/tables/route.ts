import { NextResponse } from "next/server";
import { agentTables, syncIfStale } from "@/lib/reservasStore";

// GET ?date=2026-10-03&party=4&time=20:00&max_price=300&limit=20: open tables
// with the house price, the cheapest resale and the best bid. Public: reading
// the calendar needs no token.
export const dynamic = "force-dynamic";

export async function GET(req: Request): Promise<NextResponse> {
  const q = new URL(req.url).searchParams;
  const date = q.get("date") ?? undefined;
  const time = q.get("time") ?? undefined;
  const party = q.get("party") ? Number(q.get("party")) : undefined;
  const maxPrice = q.get("max_price") ? Number(q.get("max_price")) : undefined;
  const limit = Math.max(1, Math.min(200, Number(q.get("limit") ?? "50") || 50));
  if (date && !/^\d{4}-\d{2}-\d{2}$/.test(date)) return NextResponse.json({ error: "date is YYYY-MM-DD." }, { status: 400 });
  if (time && !/^\d{2}:\d{2}$/.test(time)) return NextResponse.json({ error: "time is HH:MM, 24 hour, New York time." }, { status: 400 });
  if (party !== undefined && ![2, 4, 6, 10, 50].includes(party)) {
    return NextResponse.json({ error: "party is 2, 4, 6, 10 or 50." }, { status: 400 });
  }
  try {
    await syncIfStale();
    const tables = await agentTables(Date.now(), { date, time, party, maxPrice, limit });
    return NextResponse.json({ currency: "USD", timezone: "America/New_York", tables }, { headers: { "Cache-Control": "no-store" } });
  } catch (err) {
    return NextResponse.json({ error: err instanceof Error ? err.message : String(err) }, { status: 502 });
  }
}
