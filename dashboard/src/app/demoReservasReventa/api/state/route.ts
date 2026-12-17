import { NextResponse } from "next/server";
import { stateView, syncIfStale } from "@/lib/reservasStore";

// GET: every table's book with its owners, the tape and the venue's numbers.
// A database read, brought up to date from the cell first when the last sync is
// older than a few seconds (reservasStore.ts, syncFromCell): no viewers, no work.
export const dynamic = "force-dynamic";

// ?week=0 is this week, up to the last week of the month-long window.
export async function GET(req: Request): Promise<NextResponse> {
  const week = Number(new URL(req.url).searchParams.get("week") ?? "0");
  try {
    await syncIfStale();
    return NextResponse.json(await stateView(Date.now(), Number.isFinite(week) ? week : 0), { headers: { "Cache-Control": "no-store" } });
  } catch (err) {
    return NextResponse.json({ error: err instanceof Error ? err.message : String(err) }, { status: 502 });
  }
}
