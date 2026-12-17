// The React layer, which since the vanilla rewrite draws nothing of its own.
//
// Every component here mounts the framework-free widget of the same name into a host div and
// hands it state on each render. That is the whole file, and it is deliberate: two renderers for
// one component is two sets of bugs, and the kit's promise is that a React page and a plain
// script tag see the same book, the same colours and the same resync behaviour.

import { useEffect, useRef, type RefObject } from "react";
import type { BookState, FeedStatus, Trade } from "./core/feed.js";
import type { VenueMarket } from "./core/venue.js";
import type { MarketFeed } from "./hooks.js";
import type { Widget } from "./vanilla/base.js";
import { mountOrderBook } from "./vanilla/orderbook.js";
import { mountDepthChart } from "./vanilla/depth.js";
import { mountCandleChart, type Interval } from "./vanilla/candles.js";
import { mountTradeTape } from "./vanilla/tape.js";
import { mountMarketSummary, type MarketSummaryState } from "./vanilla/summary.js";
import { mountTickerBanner } from "./vanilla/ticker.js";
import { mountOrderTicket, type SubmitAdapter, type TicketMarket } from "./vanilla/ticket.js";
import type { Skin } from "./vanilla/base.js";

interface LiveWidget<S> extends Widget<S> {
  setStatus?(status: FeedStatus): void;
}

/** useWidget mounts one vanilla widget under a host element and keeps it fed. The factory is
 * held in a ref so a re-rendered closure does not remount the widget, which for a chart would
 * mean losing the viewport on every tick. */
function useWidget<S>(
  factory: (target: HTMLElement) => LiveWidget<S>,
  state: S,
  status?: FeedStatus,
): { ref: RefObject<HTMLDivElement> } {
  const ref = useRef<HTMLDivElement>(null);
  const widget = useRef<LiveWidget<S> | null>(null);
  const make = useRef(factory);
  make.current = factory;

  useEffect(() => {
    if (!ref.current) return;
    const w = make.current(ref.current);
    widget.current = w;
    return () => {
      w.destroy();
      widget.current = null;
    };
  }, []);

  useEffect(() => {
    widget.current?.update(state);
  }, [state]);

  useEffect(() => {
    if (status) widget.current?.setStatus?.(status);
  }, [status]);

  return { ref };
}

export function OrderBook({
  feed,
  depth = 12,
  skin,
  onPrice,
}: {
  feed: MarketFeed;
  depth?: number;
  skin?: Skin;
  onPrice?: (level: { price: string; size: string; side: "bid" | "ask" }) => void;
}) {
  const { ref } = useWidget<BookState | null>(
    (target) => mountOrderBook({ target, depth, skin, onPrice }),
    feed.book,
    feed.status,
  );
  return <div ref={ref} />;
}

export function DepthChart({ feed, skin }: { feed: MarketFeed; skin?: Skin }) {
  const { ref } = useWidget<BookState | null>(
    (target) => mountDepthChart({ target, skin }),
    feed.book,
    feed.status,
  );
  return <div ref={ref} />;
}

export function TradeTape({ feed, rows = 40, skin }: { feed: MarketFeed; rows?: number; skin?: Skin }) {
  const { ref } = useWidget<Trade[]>(
    (target) => mountTradeTape({ target, rows, skin }),
    feed.trades,
    feed.status,
  );
  return <div ref={ref} />;
}

export function MarketSummary({
  feed,
  market,
  reference,
  skin,
}: {
  feed: MarketFeed;
  market: string;
  reference?: string;
  skin?: Skin;
}) {
  const state: MarketSummaryState = { ticker: feed.ticker, event: feed.marketEvent, reference };
  const { ref } = useWidget<MarketSummaryState>(
    (target) => mountMarketSummary({ target, market, skin }),
    state,
    feed.status,
  );
  return <div ref={ref} />;
}

export function MarketChart({
  feed,
  height = 320,
  intervals,
  interval,
  onInterval,
  skin,
}: {
  feed: MarketFeed;
  height?: number;
  intervals?: Interval[];
  interval?: Interval;
  onInterval?: (interval: Interval) => void;
  skin?: Skin;
}) {
  const { ref } = useWidget(
    (target) => mountCandleChart({ target, intervals, interval, onInterval, skin }),
    feed.candles,
    feed.status,
  );
  return <div ref={ref} style={{ height }} />;
}

export function TickerBanner({
  markets,
  brand,
  speed,
  skin,
  onSelect,
}: {
  markets: VenueMarket[];
  brand?: string;
  speed?: number;
  skin?: Skin;
  onSelect?: (symbol: string) => void;
}) {
  const { ref } = useWidget<VenueMarket[]>(
    (target) => mountTickerBanner({ target, brand, speed, skin, onSelect }),
    markets,
  );
  return <div ref={ref} />;
}

export function OrderTicket({
  market,
  submit,
  skin,
}: {
  market: string | TicketMarket;
  submit: SubmitAdapter;
  skin?: Skin;
}) {
  const { ref } = useWidget<void>(
    (target) => mountOrderTicket({ target, market, submit, skin }),
    undefined,
  );
  return <div ref={ref} />;
}
