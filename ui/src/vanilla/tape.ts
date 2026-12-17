// The tape: public trades, newest at the top, coloured by the side that took liquidity.
//
// It is fed the whole list rather than one trade at a time, because the list is what a feed
// client already holds and because a component that keeps its own history would drift from it
// after a resync. Rows are pooled like the ladder's, and a row is animated only when its seq was
// not on screen a moment ago, so a rerender does not flash the whole column.

import { FeedStatus, Trade } from "../core/feed.js";
import { compactSize } from "../core/decimal.js";
import { BaseOptions, Widget, el, panel, setStatus, statusDot } from "./base.js";

export interface TradeTapeOptions extends BaseOptions {
  /** Rows kept on screen. Default 40. */
  rows?: number;
  /** Show sizes grouped and abbreviated (12.4K). Default false: the exact wire value. */
  compact?: boolean;
  labels?: { price?: string; size?: string; time?: string };
}

export interface TradeTapeWidget extends Widget<Trade[]> {
  setStatus(status: FeedStatus): void;
}

interface Row {
  node: HTMLElement;
  arrow: HTMLElement;
  price: HTMLElement;
  qty: HTMLElement;
  time: HTMLElement;
}

export function mountTradeTape(opts: TradeTapeOptions): TradeTapeWidget {
  const max = opts.rows ?? 40;
  const p = panel({ ...opts, title: opts.title ?? "Trades" }, "trade-tape", "clb-tape-body");
  const doc = p.doc;
  const dot = statusDot(doc);
  p.meta?.appendChild(dot);

  const head = el(doc, "div", "clb-tape-row");
  head.append(
    el(doc, "span", "clb-label", ""),
    el(doc, "span", "clb-label", opts.labels?.price ?? "price"),
    el(doc, "span", "clb-label", opts.labels?.size ?? "size"),
    el(doc, "span", "clb-label", opts.labels?.time ?? "time"),
  );
  p.body.appendChild(head);

  const pool: Row[] = [];
  let topSeq = 0;

  function rowAt(i: number): Row {
    let row = pool[i];
    if (!row) {
      const node = el(doc, "div", "clb-tape-row");
      const arrow = el(doc, "span");
      const price = el(doc, "span", "clb-num");
      const qty = el(doc, "span", "clb-num");
      const time = el(doc, "span", "clb-num");
      node.append(arrow, price, qty, time);
      row = { node, arrow, price, qty, time };
      pool[i] = row;
      p.body.appendChild(node);
    }
    return row;
  }

  function update(trades: Trade[]): void {
    const list = trades.slice(0, max);
    let newTop = topSeq;
    list.forEach((t, i) => {
      const row = rowAt(i);
      row.node.hidden = false;
      row.node.dataset.side = t.takerSide;
      row.arrow.textContent = t.takerSide === "buy" ? "▲" : "▼";
      row.price.textContent = t.price;
      row.qty.textContent = opts.compact ? compactSize(t.qty) : t.qty;
      row.time.textContent = t.ts.slice(11, 19);
      if (t.seq > topSeq) {
        row.node.classList.remove("clb-new");
        void row.node.offsetWidth;
        row.node.classList.add("clb-new");
        if (t.seq > newTop) newTop = t.seq;
      }
    });
    topSeq = newTop;
    for (let i = list.length; i < pool.length; i++) pool[i].node.hidden = true;
  }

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
