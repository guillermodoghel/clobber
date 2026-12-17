import { NextResponse } from "next/server";
import { stateView, syncIfStale } from "@/lib/entradasStore";

// GET: every show and section's book with its owners, the tape and the box
// office's numbers. A database read, brought up to date from the cell first
// when the last sync is older than a few seconds (entradasStore.ts,
// syncFromCell): no viewers, no work.
export const dynamic = "force-dynamic";

export async function GET(): Promise<NextResponse> {
  try {
    await syncIfStale();
    return NextResponse.json(await stateView(Date.now()), { headers: { "Cache-Control": "no-store" } });
  } catch (err) {
    return NextResponse.json({ error: err instanceof Error ? err.message : String(err) }, { status: 502 });
  }
}
