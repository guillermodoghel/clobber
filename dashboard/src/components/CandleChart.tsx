"use client";

// The candles panel: lightweight-charts (the same library M6 standardises on)
// fed with REST history and updated in place by candles.{interval} frames. The
// forming candle updates through the same series.update call the library is
// built around, so the last bar breathes.
//
// It owns four things beyond the bars, because a chart that only draws price
// makes the reader guess at the rest:
//
//   The timeframe. The picker lives here rather than in each surface, so every
//   chart on the dashboard switches the same way. The parent refetches: history
//   is per interval and comes from the candles endpoint.
//
//   Volume, in its own pane, coloured by the direction of its own bar. It is
//   the number that says whether a move was one lonely fill or a real one.
//
//   Two moving averages over the closes, off by default. They are a drawing
//   aid computed in floats and are labelled as such; every number printed as
//   TEXT on this panel is the decimal string the API sent, or a BigInt sum of
//   them (see lib/candles.ts).
//
//   A readout: the hovered bar's OHLCV (the last bar when the pointer is away)
//   and the window's own OHLCV underneath.
//
// The empty state is the part worth reading. Candles are derived from trades
// and empty buckets are omitted by the contract, so a market that trades a few
// times a day has NO 1m candles in the endpoint's default window of 500
// buckets, which is about eight hours. That is not a broken chart, and the
// panel says which timeframe would show the trades instead of drawing nothing.

import { useEffect, useMemo, useRef, useState } from "react";
import {
  CandlestickSeries,
  CrosshairMode,
  LineStyle,
  HistogramSeries,
  LineSeries,
  createChart,
  type CandlestickData,
  type HistogramData,
  type IChartApi,
  type ISeriesApi,
  type LineData,
  type MouseEventParams,
  type Time,
  type UTCTimestamp,
  type WhitespaceData,
} from "lightweight-charts";
import {
  INTERVALS,
  barTime,
  formatBps,
  humanWindow,
  mergeLive,
  movingAverage,
  summarize,
  type Interval,
  type OHLCV,
} from "@/lib/candles";

// The design system's palette, on paper. lightweight-charts takes colours as
// strings at construction, so these cannot be tokens; they are the same values
// the site's own candles use (site/landing/design/clobber.css). The two moving
// averages take the quiet blue and violet the system uses for code, which are
// the only other two hues in it and both clear 4.5:1 on paper.
const UP = "#167A5B";
const DOWN = "#BD493B";
const UP_FILL = "rgba(22, 122, 91, 0.42)";
const DOWN_FILL = "rgba(189, 73, 59, 0.42)";
const FAST_MA = { period: 7, color: "#3A5F8A" };
const SLOW_MA = { period: 25, color: "#7A4E9E" };
const AXIS_TEXT = "#56646D";      // muted
const GRID_LINE = "#ECEDEA";      // rule, softer still: horizontal only
const CROSSHAIR = "#8A959B";
const PANE_SEPARATOR = "#ECEDEA"; // the grid's own rule
const VOLUME_PANE_PX = 72;
const LABEL_GROUND = "#142029";   // ink, the crosshair's axis labels
// How many bars the chart opens on. The endpoint hands back up to 500, and
// 500 one-minute candles in 700px is a barcode, not a chart: the rest stays
// one drag or scroll away.
const VISIBLE_BARS = 120;

function toBar(c: OHLCV): CandlestickData<UTCTimestamp> | null {
  const time = barTime(c.time);
  if (time === null) return null;
  return {
    time: time as UTCTimestamp,
    open: Number(c.open),
    high: Number(c.high),
    low: Number(c.low),
    close: Number(c.close),
  };
}

function toVolume(c: OHLCV): HistogramData<UTCTimestamp> | null {
  const time = barTime(c.time);
  if (time === null) return null;
  return {
    time: time as UTCTimestamp,
    value: Number(c.volume),
    color: Number(c.close) >= Number(c.open) ? UP_FILL : DOWN_FILL,
  };
}

export function CandleChart({
  history,
  live,
  interval,
  onIntervalChange,
  intervals = INTERVALS,
  busy = false,
  error = null,
  unit,
}: {
  history: OHLCV[];
  // The latest frame for the selected interval, or undefined. A frame for a
  // bucket the history already has updates it in place; a newer bucket appends.
  live?: OHLCV;
  interval: Interval;
  // Omitted for a chart with no picker: the panel then draws what it is given.
  onIntervalChange?: (next: Interval) => void;
  intervals?: readonly Interval[];
  // The parent's refetch is in flight; the picker greys out rather than queuing.
  busy?: boolean;
  error?: string | null;
  // What the price is denominated in, e.g. "ADA per SOL". Display only.
  unit?: string;
}) {
  const holder = useRef<HTMLDivElement>(null);
  const chart = useRef<IChartApi | null>(null);
  const candles = useRef<ISeriesApi<"Candlestick"> | null>(null);
  const volume = useRef<ISeriesApi<"Histogram"> | null>(null);
  const fast = useRef<ISeriesApi<"Line"> | null>(null);
  const slow = useRef<ISeriesApi<"Line"> | null>(null);
  // The newest bar time the series holds: lightweight-charts refuses (loudly)
  // an update older than its last bar, and a stale frame can be exactly that,
  // e.g. right after an interval switch when the previous interval's last
  // frame is still in hand, or when a frame lands before the history fetch.
  const lastTime = useRef<number>(0);

  const [hovered, setHovered] = useState<number | null>(null);
  const [showMA, setShowMA] = useState(false);

  // History plus the forming bar, which is what every reading on the panel is
  // taken from. The chart itself is fed the two halves separately, so the last
  // bar keeps updating in place rather than being redrawn.
  const bars = useMemo(() => mergeLive(history, live), [history, live]);
  const byTime = useMemo(() => {
    const m = new Map<number, OHLCV>();
    for (const bar of bars) {
      const t = barTime(bar.time);
      if (t !== null) m.set(t, bar);
    }
    return m;
  }, [bars]);
  const byTimeRef = useRef(byTime);
  byTimeRef.current = byTime;

  const summary = useMemo(() => summarize(bars), [bars]);
  const reading =
    (hovered !== null ? byTime.get(hovered) : undefined) ??
    (bars.length > 0 ? bars[bars.length - 1] : undefined);

  useEffect(() => {
    if (!holder.current) return;
    // The page's own mono (next/font renames the family, so it is read off
    // the variable rather than named), so the axes count in the same figures
    // as every other number on the dashboard.
    const mono =
      getComputedStyle(document.documentElement)
        .getPropertyValue("--font-plex-mono")
        .trim() || "ui-monospace, monospace";
    const c = createChart(holder.current, {
      autoSize: true,
      layout: {
        background: { color: "transparent" },
        textColor: AXIS_TEXT,
        fontFamily: mono,
        fontSize: 11,
        attributionLogo: false,
        panes: { separatorColor: PANE_SEPARATOR, separatorHoverColor: PANE_SEPARATOR },
      },
      grid: {
        vertLines: { visible: false },
        horzLines: { color: GRID_LINE },
      },
      crosshair: {
        mode: CrosshairMode.Normal,
        vertLine: { color: CROSSHAIR, width: 1, style: LineStyle.Dashed, labelBackgroundColor: LABEL_GROUND },
        horzLine: { color: CROSSHAIR, width: 1, style: LineStyle.Dashed, labelBackgroundColor: LABEL_GROUND },
      },
      timeScale: {
        timeVisible: true,
        secondsVisible: false,
        borderVisible: false,
        barSpacing: 7,
        minBarSpacing: 2,
        rightOffset: 3,
      },
      rightPriceScale: { borderVisible: false },
    });

    const price = c.addSeries(CandlestickSeries, {
      upColor: UP,
      downColor: DOWN,
      borderVisible: false,
      priceLineStyle: LineStyle.Dotted,
      wickUpColor: UP,
      wickDownColor: DOWN,
    });
    price.priceScale().applyOptions({
      scaleMargins: { top: 0.08, bottom: 0.06 },
    });

    const fastLine = c.addSeries(LineSeries, {
      color: FAST_MA.color,
      lineWidth: 1,
      priceLineVisible: false,
      lastValueVisible: false,
      crosshairMarkerVisible: false,
    });
    const slowLine = c.addSeries(LineSeries, {
      color: SLOW_MA.color,
      lineWidth: 1,
      priceLineVisible: false,
      lastValueVisible: false,
      crosshairMarkerVisible: false,
    });

    // Volume gets its own pane: the two share no units, and sharing the price
    // pane either overlays them or stretches the price axis into the volume's
    // strip (0.00 and -0.10 on a binary market). Its axis is kept, since a
    // pane with no visible scale throws in lightweight-charts 5, but its
    // labels are transparent: they used to sit right under the prices and
    // read as prices. The exact volume of any bar is in the readout above.
    const volumePane = c.addPane();
    const vol = volumePane.addSeries(HistogramSeries, {
      priceFormat: { type: "volume" },
      priceLineVisible: false,
      lastValueVisible: false,
    });
    vol.priceScale().applyOptions({
      textColor: "transparent",
      ticksVisible: false,
      borderVisible: false,
      scaleMargins: { top: 0.15, bottom: 0 },
    });
    volumePane.setHeight(VOLUME_PANE_PX);

    const onMove = (param: MouseEventParams<Time>) => {
      const t = typeof param.time === "number" ? param.time : null;
      setHovered(t !== null && byTimeRef.current.has(t) ? t : null);
    };
    c.subscribeCrosshairMove(onMove);

    chart.current = c;
    candles.current = price;
    volume.current = vol;
    fast.current = fastLine;
    slow.current = slowLine;
    return () => {
      c.unsubscribeCrosshairMove(onMove);
      c.remove();
      chart.current = null;
      candles.current = null;
      volume.current = null;
      fast.current = null;
      slow.current = null;
    };
  }, []);

  // Seconds never matter here, but on a daily chart the time of day is noise.
  useEffect(() => {
    chart.current?.applyOptions({
      timeScale: { timeVisible: interval !== "1d", secondsVisible: false },
    });
  }, [interval]);

  // History swaps wholesale on interval change.
  useEffect(() => {
    if (!candles.current || !volume.current) return;
    const priceBars = history.map(toBar).filter((b): b is CandlestickData<UTCTimestamp> => b !== null);
    const volumeBars = history.map(toVolume).filter((b): b is HistogramData<UTCTimestamp> => b !== null);
    candles.current.setData(priceBars);
    volume.current.setData(volumeBars);
    lastTime.current =
      priceBars.length > 0 ? (priceBars[priceBars.length - 1].time as number) : 0;
    const scale = chart.current?.timeScale();
    if (scale) {
      const n = priceBars.length;
      if (n > VISIBLE_BARS) {
        scale.setVisibleLogicalRange({ from: n - VISIBLE_BARS, to: n + 2 });
      } else {
        scale.fitContent();
      }
    }
  }, [history]);

  // Live frames update the forming bar (or append the next one); update() is
  // the library's own path for exactly this. A frame older than the newest bar
  // is stale by definition (candles are derived, not gap-checked) and is
  // dropped rather than handed to a library that would throw on it.
  useEffect(() => {
    if (!candles.current || !volume.current || !live) return;
    const bar = toBar(live);
    const vol = toVolume(live);
    if (!bar || !vol) return;
    if ((bar.time as number) < lastTime.current) return;
    lastTime.current = bar.time as number;
    candles.current.update(bar);
    volume.current.update(vol);
  }, [live]);

  // The averages are derived, so they are recomputed from the merged bars and
  // set wholesale on both halves of the update. A line series takes setData
  // without disturbing the visible range, which is why they can afford it.
  useEffect(() => {
    if (!fast.current || !slow.current) return;
    const line = (period: number) => {
      if (!showMA) return [];
      const values = movingAverage(bars, period);
      const out: (LineData<UTCTimestamp> | WhitespaceData<UTCTimestamp>)[] = [];
      bars.forEach((bar, i) => {
        const time = barTime(bar.time);
        if (time === null) return;
        const value = values[i];
        out.push(
          value === null
            ? { time: time as UTCTimestamp }
            : { time: time as UTCTimestamp, value },
        );
      });
      return out;
    };
    fast.current.setData(line(FAST_MA.period));
    slow.current.setData(line(SLOW_MA.period));
  }, [bars, showMA]);

  const empty = bars.length === 0;
  const changed = summary?.changeBps ?? null;

  return (
    <div>
      <div className="mb-3 flex flex-wrap items-center justify-between gap-3">
        <div className="flex items-center gap-2">
          {onIntervalChange ? (
            <div className="inline-flex rounded-md border border-edge bg-ink p-0.5">
              {intervals.map((i) => (
                <button
                  key={i}
                  type="button"
                  onClick={() => i !== interval && onIntervalChange(i)}
                  disabled={busy && i !== interval}
                  aria-pressed={i === interval}
                  className={
                    i === interval
                      ? "rounded px-2.5 py-0.5 font-mono text-xs font-medium text-fg shadow-[0_0_0_1px_#D3D7D3] bg-panel"
                      : "rounded px-2.5 py-0.5 font-mono text-xs text-dim hover:text-fg"
                  }
                >
                  {i}
                </button>
              ))}
            </div>
          ) : null}
          <button
            type="button"
            onClick={() => setShowMA((v) => !v)}
            aria-pressed={showMA}
            title={`Simple moving averages over the last ${FAST_MA.period} and ${SLOW_MA.period} bars that exist. Empty buckets are omitted, so on a quiet market they span more time than their names suggest.`}
            className={
              showMA
                ? "rounded-md border border-fg px-2.5 py-1 font-mono text-xs font-medium text-fg"
                : "rounded-md border border-edge px-2.5 py-1 font-mono text-xs text-dim hover:text-fg"
            }
          >
            MA
          </button>
          {showMA ? (
            <span className="ml-1 flex items-center gap-3 font-mono text-[11px] text-dim">
              <span style={{ color: FAST_MA.color }}>MA{FAST_MA.period}</span>
              <span style={{ color: SLOW_MA.color }}>MA{SLOW_MA.period}</span>
            </span>
          ) : null}
        </div>
        {error ? <span className="text-xs text-danger">{error}</span> : null}
      </div>

      {reading ? (
        <div className="mb-2 flex flex-wrap items-baseline gap-x-4 gap-y-1 font-mono text-xs">
          <span className="text-dim">
            {hovered !== null ? "Bar" : "Last"}{" "}
            <span className="text-fg">{stamp(reading.time, interval)}</span>
          </span>
          <span className="text-dim">
            O <span className="text-fg">{reading.open}</span>
          </span>
          <span className="text-dim">
            H <span className="text-fg">{reading.high}</span>
          </span>
          <span className="text-dim">
            L <span className="text-fg">{reading.low}</span>
          </span>
          <span className="text-dim">
            C <span className="text-fg">{reading.close}</span>
          </span>
          <span className="text-dim">
            Vol <span className="text-fg">{reading.volume}</span>
          </span>
          <span className="text-dim">
            {reading.trades} {reading.trades === 1 ? "trade" : "trades"}
          </span>
          {reading.closed ? null : <span className="text-accent">forming</span>}
        </div>
      ) : null}

      <div className="relative">
        <div ref={holder} className="h-[26rem] w-full" />
        {empty ? (
          <div className="pointer-events-none absolute inset-0 flex items-center justify-center px-6">
            <div className="pointer-events-auto max-w-md text-center">
              <p className="text-sm text-fg">
                No trades in the last {humanWindow(interval)}.
              </p>
              <p className="mt-2 text-xs text-dim">
                Candles are derived from trades, and a bucket with no trade in
                it is not drawn. This chart loads the most recent 500 {interval}{" "}
                buckets, so a market that trades a few times a day shows nothing
                at this timeframe.
              </p>
              {onIntervalChange ? (
                <div className="mt-3 flex items-center justify-center gap-2">
                  {intervals
                    .filter((i) => i !== interval)
                    .map((i) => (
                      <button
                        key={i}
                        type="button"
                        onClick={() => onIntervalChange(i)}
                        disabled={busy}
                        className="rounded-md border border-edge px-3 py-1 text-xs text-dim hover:text-fg"
                      >
                        Try {i}
                      </button>
                    ))}
                </div>
              ) : null}
            </div>
          </div>
        ) : null}
      </div>

      {summary ? (
        <div className="mt-3 flex flex-wrap items-baseline gap-x-5 gap-y-1 border-t border-edge pt-3 font-mono text-xs">
          <span className="text-dim">
            Window{" "}
            <span className="text-fg">
              {summary.bars} {summary.bars === 1 ? "bar" : "bars"}
            </span>
          </span>
          <span className="text-dim">
            Change{" "}
            {changed === null ? (
              <span className="text-fg">-</span>
            ) : (
              <span
                className={
                  changed > 0
                    ? "text-accent"
                    : changed < 0
                      ? "text-danger"
                      : "text-fg"
                }
              >
                {formatBps(changed)}
              </span>
            )}
          </span>
          <span className="text-dim">
            High <span className="text-fg">{summary.high}</span>
          </span>
          <span className="text-dim">
            Low <span className="text-fg">{summary.low}</span>
          </span>
          <span className="text-dim">
            Volume <span className="text-fg">{summary.volume}</span>
          </span>
          <span className="text-dim">
            Trades <span className="text-fg">{summary.trades}</span>
          </span>
          {unit ? <span className="text-dim">{unit}</span> : null}
        </div>
      ) : null}
    </div>
  );
}

// stamp renders a bucket's opening time: the date alone on a daily chart, the
// date and the minute below it. UTC in both cases, which is what the buckets
// are aligned to.
function stamp(iso: string, interval: Interval): string {
  if (interval === "1d") return iso.slice(0, 10);
  return `${iso.slice(0, 10)} ${iso.slice(11, 16)}Z`;
}
