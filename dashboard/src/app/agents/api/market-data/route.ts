import { NextResponse } from "next/server";
import { agentsConfig } from "@/lib/agents";
import { getBook, getTrades, listAllMarkets } from "@/lib/api";

// GET /agents/api/market-data: what is open, with no credential at all, so an
// agent can look before it joins. ?market=SYMBOL adds that market's book and
// its recent trades.
export async function GET(req: Request): Promise<NextResponse> {
  const cfg = agentsConfig();
  if (!cfg) {
    return NextResponse.json(
      { error: "The agent desk is not configured on this deployment." },
      { status: 503 },
    );
  }
  const symbol = new URL(req.url).searchParams.get("market");
  try {
    const markets = await listAllMarkets(cfg.adminKey);
    if (!symbol) {
      return NextResponse.json({ markets });
    }
    const [book, trades] = await Promise.all([
      getBook(cfg.adminKey, symbol),
      getTrades(cfg.adminKey, symbol),
    ]);
    return NextResponse.json({
      markets: markets.filter((m) => m.symbol === symbol),
      book,
      trades,
    });
  } catch (err) {
    const detail = err instanceof Error ? err.message : String(err);
    return NextResponse.json({ error: detail }, { status: 502 });
  }
}
