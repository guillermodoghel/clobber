import { NextResponse } from "next/server";
import { getBalances } from "@/lib/api";
import {
  currentSession,
  demoConfig,
  healSession,
  isDeadAccount,
} from "@/lib/demo";

// GET /demo/api/balances: the session's own balances, read server-side. The
// balances feed channel needs an account-scoped credential the browser must
// not hold, so the demo polls this after every action instead.
export async function GET(req: Request): Promise<NextResponse> {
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
    try {
      const balances = await getBalances(cfg.adminKey, session.accountId);
      return NextResponse.json(balances);
    } catch (err) {
      if (!isDeadAccount(err)) throw err;
      const healed = await healSession(cfg, session);
      const balances = await getBalances(cfg.adminKey, healed.accountId);
      return NextResponse.json(balances);
    }
  } catch (err) {
    const detail = err instanceof Error ? err.message : String(err);
    return NextResponse.json({ error: detail }, { status: 502 });
  }
}
