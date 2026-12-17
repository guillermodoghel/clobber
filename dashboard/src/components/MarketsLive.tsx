"use client";

// The markets table, live: one feed connection for the whole page (the ticker
// channel over the environment's publishable key), bid, ask and last filling
// in as the market moves. This replaced a per-row REST detail fetch, up to 25
// calls per render, with zero.
//
// The 24h change, trades and line are a second, unrelated source
// (CLO-118): the page fetches those server side, bounded and in parallel
// (src/lib/marketPerformance.ts), and hands the result in as `performance`.
// It never touches the four live columns to its left, which stay exactly
// the feed's own numbers, and it never fetches more than `candleCap` rows,
// no matter how many markets this table renders.

import { Fragment } from "react";
import Link from "next/link";
import { useRouter } from "next/navigation";
import type { Market } from "@/lib/api";
import { marketGroup, type MarketGroup } from "@/lib/marketFilters";
import {
  decimalsFromTick,
  formatDecimal,
  formatVolume,
} from "@/lib/priceFormat";
import type { MarketPerformanceEntry } from "@/lib/marketPerformance";
import { useMarketFeed } from "@/lib/useMarketFeed";
import { Sparkline } from "@/components/Sparkline";

function statusClass(status: string): string {
  switch (status) {
    case "open":
      return "text-accent";
    case "halted":
      return "text-danger";
    default:
      return "text-dim";
  }
}

const GROUP_LABEL: Record<MarketGroup, string> = {
  open: "Open",
  halted: "Halted",
  settled: "Settled",
};

export function MarketsLive({
  envId,
  markets,
  feedUrl,
  feedKey,
  showGroups = false,
  performance,
  candleCap,
}: {
  envId: string;
  markets: Market[];
  feedUrl: string;
  feedKey: string;
  // Whether to break the table into Open / Halted / Settled sections. Only
  // worth doing over the unfiltered (All) view: a single-status filter is
  // already one group, and a header repeating the chip's own label would
  // just be noise.
  showGroups?: boolean;
  // One entry per market the page fetched candles for; a symbol missing
  // from this map is a row past the fan out cap, never an error.
  performance: Record<string, MarketPerformanceEntry>;
  candleCap: number;
}) {
  const router = useRouter();
  const feed = useMarketFeed({
    url: feedUrl,
    feedKey,
    channels: ["ticker", "markets"],
    markets: markets.map((m) => m.symbol),
  });

  const th = "px-3 py-2.5 text-right font-medium";
  return (
    <table className="w-full text-left text-sm">
      <thead>
        <tr className="border-b border-edge text-xs text-dim">
          {/* Sticky since CLO-123: on a narrow window this table scrolls sideways, and
              scrolling used to take the symbol with it. Its own opaque background, or the
              cells that scroll under it show through. */}
          <th className="sticky left-0 z-20 bg-panel px-4 py-2.5 font-medium">Market</th>
          <th className="px-3 py-2.5 font-medium">Status</th>
          <th className={th}>Bid</th>
          <th className={th}>Ask</th>
          <th className={th}>Last</th>
          <th className={th} title="From the candles of the last 24h">24h</th>
          <th className={th} title="Volume over the last 24h, from the feed">Volume</th>
          <th className={th} title="Trades over the last 24h, from the candles">Trades</th>
          <th className="px-4 py-2.5 font-medium">Last 24h</th>
        </tr>
      </thead>
      <tbody>
        {markets.map((market, i) => {
          const tick = feed.tickers[market.symbol];
          const live = feed.marketEvents[market.symbol];
          const status = live?.status ?? market.status;
          const group = marketGroup(market.status);
          const priceDecimals = decimalsFromTick(market.tick_size);
          const href = `/dashboard/env/${envId}/markets/${encodeURIComponent(market.symbol)}`;
          const newGroup =
            showGroups && (i === 0 || marketGroup(markets[i - 1].status) !== group);
          return (
            <Fragment key={market.id}>
              {newGroup ? (
                <tr key={`group-${group}`} className="border-b border-edge/60 bg-ink/60">
                  <td
                    colSpan={9}
                    className="sticky left-0 z-10 px-4 py-1.5 font-mono text-[11px] font-medium uppercase tracking-[0.08em] text-dim"
                  >
                    {GROUP_LABEL[group]}
                  </td>
                </tr>
              ) : null}
              {/* The whole row opens the market; the symbol stays a real link for
                  keyboards, middle clicks and screen readers. */}
              <tr
                className="group cursor-pointer border-b border-edge/50 last:border-b-0 hover:bg-ink/50"
                onClick={(e) => {
                  if ((e.target as HTMLElement).closest("a")) return;
                  router.push(href);
                }}
              >
              <td className="sticky left-0 z-10 bg-panel px-4 py-2.5 group-hover:bg-[#FAFAF7]">
                <Link href={href} className="whitespace-nowrap font-mono text-xs font-medium hover:underline">
                  {market.symbol}
                </Link>
                <div className="font-mono text-[11px] text-dim">{market.kind}</div>
              </td>
              <td className={`px-3 py-2.5 font-mono text-xs ${statusClass(status)}`}>
                {status}
              </td>
              {/* Prices at the market's own precision, not the wire's scale (CLO-124): the
                  feed sends "4850.290000" and those zeros only widened the column and
                  resized it on every frame. tabular-nums keeps the digits one width, so a
                  moving price does not move the layout; the exact string stays in title. */}
              <td className="min-w-16 px-3 py-2.5 text-right font-mono text-xs tabular-nums" title={tick?.best_bid}>
                {formatDecimal(tick?.best_bid, priceDecimals)}
              </td>
              <td className="min-w-16 px-3 py-2.5 text-right font-mono text-xs tabular-nums" title={tick?.best_ask}>
                {formatDecimal(tick?.best_ask, priceDecimals)}
              </td>
              <td className="min-w-16 px-3 py-2.5 text-right font-mono text-xs tabular-nums" title={tick?.last_price}>
                {formatDecimal(tick?.last_price, priceDecimals)}
              </td>
              {(() => {
                const perf = performance[market.symbol];
                const quiet = (text: string, cls = "text-dim") => (
                  <>
                    <td className="px-3 py-2.5 text-right font-mono text-xs text-dim">-</td>
                    <td className="min-w-16 px-3 py-2.5 text-right font-mono text-xs tabular-nums text-dim" title={tick?.volume_24h}>
                      {formatVolume(tick?.volume_24h)}
                    </td>
                    <td className="px-3 py-2.5 text-right font-mono text-xs text-dim">-</td>
                    <td className={`px-4 py-2.5 text-[11px] ${cls}`}>{text}</td>
                  </>
                );
                if (perf === undefined) return quiet(`past the ${candleCap}-market cap`);
                if (!perf.ok) return quiet(`unavailable: ${perf.error}`, "text-danger");
                if (perf.data === null) return quiet("no trades");
                const { changePct, trades, points } = perf.data;
                const chgClass =
                  changePct === null
                    ? "text-dim"
                    : changePct > 0
                      ? "text-accent"
                      : changePct < 0
                        ? "text-danger"
                        : "text-dim";
                return (
                  <>
                    <td
                      className={`min-w-16 px-3 py-2.5 text-right font-mono text-xs tabular-nums ${chgClass}`}
                    >
                      {changePct === null
                        ? "-"
                        : `${changePct > 0 ? "+" : ""}${changePct.toFixed(2)}%`}
                    </td>
                    <td className="min-w-16 px-3 py-2.5 text-right font-mono text-xs tabular-nums text-dim" title={tick?.volume_24h}>
                      {formatVolume(tick?.volume_24h)}
                    </td>
                    <td className="min-w-16 px-3 py-2.5 text-right font-mono text-xs tabular-nums text-dim">
                      {trades.toLocaleString("en-US")}
                    </td>
                    <td className="px-4 py-2.5">
                      {points.length >= 2 ? (
                        <div className="w-28">
                          <Sparkline
                            points={points}
                            format={(v) => v.toFixed(4)}
                            label="last 24h"
                            height={24}
                            tone="trend"
                            className=""
                          />
                        </div>
                      ) : (
                        <span className="text-xs text-dim">-</span>
                      )}
                    </td>
                  </>
                );
              })()}
              </tr>
            </Fragment>
          );
        })}
      </tbody>
    </table>
  );
}
