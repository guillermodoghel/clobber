// mountMarket: the whole market page in one call, and the shape the M6 gate is written against.
//
// It owns one FeedClient for every component on the page, which is the point: five widgets on
// five connections would be five snapshots, five prev chains and five resyncs out of step with
// each other. One connection, one book, one sequence, and the widgets are painted from it inside
// a single animation frame so a burst of deltas costs one layout instead of one per frame.
//
// Switching interval rebuilds the connection rather than mutating a live subscription, because
// the channel list is decided at subscribe time by the protocol; the reconnect re-anchors the
// book with a fresh snapshot, which is the same path a dropped connection takes.
//
// `panels` decides which of the six are drawn, and the subscription follows it: a page with no
// chart never asks for a candles channel, and a page with no tape never asks for trades. The
// layout is two columns of slots rather than a named grid, so removing a panel closes its space
// instead of leaving a hole where its grid area used to be.

import {
  BookState,
  Candle,
  Credential,
  FeedClient,
  FeedEventName,
  FeedEvents,
  FeedStatus,
  MarketEvent,
  Ticker,
  Trade,
  WebSocketLike,
} from "../core/feed.js";
import { BaseOptions, Skin, el, ensureStyles, resolveTarget } from "./base.js";
import { Interval, mountCandleChart } from "./candles.js";
import { mountDepthChart } from "./depth.js";
import { mountOrderBook } from "./orderbook.js";
import { mountMarketSummary } from "./summary.js";
import { mountTradeTape } from "./tape.js";
import { SubmitAdapter, TicketMarket, mountOrderTicket } from "./ticket.js";

/** The six pieces of a market page. `ticket` is drawn only when a submit adapter is supplied. */
export type MarketPanel = "summary" | "chart" | "book" | "depth" | "tape" | "ticket";

export const ALL_PANELS: MarketPanel[] = ["summary", "chart", "book", "depth", "tape", "ticket"];

export interface MarketPageOptions extends Omit<BaseOptions, "title"> {
  /** wss:// endpoint of the environment's feed. */
  url: string;
  credential: Credential;
  /** Symbol, or the market's metadata when the ticket should price collateral. */
  market: string | TicketMarket;
  interval?: Interval;
  intervals?: Interval[];
  depth?: number;
  tapeRows?: number;
  /** Which panels to draw. Omitted means all of them. The subscription follows this list. */
  panels?: MarketPanel[];
  /** Reference price for the summary's change, typically a 24 hour open from the host. A host
   * that learns it later calls setReference instead. */
  reference?: string;
  referenceLabel?: string;
  /** Supplying an adapter adds the ticket; leaving it out renders a read-only page. */
  submit?: SubmitAdapter;
  /** Past candles for the chart. The feed publishes the forming bucket and nothing older, and a
   * publishable key cannot call REST, so history is the host's to fetch: its backend holds the
   * key, calls GET /v1/markets/{symbol}/candles and answers here. Omitted means the chart starts
   * empty and fills as the market trades. */
  history?: (interval: Interval) => Promise<Candle[]> | Candle[];
  /** Injectable transport, for tests and for a page driven by a simulator. */
  webSocket?: (url: string) => WebSocketLike;
  onStatus?: (status: FeedStatus) => void;
  /** The chart carries its own interval picker, so the page is where the current interval is
   * known. A host that shows the interval anywhere else (a control of its own, a link it hands
   * out) needs to hear about the change rather than guess. */
  onInterval?: (interval: Interval) => void;
}

export interface MarketPage {
  readonly el: HTMLElement;
  /** Subscribe to the page's own connection. Returns the unsubscribe. The subscription survives
   * an interval change, which rebuilds the connection underneath. */
  on<E extends FeedEventName>(event: E, handler: (payload: FeedEvents[E]) => void): () => void;
  /** The live book, for a host that wants the same numbers the ladder is drawing. */
  book(): BookState | null;
  status(): FeedStatus;
  /** Supply (or replace) the price the summary's change is measured from. A page that only
   * learns a baseline once the feed has spoken (the first price of the session, an open its
   * backend fetched after the page was drawn) sets it here instead of remounting. The label
   * beside it is `referenceLabel`, and the kit never calls one kind the other. */
  setReference(price: string): void;
  /** The panels currently drawn, in the page's own order. */
  panels(): MarketPanel[];
  /** Draw a different set. Widgets that stay keep their state; the connection is rebuilt only
   * when the channels the new set needs are not the ones already subscribed. */
  setPanels(panels: MarketPanel[]): void;
  setSkin(skin: Skin): void;
  destroy(): void;
}

export function mountMarket(opts: MarketPageOptions): MarketPage {
  const market: TicketMarket = typeof opts.market === "string" ? { symbol: opts.market } : opts.market;
  const host = resolveTarget(opts.target, document);
  const doc = host.ownerDocument;
  if (opts.styles !== false) ensureStyles(doc);

  const root = el(doc, "div", "clb clb-market");
  root.dataset.clobber = "market";
  if (opts.skin) root.dataset.clobberSkin = opts.skin;
  host.appendChild(root);

  // Slots keep the order of the page independent of the order panels are turned on in. They are
  // display:contents, so the box tree sees the widgets themselves as the column's children.
  const slot = (parent: HTMLElement, name: MarketPanel): HTMLElement => {
    const s = el(doc, "div", "clb-market-slot");
    s.dataset.slot = name;
    parent.appendChild(s);
    return s;
  };
  const cols = el(doc, "div", "clb-market-cols");
  const main = el(doc, "div", "clb-market-main");
  const side = el(doc, "div", "clb-market-side");
  const slots: Record<MarketPanel, HTMLElement> = {
    summary: slot(root, "summary"),
    chart: slot(main, "chart"),
    ticket: slot(main, "ticket"),
    book: slot(side, "book"),
    depth: slot(side, "depth"),
    tape: slot(side, "tape"),
  };
  cols.append(main, side);
  root.appendChild(cols);

  let interval: Interval = opts.interval ?? "1m";
  let reference = opts.reference;
  let bookState: BookState | null = null;
  let trades: Trade[] = [];
  let candles: Candle[] = [];
  let ticker: Ticker | null = null;
  let event: MarketEvent | null = null;
  let feedStatus: FeedStatus = "connecting";
  let client: FeedClient | null = null;
  // Bumped on every rebuild so a slow history load cannot land on a later interval's chart.
  let generation = 0;

  let summary: ReturnType<typeof mountMarketSummary> | null = null;
  let chart: ReturnType<typeof mountCandleChart> | null = null;
  let book: ReturnType<typeof mountOrderBook> | null = null;
  let depth: ReturnType<typeof mountDepthChart> | null = null;
  let tape: ReturnType<typeof mountTradeTape> | null = null;
  let ticket: ReturnType<typeof mountOrderTicket> | null = null;
  // The five that carry the connection light, and everything drawn, which is the same list plus
  // the ticket: it has no light of its own, because it is not reading the feed.
  const lit = () => [summary, chart, book, depth, tape].filter((w) => w !== null);
  const drawn = () => [...lit(), ...(ticket ? [ticket] : [])];

  const wanted = (list: MarketPanel[] | undefined): MarketPanel[] => {
    const asked = list ?? ALL_PANELS;
    return ALL_PANELS.filter((p) => asked.includes(p) && (p !== "ticket" || Boolean(opts.submit)));
  };
  let panels: MarketPanel[] = wanted(opts.panels);

  function channels(): string[] {
    const on = (p: MarketPanel): boolean => panels.includes(p);
    const list = ["markets"];
    if (on("book") || on("depth")) list.push("book");
    if (on("tape")) list.push("trades");
    if (on("summary")) list.push("ticker");
    if (on("chart")) list.push(`candles.${interval}`);
    return list;
  }

  function draw(): void {
    const on = (p: MarketPanel): boolean => panels.includes(p);
    const shared = { styles: false as const };
    if (on("summary") && !summary) {
      summary = mountMarketSummary({
        ...shared,
        target: slots.summary,
        market: market.symbol,
        referenceLabel: opts.referenceLabel,
      });
    }
    if (on("chart") && !chart) {
      chart = mountCandleChart({
        ...shared,
        target: slots.chart,
        interval,
        intervals: opts.intervals ?? ["1m", "5m", "1h", "1d"],
        onInterval: (iv) => {
          interval = iv;
          candles = [];
          chart?.update(candles);
          rebuild();
          opts.onInterval?.(iv);
        },
      });
    }
    if (on("book") && !book) {
      book = mountOrderBook({
        ...shared,
        target: slots.book,
        depth: opts.depth,
        onPrice: opts.submit ? (l) => ticket?.setPrice(l.price) : undefined,
      });
    }
    if (on("depth") && !depth) depth = mountDepthChart({ ...shared, target: slots.depth });
    if (on("tape") && !tape) tape = mountTradeTape({ ...shared, target: slots.tape, rows: opts.tapeRows });
    if (on("ticket") && !ticket && opts.submit) {
      ticket = mountOrderTicket({ ...shared, target: slots.ticket, market, submit: opts.submit });
    }
    if (!on("summary") && summary) (summary.destroy(), (summary = null));
    if (!on("chart") && chart) (chart.destroy(), (chart = null));
    if (!on("book") && book) (book.destroy(), (book = null));
    if (!on("depth") && depth) (depth.destroy(), (depth = null));
    if (!on("tape") && tape) (tape.destroy(), (tape = null));
    if (!on("ticket") && ticket) (ticket.destroy(), (ticket = null));
    // The columns say what they hold, because a column with nothing in it should not keep its
    // share of the width, and :has() is younger than some of the browsers this has to run in.
    root.dataset.ticket = ticket ? "1" : "0";
    root.dataset.panels = panels.join(" ");
    cols.dataset.main = chart || ticket ? "1" : "0";
    cols.dataset.side = book || depth || tape ? "1" : "0";
  }

  const view = doc.defaultView;
  let frame = 0;
  const dirty = { book: false, trades: false, candles: false, summary: false };

  function schedule(): void {
    if (frame) return;
    const run = (): void => {
      frame = 0;
      if (dirty.book) {
        book?.update(bookState);
        depth?.update(bookState);
        dirty.book = false;
      }
      if (dirty.trades) {
        tape?.update(trades);
        dirty.trades = false;
      }
      if (dirty.candles) {
        chart?.update(candles);
        dirty.candles = false;
      }
      if (dirty.summary) {
        summary?.update({ ticker, event, reference });
        dirty.summary = false;
      }
    };
    frame = view?.requestAnimationFrame ? view.requestAnimationFrame(run) : (setTimeout(run, 16) as unknown as number);
  }

  function repaint(): void {
    dirty.book = dirty.trades = dirty.candles = dirty.summary = true;
    schedule();
  }

  // Subscriptions taken by the host, kept so a rebuild can re-register them on the new client.
  interface Watcher {
    event: FeedEventName;
    handler: (payload: never) => void;
  }
  const watchers: Watcher[] = [];
  // The event and its handler were checked against each other in on(). Once stored side by side
  // as a union the compiler can no longer relate the two, so the cast sits here, at the
  // re-registration, and never on the public signature.
  const register = (c: FeedClient, w: Watcher): (() => void) =>
    (c.on as (event: FeedEventName, handler: (payload: never) => void) => () => void)(w.event, w.handler);

  function setStatus(s: FeedStatus): void {
    feedStatus = s;
    for (const w of lit()) w.setStatus(s);
    opts.onStatus?.(s);
  }

  function rebuild(): void {
    client?.close();
    const mine = ++generation;
    if (opts.history && panels.includes("chart")) {
      void Promise.resolve(opts.history(interval)).then((past) => {
        if (mine !== generation || !past || past.length === 0) return;
        const held = new Map(candles.map((c) => [c.time, c]));
        candles = [...past.map((c) => held.get(c.time) ?? c), ...candles.filter((c) => !past.some((h) => h.time === c.time))];
        dirty.candles = true;
        schedule();
      });
    }
    client = new FeedClient({
      url: opts.url,
      credential: opts.credential,
      channels: channels(),
      markets: [market.symbol],
      webSocket: opts.webSocket,
      onStatus: setStatus,
      onBook: (_m, b) => {
        bookState = b;
        dirty.book = true;
        schedule();
      },
      onTrade: (t) => {
        trades = [t, ...trades].slice(0, (opts.tapeRows ?? 40) * 2);
        dirty.trades = true;
        schedule();
      },
      onTicker: (t) => {
        ticker = t;
        dirty.summary = true;
        schedule();
      },
      onCandle: (c) => {
        const i = candles.findIndex((p) => p.time === c.time);
        if (i >= 0) candles[i] = c;
        else candles = [...candles, c].slice(-600);
        dirty.candles = true;
        schedule();
      },
      onMarketEvent: (e) => {
        event = e;
        dirty.summary = true;
        schedule();
      },
    });
    for (const w of watchers) register(client, w);
    client.connect();
  }

  draw();
  rebuild();

  return {
    el: root,
    on(event, handler) {
      const entry: Watcher = { event, handler: handler as (payload: never) => void };
      watchers.push(entry);
      const drop = client ? register(client, entry) : undefined;
      return () => {
        const i = watchers.indexOf(entry);
        if (i >= 0) watchers.splice(i, 1);
        drop?.();
      };
    },
    book: () => bookState,
    status: () => feedStatus,
    setReference(price) {
      reference = price;
      dirty.summary = true;
      schedule();
    },
    panels: () => [...panels],
    setPanels(next) {
      const before = channels().join(",");
      panels = wanted(next);
      draw();
      for (const w of lit()) w.setStatus(feedStatus);
      repaint();
      if (channels().join(",") !== before) rebuild();
    },
    setSkin(skin: Skin) {
      root.dataset.clobberSkin = skin;
      for (const w of drawn()) w.retheme();
    },
    destroy() {
      client?.close();
      if (frame && view?.cancelAnimationFrame) view.cancelAnimationFrame(frame);
      for (const w of drawn()) w.destroy();
      root.remove();
    },
  };
}
