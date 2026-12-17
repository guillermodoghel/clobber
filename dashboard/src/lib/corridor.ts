import "server-only";
import { getMarket, type MarketDetail } from "./api";
import { SOLADA_MARKET } from "./solada";
import { FEED_BASE_URL } from "./types";

// The Solada corridor's configuration, which is NOT the demo's. The corridor
// moved out of the demo environment (which resets every morning) into its own
// permanent one on the same cell, and it runs continuously: its book, its tape,
// its candles and its market object all have to be read with that environment's
// own credentials, because a Clobber credential is scoped to exactly one
// environment by construction.
//
//   SOLADA_PK        the corridor environment's publishable key (pk_...), the
//                    browser's read credential on the feed, exactly what
//                    DEMO_PUBLISHABLE_KEY is for the demo. It is the switch:
//                    with it unset this deployment has no corridor and /demo
//                    keeps its previous behavior.
//   SOLADA_READ_KEY  optional, a read_only management key (ck_...) on the same
//                    environment. The REST API refuses a publishable key by
//                    construction, so this is the only way to seed the chart
//                    with history and to read the market object; without it the
//                    panel runs on live feed frames alone.
//   SOLADA_URL       already used by the /api/solada proxy: the daemon, which
//                    answers /healthz.
//
// The feed URL is the cell's, the same one the demo already talks to: the
// corridor moved environment, not cell.

const HEALTH_TIMEOUT_MS = 2500;

// corridorFeedUrl is the cell feed both surfaces dial, read the same way the
// demo reads it so the two can never drift apart.
export function corridorFeedUrl(): string {
  return process.env.CELL_FEED_URL ?? FEED_BASE_URL;
}

export interface CorridorConfig {
  publishableKey: string;
  // The cell's own market object, when a management key is configured; null
  // when the deployment holds only the publishable key.
  market: MarketDetail | null;
  // The swap daemon answered /healthz on this render.
  healthy: boolean;
}

// corridorConfig returns the corridor to show on /demo, or null when there is
// none to show: no publishable key configured, or a key that nothing confirms
// (neither the daemon's health nor the market's existence). Both probes run in
// parallel and neither is allowed to fail the page.
export async function corridorConfig(): Promise<CorridorConfig | null> {
  const publishableKey = process.env.SOLADA_PK;
  if (!publishableKey) return null;

  const [market, healthy] = await Promise.all([
    corridorMarket(),
    daemonHealthy(),
  ]);
  if (!market && !healthy) return null;
  return { publishableKey, market, healthy };
}

async function corridorMarket(): Promise<MarketDetail | null> {
  const key = process.env.SOLADA_READ_KEY;
  if (!key) return null;
  try {
    return await getMarket(key, SOLADA_MARKET);
  } catch {
    // A 404 means this environment has no such market; anything else means the
    // cell is having a moment. Either way the daemon's health can still carry
    // the tab, and the page must not fail over a corridor.
    return null;
  }
}

async function daemonHealthy(): Promise<boolean> {
  const base = process.env.SOLADA_URL;
  if (!base) return false;
  try {
    const res = await fetch(base.replace(/\/+$/, "") + "/healthz", {
      cache: "no-store",
      signal: AbortSignal.timeout(HEALTH_TIMEOUT_MS),
    });
    return res.ok;
  } catch {
    return false;
  }
}
