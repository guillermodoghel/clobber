"use client";

// The one hook every live screen consumes: a FeedClient wrapped in React
// state. This is the useOrderBook/useTrades/useCandles of M6 in embryo; keep
// the React here and the protocol in feed.ts, so the core extracts cleanly.

import { useEffect, useMemo, useRef, useState } from "react";
import {
  FeedClient,
  type BookState,
  type CandleFrame,
  type FeedStatus,
  type MarketEventFrame,
  type TickerFrame,
  type TradeFrame,
} from "./feed";

const TAPE_LENGTH = 60;

export interface MarketFeed {
  status: FeedStatus;
  tickers: Record<string, TickerFrame>;
  books: Record<string, BookState>;
  trades: Record<string, TradeFrame[]>; // newest first, capped
  candles: Record<string, CandleFrame>; // latest frame per market per channel: `${market}|${channel}`
  marketEvents: Record<string, MarketEventFrame>;
}

export function useMarketFeed(opts: {
  url: string;
  feedKey: string;
  channels: string[];
  markets?: string[];
}): MarketFeed {
  const [status, setStatus] = useState<FeedStatus>("connecting");
  const [tickers, setTickers] = useState<Record<string, TickerFrame>>({});
  const [books, setBooks] = useState<Record<string, BookState>>({});
  const [trades, setTrades] = useState<Record<string, TradeFrame[]>>({});
  const [candles, setCandles] = useState<Record<string, CandleFrame>>({});
  const [marketEvents, setMarketEvents] = useState<
    Record<string, MarketEventFrame>
  >({});

  // The subscription identity: reconnect only when it actually changes.
  const marketsKey = (opts.markets ?? []).join(",");
  const channelsKey = opts.channels.join(",");
  const optsRef = useRef(opts);
  optsRef.current = opts;

  useEffect(() => {
    const current = optsRef.current;
    if (!current.url || !current.feedKey) {
      // Nothing to dial: say closed rather than leave a screen claiming it is
      // connecting to a feed it was never given.
      setStatus("closed");
      return;
    }
    const client = new FeedClient({
      url: current.url,
      key: current.feedKey,
      channels: current.channels,
      markets: current.markets,
      onStatus: setStatus,
      onTicker: (t) => setTickers((prev) => ({ ...prev, [t.market]: t })),
      onBook: (market, book) =>
        setBooks((prev) => ({ ...prev, [market]: book })),
      onTrade: (t) =>
        setTrades((prev) => {
          const list = [t, ...(prev[t.market] ?? [])].slice(0, TAPE_LENGTH);
          return { ...prev, [t.market]: list };
        }),
      onCandle: (c) =>
        setCandles((prev) => ({ ...prev, [`${c.market}|${c.channel}`]: c })),
      onMarketEvent: (m) =>
        setMarketEvents((prev) => ({ ...prev, [m.market]: m })),
    });
    client.connect();
    return () => client.close();
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [opts.url, opts.feedKey, channelsKey, marketsKey]);

  return useMemo(
    () => ({ status, tickers, books, trades, candles, marketEvents }),
    [status, tickers, books, trades, candles, marketEvents],
  );
}
