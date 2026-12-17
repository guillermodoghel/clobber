// The pure half of the reservations demo's sync from the cell (CLO-287): what a
// set of fills means as tape lines, and where the next read starts. Free of
// imports so node:test drives it; the IO half is syncFromCell in reservasStore.ts.
//
// A trade is two fills, one per account. The cell has no environment-wide
// fills listing (GET /v1/fills needs the Clobber-Account header), so the sync
// reads the fills of the accounts that can trade (the venue, the fleet, the
// agents with resting orders, whoever just acted through the page) and pairs
// them by trade id. A side it did not read belongs to an account it does not
// watch, which is a web guest's.

export interface SeenFill {
  id: string;
  trade: string;
  order: string;
  account: string;
  market: string;
  side: string; // buy | sell
  liquidity: string; // maker | taker
  price: string;
  qty: string;
  created_at: string;
}

export type FillKind = "compra" | "reventa" | "devolucion" | "venta";

export interface TradeLine {
  trade: string;
  market: string;
  kind: FillKind;
  actor: string | null; // account id; null is a side the sync did not read
  counter: string | null;
  price: number;
  qty: number;
  at: string;
  makerOrder: string | null; // the resting order the trade consumed, when read
}

// classifyTrade names one trade the way the page tells it, from the side that
// is not the venue: buying from the venue is a purchase (compra), selling to
// its buyback bid a return (devolucion). Between two diners the taker's side
// decides: a buy is a resale bought (reventa), a sell a resale sold into a bid
// (venta). One side alone still classifies: the other is not the venue, since
// the venue is always read.
export function classifyTrade(fills: SeenFill[], venue: string): TradeLine | null {
  if (fills.length === 0) return null;
  const buy = fills.find((f) => f.side === "buy") ?? null;
  const sell = fills.find((f) => f.side === "sell") ?? null;
  const any = fills[0];
  const maker = fills.find((f) => f.liquidity === "maker") ?? null;
  const base = {
    trade: any.trade,
    market: any.market,
    price: Number(any.price),
    qty: Number(any.qty) || 1,
    at: any.created_at,
    makerOrder: maker ? maker.order : null,
  };
  if (sell && sell.account === venue) {
    return { ...base, kind: "compra", actor: buy ? buy.account : null, counter: venue };
  }
  if (buy && buy.account === venue) {
    return { ...base, kind: "devolucion", actor: sell ? sell.account : null, counter: venue };
  }
  const taker = fills.find((f) => f.liquidity === "taker") ?? null;
  // The taker's side, read directly or through the maker's (the opposite one).
  const takerSide = taker ? taker.side : maker ? (maker.side === "buy" ? "sell" : "buy") : any.side;
  const takerAcct = taker ? taker.account : null;
  const makerAcct = maker ? maker.account : null;
  return {
    ...base,
    kind: takerSide === "buy" ? "reventa" : "venta",
    actor: takerAcct,
    counter: makerAcct,
  };
}

// A fill whose other side is missing may only be early: the projection that
// answers GET /v1/fills writes the two sides one after the other. A one-sided
// trade younger than this waits for the next sync (the read overlap brings it
// back); an older one is a side the sync does not watch.
export const SETTLE_MS = 3_000;

// tradeLines groups the fills by trade and classifies each, holding back the
// one-sided ones that are still settling. Oldest first, the order the tape
// is written in.
export function tradeLines(fills: SeenFill[], venue: string, now: number): TradeLine[] {
  const byTrade = new Map<string, SeenFill[]>();
  for (const f of fills) {
    const list = byTrade.get(f.trade) ?? [];
    if (!list.some((x) => x.id === f.id)) list.push(f);
    byTrade.set(f.trade, list);
  }
  const out: TradeLine[] = [];
  for (const list of byTrade.values()) {
    if (list.length < 2 && now - Date.parse(list[0].created_at) < SETTLE_MS) continue;
    const line = classifyTrade(list, venue);
    if (line) out.push(line);
  }
  return out.sort((a, b) => a.at.localeCompare(b.at) || a.trade.localeCompare(b.trade));
}

// The fills cursor is a time mark: the newest fill already read. Each read
// starts OVERLAP_MS before it, because the projection can surface a fill a
// moment after a newer one, and the tape's unique ref makes the re-read free.
// A demo nobody watched for hours does not replay its whole absence: the read
// reaches back at most MAX_LOOKBACK_MS, the tape of an unwatched hour is a gap.
export const OVERLAP_MS = 60_000;
export const MAX_LOOKBACK_MS = 15 * 60_000;

export function readFrom(mark: number, now: number): number {
  const floor = now - MAX_LOOKBACK_MS;
  return Math.max(floor, (mark || 0) - OVERLAP_MS);
}

export function nextMark(mark: number, createdAts: string[]): number {
  let m = mark || 0;
  for (const c of createdAts) {
    const t = Date.parse(c);
    if (Number.isFinite(t) && t > m) m = t;
  }
  return m;
}

// Whether a newest-first page walk has reached the read's start: the last row
// of the page is older than it, or there is no next page.
export function pageReachedStart(rows: { created_at: string }[], from: number, nextCursor?: string): boolean {
  if (!nextCursor || rows.length === 0) return true;
  return Date.parse(rows[rows.length - 1].created_at) < from;
}

// pruneHot keeps the accounts that acted through the page within the window,
// the ones the sync reads fills for although nothing else says they trade.
export const HOT_MS = 15 * 60_000;

export function pruneHot(hot: Record<string, number>, now: number): Record<string, number> {
  const out: Record<string, number> = {};
  for (const [k, v] of Object.entries(hot ?? {})) if (now - v < HOT_MS) out[k] = v;
  return out;
}
