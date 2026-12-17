import { NextResponse } from "next/server";
import { getBook, getCandles, getMarket, getTrades, listMarkets } from "@/lib/api";
import { isInterval } from "@/lib/candles";
import { demoConfig } from "@/lib/demo";

// GET /demo/api/market-data: the public read-side seed. Everything here is
// data the feed also serves publicly (markets, candles history, the tape);
// this route exists because REST refuses the publishable key by construction,
// and the chart needs history before the first frame arrives. No session
// required: it is public data of a public demo.
export async function GET(req: Request): Promise<NextResponse> {
  const cfg = demoConfig();
  if (!cfg) {
    return NextResponse.json(
      { error: "The demo is not configured on this deployment." },
      { status: 503 },
    );
  }
  const url = new URL(req.url);
  const symbol = url.searchParams.get("market");
  const interval = url.searchParams.get("interval") ?? "1m";
  if (!isInterval(interval)) {
    return NextResponse.json({ error: "Bad interval." }, { status: 400 });
  }

  try {
    if (!symbol) {
      // status=open is asked of the SERVER, not of a page this route already
      // has: markets are listed in symbol order, and once the environment held
      // more than fifty symbols the day's TEMP-BA market sorted off the end of
      // the page and the demo served two kinds of three (CLO-254). The filter
      // below stays as the second gate, so a cell that ignored the parameter
      // would show nothing settled rather than a settled market.
      const markets = await listMarkets(cfg.adminKey, {
        status: "open",
        limit: 50,
      });
      return NextResponse.json({
        markets: markets.data.filter((m) => m.status === "open"),
        // The browser's read credential, alongside the markets it can read. A publishable key
        // is made to be published (the contract says so, and the /demo page has handed this
        // same pair to browsers since it existed); serving it here is what lets the landing
        // open the feed itself instead of polling a cached snapshot of it.
        feed: { url: cfg.feedUrl, key: cfg.publishableKey },
      });
    }
    // The book joins the seed for the same reason the rest of it is here: the
    // feed serves it publicly, and REST refuses the publishable key. The
    // landing's order book reads this route through a cached Pages Function,
    // so it needs no credential of its own (site/landing/functions/api).
    //
    // compact=1 is that caller: it wants the market and its book and nothing
    // else, and it asks for three markets at a time. Serving it the chart's
    // candles and tape would double the cell reads behind every landing view
    // for data nobody on that page draws.
    const compact = url.searchParams.get("compact") === "1";
    if (compact) {
      // candles=<interval> adds the tail of that interval's series, trimmed here rather than at
      // the caller: the landing draws sixty bars and the endpoint answers up to a thousand, and
      // the difference is bytes crossing the internet every time a Cloudflare location refills.
      const want = url.searchParams.get("candles");
      const bars = want && isInterval(want) ? want : null;
      const [market, book, series] = await Promise.all([
        getMarket(cfg.adminKey, symbol),
        getBook(cfg.adminKey, symbol).catch(() => null),
        bars
          ? getCandles(cfg.adminKey, symbol, bars).catch(() => ({ candles: [] }))
          : Promise.resolve({ candles: [] }),
      ]);
      return NextResponse.json({
        market,
        book,
        candles: bars ? series.candles.slice(-60) : undefined,
      });
    }
    const [market, candles, trades, book] = await Promise.all([
      getMarket(cfg.adminKey, symbol),
      getCandles(cfg.adminKey, symbol, interval).catch(() => ({ candles: [] })),
      getTrades(cfg.adminKey, symbol, 30).catch(() => ({ data: [] })),
      getBook(cfg.adminKey, symbol).catch(() => null),
    ]);
    return NextResponse.json({
      market,
      candles: candles.candles,
      trades: trades.data,
      book,
    });
  } catch (err) {
    const detail = err instanceof Error ? err.message : String(err);
    return NextResponse.json({ error: detail }, { status: 502 });
  }
}
