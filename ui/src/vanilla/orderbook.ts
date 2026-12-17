// The depth ladder: asks falling into the spread, bids under it, sizes exactly as the feed
// states them.
//
// Two properties earn their complexity. Rows are pooled and mutated in place instead of being
// rebuilt, because a book at 20 levels updating ten times a second rebuilds 200 nodes a second
// and the browser shows it as jitter in the column a trader is trying to read. And the running
// total is summed in decimal, not in floats: it is the number a taker uses to size an order,
// and a total that drifts in the last digit is a total nobody trusts.

import { BookState, FeedStatus, Level } from "../core/feed.js";
import { addDec, decimals, mulDec, subDec, toNumber } from "../core/decimal.js";
import {
  BaseOptions,
  Widget,
  el,
  panel,
  setStatus,
  statusDot,
} from "./base.js";

export interface OrderBookOptions extends BaseOptions {
  /** Levels per side. Default 12. */
  depth?: number;
  /** Column headings, for a host that speaks another language. */
  labels?: { price?: string; size?: string; total?: string; spread?: string };
  /** Called with the clicked level, which is how a book and a ticket are wired together. */
  onPrice?: (level: Level & { side: "bid" | "ask" }) => void;
  /** Draw the cumulative-size wash behind each row. Default true. */
  bars?: boolean;
}

export interface OrderBookWidget extends Widget<BookState | null> {
  setStatus(status: FeedStatus): void;
}

interface Row {
  node: HTMLElement;
  price: HTMLElement;
  size: HTMLElement;
  total: HTMLElement;
  lastSize: string;
}

export function mountOrderBook(opts: OrderBookOptions): OrderBookWidget {
  const depth = opts.depth ?? 12;
  const bars = opts.bars !== false;
  const labels = {
    price: opts.labels?.price ?? "price",
    size: opts.labels?.size ?? "size",
    total: opts.labels?.total ?? "total",
    spread: opts.labels?.spread ?? "spread",
  };
  const p = panel({ ...opts, title: opts.title ?? "Order book" }, "order-book", "clb-book-body");
  const doc = p.doc;
  const dot = statusDot(doc);
  p.meta?.appendChild(dot);

  const cols = el(doc, "div", "clb-book-cols");
  cols.append(
    el(doc, "span", "clb-label", labels.price),
    el(doc, "span", "clb-label", labels.size),
    el(doc, "span", "clb-label", labels.total),
  );
  const askSide = el(doc, "div", "clb-side clb-side-asks");
  const spread = el(doc, "div", "clb-spread");
  const spreadLabel = el(doc, "span", "clb-label", labels.spread);
  const spreadValue = el(doc, "span", "clb-num");
  const spreadMid = el(doc, "span", "clb-num clb-flat");
  spread.append(spreadValue, spreadLabel, spreadMid);
  const bidSide = el(doc, "div", "clb-side");
  p.body.append(cols, askSide, spread, bidSide);

  const askRows: Row[] = [];
  const bidRows: Row[] = [];

  function rowFor(pool: Row[], side: "bid" | "ask", host: HTMLElement, i: number): Row {
    let row = pool[i];
    if (!row) {
      const node = el(doc, "div", "clb-row");
      node.dataset.side = side;
      const price = el(doc, "span", "clb-num");
      const size = el(doc, "span", "clb-num");
      const total = el(doc, "span", "clb-num");
      node.append(price, size, total);
      if (opts.onPrice) {
        node.dataset.clickable = "1";
        node.addEventListener("click", () => {
          const p0 = price.textContent ?? "";
          const s0 = size.textContent ?? "";
          if (p0) opts.onPrice?.({ price: p0, size: s0, side });
        });
      }
      row = { node, price, size, total, lastSize: "" };
      pool[i] = row;
      host.appendChild(node);
    }
    return row;
  }

  function paintSide(
    pool: Row[],
    host: HTMLElement,
    side: "bid" | "ask",
    levels: Level[],
    maxTotal: number,
  ): void {
    let running = "0";
    const totals: string[] = [];
    for (const l of levels) {
      running = addDec(running, l.size) ?? running;
      totals.push(running);
    }
    // Asks read from the spread outwards, so the nearest level sits at the bottom of the block:
    // the array is reversed for display while the totals stay cumulative from the touch.
    const order = side === "ask" ? levels.map((_, i) => levels.length - 1 - i) : levels.map((_, i) => i);
    order.forEach((src, slot) => {
      const level = levels[src];
      const row = rowFor(pool, side, host, slot);
      row.node.hidden = false;
      if (row.price.textContent !== level.price) row.price.textContent = level.price;
      if (row.size.textContent !== level.size) {
        if (row.lastSize) {
          const grew = toNumber(level.size) > toNumber(row.lastSize);
          row.node.classList.remove("clb-flash-up", "clb-flash-down");
          // Reading offsetWidth restarts the animation on a row that flashed a moment ago.
          void row.node.offsetWidth;
          row.node.classList.add(grew ? "clb-flash-up" : "clb-flash-down");
        }
        row.size.textContent = level.size;
        row.lastSize = level.size;
      }
      const total = totals[src];
      if (row.total.textContent !== total) row.total.textContent = total;
      row.node.style.setProperty(
        "--clb-bar",
        bars && maxTotal > 0 ? `${Math.min(100, (toNumber(total) / maxTotal) * 100).toFixed(2)}%` : "0%",
      );
    });
    for (let i = levels.length; i < pool.length; i++) pool[i].node.hidden = true;
  }

  function update(book: BookState | null): void {
    const asks = (book?.asks ?? []).slice(0, depth);
    const bids = (book?.bids ?? []).slice(0, depth);
    const sum = (ls: Level[]): number => ls.reduce((acc, l) => acc + toNumber(l.size), 0);
    const maxTotal = Math.max(sum(asks), sum(bids));
    paintSide(askRows, askSide, "ask", asks, maxTotal);
    paintSide(bidRows, bidSide, "bid", bids, maxTotal);

    const bestBid = bids[0]?.price;
    const bestAsk = asks[0]?.price;
    if (bestBid && bestAsk) {
      const scale = Math.max(decimals(bestBid), decimals(bestAsk));
      spreadValue.textContent = subDec(bestAsk, bestBid) ?? "";
      const sum2 = addDec(bestBid, bestAsk);
      spreadMid.textContent = sum2 ? `mid ${mulDec(sum2, "0.5", scale + 1, "nearest") ?? ""}` : "";
    } else {
      spreadValue.textContent = "";
      spreadMid.textContent = book ? "no two sided market" : "";
    }
  }

  update(null);

  return {
    el: p.root,
    update,
    setStatus: (s) => setStatus(dot, s),
    retheme() {},
    destroy() {
      p.root.remove();
    },
  };
}
