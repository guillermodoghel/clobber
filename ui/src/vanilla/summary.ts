// The one line a market page opens with: last, the move, the touch, the day's volume, and the
// lifecycle state told honestly.
//
// Honestly is the whole point of the status badge. A market that is halted, closed, resolved or
// voided must not render as a live market with stale numbers, so the badge shows the state and
// the outcome the moment the markets channel says so, and the change label always names what
// the move is measured from.

import { FeedStatus, MarketEvent, Ticker } from "../core/feed.js";
import { changePct, groupThousands } from "../core/decimal.js";
import { BaseOptions, Widget, el, panel, setStatus, statusDot } from "./base.js";

export interface MarketSummaryState {
  ticker: Ticker | null;
  event?: MarketEvent | null;
  /** Price the change is measured from, when the host knows one (a 24 hour open). */
  reference?: string;
}

export interface MarketSummaryOptions extends BaseOptions {
  market: string;
  /** What the change is measured against, for the label under the number. Default "24h". */
  referenceLabel?: string;
  labels?: { last?: string; change?: string; bid?: string; ask?: string; volume?: string };
}

export interface MarketSummaryWidget extends Widget<MarketSummaryState> {
  setStatus(status: FeedStatus): void;
}

export function mountMarketSummary(opts: MarketSummaryOptions): MarketSummaryWidget {
  const p = panel({ ...opts, title: opts.title ?? opts.market }, "market-summary", "clb-summary-body");
  const doc = p.doc;
  const dot = statusDot(doc);
  const badge = el(doc, "span", "clb-badge");
  badge.hidden = true;
  p.meta?.append(badge, dot);

  const stat = (cls: string, label: string): { wrap: HTMLElement; value: HTMLElement } => {
    const wrap = el(doc, "div", `clb-stat ${cls}`);
    const value = el(doc, "div", "clb-stat-v", "");
    wrap.append(value, el(doc, "div", "clb-label", label));
    p.body.appendChild(wrap);
    return { wrap, value };
  };
  const last = stat("clb-stat-last", opts.labels?.last ?? "last");
  const changeWrap = el(doc, "div", "clb-stat");
  const changeValue = el(doc, "div", "clb-stat-v clb-stat-change");
  const changeLabel = el(doc, "div", "clb-label", opts.labels?.change ?? opts.referenceLabel ?? "24h");
  changeWrap.append(changeValue, changeLabel);
  p.body.appendChild(changeWrap);
  const bid = stat("", opts.labels?.bid ?? "bid");
  const ask = stat("", opts.labels?.ask ?? "ask");
  const vol = stat("", opts.labels?.volume ?? "24h volume");

  const blank = "–"; // en dash: a value the feed has not stated yet

  function update(s: MarketSummaryState): void {
    const t = s.ticker;
    last.value.textContent = t?.lastPrice ?? blank;
    bid.value.textContent = t?.bestBid ?? blank;
    ask.value.textContent = t?.bestAsk ?? blank;
    vol.value.textContent = t?.volume24h ? groupThousands(t.volume24h) : blank;

    const pct = s.reference && t?.lastPrice ? changePct(s.reference, t.lastPrice) : null;
    changeValue.textContent = pct ?? blank;
    changeValue.className =
      "clb-stat-v clb-stat-change " +
      (pct === null || pct.startsWith("+0.00") || pct === "0.00"
        ? "clb-flat"
        : pct.startsWith("-")
          ? "clb-down"
          : "clb-up");
    if (pct !== null) changeValue.textContent = `${pct}%`;

    const status = s.event?.status;
    if (status && status !== "open") {
      badge.hidden = false;
      badge.textContent = s.event?.outcome ? `${status}: ${s.event.outcome}` : status;
    } else {
      badge.hidden = true;
    }
  }

  update({ ticker: null });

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
