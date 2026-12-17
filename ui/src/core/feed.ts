// The headless core of @clobber/ui: the wire client every hook and component stands on.
//
// It speaks exactly the published feed protocol and nothing else, the same discipline the Go
// reference client (feed/feedclient) holds: if a fact is needed, the fact must be on the wire.
// Protocol rules encoded here, all from the contract's sequencing section:
//
// - book and trades frames carry seq and prev; a frame whose prev is not the last delivered
//   seq for that market means loss, and recovery is a fresh subscribe: the snapshot that
//   answers re-anchors the chain at its own seq (the browser-credential resync recipe).
// - ticker and candles.{interval} are derived: throttled, no prev, never gap-checked; their
//   seq is an anchor, not a counter.
// - Book deltas carry absolute sizes; size zero removes the level. Every delta is an
//   assignment, so a book can never drift.
//
// Credentials: a publishable key (pk_) for every public channel of the environment, or a feed
// token (ft_) for one market. Feed tokens expire in fifteen minutes by design, so the client
// takes a getToken callback and re-authenticates on expiry instead of dying.

export interface Level {
  price: string;
  size: string;
}

export interface BookState {
  seq: number;
  /** Sorted for display: bids descending, asks ascending. */
  bids: Level[];
  asks: Level[];
}

export interface Trade {
  market: string;
  seq: number;
  price: string;
  qty: string;
  takerSide: "buy" | "sell";
  ts: string;
}

export interface Ticker {
  market: string;
  seq: number;
  bestBid?: string;
  bidQty?: string;
  bestAsk?: string;
  askQty?: string;
  lastPrice?: string;
  volume24h?: string;
  ts: string;
}

export interface Candle {
  interval: string;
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

export interface MarketEvent {
  market: string;
  event: string;
  status: string;
  outcome?: string;
  ts: string;
}

export type FeedStatus = "connecting" | "live" | "resyncing" | "closed";

/** Credential is a publishable key or a feed token supplier, never an API key: an API key in
 * front-end code lets anyone drain every account on the platform, so the type does not admit
 * one. */
export type Credential =
  | { publishableKey: string }
  | { getToken: () => Promise<string> | string };

/** FeedEvents is the observer surface: the same facts the callbacks carry, addressable by name,
 * so a page can subscribe and unsubscribe while it runs instead of deciding everything at
 * construction. `message` is every frame as it arrived, before any interpretation, which is what
 * a log or a debugger wants. */
export interface FeedEvents {
  status: FeedStatus;
  /** The venue closed the socket, with the close code from the contract's table: 4001 a
   * credential it refused (unknown key, revoked, or an origin the key does not allow), 4003 a
   * private channel without an account, 4008 missed heartbeats, 4009 a slow consumer, 4029 too
   * many connections for this credential, 4040 migrating. The client reconnects either way,
   * because none of them is fatal to a page that is still open; the event exists so a page can
   * say which one it was instead of blinking "connecting" at somebody who mistyped a key. */
  disconnect: { code: number; reason: string };
  book: { market: string; book: BookState };
  trade: Trade;
  ticker: Ticker;
  candle: Candle;
  market: MarketEvent;
  message: Record<string, unknown>;
}

export type FeedEventName = keyof FeedEvents;

export interface FeedOptions {
  /** wss:// endpoint of the environment's feed. */
  url: string;
  credential: Credential;
  channels: string[];
  markets?: string[];
  onStatus?: (status: FeedStatus) => void;
  onBook?: (market: string, book: BookState) => void;
  onTrade?: (trade: Trade) => void;
  onTicker?: (ticker: Ticker) => void;
  onCandle?: (candle: Candle) => void;
  onMarketEvent?: (event: MarketEvent) => void;
  /** Injectable for tests and non-browser runtimes; defaults to the global WebSocket. */
  webSocket?: (url: string) => WebSocketLike;
  /** Reconnect backoff bounds in milliseconds. */
  minBackoffMs?: number;
  maxBackoffMs?: number;
}

/** The subset of the WebSocket API the client touches, so tests can hand in a fake. */
export interface WebSocketLike {
  send(data: string): void;
  close(code?: number): void;
  onopen: ((ev?: unknown) => void) | null;
  onmessage: ((ev: { data: unknown }) => void) | null;
  onclose: ((ev?: { code?: number; reason?: string }) => void) | null;
  onerror: ((ev?: unknown) => void) | null;
}

interface SideMap {
  [price: string]: string;
}

export class FeedClient {
  private opts: FeedOptions;
  private ws: WebSocketLike | null = null;
  private closed = false;
  private backoff: number;
  private last = new Map<string, number>();
  private books = new Map<string, { bids: SideMap; asks: SideMap; seq: number }>();
  private listeners = new Map<FeedEventName, Set<(payload: never) => void>>();

  constructor(opts: FeedOptions) {
    this.opts = opts;
    this.backoff = opts.minBackoffMs ?? 1000;
  }

  /** on subscribes to one event and returns the unsubscribe, which is the shape a component's
   * teardown wants. The constructor callbacks still work and fire first; this is the same data
   * for a caller that is not the one that opened the connection. */
  on<E extends FeedEventName>(event: E, handler: (payload: FeedEvents[E]) => void): () => void {
    let set = this.listeners.get(event);
    if (!set) {
      set = new Set();
      this.listeners.set(event, set);
    }
    set.add(handler as (payload: never) => void);
    return () => this.off(event, handler);
  }

  off<E extends FeedEventName>(event: E, handler: (payload: FeedEvents[E]) => void): void {
    this.listeners.get(event)?.delete(handler as (payload: never) => void);
  }

  /** emit never lets one bad listener break the feed: a handler that throws is reported to the
   * console and the rest still run, because losing the book to somebody else's bug is worse than
   * a noisy console. */
  private emit<E extends FeedEventName>(event: E, payload: FeedEvents[E]): void {
    const set = this.listeners.get(event);
    if (!set) return;
    for (const handler of [...set]) {
      try {
        (handler as (p: FeedEvents[E]) => void)(payload);
      } catch (err) {
        console.error(`@clobber/ui: a ${event} listener threw`, err);
      }
    }
  }

  connect(): void {
    this.closed = false;
    void this.dial();
  }

  close(): void {
    this.closed = true;
    this.ws?.close(1000);
    this.ws = null;
  }

  /** The current book for a market, when one has been assembled. */
  book(market: string): BookState | undefined {
    return this.books.has(market) ? this.assemble(market) : undefined;
  }

  private status(s: FeedStatus): void {
    this.opts.onStatus?.(s);
    this.emit("status", s);
  }

  private async credentialFrame(): Promise<Record<string, string>> {
    const c = this.opts.credential;
    if ("publishableKey" in c) return { op: "auth", key: c.publishableKey };
    return { op: "auth", feed_token: await c.getToken() };
  }

  private async dial(): Promise<void> {
    if (this.closed) return;
    this.status("connecting");
    const make =
      this.opts.webSocket ??
      ((url: string) => new WebSocket(url) as unknown as WebSocketLike);
    let ws: WebSocketLike;
    try {
      ws = make(this.opts.url);
    } catch {
      this.retry();
      return;
    }
    this.ws = ws;
    ws.onopen = () => {
      void (async () => {
        this.backoff = this.opts.minBackoffMs ?? 1000;
        try {
          ws.send(JSON.stringify(await this.credentialFrame()));
        } catch {
          // getToken failed: close and retry, which will mint again.
          ws.close(1000);
          return;
        }
        this.subscribe();
      })();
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
    ws.onclose = (ev) => {
      if (this.closed) return;
      this.status("closed");
      this.emit("disconnect", { code: Number(ev?.code ?? 0), reason: String(ev?.reason ?? "") });
      this.retry();
    };
    ws.onerror = () => {
      /* onclose follows; nothing to do here */
    };
  }

  private retry(): void {
    if (this.closed) return;
    // A reconnect starts a fresh prev chain: the subscribe re-anchors with a snapshot, and a
    // fresh feed token is minted by credentialFrame if that is the credential, which is how
    // fifteen-minute tokens live forever from the component's point of view.
    this.last.clear();
    setTimeout(() => void this.dial(), this.backoff);
    this.backoff = Math.min(this.backoff * 2, this.opts.maxBackoffMs ?? 10_000);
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

  /** The browser resync recipe: subscribe again; the fresh snapshot re-anchors the chain. */
  private resync(): void {
    this.status("resyncing");
    this.subscribe();
  }

  private handle(frame: Record<string, unknown>): void {
    // Every frame, uninterpreted, before the channel dispatch below: a subscriber that wants to
    // log or replay the wire gets exactly what arrived.
    this.emit("message", frame);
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
      const tick: Ticker = {
        market,
        seq: num(frame.seq),
        bestBid: str(frame.best_bid),
        bidQty: str(frame.bid_qty),
        bestAsk: str(frame.best_ask),
        askQty: str(frame.ask_qty),
        lastPrice: str(frame.last_price),
        volume24h: str(frame.volume_24h),
        ts: String(frame.ts ?? ""),
      };
      this.opts.onTicker?.(tick);
      this.emit("ticker", tick);
      return;
    }
    if (channel.startsWith("candles.")) {
      const candle: Candle = {
        interval: channel.slice("candles.".length),
        market,
        seq: num(frame.seq),
        time: String(frame.time ?? ""),
        open: String(frame.open ?? ""),
        high: String(frame.high ?? ""),
        low: String(frame.low ?? ""),
        close: String(frame.close ?? ""),
        volume: String(frame.volume ?? ""),
        trades: num(frame.trades),
        closed: Boolean(frame.closed),
      };
      this.opts.onCandle?.(candle);
      this.emit("candle", candle);
      return;
    }
    if (channel === "markets") {
      const event: MarketEvent = {
        market,
        event: String(frame.event ?? ""),
        status: String(frame.status ?? ""),
        outcome: str(frame.outcome),
        ts: String(frame.ts ?? ""),
      };
      this.opts.onMarketEvent?.(event);
      this.emit("market", event);
      return;
    }

    // Gap-checked streams. A frame at or below the anchor is inside the last snapshot; a
    // frame whose prev is not what was last delivered means loss.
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
      if (!book) return; // a delta racing the first snapshot; the snapshot will land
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
      const trade: Trade = {
        market,
        seq,
        price: String(frame.price ?? ""),
        qty: String(frame.qty ?? ""),
        takerSide: frame.taker_side === "sell" ? "sell" : "buy",
        ts: String(frame.ts ?? ""),
      };
      this.opts.onTrade?.(trade);
      this.emit("trade", trade);
      return;
    }
  }

  private assemble(market: string): BookState {
    const book = this.books.get(market)!;
    const bids = Object.entries(book.bids)
      .sort((a, b) => Number(b[0]) - Number(a[0]))
      .map(([price, size]) => ({ price, size }));
    const asks = Object.entries(book.asks)
      .sort((a, b) => Number(a[0]) - Number(b[0]))
      .map(([price, size]) => ({ price, size }));
    return { seq: book.seq, bids, asks };
  }

  private emitBook(market: string): void {
    if (!this.opts.onBook && !this.listeners.has("book")) return;
    const book = this.assemble(market);
    this.opts.onBook?.(market, book);
    this.emit("book", { market, book });
  }
}

function num(v: unknown): number {
  return typeof v === "number" ? v : 0;
}

function str(v: unknown): string | undefined {
  return typeof v === "string" ? v : undefined;
}

function isZero(s: string): boolean {
  return Number(s) === 0;
}
