import { NextResponse } from "next/server";
import {
  claimFaucet,
  currentSession,
  demoConfig,
  healSession,
  isDeadAccount,
} from "@/lib/demo";

// POST /demo/api/faucet: today's credits, once. The unique constraint on
// (session, currency, day) IS the rate limit: there is no way to claim twice
// in a day however hard the client retries.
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
  try {
    let active = session;
    let granted: boolean;
    try {
      ({ granted } = await claimFaucet(cfg, active));
    } catch (err) {
      if (!isDeadAccount(err)) throw err;
      // A session from before a cell reset: its account died with the old cell.
      // Remap onto a fresh one (grants included) and pay out.
      active = await healSession(cfg, active);
      ({ granted } = await claimFaucet(cfg, active));
    }
    if (!granted) {
      return NextResponse.json(
        { error: "Today's faucet is already claimed. Come back tomorrow." },
        { status: 409 },
      );
    }
    return NextResponse.json({ granted: true });
  } catch (err) {
    const detail = err instanceof Error ? err.message : String(err);
    return NextResponse.json(
      { error: `The faucet could not pay out: ${detail}` },
      { status: 502 },
    );
  }
}
