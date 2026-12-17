import { NextResponse } from "next/server";
import { getCandles, getMarket, getTrades } from "@/lib/api";
import { isInterval } from "@/lib/candles";
import { SOLADA_MARKET } from "@/lib/solada";

// GET /api/corridor/market-data: the corridor's read-side seed, read from the
// corridor's OWN environment, never the demo's. Everything here is data the
// feed also serves publicly (the market, the candle history, the tape); the
// route exists because REST refuses a publishable key by construction and the
// chart needs bars before the first frame arrives.
//
// It sits outside /demo because both surfaces fetch it: the demo's Solada tab
// and the standalone page at solada.clobberhq.com, which is why the corridor
// host's middleware lets /api/corridor through untouched.
//
// SOLADA_READ_KEY is a read_only key on that environment and stays server side.
// Without it the corridor still runs: the page reads the live feed with the
// publishable key and this route says, honestly, that it has no history to
// hand over.

export const dynamic = "force-dynamic";

export async function GET(req: Request): Promise<NextResponse> {
  const key = process.env.SOLADA_READ_KEY;
  if (!key) {
    return NextResponse.json(
      {
        error:
          "This deployment reads the corridor over the feed only, so it has no history to seed.",
        unseeded: true,
      },
      { status: 503 },
    );
  }

  const url = new URL(req.url);
  const interval = url.searchParams.get("interval") ?? "1m";
  if (!isInterval(interval)) {
    return NextResponse.json({ error: "Bad interval." }, { status: 400 });
  }
  // The corridor environment holds exactly one market; the parameter exists for
  // symmetry with the demo's route and may only name that one.
  const symbol = url.searchParams.get("market") ?? SOLADA_MARKET;
  if (symbol !== SOLADA_MARKET) {
    return NextResponse.json(
      { error: "The corridor serves only " + SOLADA_MARKET + "." },
      { status: 404 },
    );
  }

  try {
    const [market, candles, trades] = await Promise.all([
      getMarket(key, symbol),
      getCandles(key, symbol, interval).catch(() => ({ candles: [] })),
      getTrades(key, symbol, 30).catch(() => ({ data: [] })),
    ]);
    return NextResponse.json({
      market,
      candles: candles.candles,
      trades: trades.data,
    });
  } catch (err) {
    const detail = err instanceof Error ? err.message : String(err);
    return NextResponse.json({ error: detail }, { status: 502 });
  }
}
