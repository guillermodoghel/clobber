// The candle chart, on TradingView's lightweight-charts, which MILESTONES names as the kit's
// charting base.
//
// Two things are ours and not the library's. The forming candle arrives once a second on
// candles.{interval} and is written with series.update() rather than a full setData, so the last
// bar animates instead of the whole series being replaced ten times a minute. And the colours
// come from the skin: lightweight-charts is themed through an options object, so the widget
// reads the same CSS variables every other component inherits and applies them, which is what
// keeps a host's own skin from stopping at the edge of the canvas.

import {
  ColorType,
  createChart,
  type CandlestickData,
  type HistogramData,
  type IChartApi,
  type ISeriesApi,
  type UTCTimestamp,
} from "lightweight-charts";
import { Candle, FeedStatus } from "../core/feed.js";
import { toNumber } from "../core/decimal.js";
import {
  BaseOptions,
  Widget,
  el,
  onResize,
  onSkinChange,
  panel,
  readTheme,
  setStatus,
  statusDot,
} from "./base.js";

export type Interval = "1m" | "5m" | "1h" | "1d";

export interface CandleChartOptions extends BaseOptions {
  /** Intervals offered in the header. Omit for no switcher. */
  intervals?: Interval[];
  /** The one currently selected, which the host also uses to pick the channel. */
  interval?: Interval;
  onInterval?: (interval: Interval) => void;
  /** Draw the volume histogram under the candles. Default true. */
  volume?: boolean;
}

export interface CandleChartWidget extends Widget<Candle[]> {
  setStatus(status: FeedStatus): void;
  setInterval(interval: Interval): void;
}

export function mountCandleChart(opts: CandleChartOptions): CandleChartWidget {
  const p = panel({ ...opts, title: opts.title ?? "Price" }, "market-chart", "clb-chart-body");
  const doc = p.doc;
  const dot = statusDot(doc);
  let interval: Interval = opts.interval ?? "1m";

  const buttons = new Map<Interval, HTMLButtonElement>();
  if (opts.intervals && opts.intervals.length > 0 && p.meta) {
    const group = el(doc, "div", "clb-intervals");
    for (const iv of opts.intervals) {
      const b = el(doc, "button", undefined, iv);
      b.type = "button";
      b.setAttribute("aria-pressed", String(iv === interval));
      b.addEventListener("click", () => {
        setIntervalValue(iv);
        opts.onInterval?.(iv);
      });
      buttons.set(iv, b);
      group.appendChild(b);
    }
    p.meta.appendChild(group);
  }
  p.meta?.appendChild(dot);

  function setIntervalValue(iv: Interval): void {
    interval = iv;
    for (const [k, b] of buttons) b.setAttribute("aria-pressed", String(k === iv));
  }

  let theme = readTheme(p.root);
  const chart: IChartApi = createChart(p.body, {
    autoSize: false,
    layout: {
      background: { type: ColorType.Solid, color: "transparent" },
      textColor: theme.muted,
      fontFamily: theme.mono,
      fontSize: 10,
    },
    grid: {
      vertLines: { visible: false },
      horzLines: { color: theme.gridSoft },
    },
    rightPriceScale: { borderColor: theme.gridSoft },
    timeScale: { borderColor: theme.gridSoft, timeVisible: true, secondsVisible: false },
    crosshair: {
      vertLine: { color: theme.grid, labelBackgroundColor: theme.accent },
      horzLine: { color: theme.grid, labelBackgroundColor: theme.accent },
    },
    handleScale: { axisPressedMouseMove: { time: true, price: false } },
  });
  const series: ISeriesApi<"Candlestick"> = chart.addCandlestickSeries(candleColors(theme));
  const volume: ISeriesApi<"Histogram"> | null =
    opts.volume === false
      ? null
      : chart.addHistogramSeries({ priceScaleId: "vol", priceFormat: { type: "volume" } });
  if (volume) chart.priceScale("vol").applyOptions({ scaleMargins: { top: 0.82, bottom: 0 } });

  function candleColors(t: typeof theme) {
    return {
      upColor: t.bid,
      downColor: t.ask,
      borderUpColor: t.bid,
      borderDownColor: t.ask,
      wickUpColor: t.bid,
      wickDownColor: t.ask,
    };
  }

  function resize(): void {
    const rect = p.body.getBoundingClientRect();
    if (rect.width > 0 && rect.height > 0) {
      chart.resize(Math.floor(rect.width), Math.floor(rect.height));
    }
  }

  // An empty chart is the normal first minute of a page holding a publishable key: the feed
  // publishes the forming bucket and nothing older, so there is nothing to draw until the
  // market trades. A blank rectangle reads as a broken widget, so it says which one it is.
  const blank = el(doc, "div", "clb-chart-empty", "No candles yet. The chart fills as the market trades.");
  p.body.appendChild(blank);

  let lastTime = 0;
  let lastCount = 0;
  let fitted = false;

  function rows(cs: Candle[]): { candle: CandlestickData; volume: HistogramData }[] {
    return cs
      .map((c) => {
        const time = Math.floor(Date.parse(c.time) / 1000) as UTCTimestamp;
        return {
          candle: {
            time,
            open: toNumber(c.open),
            high: toNumber(c.high),
            low: toNumber(c.low),
            close: toNumber(c.close),
          },
          volume: {
            time,
            value: toNumber(c.volume),
            color: toNumber(c.close) >= toNumber(c.open) ? theme.bidWash : theme.askWash,
          },
        };
      })
      .filter((r) => isFinite(r.candle.time as number))
      .sort((a, b) => (a.candle.time as number) - (b.candle.time as number));
  }

  function update(cs: Candle[]): void {
    const data = rows(cs);
    blank.hidden = data.length > 0;
    if (data.length === 0) {
      series.setData([]);
      volume?.setData([]);
      lastTime = 0;
      lastCount = 0;
      return;
    }
    const last = data[data.length - 1];
    const sameShape = data.length === lastCount && (last.candle.time as number) === lastTime;
    if (sameShape) {
      // Only the forming bucket moved: one update, so the bar grows in place.
      series.update(last.candle);
      volume?.update(last.volume);
    } else {
      series.setData(data.map((r) => r.candle));
      volume?.setData(data.map((r) => r.volume));
      lastCount = data.length;
      lastTime = last.candle.time as number;
      // Fitting one bar to the width draws a wall, which is what the first minute of a page
      // holding a publishable key would otherwise look like: no history, one forming bucket.
      // Below a handful of bars the default spacing tells the truth better.
      if (!fitted && data.length >= 4) {
        chart.timeScale().fitContent();
        fitted = true;
      }
    }
  }

  const stopResize = onResize(p.body, resize);
  const stopSkin = onSkinChange(p.root, () => retheme());
  resize();

  function retheme(): void {
    theme = readTheme(p.root);
    chart.applyOptions({
      layout: { textColor: theme.muted, fontFamily: theme.mono },
      grid: { horzLines: { color: theme.gridSoft } },
      rightPriceScale: { borderColor: theme.gridSoft },
      timeScale: { borderColor: theme.gridSoft },
      crosshair: {
        vertLine: { color: theme.grid, labelBackgroundColor: theme.accent },
        horzLine: { color: theme.grid, labelBackgroundColor: theme.accent },
      },
    });
    series.applyOptions(candleColors(theme));
  }

  return {
    el: p.root,
    update,
    setStatus: (s) => setStatus(dot, s),
    setInterval: setIntervalValue,
    retheme,
    destroy() {
      stopResize();
      stopSkin();
      chart.remove();
      p.root.remove();
    },
  };
}
