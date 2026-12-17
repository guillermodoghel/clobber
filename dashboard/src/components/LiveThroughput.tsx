"use client";

// The admin's Commands/s tile, live: it polls the cell's lifetime command
// counter every 2.5 s while the page is visible and reads the rate between its
// own polls over the last ten seconds (liveRate.ts). The page renders it with
// the reading its snapshot already took, so the first rate is one poll away.

import { useEffect, useState } from "react";
import { readCellCommandsAction } from "@/app/admin-actions";
import { Sparkline } from "@/components/Sparkline";
import {
  appendReading,
  rateAt,
  ratePoints,
  type CounterReading,
} from "@/lib/liveRate";

const POLL_MS = 2_500;

export function LiveThroughput({ initial }: { initial: CounterReading }) {
  const [readings, setReadings] = useState<CounterReading[]>([initial]);
  const [error, setError] = useState<string | null>(null);

  useEffect(() => {
    let stopped = false;
    let timer: ReturnType<typeof setTimeout> | undefined;
    const tick = async () => {
      if (document.visibilityState === "visible") {
        const res = await readCellCommandsAction().catch((err: unknown) => ({
          ok: false as const,
          error: err instanceof Error ? err.message : String(err),
        }));
        if (stopped) return;
        if (res.ok) {
          setError(null);
          setReadings((b) => appendReading(b, { t: res.t, total: res.total }));
        } else {
          setError(res.error);
        }
      }
      // Chained rather than setInterval: a slow scrape never stacks polls.
      if (!stopped) timer = setTimeout(tick, POLL_MS);
    };
    void tick();
    return () => {
      stopped = true;
      clearTimeout(timer);
    };
  }, []);

  const rate = rateAt(readings);
  const points = ratePoints(readings);

  return (
    <div className="panel px-5 py-4">
      <div className="flex items-baseline justify-between text-xs text-dim">
        <span>Commands/s</span>
        <span className={error ? "text-danger" : "text-accent"}>{error ? "stale" : "live"}</span>
      </div>
      <div className="mt-1 font-mono text-xl tabular-nums">
        {rate === null ? "…" : rate.toFixed(1)}
      </div>
      <Sparkline points={points} format={(v) => `${v.toFixed(1)}/s`} label="since you opened this page" />
      <div className="mt-1 text-xs text-dim">
        {error ? `The cell did not answer: ${error}` : "cell-wide, over the last 10 s"}
      </div>
    </div>
  );
}
