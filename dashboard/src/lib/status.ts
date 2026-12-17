import "server-only";

import { statusMetrics, type MetricReading } from "@/lib/newrelic";
import { formatSeconds, recoveryPoint } from "@/lib/recovery";
import { dispatchState, webhookDispatch } from "@/lib/webhookDispatch";
import {
  degraded,
  down,
  readFeed,
  readHealth,
  readUnauthenticated,
  unknown,
  up,
  describe,
  type Reading,
} from "@/lib/statusReadings";

// The page imports the state union from here, and it is defined next to the readings that
// produce it.
export type { SurfaceState } from "@/lib/statusReadings";


// The public status page's data, read live on every request: the same shape
// site/status_collect.py used to write hourly to a committed JSON file, now
// computed server side the way the admin Cell screen already reads the metrics
// (dashboard/src/lib/newrelic.ts). Two sources, both live:
//
//   probes   the public surfaces, requested from this server exactly as a
//            customer would request them. A surface is operational because it
//            answered, not because somebody believed it was.
//   metrics  New Relic, which the cell pushes to every 60 seconds. The window of
//            every number travels with it so the page can label it.
//
// Nothing here interprets a missing signal as a healthy one. A probe that does
// not answer is down, and a metric with no points is left off the page.

const TIMEOUT_MS = 12_000;
export const WINDOW_HOURS = 24;

const UA = "clobber-status-check/1";

export interface Surface extends Reading {
  key: string;
  name: string;
  host: string;
}

interface ProbeResult {
  status: number | null;
  body: string;
  ms: number;
}

async function fetchProbe(url: string): Promise<ProbeResult> {
  const start = Date.now();
  try {
    const res = await fetch(url, {
      cache: "no-store",
      signal: AbortSignal.timeout(TIMEOUT_MS),
      headers: { "User-Agent": UA },
    });
    const body = (await res.text()).slice(0, 4096);
    return { status: res.status, body, ms: Date.now() - start };
  } catch (err) {
    const detail = err instanceof Error ? err.message : String(err);
    return { status: null, body: detail, ms: Date.now() - start };
  }
}

// Two requests, because a health endpoint answering proves a process is alive and proves nothing
// about the surface customers use. The second asks for markets with no credential: the right
// answer is a 401 carrying the documented error code, which exercises routing, the auth path and
// the error catalog in one, and is the check that actually speaks for the REST API.
//
// The health body is read but not published: on this hostname it is the router's, and what it can
// say about the cell behind it is nothing. See the note in statusReadings.ts.
async function probeRest(): Promise<Reading> {
  const health = await fetchProbe("https://api-sandbox.clobberhq.com/healthz");
  const read = readHealth(health.status, health.body, health.ms);
  if (read.reading) return read.reading;

  const auth = await fetchProbe("https://api-sandbox.clobberhq.com/v1/markets");
  const refused = readUnauthenticated(auth.status, auth.body, auth.ms);
  if (refused) return refused;

  return up(
    "Answers, and refuses an unauthenticated request with the documented invalid_api_key.",
    Math.max(health.ms, auth.ms),
  );
}

async function probeFeed(): Promise<Reading> {
  const res = await fetchProbe("https://feed-sandbox.clobberhq.com/");
  return readFeed(res.status, res.body, res.ms);
}

async function probePage(url: string, name: string): Promise<Reading> {
  const res = await fetchProbe(url);
  if (res.status === 200) return up("Served.", res.ms);
  return down(`${name} answered ${describe(res.status, res.body)}.`, res.ms);
}

function plural(n: number, word: string): string {
  return `${n.toLocaleString()} ${word}${n === 1 ? "" : "s"}`;
}

function deliveries(n: number): string {
  return `${n.toLocaleString()} ${n === 1 ? "delivery" : "deliveries"}`;
}

// The same lag as the row of the table: operational while the bucket is within a cadence or
// two of the journal, degraded when it has fallen far enough behind that a region going down
// would cost real orders rather than the tail of one second.
function replicationState(m: Record<string, MetricReading>): Reading {
  const rp = recoveryPoint(m);
  if (!rp) return unknown("No reading for the shipping lag.");
  const behind = rp.seconds === null ? "" : `, about ${formatSeconds(rp.seconds)} of writing`;
  const said = `The bucket is ${plural(rp.commands, "command")} behind the journal${behind}.`;
  return rp.commands > 5000 ? degraded(said) : up(said, null);
}

function projectionState(m: Record<string, MetricReading>): Reading {
  const writable = m.projection_db_writable;
  const lag = m.projection_lag_seconds;
  if (!writable || !lag) return unknown("No reading for the projection.");
  if (writable.value < 1) return down("The projection database is refusing writes.", null);
  if (lag.value > 60) return degraded(`The projection is ${lag.value.toFixed(0)} s behind the engine.`);
  return up(`The projection is ${lag.value.toFixed(1)} s behind the engine.`, null);
}


// Whether subscribers are actually getting told about fills, cancels and settlements.
//
// Webhook delivery had a row here until 2026-09-07 that could never have said anything: it read
// the two per tenant series, and both are rendered from maps that are empty on a cell where
// nothing is queued and nothing was abandoned, so the row was pinned to "no reading" whatever the
// dispatcher was doing (CLO-204). The cell publishes its own summary now, and the deadman in it
// is what this row reads: a dispatcher that completed a pass two seconds ago is delivering,
// whether or not anybody has registered an endpoint.
//
// Null, not a row, when the cell publishes nothing: a cell with no webhook root serves the
// documented 501 and is not a system that is up or down. A status page does not list what it
// cannot read, and between this commit and the cell that carries the series there is a window
// where it cannot.
function webhookState(m: Record<string, MetricReading>): Reading | null {
  const d = webhookDispatch(m);
  if (!d) return null;
  const said =
    d.ageS > 90
      ? `The dispatcher has not completed a pass in ${formatSeconds(d.ageS)}.`
      : `The dispatcher completed a pass ${formatSeconds(d.ageS)} ago.`;
  // What it has done, when the cell says so. A give-up is a customer who never heard about an
  // event: it is reported here and never in the light, because the endpoint that refused for a
  // day is not our system being down.
  const done =
    d.delivered === null
      ? ""
      : ` ${deliveries(d.delivered)} sent since this cell started${
          d.gaveUp ? `, ${deliveries(d.gaveUp)} abandoned after the retry window` : ""
        }.`;
  return dispatchState(d) === "degraded" ? degraded(said + done) : up(said + done, null);
}

export interface StatusReport {
  generatedAt: string; // this is a live read: the moment this request ran
  surfaces: Surface[];
  metrics: Record<string, MetricReading>;
  metricsError: string | null;
}

export async function buildStatusReport(): Promise<StatusReport> {
  const [rest, feed, dashboard, docs, metricsSettled] = await Promise.all([
    probeRest(),
    probeFeed(),
    probePage("https://dashboard.clobberhq.com/", "The dashboard"),
    probePage("https://docs.clobberhq.com/", "The documentation"),
    statusMetrics()
      .then((m) => ({ ok: true as const, m }))
      .catch((err: unknown) => ({ ok: false as const, err })),
  ]);

  const metrics = metricsSettled.ok ? metricsSettled.m : {};
  const metricsError = metricsSettled.ok
    ? null
    : metricsSettled.err instanceof Error
      ? metricsSettled.err.message
      : String(metricsSettled.err);

  const webhooks = webhookState(metrics);
  const surfaces: Surface[] = [
    { key: "rest", name: "REST API", host: "api-sandbox.clobberhq.com", ...rest },
    { key: "feed", name: "WebSocket feed", host: "feed-sandbox.clobberhq.com", ...feed },
    ...(webhooks ? [{ key: "webhooks", name: "Webhook delivery", host: "us-east-1", ...webhooks }] : []),
    { key: "replication", name: "Journal replication", host: "us-east-1", ...replicationState(metrics) },
    { key: "projection", name: "Market data", host: "us-east-1", ...projectionState(metrics) },
    { key: "dashboard", name: "Dashboard", host: "dashboard.clobberhq.com", ...dashboard },
    { key: "docs", name: "Documentation", host: "docs.clobberhq.com", ...docs },
  ];

  return {
    generatedAt: new Date().toISOString(),
    surfaces,
    metrics,
    metricsError,
  };
}
