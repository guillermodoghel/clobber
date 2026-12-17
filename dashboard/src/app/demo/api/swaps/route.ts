import { NextResponse } from "next/server";
import { currentSession, demoConfig } from "@/lib/demo";
import { parseStoredSwap, recordSwap } from "@/lib/demoSwaps";

const MAX_BODY_BYTES = 4096;

// POST /demo/api/swaps: the corridor panel reports the swap it just started,
// and the account view lists it from then on. Idempotent on swap id. The
// browser's claim is all there is: soladad keeps no per-visitor listing, and
// the only thing a false claim buys is a row in your own history.
export async function POST(req: Request): Promise<NextResponse> {
  const cfg = demoConfig();
  if (!cfg) {
    return NextResponse.json(
      { error: "The demo is not configured on this deployment." },
      { status: 503 },
    );
  }
  const session = await currentSession(cfg, req);
  if (!session) {
    return NextResponse.json(
      { error: "Create your demo identity first." },
      { status: 401 },
    );
  }
  const text = await req.text();
  if (text.length > MAX_BODY_BYTES) {
    return NextResponse.json({ error: "That request is too large." }, { status: 413 });
  }
  let body: unknown;
  try {
    body = JSON.parse(text);
  } catch {
    return NextResponse.json({ error: "Malformed request." }, { status: 400 });
  }
  const stored = parseStoredSwap(body);
  if (!stored) {
    return NextResponse.json({ error: "That is not a swap." }, { status: 400 });
  }
  try {
    await recordSwap(session, stored);
    return NextResponse.json({ recorded: true }, { status: 201 });
  } catch (err) {
    const detail = err instanceof Error ? err.message : String(err);
    return NextResponse.json({ error: detail }, { status: 502 });
  }
}
