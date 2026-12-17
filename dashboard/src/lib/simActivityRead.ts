import "server-only";

// The server half of the "Simulated activity" panel (CLO-109): it reads what
// is actually trading in an environment, so the panel can report traffic next
// to the request instead of dressing the request up as traffic. The decision
// between the two is pure and lives in simActivity.ts; this file only fetches.
//
// It reads BOTH sources and lets simActivity.ts's pickReading choose between
// them (CLO-116): the cell's own per tenant counters (cp.ts's tenantMetrics)
// measure the present directly and win when they answer, and the control
// plane's usage minutes (cp-client.ts's environmentUsage, the same rows the
// overview draws) are what is left when the cell admin is not configured.
//
// The order used to be the other way around, with usage first and the counters
// as a fallback for when usage looked empty or stale. Production took that
// apart in one afternoon: usage went silent for hours (env_demo, 12,167
// place_order commands on the cell against five usage minutes in six hours),
// then a stale row was believed, and then a blue-green deploy wrote a five
// command minute for a tenant doing three hundred and forty, which is fresh
// and false at once. See CLO-110 for the pipeline itself.
//
// No new endpoint either way, and the granularity is the tenant's, which is
// also the toggle's: the fleet animates every open market of an environment,
// never a chosen one.
//
// Not a server action on purpose. It takes a resolved EnvironmentRow, which
// the caller has already checked against the signed-in user's org; exporting
// it from a "use server" file would publish a callable endpoint that reads
// usage for any tenant id a caller cared to type.

import { environmentUsage, tenantMetrics } from "@/lib/cp";
import type { EnvironmentRow } from "@/lib/environments";
import { parseSimMode, type SimMode } from "@/lib/simRate";
import {
  metricsReading,
  pickReading,
  readActivity,
  type ActivityReading,
} from "@/lib/simActivity";

const HOUR_MS = 60 * 60 * 1000;

export interface SimActivitySnapshot {
  enabled: boolean;
  since: string | null;
  // The pace asked for, arrivals per second per market; null is the default.
  rate: number | null;
  // How the fleet animates it (CLO-286); flow counts rate across the
  // environment instead of per market.
  mode: SimMode;
  // Null when the usage call failed: unknown, which the panel says out loud
  // rather than drawing as a quiet environment.
  reading: ActivityReading | null;
}

export async function simActivitySnapshot(
  env: EnvironmentRow,
): Promise<SimActivitySnapshot> {
  const to = new Date();
  const from = new Date(to.getTime() - HOUR_MS);

  // Both sources, in parallel: the sample the counters need (tenantMetrics
  // holds its two scrapes 800ms apart) then overlaps the usage call instead of
  // following it, so asking both costs about what asking one used to.
  const [usage, metrics] = await Promise.all([
    environmentUsage(env.cell_tenant_id, from, to)
      .then(readActivity)
      .catch(() => null),
    tenantMetrics(env.cell_tenant_id)
      .then((m) => metricsReading(m.commandsPerSecond, new Date()))
      // Unconfigured (CELL_ADMIN_URL is optional) or unreachable.
      .catch(() => null),
  ]);
  const reading = pickReading(metrics, usage, to);

  return {
    enabled: env.simulate_activity,
    since: env.simulate_activity_since,
    rate: env.sim_rate,
    mode: parseSimMode(env.sim_mode),
    reading,
  };
}
