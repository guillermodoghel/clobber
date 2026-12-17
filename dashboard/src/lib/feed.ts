// The browser side of the WebSocket feed: connect with a publishable key,
// maintain order books by snapshot plus deltas, detect loss on the prev chain,
// and resync the documented way. Framework-free on purpose: this file is the
// direct prototype of the M6 headless core (@clobber/ui's useOrderBook /
// useTrades / useCandles), written to be extracted, not thrown away. React
// enters one file over (useMarketFeed.ts).
//
// Protocol notes this client encodes, all from the published contract:
// - book and trades frames carry seq and prev; a frame whose prev is not the
//   last delivered seq for that market means loss. The pk_ resync is a repeated
//   subscribe: the server re-anchors with a fresh snapshot (REST refuses pk_).
// - ticker and candles.{interval} are derived: throttled, no prev, never
//   gap-checked; their seq is an anchor, not a counter.
// - Level size 0 means the level is gone. Sizes are absolute, never deltas.

export interface TickerFrame {
  market: string;
  seq: number;
  best_bid?: string;
  bid_qty?: string;
  best_ask?: string;
  ask_qty?: string;
  last_price?: string;
  volume_24h?: string;
  ts: string;
}

export interface TradeFrame {
  market: string;
  seq: number;
  price: string;
  qty: string;
  taker_side: string;
  ts: string;
}

export interface CandleFrame {
  channel: string; // candles.1m | candles.5m | candles.1h | candles.1d
  market: string;
  seq: number;
  time: string;
  open: string;
  high: string;
  low: string;
  close: string;
  volume: string;
  trades: number;
  closed: boolean;
}

export interface BookState {
  seq: number;
  // Sorted for display: bids descending, asks ascending, [price, size].
  bids: [string, string][];
  asks: [string, string][];
}

export interface MarketEventFrame {
  market: string;
  event: string;
  status: string;
  outcome?: string;
  ts: string;
}

export type FeedStatus = "connecting" | "live" | "resyncing" | "closed";

export interface FeedOptions {
  url: string;
  key: string;
  channels: string[];
  markets?: string[];
  onStatus?: (status: FeedStatus) => void;
  onTicker?: (t: TickerFrame) => void;
  onTrade?: (t: TradeFrame) => void;
  onBook?: (market: string, book: BookState) => void;
  onCandle?: (c: CandleFrame) => void;
  onMarketEvent?: (m: MarketEventFrame) => void;
}

interface SideMap {
  [price: string]: string;
}

export class FeedClient {
  private opts: FeedOptions;
  private ws: WebSocket | null = null;
  private closed = false;
  private backoff = 1000;
  private last = new Map<string, number>(); // prev chain per market
  private books = new Map<string, { bids: SideMap; asks: SideMap; seq: number }>();

  constructor(opts: FeedOptions) {
    this.opts = opts;
  }

  connect(): void {
    this.closed = false;
    this.dial();
  }

  close(): void {
    this.closed = true;
    this.ws?.close(1000);
    this.ws = null;
  }

  private status(s: FeedStatus): void {
    this.opts.onStatus?.(s);
  }

  private dial(): void {
    if (this.closed) return;
    this.status("connecting");
    let ws: WebSocket;
    try {
      ws = new WebSocket(this.opts.url);
    } catch {
      this.retry();
      return;
    }
    this.ws = ws;
    ws.onopen = () => {
      this.backoff = 1000;
      ws.send(JSON.stringify({ op: "auth", key: this.opts.key }));
      this.subscribe();
    };
    ws.onmessage = (ev) => {
      let frame: Record<string, unknown>;
      try {
        frame = JSON.parse(String(ev.data));
      } catch {
        return;
      }
      this.handle(frame);
    };
    ws.onclose = () => {
      if (this.closed) return;
      this.status("closed");
      this.retry();
    };
  }

  private retry(): void {
    if (this.closed) return;
    // A reconnect starts a fresh prev chain: the subscribe re-anchors with a
    // snapshot, so nothing carries over.
    this.last.clear();
    setTimeout(() => this.dial(), this.backoff);
    this.backoff = Math.min(this.backoff * 2, 10_000);
  }

  private subscribe(): void {
    const req: Record<string, unknown> = {
      op: "subscribe",
      channels: this.opts.channels,
    };
    if (this.opts.markets && this.opts.markets.length > 0) {
      req.markets = this.opts.markets;
    }
    this.ws?.send(JSON.stringify(req));
  }

  // resync is the pk_ recipe from the contract's sequencing section: subscribe
  // again, get a fresh snapshot whose seq re-anchors the chain, discard
  // everything at or below it (the seq check below does that for free).
  private resync(): void {
    this.status("resyncing");
    this.subscribe();
  }

  private handle(frame: Record<string, unknown>): void {
    const channel = frame.channel as string | undefined;
    const market = frame.market as string | undefined;

    if (frame.type === "subscribed") {
      this.status("live");
      return;
    }
    if (frame.type === "snapshot" && channel === "book" && market) {
      const book = { bids: {} as SideMap, asks: {} as SideMap, seq: num(frame.seq) };
      for (const [p, s] of (frame.bids as [string, string][]) ?? []) book.bids[p] = s;
      for (const [p, s] of (frame.asks as [string, string][]) ?? []) book.asks[p] = s;
      this.books.set(market, book);
      this.last.set(market, book.seq);
      this.emitBook(market);
      this.status("live");
      return;
    }
    if (!channel || !market) return;

    // Derived channels: no prev, no gap check, straight through.
    if (channel === "ticker") {
      this.opts.onTicker?.(frame as unknown as TickerFrame);
      return;
    }
    if (channel.startsWith("candles.")) {
      this.opts.onCandle?.(frame as unknown as CandleFrame);
      return;
    }
    if (channel === "markets") {
      this.opts.onMarketEvent?.(frame as unknown as MarketEventFrame);
      return;
    }

    // Gap-checked streams. A frame at or below the anchor is inside the last
    // snapshot; a frame whose prev is not what we last saw means loss.
    const seq = num(frame.seq);
    const prev = num(frame.prev);
    const lastSeq = this.last.get(market);
    if (lastSeq !== undefined && seq <= lastSeq) return;
    if (lastSeq !== undefined && prev !== 0 && prev !== lastSeq) {
      this.resync();
      return;
    }
    this.last.set(market, seq);

    if (channel === "book") {
      const book = this.books.get(market);
      if (!book) return; // deltas before any snapshot: the subscribe races, snapshot will land
      for (const [p, s] of (frame.bids as [string, string][]) ?? []) {
        if (isZero(s)) delete book.bids[p];
        else book.bids[p] = s;
      }
      for (const [p, s] of (frame.asks as [string, string][]) ?? []) {
        if (isZero(s)) delete book.asks[p];
        else book.asks[p] = s;
      }
      book.seq = seq;
      this.emitBook(market);
      return;
    }
    if (channel === "trades") {
      this.opts.onTrade?.(frame as unknown as TradeFrame);
      return;
    }
  }

  private emitBook(market: string): void {
    const book = this.books.get(market);
    if (!book || !this.opts.onBook) return;
    const bids = Object.entries(book.bids).sort((a, b) => Number(b[0]) - Number(a[0]));
    const asks = Object.entries(book.asks).sort((a, b) => Number(a[0]) - Number(b[0]));
    this.opts.onBook(market, { seq: book.seq, bids, asks });
  }
}

function num(v: unknown): number {
  return typeof v === "number" ? v : 0;
}

function isZero(s: string): boolean {
  return Number(s) === 0;
}
