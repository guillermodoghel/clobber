"use client";

// The market detail, live: candles, book ladder and tape over one feed
// connection, lifecycle actions alongside. Server-rendered props seed every
// panel (REST via the management key); the publishable key keeps them moving.

import { useEffect, useMemo, useState, useTransition } from "react";
import type { Candle, MarketDetail, Trade } from "@/lib/api";
import { fetchCandlesAction } from "@/app/env-actions";
import { INTERVALS, type Interval } from "@/lib/candles";
import { useMarketFeed } from "@/lib/useMarketFeed";
import {
  decimalsFromTick,
  formatDecimal,
  formatVolume,
} from "@/lib/priceFormat";
import { CandleChart } from "./CandleChart";
import { MarketActions } from "./MarketActions";

interface TapeRow {
  seq: number;
  price: string;
  qty: string;
  side: string;
  ts: string;
}

export function MarketView({
  envId,
  market,
  initialCandles,
  initialTrades,
  feedUrl,
  feedKey,
}: {
  envId: string;
  market: MarketDetail;
  initialCandles: Candle[];
  initialTrades: Trade[];
  feedUrl: string;
  feedKey: string;
}) {
  const [interval, setInterval] = useState<Interval>("5m");
  const [history, setHistory] = useState<Candle[]>(initialCandles);
  const [historyError, setHistoryError] = useState<string | null>(null);
  const [switching, startSwitch] = useTransition();

  const feed = useMarketFeed({
    url: feedUrl,
    feedKey,
    channels: [
      "book",
      "trades",
      "ticker",
      "markets",
      ...INTERVALS.map((i) => `candles.${i}`),
    ],
    markets: [market.symbol],
  });

  function pickInterval(next: Interval) {
    if (next === interval) return;
    setInterval(next);
    startSwitch(async () => {
      const res = await fetchCandlesAction(envId, market.symbol, next);
      if (res.ok) {
        setHistory(res.candles);
        setHistoryError(null);
      } else {
        setHistory([]);
        setHistoryError(res.error);
      }
    });
  }

  const ticker = feed.tickers[market.symbol];
  const book = feed.books[market.symbol];
  const liveCandle = feed.candles[`${market.symbol}|candles.${interval}`];
  const liveEvent = feed.marketEvents[market.symbol];
  const status = liveEvent?.status ?? market.status;
  const priceDecimals = decimalsFromTick(market.tick_size);

  // The tape: live frames first, the REST seed filling out the rest, deduped
  // by seq.
  const tape = useMemo<TapeRow[]>(() => {
    const live = (feed.trades[market.symbol] ?? []).map((t) => ({
      seq: t.seq,
      price: t.price,
      qty: t.qty,
      side: t.taker_side,
      ts: t.ts,
    }));
    const seen = new Set(live.map((t) => t.seq));
    const seeded = initialTrades
      .filter((t) => !seen.has(t.seq))
      .map((t) => ({
        seq: t.seq,
        price: t.price,
        qty: t.qty,
        side: t.side,
        ts: t.created_at,
      }));
    return [...live, ...seeded].sort((a, b) => b.seq - a.seq).slice(0, 30);
  }, [feed.trades, market.symbol, initialTrades]);

  // A resolution arriving over the markets channel repaints the header without
  // a reload; the outcome is worth showing the moment it exists.
  useEffect(() => {
    // no-op: liveEvent is already read in render; this effect documents intent.
  }, [liveEvent]);

  const bidLevels = (book?.bids ?? []).slice(0, BOOK_DEPTH);
  const askLevels = (book?.asks ?? []).slice(0, BOOK_DEPTH);
  // Each row's bar is its size against the largest level on screen, both
  // sides on one scale, so the two halves of the ladder compare honestly.
  const maxSize = Math.max(
    0,
    ...bidLevels.map(([, size]) => Number(size)),
    ...askLevels.map(([, size]) => Number(size)),
  );
  const bestBid = ticker?.best_bid ?? market.best_bid;
  const bestAsk = ticker?.best_ask ?? market.best_ask;
  const spread =
    bestBid && bestAsk && Number.isFinite(Number(bestAsk) - Number(bestBid))
      ? (Number(bestAsk) - Number(bestBid)).toFixed(priceDecimals)
      : null;

  return (
    <section>
      <div className="flex flex-wrap items-start justify-between gap-4">
        <div className="min-w-0">
          <div className="flex flex-wrap items-center gap-2">
            <h2 className="font-mono text-xl font-semibold tracking-tight">
              {market.symbol}
            </h2>
            <span className="rounded border border-edge px-1.5 py-px font-mono text-[11px] text-dim">
              {market.kind}
            </span>
            <span
              className={`rounded border px-1.5 py-px font-mono text-[11px] ${
                status === "open"
                  ? "border-accent/40 text-accent"
                  : status === "halted"
                    ? "border-danger/40 text-danger"
                    : "border-edge text-dim"
              }`}
            >
              {status}
            </span>
            <span
              className="ml-1 inline-flex items-center gap-1.5 text-xs text-dim"
              title="Feed connection state"
            >
              <span
                className={`h-1.5 w-1.5 rounded-full ${
                  feed.status === "live" ? "bg-accent" : "bg-edge"
                }`}
              />
              {feed.status === "live" ? "live" : feed.status}
            </span>
          </div>
          <p className="mt-1 text-xs text-dim">
            Settles in {market.settlement_currency}
            {market.base_currency ? `, base ${market.base_currency}` : ""} · tick{" "}
            <span className="font-mono">{market.tick_size}</span>
          </p>
        </div>
        <MarketActions
          envId={envId}
          symbol={market.symbol}
          status={status}
          kind={market.kind}
        />
      </div>

      {/* Same rule as the markets list (CLO-124): the market's own tick decides the
          precision, the wire's scale does not, and the exact string stays in the title.
          A header that resized on every frame was the same bug in a different place. */}
      <div className="mt-5 flex flex-wrap items-end gap-x-8 gap-y-3">
        <div>
          <div className="text-xs text-dim">Last</div>
          <div
            className="font-mono text-3xl font-medium tabular-nums leading-tight"
            title={ticker?.last_price ?? market.last_price}
          >
            {formatDecimal(ticker?.last_price ?? market.last_price, priceDecimals)}
          </div>
        </div>
        <Stat
          label="Bid"
          value={formatDecimal(bestBid, priceDecimals)}
          title={bestBid}
          className="text-accent"
        />
        <Stat
          label="Ask"
          value={formatDecimal(bestAsk, priceDecimals)}
          title={bestAsk}
          className="text-danger"
        />
        <Stat label="Spread" value={spread ?? "-"} />
        <Stat
          label="Volume 24h"
          value={formatVolume(ticker?.volume_24h ?? market.volume_24h)}
          title={ticker?.volume_24h ?? market.volume_24h}
        />
      </div>

      {liveEvent?.outcome ? (
        <div className="mt-4 rounded-md border border-accent/40 bg-accent/10 px-3 py-2 text-sm text-accent">
          Resolved: {liveEvent.outcome}
        </div>
      ) : null}

      <div className="panel mt-5 p-4">
        <CandleChart
          history={history}
          live={liveCandle}
          interval={interval}
          onIntervalChange={pickInterval}
          busy={switching}
          error={historyError}
        />
      </div>

      <div className="mt-4 grid gap-4 md:grid-cols-2">
        <div className="panel flex flex-col p-4">
          <h3 className="text-sm font-semibold">Order book</h3>
          {bidLevels.length === 0 && askLevels.length === 0 ? (
            <p className="mt-3 text-sm text-dim">
              The book is empty. Orders placed through the API appear here
              instantly.
            </p>
          ) : (
            <div className="mt-3 font-mono text-xs tabular-nums">
              <div className="grid grid-cols-2 pb-1 text-dim">
                <span>Price</span>
                <span className="text-right">Size</span>
              </div>
              {/* Asks on top, best ask nearest the spread; bids below it. */}
              {[...askLevels].reverse().map(([price, size]) => (
                <LadderRow
                  key={`a${price}`}
                  price={price}
                  size={size}
                  share={maxSize > 0 ? Number(size) / maxSize : 0}
                  side="ask"
                />
              ))}
              <div className="my-1 flex items-center justify-between border-y border-edge/70 py-1 text-dim">
                <span>Spread</span>
                <span>{spread ?? "-"}</span>
              </div>
              {bidLevels.map(([price, size]) => (
                <LadderRow
                  key={`b${price}`}
                  price={price}
                  size={size}
                  share={maxSize > 0 ? Number(size) / maxSize : 0}
                  side="bid"
                />
              ))}
            </div>
          )}
        </div>

        <div className="panel flex flex-col p-4">
          <h3 className="text-sm font-semibold">Trades</h3>
          {tape.length === 0 ? (
            <p className="mt-3 text-sm text-dim">No trades yet.</p>
          ) : (
            <div className="mt-3 font-mono text-xs tabular-nums">
              <div className="grid grid-cols-3 pb-1 text-dim">
                <span>Price</span>
                <span className="text-right">Qty</span>
                <span className="text-right">Time (UTC)</span>
              </div>
              <div className="max-h-[27rem] overflow-y-auto">
                {tape.map((t) => (
                  <div key={t.seq} className="grid grid-cols-3 py-[3px]">
                    <span
                      className={t.side === "buy" ? "text-accent" : "text-danger"}
                    >
                      {t.price}
                    </span>
                    <span className="text-right">{t.qty}</span>
                    <span className="text-right text-dim">
                      {t.ts.slice(11, 19) || t.ts}
                    </span>
                  </div>
                ))}
              </div>
            </div>
          )}
        </div>
      </div>
    </section>
  );
}

// Levels per side on the ladder: ten each plus the spread row lines up with
// the tape's thirty rows beside it.
const BOOK_DEPTH = 10;

function LadderRow({
  price,
  size,
  share,
  side,
}: {
  price: string;
  size: string;
  share: number;
  side: "bid" | "ask";
}) {
  return (
    <div className="relative grid grid-cols-2 py-[3px]">
      <span
        aria-hidden="true"
        className={`absolute inset-y-px right-0 rounded-sm ${
          side === "bid" ? "bg-accent/10" : "bg-danger/10"
        }`}
        style={{ width: `${Math.min(100, share * 100).toFixed(1)}%` }}
      />
      <span className={`relative ${side === "bid" ? "text-accent" : "text-danger"}`}>
        {price}
      </span>
      <span className="relative text-right">{size}</span>
    </div>
  );
}

function Stat({
  label,
  value,
  className,
  title,
}: {
  label: string;
  value?: string;
  className?: string;
  // The exact wire string, when the value shown is a rounded one.
  title?: string;
}) {
  return (
    <div>
      <div className="text-xs text-dim">{label}</div>
      <div
        className={`font-mono text-base tabular-nums ${className ?? ""}`}
        title={title}
      >
        {value ?? "-"}
      </div>
    </div>
  );
}
