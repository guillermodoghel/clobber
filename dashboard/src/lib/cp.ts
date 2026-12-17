import "server-only";

// The control plane and cell admin API client. Server-side only: CP_URL,
// CP_TOKEN, CELL_ADMIN_URL and CELL_ADMIN_TOKEN are read here at call time
// and never reach the client bundle.
//
// Vocabulary: this file is the mapping point. One dashboard ENVIRONMENT is
// exactly one cell TENANT, and "tenant" is allowed to appear here because it is
// the cell's own word in its own admin paths (/admin/v1/tenants/...) and in
// the control plane's environment id, which is that same tenant id. Nowhere
// else in this dashboard, and never in anything a user reads.
//
// W6-D2 (P3, docs/BACKLOG.md): every admin call that touches placement,
// keys or limits goes through the control plane (CP_URL / CP_TOKEN),
// never straight to a cell (controlplane/server.go, placement.go, keys.go).
// That client (CellError, CellKey, listRegions, createTenant, createKey,
// createPublishableKey, revokeKey, setTenantLimits) lives in ./cp-client.ts
// and is re-exported below; it is split out only so cp.test.ts can import it
// without tripping the "server-only" guard (see that file's header comment).
//
//   POST   /cp/v1/environments               { env_id, kind, tier, region }
//     201  { env_id, cell_id, region, key: { id, secret, role, kind } }
//   GET    /cp/v1/fleet
//     200  { cells: [ { id, region, kind, reachable, ... } ] }
//   POST   /cp/v1/environments/{env}/keys              { role, kind }
//     201  { tenant, key: { id, secret, role, kind } }   secret shown once
//   DELETE /cp/v1/environments/{env}/keys/{id}
//     200  { id, revoked: true }
//   POST   /cp/v1/environments/{env}/publishable_keys   {}
//     201  { tenant, key: { id, secret, role, kind } }
//   PUT    /cp/v1/environments/{env}/limits             { preset }
//     200  { tenant, limits }
//   GET    /cp/v1/environments/{env}/usage?from&to&granularity=minute|day  (W7-D4)
//     200  { env_id, granularity, minutes: [ { minute, commands, refusals, ... } ] }
//     200  { env_id, granularity, days:    [ { day, commands, refusals, engine_nanos, ... } ] }
//
// Every one of the above forwards the cell's own response and error body
// verbatim (controlplane/keys.go's forwardJSON), so a refusal from the cell
// (say, a 409) surfaces here with the same code the cell answered.
//
// CELL_ADMIN_URL / CELL_ADMIN_TOKEN stay only for the staff-only operator
// reads below that go straight at one cell (the tape, the cell snapshot, per
// tenant /metrics) until a usage endpoint lands on the control plane
// (docs/BACKLOG.md, wave 6): tenantMetrics, listTenants, tenantLimits,
// cellHealth, cellSnapshot, readTape. Optional per README/.env.example.

export {
  CellError,
  createKey,
  createMigration,
  createPublishableKey,
  createTenant,
  dismissProposal,
  environmentUsage,
  environmentUsageDaily,
  executeProposal,
  getMigration,
  listFleet,
  listMigrations,
  listProposals,
  listRegions,
  ProposalsUnavailableError,
  revokeKey,
  setTenantLimits,
  type CellKey,
  type EnvironmentKind,
  type FleetCapacity,
  type FleetCell,
  type MigrationRow,
  type MigrationStepRow,
  type PlacedTenant,
  type RebalanceProposal,
  type TenantLimits,
  type UsageDailyRow,
  type UsageMinuteRow,
} from "./cp-client";
import { CellError, type TenantLimits } from "./cp-client";
import { parseMetricByKind, type KindCount } from "./promMetrics";

const TIMEOUT_MS = 10_000;

async function call<T>(
  method: string,
  path: string,
  body?: unknown,
  timeoutMs: number = TIMEOUT_MS,
): Promise<T> {
  const base = process.env.CELL_ADMIN_URL;
  const token = process.env.CELL_ADMIN_TOKEN;
  if (!base || !token) {
    throw new CellError(
      "The cell admin API is not configured (CELL_ADMIN_URL / CELL_ADMIN_TOKEN).",
    );
  }

  let res: Response;
  try {
    res = await fetch(base.replace(/\/$/, "") + path, {
      method,
      headers: {
        Authorization: `Bearer ${token}`,
        "Content-Type": "application/json",
      },
      body: body === undefined ? undefined : JSON.stringify(body),
      cache: "no-store",
      signal: AbortSignal.timeout(timeoutMs),
    });
  } catch (err) {
    const detail = err instanceof Error ? err.message : String(err);
    throw new CellError(`The sandbox cell is unreachable (${detail}).`);
  }

  if (!res.ok) {
    let detail = "";
    try {
      const text = await res.text();
      detail = text.slice(0, 300);
    } catch {
      // body unavailable, keep the status alone
    }
    throw new CellError(
      `The sandbox cell answered ${res.status}${detail ? `: ${detail}` : ""}`,
      res.status,
    );
  }

  if (res.status === 204) {
    return undefined as T;
  }
  try {
    return (await res.json()) as T;
  } catch {
    return undefined as T;
  }
}

// The environment overview's numbers, parsed off the cell's own /metrics (Prometheus text on
// the admin listener) with two scrapes bracketing a short window so rates are real rates.
export interface TenantMetrics {
  commandsTotal: number;
  commandsPerSecond: number;
  refusalsTotal: number;
  refusalRate: number; // refusals over commands, lifetime
  restingOrders: number;
  priceLevels: number;
  engineSeconds: number;
  wsConnections: number; // cell-wide: the feed does not split by tenant yet
  // Per kind delta over the same two-scrape window commandsPerSecond uses
  // (CLO-118): how much of the rate above is place_order against
  // cancel_all against everything else, read off the counter's own kind
  // label rather than collapsed like parseMetric sums it.
  commandsByKind: KindCount[];
}

// One tenant can own several lines of the same metric: commands and engine seconds split
// by command kind, refusals by error code. So match the tenant label exactly, tolerate any
// labels that follow it, and add the lines up. The closing quote is part of the prefix,
// which is what keeps tenant "ten_a" from also matching tenant "ten_abc".
function parseMetric(text: string, name: string, tenant?: string): number {
  if (!tenant) {
    for (const line of text.split("\n")) {
      if (line.startsWith(name + " ")) {
        const v = Number(line.slice(name.length + 1));
        if (!Number.isNaN(v)) return v;
      }
    }
    return 0;
  }
  const prefix = `${name}{tenant="${tenant}"`;
  let total = 0;
  for (const line of text.split("\n")) {
    if (!line.startsWith(prefix)) continue;
    const next = line[prefix.length];
    if (next !== "}" && next !== ",") continue;
    const space = line.lastIndexOf(" ");
    if (space < 0) continue;
    const v = Number(line.slice(space + 1));
    if (!Number.isNaN(v)) total += v;
  }
  return total;
}

export async function tenantMetrics(tenant: string): Promise<TenantMetrics> {
  const first = await scrapeText();
  await new Promise((r) => setTimeout(r, 800));
  const second = await scrapeText();

  const commandsTotal = parseMetric(second, "clobber_commands_total", tenant);
  const dCommands =
    commandsTotal - parseMetric(first, "clobber_commands_total", tenant);
  const refusalsTotal = parseMetric(second, "clobber_refusals_total", tenant);

  const firstByKind = new Map(
    parseMetricByKind(first, "clobber_commands_total", tenant).map((k) => [
      k.kind,
      k.count,
    ]),
  );
  const commandsByKind: KindCount[] = parseMetricByKind(
    second,
    "clobber_commands_total",
    tenant,
  ).map((k) => ({
    kind: k.kind,
    count: Math.max(0, k.count - (firstByKind.get(k.kind) ?? k.count)),
  }));

  return {
    commandsTotal,
    commandsPerSecond: Math.max(0, dCommands / 0.8),
    refusalsTotal,
    refusalRate: commandsTotal > 0 ? refusalsTotal / commandsTotal : 0,
    restingOrders: parseMetric(second, "clobber_resting_orders", tenant),
    priceLevels: parseMetric(second, "clobber_price_levels", tenant),
    engineSeconds: parseMetric(second, "clobber_engine_seconds_total", tenant),
    wsConnections: parseMetric(second, "clobber_ws_connections"),
    commandsByKind,
  };
}

async function scrapeText(): Promise<string> {
  const base = process.env.CELL_ADMIN_URL;
  const token = process.env.CELL_ADMIN_TOKEN;
  if (!base || !token) {
    throw new CellError(
      "The cell admin API is not configured (CELL_ADMIN_URL / CELL_ADMIN_TOKEN).",
    );
  }
  const res = await fetch(base.replace(/\/$/, "") + "/metrics", {
    headers: { Authorization: `Bearer ${token}` },
    cache: "no-store",
    signal: AbortSignal.timeout(TIMEOUT_MS),
  });
  if (!res.ok) {
    throw new CellError(`The cell's metrics answered ${res.status}.`);
  }
  return res.text();
}

export interface CellTenantRow {
  id: string;
  limits: TenantLimits | null;
}

// The cell's own answer to "what do you hold": every tenant with its caps, the
// reconciliation source the admin tenants screen joins against.
export async function listTenants(): Promise<CellTenantRow[]> {
  const res = await call<{
    data?: { id?: string; tenant?: string; limits?: TenantLimits }[];
  }>("GET", "/admin/v1/tenants");
  return (res.data ?? []).flatMap((row) => {
    const id = row.id ?? row.tenant;
    return id ? [{ id, limits: row.limits ?? null }] : [];
  });
}

export async function tenantLimits(tenant: string): Promise<TenantLimits | null> {
  for (const row of await listTenants()) {
    if (row.id === tenant) return row.limits;
  }
  return null;
}

// The /healthz answer. It lives outside the operator token on purpose, and it
// answers 503 with the same body when a subsystem fails, so both statuses parse.
export interface CellHealth {
  status: string;
  engine: boolean;
  journal: boolean;
  uptime_s: number;
}

export async function cellHealth(): Promise<CellHealth> {
  const base = process.env.CELL_ADMIN_URL;
  if (!base) {
    throw new CellError("The cell admin API is not configured (CELL_ADMIN_URL).");
  }
  let res: Response;
  try {
    res = await fetch(base.replace(/\/$/, "") + "/healthz", {
      cache: "no-store",
      signal: AbortSignal.timeout(TIMEOUT_MS),
    });
  } catch (err) {
    const detail = err instanceof Error ? err.message : String(err);
    throw new CellError(`The sandbox cell is unreachable (${detail}).`);
  }
  if (res.status !== 200 && res.status !== 503) {
    throw new CellError(`The cell's health answered ${res.status}.`, res.status);
  }
  return (await res.json()) as CellHealth;
}

// The admin overview's whole reading in one pass: every tenant's counters plus
// the cell-wide and process numbers, from two scrapes bracketing a short window
// so the rates and the CPU utilization are measured, not derived from lifetimes.
export interface TenantStats {
  commandsTotal: number;
  commandsPerSecond: number;
  refusalsTotal: number;
  restingOrders: number;
  priceLevels: number;
  engineSeconds: number;
}

export interface CellSnapshot {
  tenants: Record<string, TenantStats>;
  journalSeq: number;
  wsConnections: number;
  commandsTotal: number;
  commandsPerSecond: number;
  // Lifetime ack latency off the histogram: the average, and the bucket bound
  // that covers 99% of acks (an upper estimate, the honest reading of buckets).
  ackAvgMs: number | null;
  ackP99Ms: number | null;
  // The process and host gauges. Null means the running clobberd does not
  // expose the gauge yet (they shipped 2026-08-18); the screen says so instead
  // of showing a zero.
  cpuPercent: number | null;
  rssBytes: number | null;
  heapBytes: number | null;
  goroutines: number | null;
  hostMemTotalBytes: number | null;
  hostMemAvailableBytes: number | null;
  swapTotalBytes: number | null;
  swapFreeBytes: number | null;
  load1: number | null;
  // The cell's own metrics export (gateway/metricspush.go). Null means the running
  // clobberd has no CLOBBER_NEWRELIC_LICENSE_KEY; 0 means configured but no push
  // accepted yet; otherwise the unix time of the last accepted push.
  metricsLastPushUnix: number | null;
  metricsPushFailures: number | null;
}

interface Exposition {
  plain: Map<string, number>;
  byTenant: Map<string, Map<string, number>>;
  ackBuckets: { le: number; cum: number }[];
}

// One pass over the exposition text into lookups. Only the two label shapes the
// cell emits exist: {tenant="..."} and the histogram's {le="..."}.
function parseExposition(text: string): Exposition {
  const plain = new Map<string, number>();
  const byTenant = new Map<string, Map<string, number>>();
  const ackBuckets: { le: number; cum: number }[] = [];
  for (const line of text.split("\n")) {
    if (!line || line.startsWith("#")) continue;
    const space = line.lastIndexOf(" ");
    if (space < 0) continue;
    const value = Number(line.slice(space + 1));
    if (Number.isNaN(value)) continue;
    const name = line.slice(0, space);
    // Anchor the tenant capture so a greedy match cannot swallow the labels that follow
    // it, and allow those labels through: commands and engine seconds split by command
    // kind, refusals by error code. Several lines then roll up to one tenant, so add
    // rather than overwrite. Gauges still emit one line per tenant, where a sum of one
    // term is the value itself, so this stays correct for them.
    const tenantMatch = name.match(/^([a-z_]+)\{tenant="([^"]*)"(?:,[^}]*)?\}$/);
    if (tenantMatch) {
      let m = byTenant.get(tenantMatch[1]);
      if (!m) byTenant.set(tenantMatch[1], (m = new Map()));
      m.set(tenantMatch[2], (m.get(tenantMatch[2]) ?? 0) + value);
      continue;
    }
    const leMatch = name.match(/^clobber_ack_seconds_bucket\{le="(.*)"\}$/);
    if (leMatch) {
      const le = leMatch[1] === "+Inf" ? Infinity : Number(leMatch[1]);
      ackBuckets.push({ le, cum: value });
      continue;
    }
    if (!name.includes("{")) plain.set(name, value);
  }
  return { plain, byTenant, ackBuckets };
}

// cellCommandsTotal is one scrape and one number: every tenant's lifetime
// commands, summed. The admin's live throughput tile (LiveThroughput) polls it
// every few seconds and takes the rate between its own polls, because the
// cell's traffic arrives in bursts (the bots requote every few seconds) and
// cellSnapshot's 800 ms window below lands between two of them more often
// than not: on 2026-09-27 it read 0.0 over a cell doing about 9 a second.
export async function cellCommandsTotal(): Promise<number> {
  const { byTenant } = parseExposition(await scrapeText());
  let total = 0;
  for (const v of (byTenant.get("clobber_commands_total") ?? new Map()).values()) {
    total += v;
  }
  return total;
}

const SNAPSHOT_WINDOW_MS = 800;

export async function cellSnapshot(): Promise<CellSnapshot> {
  const first = parseExposition(await scrapeText());
  await new Promise((r) => setTimeout(r, SNAPSHOT_WINDOW_MS));
  const second = parseExposition(await scrapeText());
  const windowS = SNAPSHOT_WINDOW_MS / 1000;

  const tenants: Record<string, TenantStats> = {};
  let commandsTotal = 0;
  let dCommands = 0;
  const commands = second.byTenant.get("clobber_commands_total") ?? new Map();
  for (const [tenant, total] of commands) {
    const before =
      first.byTenant.get("clobber_commands_total")?.get(tenant) ?? total;
    commandsTotal += total;
    dCommands += total - before;
    tenants[tenant] = {
      commandsTotal: total,
      commandsPerSecond: Math.max(0, (total - before) / windowS),
      refusalsTotal:
        second.byTenant.get("clobber_refusals_total")?.get(tenant) ?? 0,
      restingOrders:
        second.byTenant.get("clobber_resting_orders")?.get(tenant) ?? 0,
      priceLevels:
        second.byTenant.get("clobber_price_levels")?.get(tenant) ?? 0,
      engineSeconds:
        second.byTenant.get("clobber_engine_seconds_total")?.get(tenant) ?? 0,
    };
  }

  const ackN = second.plain.get("clobber_ack_seconds_count") ?? 0;
  const ackSum = second.plain.get("clobber_ack_seconds_sum") ?? 0;
  let ackP99Ms: number | null = null;
  if (ackN > 0) {
    for (const b of second.ackBuckets) {
      if (b.cum >= ackN * 0.99) {
        ackP99Ms = b.le === Infinity ? null : b.le * 1000;
        break;
      }
    }
  }

  const gauge = (name: string): number | null => second.plain.get(name) ?? null;
  const cpuNow = second.plain.get("clobber_process_cpu_seconds");
  const cpuBefore = first.plain.get("clobber_process_cpu_seconds");
  const cpuPercent =
    cpuNow !== undefined && cpuBefore !== undefined
      ? Math.max(0, ((cpuNow - cpuBefore) / windowS) * 100)
      : null;

  return {
    tenants,
    journalSeq: second.plain.get("clobber_journal_seq") ?? 0,
    wsConnections: second.plain.get("clobber_ws_connections") ?? 0,
    commandsTotal,
    commandsPerSecond: Math.max(0, dCommands / windowS),
    ackAvgMs: ackN > 0 ? (ackSum / ackN) * 1000 : null,
    ackP99Ms,
    cpuPercent,
    rssBytes: gauge("clobber_process_rss_bytes"),
    heapBytes: gauge("clobber_process_heap_bytes"),
    goroutines: gauge("clobber_process_goroutines"),
    hostMemTotalBytes: gauge("clobber_host_memory_total_bytes"),
    hostMemAvailableBytes: gauge("clobber_host_memory_available_bytes"),
    swapTotalBytes: gauge("clobber_host_swap_total_bytes"),
    swapFreeBytes: gauge("clobber_host_swap_free_bytes"),
    load1: gauge("clobber_host_load1"),
    metricsLastPushUnix: gauge("clobber_newrelic_last_push_unix"),
    metricsPushFailures: gauge("clobber_newrelic_push_failures"),
  };
}

// ---- the journal read side ----

// One journaled command as the cell's tape renders it: integers in the engine's
// own units, decimal rendering is the edge's job. idem_key and request_hash are
// present exactly when the request carried an Idempotency-Key.
export interface TapeRecord {
  seq: number;
  tenant: string;
  issued_at: string;
  issued_at_ns?: number;
  id: string;
  idem_key?: string;
  request_hash?: string;
  kind: string;
  body: Record<string, unknown>;
}

export interface TapePage {
  data: TapeRecord[];
  source?: string;
  epoch?: number;
  next_cursor?: string;
  next_from?: number;
  resume_before?: number;
  exhausted: boolean;
  scanned: number;
}

// TAPE_TIMEOUT_MS is longer than the ordinary call's: a cold read of the
// bucket (a time seek into an epoch the cell has not listed yet) is several
// seconds of ranged reads, and cutting it at ten seconds leaves nothing cached
// for the retry. The route declares a matching maxDuration.
export const TAPE_TIMEOUT_MS = 45_000;

// readTape pages the cell's command log through the admin surface. The caller
// owns the query (positioning, filters); this only carries it.
export async function readTape(params: URLSearchParams): Promise<TapePage> {
  return call<TapePage>(
    "GET",
    `/admin/v1/journal/commands?${params.toString()}`,
    undefined,
    TAPE_TIMEOUT_MS,
  );
}
