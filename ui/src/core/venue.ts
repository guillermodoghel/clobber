// VenueFeed: one subscription, every market of an environment.
//
// The banner needs what a trading floor's wall needs: a row per market, its last price, which
// way it moved and by how much. The feed gives all of it over a single connection, because a
// subscribe frame with no `markets` filter is venue wide (feed/render.go records it as an
// all-channel subscription), so a publishable key that can see the environment can drive the
// whole strip without one request per symbol.
//
// The honest part is the reference price. A `pk_` opens the feed and nothing else: REST refuses
// it by design, so the browser cannot fetch a 24 hour open by itself. A host that knows the
// open passes it in (`references`, minted by its own backend), and the strip says "24h"; with
// no reference the strip measures from the first price it saw and says "session". It never
// labels one as the other.

import {
  Credential,
  FeedClient,
  FeedStatus,
  MarketEvent,
  Ticker,
  Trade,
  WebSocketLike,
} from "./feed.js";
import { changePct } from "./decimal.js";

export type Direction = "up" | "down" | "flat";
export type ReferenceKind = "given" | "session" | "none";

export interface VenueMarket {
  symbol: string;
  last?: string;
  bestBid?: string;
  bestAsk?: string;
  volume24h?: string;
  /** The price the change is measured from, and where it came from. */
  reference?: string;
  referenceKind: ReferenceKind;
  /** Signed percentage with two fraction digits, or undefined while there is no reference. */
  changePct?: string;
  /** Direction of the last price move, for the tick arrow and the flash. */
  direction: Direction;
  /** Lifecycle, when the markets channel has said something about it. */
  status?: string;
  outcome?: string;
  updatedAt?: string;
}

export interface VenueOptions {
  url: string;
  credential: Credential;
  /** Restrict the strip to these symbols. Omitted means every market of the environment. */
  markets?: string[];
  /** Known reference prices per symbol, typically the 24 hour open from the host's backend. */
  references?: Record<string, string>;
  onUpdate?: (markets: VenueMarket[]) => void;
  onStatus?: (status: FeedStatus) => void;
  webSocket?: (url: string) => WebSocketLike;
  minBackoffMs?: number;
  maxBackoffMs?: number;
}

export class VenueFeed {
  private opts: VenueOptions;
  private client: FeedClient;
  private state = new Map<string, VenueMarket>();
  private order: string[] = [];

  constructor(opts: VenueOptions) {
    this.opts = opts;
    for (const [symbol, price] of Object.entries(opts.references ?? {})) {
      this.seed(symbol).reference = price;
      this.seed(symbol).referenceKind = "given";
    }
    this.client = new FeedClient({
      url: opts.url,
      credential: opts.credential,
      channels: ["ticker", "trades", "markets"],
      markets: opts.markets,
      webSocket: opts.webSocket,
      minBackoffMs: opts.minBackoffMs,
      maxBackoffMs: opts.maxBackoffMs,
      onStatus: (s) => opts.onStatus?.(s),
      onTicker: (t) => this.onTicker(t),
      onTrade: (t) => this.onTrade(t),
      onMarketEvent: (e) => this.onMarketEvent(e),
    });
  }

  connect(): void {
    this.client.connect();
  }

  close(): void {
    this.client.close();
  }

  /** The strip, in the order the markets first appeared. */
  markets(): VenueMarket[] {
    return this.order.map((s) => ({ ...this.state.get(s)! }));
  }

  market(symbol: string): VenueMarket | undefined {
    const m = this.state.get(symbol);
    return m ? { ...m } : undefined;
  }

  /** setReference supplies (or replaces) the price the change is measured from. A host that
   * learns the 24 hour open after the strip is already live calls this and the label flips from
   * session to 24h without a reconnect. */
  setReference(symbol: string, price: string): void {
    const m = this.seed(symbol);
    m.reference = price;
    m.referenceKind = "given";
    this.recompute(m);
    this.emit();
  }

  private seed(symbol: string): VenueMarket {
    let m = this.state.get(symbol);
    if (!m) {
      m = { symbol, direction: "flat", referenceKind: "none" };
      this.state.set(symbol, m);
      this.order.push(symbol);
    }
    return m;
  }

  private onTicker(t: Ticker): void {
    const m = this.seed(t.market);
    m.bestBid = t.bestBid;
    m.bestAsk = t.bestAsk;
    m.volume24h = t.volume24h ?? m.volume24h;
    if (t.lastPrice) this.tick(m, t.lastPrice);
    m.updatedAt = t.ts || m.updatedAt;
    this.recompute(m);
    this.emit();
  }

  private onTrade(t: Trade): void {
    const m = this.seed(t.market);
    this.tick(m, t.price);
    m.updatedAt = t.ts || m.updatedAt;
    this.recompute(m);
    this.emit();
  }

  private onMarketEvent(e: MarketEvent): void {
    const m = this.seed(e.market);
    m.status = e.status;
    m.outcome = e.outcome;
    m.updatedAt = e.ts || m.updatedAt;
    this.emit();
  }

  private tick(m: VenueMarket, price: string): void {
    if (m.last !== undefined && price !== m.last) {
      m.direction = Number(price) > Number(m.last) ? "up" : "down";
    }
    m.last = price;
    // With no reference from the host, the first price this connection sees becomes the
    // baseline, and the strip labels the number "session" so nobody reads it as a 24h move.
    if (m.reference === undefined) {
      m.reference = price;
      m.referenceKind = "session";
    }
  }

  private recompute(m: VenueMarket): void {
    m.changePct =
      m.last !== undefined && m.reference !== undefined
        ? changePct(m.reference, m.last) ?? undefined
        : undefined;
  }

  private emit(): void {
    this.opts.onUpdate?.(this.markets());
  }
}
