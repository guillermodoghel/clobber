// The venue strip: every market of an environment crossing the top of the page, the way a floor
// board reads.
//
// Three things decide how it is built. The loop has to be seamless, so the track holds two
// identical copies of the quote list and the animation translates by exactly half its width; a
// single copy would snap back at the end of every pass. The cells are keyed by symbol and
// mutated in place, because rebuilding the track restarts the animation and the strip would
// stutter on every tick. And the animation's duration is computed from the track's own width, so
// the speed is pixels per second and stays the same whether the venue has four markets or forty.
//
// prefers-reduced-motion turns the marquee off in the stylesheet and leaves a strip that
// scrolls by hand, which is the accessible reading of the same data rather than a degraded one.

import { FeedStatus } from "../core/feed.js";
import { VenueMarket } from "../core/venue.js";
import { BaseOptions, Widget, el, ensureStyles, onResize, resolveTarget, setStatus, statusDot } from "./base.js";

export interface TickerBannerOptions extends BaseOptions {
  /** Label in the coloured tab at the left. Default "CLOBBER". */
  brand?: string;
  /** Scroll speed in pixels per second. Default 60. */
  speed?: number;
  /** Show the change percentage. Default true. */
  change?: boolean;
  /** Clicking a quote hands back the symbol, for a host that navigates to the market. */
  onSelect?: (symbol: string) => void;
}

export interface TickerBannerWidget extends Widget<VenueMarket[]> {
  setStatus(status: FeedStatus): void;
}

interface Cell {
  nodes: HTMLElement[];
  last: HTMLElement[];
  change: HTMLElement[];
  prevLast?: string;
}

export function mountTickerBanner(opts: TickerBannerOptions): TickerBannerWidget {
  const host = resolveTarget(opts.target, document);
  const doc = host.ownerDocument;
  if (opts.styles !== false) ensureStyles(doc);
  const speed = opts.speed ?? 60;
  const showChange = opts.change !== false;

  const root = el(doc, "div", "clb clb-ticker");
  root.dataset.clobber = "ticker-banner";
  if (opts.skin) root.dataset.clobberSkin = opts.skin;

  const brand = el(doc, "div", "clb-ticker-brand");
  const dot = statusDot(doc);
  brand.append(dot, el(doc, "span", undefined, opts.brand ?? "CLOBBER"));
  const view = el(doc, "div", "clb-ticker-view");
  const track = el(doc, "div", "clb-ticker-track");
  const copyA = el(doc, "div", "clb-ticker-copy");
  const copyB = el(doc, "div", "clb-ticker-copy");
  for (const copy of [copyA, copyB]) {
    copy.style.display = "flex";
    copy.style.alignItems = "stretch";
    copy.style.height = "100%";
    copy.setAttribute("aria-hidden", copy === copyB ? "true" : "false");
  }
  track.append(copyA, copyB);
  view.appendChild(track);
  root.append(brand, view);
  host.appendChild(root);

  const cells = new Map<string, Cell>();
  let order: string[] = [];

  function buildCell(m: VenueMarket, copy: HTMLElement): { node: HTMLElement; last: HTMLElement; change: HTMLElement } {
    const node = el(doc, "div", "clb-quote");
    const sym = el(doc, "span", "clb-quote-sym", m.symbol);
    const last = el(doc, "span", "clb-quote-last");
    const change = el(doc, "span", "clb-quote-chg");
    node.append(sym, last);
    if (showChange) node.appendChild(change);
    if (opts.onSelect) {
      node.style.cursor = "pointer";
      node.addEventListener("click", () => opts.onSelect?.(m.symbol));
    }
    copy.appendChild(node);
    return { node, last, change };
  }

  function rebuild(markets: VenueMarket[]): void {
    copyA.textContent = "";
    copyB.textContent = "";
    cells.clear();
    for (const m of markets) {
      const a = buildCell(m, copyA);
      const b = buildCell(m, copyB);
      cells.set(m.symbol, {
        nodes: [a.node, b.node],
        last: [a.last, b.last],
        change: [a.change, b.change],
      });
    }
    order = markets.map((m) => m.symbol);
    measure();
  }

  function measure(): void {
    const width = copyA.getBoundingClientRect().width;
    if (width <= 0) return;
    // Half the track is one full pass; duration is that distance at the chosen speed.
    root.style.setProperty("--clb-marquee", `${Math.max(6, width / speed).toFixed(2)}s`);
  }

  const blank = "–";

  function update(markets: VenueMarket[]): void {
    const symbols = markets.map((m) => m.symbol);
    if (symbols.length !== order.length || symbols.some((s, i) => s !== order[i])) {
      rebuild(markets);
    }
    for (const m of markets) {
      const cell = cells.get(m.symbol);
      if (!cell) continue;
      const last = m.last ?? blank;
      const changed = cell.prevLast !== undefined && cell.prevLast !== last;
      cell.prevLast = last;
      for (const node of cell.nodes) {
        node.dataset.dir = m.direction;
        node.classList.toggle("clb-quote-halt", Boolean(m.status && m.status !== "open"));
        if (changed) {
          node.classList.remove("clb-flash-up", "clb-flash-down");
          void node.offsetWidth;
          node.classList.add(m.direction === "down" ? "clb-flash-down" : "clb-flash-up");
        }
      }
      for (const node of cell.last) node.textContent = last;
      if (showChange) {
        // The arrow belongs to the percentage, not to the last tick: a market up on the day and
        // down on its last trade would otherwise read as a green minus sign.
        const up = m.changePct !== undefined && !m.changePct.startsWith("-") && m.changePct !== "0.00";
        const down = m.changePct !== undefined && m.changePct.startsWith("-");
        const arrow = up ? "▲" : down ? "▼" : "";
        const text = m.changePct !== undefined ? `${arrow} ${m.changePct}%` : "";
        for (const node of cell.change) {
          node.textContent = text;
          node.className =
            "clb-quote-chg " +
            (m.changePct === undefined || m.changePct === "0.00"
              ? "clb-flat"
              : m.changePct.startsWith("-")
                ? "clb-down"
                : "clb-up");
        }
      }
    }
    measure();
  }

  const stopResize = onResize(view, measure);

  return {
    el: root,
    update,
    setStatus: (s) => setStatus(dot, s),
    retheme: measure,
    destroy() {
      stopResize();
      root.remove();
    },
  };
}
