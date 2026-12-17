"use client";

// The corridor, whole: its own feed connection plus the panel that draws it.
// Both surfaces mount THIS, so /demo's Solada tab and the standalone page at
// solada.clobberhq.com render the same corridor through the same code.
//
// The connection is its own because the corridor is its own environment: a
// Clobber credential reads exactly one environment, so the demo's publishable
// key cannot see SOL-ADA and this component is handed the corridor's. With no
// key configured the hook never dials and the panel says so, which is the
// honest state for a deployment without a corridor.

import { INTERVALS } from "@/lib/candles";
import { useMarketFeed } from "@/lib/useMarketFeed";
import { SoladaPanel } from "@/app/demo/SoladaPanel";
import { CORRIDOR_SEED_URL, SOLADA_MARKET } from "@/lib/solada";

// The channels the panel consumes: top of book, the book itself, the tape,
// market status, and every candle interval the chart can be switched to. All
// four on the one connection, so picking a timeframe is a repaint rather than
// a resubscribe, and so the forming bar keeps breathing whichever one is shown.
const CORRIDOR_CHANNELS = [
  "ticker",
  "book",
  "trades",
  "markets",
  ...INTERVALS.map((i) => `candles.${i}`),
];

export function SoladaCorridor({
  publishableKey,
  feedUrl,
  settlementCurrency,
}: {
  publishableKey: string;
  feedUrl: string;
  settlementCurrency: string;
}) {
  const feed = useMarketFeed({
    url: feedUrl,
    feedKey: publishableKey,
    channels: CORRIDOR_CHANNELS,
    markets: [SOLADA_MARKET],
  });

  return (
    <SoladaPanel
      symbol={SOLADA_MARKET}
      settlementCurrency={settlementCurrency}
      seedUrl={CORRIDOR_SEED_URL}
      feed={feed}
    />
  );
}
