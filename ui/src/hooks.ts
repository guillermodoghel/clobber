// The React layer over the headless core: one shared connection per (url, credential,
// channels, markets) tuple, hooks that surface slices of it. Reconnection, book maintenance
// and gap resync live in FeedClient; these hooks only translate its callbacks into state.
import { useEffect, useMemo, useRef, useState } from "react";
import {
  BookState,
  Candle,
  Credential,
  FeedClient,
  FeedStatus,
  MarketEvent,
  Ticker,
  Trade,
} from "./core/feed.js";
import { VenueFeed, VenueMarket } from "./core/venue.js";

export interface UseMarketOptions {
  /** wss:// endpoint of the environment's feed. */
  url: string;
  credential: Credential;
  market: string;
  /** Candle interval for useCandles and the chart. Default 1m. */
  interval?: "1m" | "5m" | "1h" | "1d";
  /** How many tape rows to retain. Default 50. */
  tapeDepth?: number;
}

export interface MarketFeed {
  status: FeedStatus;
  book: BookState | null;
  trades: Trade[];
  ticker: Ticker | null;
  candles: Candle[];
  marketEvent: MarketEvent | null;
}

/** useMarketFeed is the one subscription the per-slice hooks share. */
export function useMarketFeed(opts: UseMarketOptions): MarketFeed {
  const [status, setStatus] = useState<FeedStatus>("connecting");
  const [book, setBook] = useState<BookState | null>(null);
  const [trades, setTrades] = useState<Trade[]>([]);
  const [ticker, setTicker] = useState<Ticker | null>(null);
  const [candles, setCandles] = useState<Candle[]>([]);
  const [marketEvent, setMarketEvent] = useState<MarketEvent | null>(null);
  const credentialRef = useRef(opts.credential);
  credentialRef.current = opts.credential;

  const interval = opts.interval ?? "1m";
  const tapeDepth = opts.tapeDepth ?? 50;

  useEffect(() => {
    const client = new FeedClient({
      url: opts.url,
      // The ref indirection keeps a re-rendered getToken closure current without
      // reconnecting.
      credential:
        "publishableKey" in credentialRef.current
          ? credentialRef.current
          : { getToken: () => ("getToken" in credentialRef.current ? credentialRef.current.getToken() : "") },
      channels: ["book", "trades", "ticker", "markets", `candles.${interval}`],
      markets: [opts.market],
      onStatus: setStatus,
      onBook: (_m, b) => setBook(b),
      onTrade: (t) =>
        setTrades((prev) => {
          const next = [t, ...prev];
          return next.length > tapeDepth ? next.slice(0, tapeDepth) : next;
        }),
      onTicker: setTicker,
      onCandle: (c) =>
        setCandles((prev) => {
          // The forming candle re-emits: replace by bucket time, append when a new bucket
          // opens, keep a bounded window.
          const i = prev.findIndex((p) => p.time === c.time);
          const next = i >= 0 ? [...prev.slice(0, i), c, ...prev.slice(i + 1)] : [...prev, c];
          return next.length > 500 ? next.slice(next.length - 500) : next;
        }),
      onMarketEvent: setMarketEvent,
    });
    client.connect();
    return () => client.close();
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [opts.url, opts.market, interval, tapeDepth]);

  return useMemo(
    () => ({ status, book, trades, ticker, candles, marketEvent }),
    [status, book, trades, ticker, candles, marketEvent],
  );
}

/** useOrderBook: the live depth ladder for one market. */
export function useOrderBook(opts: UseMarketOptions): { status: FeedStatus; book: BookState | null } {
  const { status, book } = useMarketFeed(opts);
  return { status, book };
}

/** useTrades: the rolling public tape. */
export function useTrades(opts: UseMarketOptions): { status: FeedStatus; trades: Trade[] } {
  const { status, trades } = useMarketFeed(opts);
  return { status, trades };
}

/** useCandles: the interval's candles with the forming one live. */
export function useCandles(opts: UseMarketOptions): { status: FeedStatus; candles: Candle[] } {
  const { status, candles } = useMarketFeed(opts);
  return { status, candles };
}

/** useMarket: ticker plus lifecycle for one market. */
export function useMarket(opts: UseMarketOptions): {
  status: FeedStatus;
  ticker: Ticker | null;
  marketEvent: MarketEvent | null;
} {
  const { status, ticker, marketEvent } = useMarketFeed(opts);
  return { status, ticker, marketEvent };
}

export interface UseVenueOptions {
  /** wss:// endpoint of the environment's feed. */
  url: string;
  credential: Credential;
  /** Restrict the strip to these symbols. Omitted means every market of the environment. */
  markets?: string[];
  /** Known reference prices per symbol, typically the 24 hour open from your backend. */
  references?: Record<string, string>;
}

/** useVenueFeed is the ticker's hook: one subscription with no market filter, which the feed
 * treats as venue wide, and a row per market with its move. It exists because <TickerBanner>
 * takes the rows rather than a connection, so a React page had no way to produce them without
 * reaching into the core. */
export function useVenueFeed(opts: UseVenueOptions): { status: FeedStatus; markets: VenueMarket[] } {
  const [status, setStatus] = useState<FeedStatus>("connecting");
  const [markets, setMarkets] = useState<VenueMarket[]>([]);
  const credentialRef = useRef(opts.credential);
  credentialRef.current = opts.credential;

  const symbols = opts.markets?.join(",") ?? "";
  const references = opts.references;

  useEffect(() => {
    const feed = new VenueFeed({
      url: opts.url,
      credential:
        "publishableKey" in credentialRef.current
          ? credentialRef.current
          : { getToken: () => ("getToken" in credentialRef.current ? credentialRef.current.getToken() : "") },
      markets: symbols ? symbols.split(",") : undefined,
      references,
      onStatus: setStatus,
      onUpdate: setMarkets,
    });
    feed.connect();
    return () => feed.close();
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [opts.url, symbols]);

  return { status, markets };
}
