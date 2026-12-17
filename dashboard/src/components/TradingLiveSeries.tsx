"use client";

// The Trading panel's own line and command mix (CLO-118): a series the
// panel builds from its own polls while this page stays open, and the
// counter's kind label read out beside the headline rate. Same "poll a
// server action every 30s" shape SimulateActivityToggle and the Keys tab's
// bots panel use; unlike those two, the number this draws never claims to
// be an hour of history, because it is not one: the sparkline only ever
// holds samples taken after this component mounted.

import { useCallback, useEffect, useState } from "react";
import { readTradingPanelAction } from "@/app/env-actions";
import { Sparkline } from "@/components/Sparkline";
import {
  appendSample,
  toSparklinePoints,
  type LiveSample,
} from "@/lib/liveSeries";
import { rateLabel } from "@/lib/simActivity";
import type { TradingPanelSnapshot } from "@/lib/tradingPanelRead";

// Same cadence the overview's other panel polls at (SimulateActivityToggle):
// often enough that a session open a few minutes draws a real line, rarely
// enough that a dashboard left open all day is not a load generator.
const REFRESH_MS = 30_000;

function initialSamples(snapshot: TradingPanelSnapshot): LiveSample[] {
  const p = snapshot.reading?.perSecond;
  return p !== null && p !== undefined ? [{ t: Date.now(), perSecond: p }] : [];
}

export function TradingLiveSeries({
  envId,
  initial,
}: {
  envId: string;
  initial: TradingPanelSnapshot;
}) {
  const [snapshot, setSnapshot] = useState(initial);
  const [samples, setSamples] = useState<LiveSample[]>(() => initialSamples(initial));

  const refresh = useCallback(async () => {
    const res = await readTradingPanelAction(envId);
    if (!res.ok) return;
    setSnapshot(res.snapshot);
    const p = res.snapshot.reading?.perSecond;
    if (p !== null && p !== undefined) {
      setSamples((s) => appendSample(s, { t: Date.now(), perSecond: p }));
    }
  }, [envId]);

  useEffect(() => {
    const id = setInterval(() => {
      void refresh();
    }, REFRESH_MS);
    return () => clearInterval(id);
  }, [refresh]);

  const points = toSparklinePoints(samples);

  return (
    <div className="mt-5 grid gap-6 border-t border-edge pt-4 md:grid-cols-2">
      <div>
        <div className="flex items-baseline justify-between text-xs">
          <span className="text-dim">This session</span>
          <span className="font-mono tabular-nums text-fg">
            {rateLabel(snapshot.reading?.perSecond ?? null)}
          </span>
        </div>
        {points.length >= 2 ? (
          <Sparkline
            points={points}
            format={(v) => `${v.toFixed(1)}/s`}
            label="since you opened this page"
            height={36}
          />
        ) : (
          <div className="mt-2 text-xs text-dim">
            Sampled every 30s while this page is open.
          </div>
        )}
      </div>

      <div>
        <div className="text-xs text-dim">Command mix</div>
        {snapshot.mix ? (
          <ul className="mt-2 space-y-1.5">
            {snapshot.mix.map((row) => (
              <li key={row.kind} className="flex items-center gap-2 text-xs">
                <span className="w-24 shrink-0 truncate font-mono text-dim">
                  {row.kind}
                </span>
                <span className="h-1 flex-1 overflow-hidden rounded-full bg-edge/60">
                  <span
                    className="block h-full rounded-full bg-fg/70"
                    style={{ width: `${Math.max(2, row.share * 100).toFixed(1)}%` }}
                  />
                </span>
                <span className="w-9 shrink-0 text-right font-mono tabular-nums">
                  {(row.share * 100).toFixed(0)}%
                </span>
              </li>
            ))}
          </ul>
        ) : (
          <div className="mt-2 text-xs text-dim">
            {snapshot.mixError
              ? `No breakdown: the cell's metrics did not answer (${snapshot.mixError}).`
              : "No commands in this window."}
          </div>
        )}
      </div>
    </div>
  );
}
