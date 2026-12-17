// The depth chart: the same book the ladder shows, as the shape a trader reads in one glance.
//
// Cumulative size on the vertical, price on the horizontal, the two sides meeting at the
// spread. It is drawn on a canvas and owns no library: a step area and two axes are a hundred
// lines, and a charting dependency here would have to be themed through its own options object
// instead of through the skin's variables like everything else in the kit.
//
// Drawing is float work, because pixels are floats. Every number that reaches the eye as a
// price or a size is the wire's own string, formatted by nobody.

import { BookState, FeedStatus, Level } from "../core/feed.js";
import { addDec, toNumber } from "../core/decimal.js";
import {
  BaseOptions,
  Theme,
  Widget,
  el,
  fitCanvas,
  onResize,
  onSkinChange,
  panel,
  readTheme,
  setStatus,
  statusDot,
} from "./base.js";

export interface DepthChartOptions extends BaseOptions {
  /** Levels per side to fold into the curve. Default 50. */
  depth?: number;
  /** Price band around the mid, as a fraction of the mid, that the horizontal axis covers.
   * Omitted means the axis fits whatever the folded levels span. */
  band?: number;
}

export interface DepthChartWidget extends Widget<BookState | null> {
  setStatus(status: FeedStatus): void;
}

interface Point {
  price: number;
  total: number;
  priceText: string;
  totalText: string;
}

export function mountDepthChart(opts: DepthChartOptions): DepthChartWidget {
  const depth = opts.depth ?? 50;
  const p = panel({ ...opts, title: opts.title ?? "Depth" }, "depth-chart", "clb-canvas-wrap");
  const doc = p.doc;
  const dot = statusDot(doc);
  p.meta?.appendChild(dot);

  const canvas = el(doc, "canvas");
  const tip = el(doc, "div", "clb-tip");
  p.body.append(canvas, tip);

  let theme: Theme = readTheme(p.root);
  let book: BookState | null = null;
  let hover: { x: number; y: number } | null = null;

  function cumulate(levels: Level[]): Point[] {
    const out: Point[] = [];
    let running = "0";
    for (const l of levels.slice(0, depth)) {
      running = addDec(running, l.size) ?? running;
      out.push({
        price: toNumber(l.price),
        total: toNumber(running),
        priceText: l.price,
        totalText: running,
      });
    }
    return out;
  }

  function draw(): void {
    const fit = fitCanvas(canvas);
    if (!fit) return;
    const { ctx, w, h } = fit;
    const padL = 6;
    const padR = 6;
    const padT = 10;
    const padB = 16;
    const plotW = Math.max(1, w - padL - padR);
    const plotH = Math.max(1, h - padT - padB);

    const bids = cumulate(book?.bids ?? []);
    const asks = cumulate(book?.asks ?? []);
    if (bids.length === 0 && asks.length === 0) {
      ctx.fillStyle = theme.muted;
      ctx.font = `11px ${theme.mono}`;
      ctx.textAlign = "center";
      ctx.fillText("no depth", w / 2, h / 2);
      return;
    }

    const bestBid = bids[0]?.price;
    const bestAsk = asks[0]?.price;
    const mid =
      bestBid !== undefined && bestAsk !== undefined
        ? (bestBid + bestAsk) / 2
        : bestBid ?? bestAsk ?? 0;
    let lo = bids.length ? bids[bids.length - 1].price : mid;
    let hi = asks.length ? asks[asks.length - 1].price : mid;
    if (opts.band && mid > 0) {
      lo = Math.max(lo, mid * (1 - opts.band));
      hi = Math.min(hi, mid * (1 + opts.band));
    }
    // A one sided or single level book would collapse the axis; give it a visible width.
    if (hi - lo < 1e-9) {
      const pad = Math.max(Math.abs(mid) * 0.01, 0.01);
      lo = mid - pad;
      hi = mid + pad;
    }
    const yMax = Math.max(
      bids.length ? bids[bids.length - 1].total : 0,
      asks.length ? asks[asks.length - 1].total : 0,
    );
    const x = (price: number): number => padL + ((price - lo) / (hi - lo)) * plotW;
    const y = (total: number): number => padT + plotH - (yMax > 0 ? (total / yMax) * plotH : 0);

    // Horizontal guides at a quarter of the vertical range.
    ctx.strokeStyle = theme.gridSoft;
    ctx.lineWidth = 1;
    ctx.beginPath();
    for (let i = 1; i <= 3; i++) {
      const gy = Math.round(padT + (plotH * i) / 4) + 0.5;
      ctx.moveTo(padL, gy);
      ctx.lineTo(w - padR, gy);
    }
    ctx.stroke();

    const side = (pts: Point[], dir: 1 | -1, stroke: string, fill: string): void => {
      if (pts.length === 0) return;
      const start = dir === 1 ? bestAsk ?? pts[0].price : bestBid ?? pts[0].price;
      ctx.beginPath();
      ctx.moveTo(x(start), y(0));
      let prevTotal = 0;
      for (const pt of pts) {
        ctx.lineTo(x(pt.price), y(prevTotal));
        ctx.lineTo(x(pt.price), y(pt.total));
        prevTotal = pt.total;
      }
      const edge = dir === 1 ? Math.min(hi, pts[pts.length - 1].price) : Math.max(lo, pts[pts.length - 1].price);
      ctx.lineTo(x(edge), y(prevTotal));
      ctx.strokeStyle = stroke;
      ctx.lineWidth = 1.5;
      ctx.stroke();
      ctx.lineTo(x(edge), y(0));
      ctx.lineTo(x(start), y(0));
      ctx.closePath();
      ctx.fillStyle = fill;
      ctx.fill();
    };
    side(bids, -1, theme.bid, theme.bidWash);
    side(asks, 1, theme.ask, theme.askWash);

    // The spread, dashed, where the two sides stop.
    if (bestBid !== undefined && bestAsk !== undefined) {
      ctx.save();
      ctx.setLineDash([2, 3]);
      ctx.strokeStyle = theme.muted;
      ctx.beginPath();
      const mx = Math.round(x(mid)) + 0.5;
      ctx.moveTo(mx, padT);
      ctx.lineTo(mx, padT + plotH);
      ctx.stroke();
      ctx.restore();
    }

    ctx.fillStyle = theme.muted;
    ctx.font = `10px ${theme.mono}`;
    ctx.textBaseline = "top";
    ctx.textAlign = "left";
    if (bids.length) ctx.fillText(bids[bids.length - 1].priceText, padL, padT + plotH + 4);
    ctx.textAlign = "right";
    if (asks.length) ctx.fillText(asks[asks.length - 1].priceText, w - padR, padT + plotH + 4);
    ctx.textAlign = "left";
    ctx.textBaseline = "top";
    if (yMax > 0) ctx.fillText(String(Math.round(yMax)), padL, padT - 8 + 4);

    if (hover) {
      const price = lo + ((hover.x - padL) / plotW) * (hi - lo);
      const pick = price <= mid ? nearest(bids, price) : nearest(asks, price);
      if (pick) {
        ctx.strokeStyle = theme.grid;
        ctx.beginPath();
        const hx = Math.round(x(pick.price)) + 0.5;
        ctx.moveTo(hx, padT);
        ctx.lineTo(hx, padT + plotH);
        ctx.stroke();
        ctx.fillStyle = price <= mid ? theme.bid : theme.ask;
        ctx.beginPath();
        ctx.arc(x(pick.price), y(pick.total), 3, 0, Math.PI * 2);
        ctx.fill();
        tip.textContent = `${pick.priceText}  ${pick.totalText}`;
        tip.dataset.show = "1";
        tip.style.left = `${x(pick.price)}px`;
        tip.style.top = `${y(pick.total)}px`;
      } else {
        tip.dataset.show = "0";
      }
    } else {
      tip.dataset.show = "0";
    }
  }

  function nearest(pts: Point[], price: number): Point | null {
    let best: Point | null = null;
    let bestD = Infinity;
    for (const pt of pts) {
      const d = Math.abs(pt.price - price);
      if (d < bestD) {
        bestD = d;
        best = pt;
      }
    }
    return best;
  }

  const onMove = (ev: MouseEvent): void => {
    const rect = canvas.getBoundingClientRect();
    hover = { x: ev.clientX - rect.left, y: ev.clientY - rect.top };
    draw();
  };
  const onLeave = (): void => {
    hover = null;
    draw();
  };
  canvas.addEventListener("mousemove", onMove);
  canvas.addEventListener("mouseleave", onLeave);

  const stopResize = onResize(p.body, draw);
  const stopSkin = onSkinChange(p.root, () => {
    theme = readTheme(p.root);
    draw();
  });
  draw();

  return {
    el: p.root,
    update(next) {
      book = next;
      draw();
    },
    setStatus: (s) => setStatus(dot, s),
    retheme() {
      theme = readTheme(p.root);
      draw();
    },
    destroy() {
      canvas.removeEventListener("mousemove", onMove);
      canvas.removeEventListener("mouseleave", onLeave);
      stopResize();
      stopSkin();
      p.root.remove();
    },
  };
}
