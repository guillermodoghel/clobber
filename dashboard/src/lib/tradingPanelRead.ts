import "server-only";

// The server half of the Trading panel's metric (CLO-118): the same
// trading reading the overview headline draws (simActivity.ts's
// pickReading, CLO-116) plus the command mix behind it (commandMix.ts),
// read off the same two cell scrapes tenantMetrics already takes for the
// rate. No second cell call for the mix: it comes off tenantMetrics' own
// commandsByKind field.
//
// Used twice: once inline on the overview's own server render, built from
// the metrics/usage that page already fetches so the first paint costs
// nothing extra, and once per poll from readTradingPanelAction
// (src/app/env-actions.ts), the same "poll a server action every 30s" shape
// simActivityRead.ts / the Simulated activity tab's panel use. Kept out of that
// "use server" file for the same reason simActivityRead.ts is: it takes a
// resolved EnvironmentRow the caller has already checked against the
// signed-in user's org, and exporting it as an action would publish a
// callable endpoint that reads any tenant id a caller cared to type.

import { environmentUsage, tenantMetrics } from "@/lib/cp";
import { commandMix, type KindShare } from "@/lib/commandMix";
import type { EnvironmentRow } from "@/lib/environments";
import {
  metricsReading,
  pickReading,
  readActivity,
  type ActivityReading,
} from "@/lib/simActivity";

const HOUR_MS = 60 * 60 * 1000;

export interface TradingPanelSnapshot {
  reading: ActivityReading | null;
  mix: KindShare[] | null;
  // Set only when the cell's metrics did not answer, so the panel can say
  // WHY the mix is empty instead of drawing a silent blank.
  mixError: string | null;
}

export async function tradingPanelSnapshot(
  env: EnvironmentRow,
): Promise<TradingPanelSnapshot> {
  const to = new Date();
  const from = new Date(to.getTime() - HOUR_MS);

  const [usage, metricsResult] = await Promise.all([
    environmentUsage(env.cell_tenant_id, from, to)
      .then(readActivity)
      .catch(() => null),
    tenantMetrics(env.cell_tenant_id)
      .then((m) => ({ ok: true as const, m }))
      .catch((err) => ({
        ok: false as const,
        error: err instanceof Error ? err.message : String(err),
      })),
  ]);

  const metrics = metricsResult.ok
    ? metricsReading(metricsResult.m.commandsPerSecond, new Date())
    : null;

  return {
    reading: pickReading(metrics, usage, new Date()),
    mix: metricsResult.ok ? commandMix(metricsResult.m.commandsByKind) : null,
    mixError: metricsResult.ok ? null : metricsResult.error,
  };
}
