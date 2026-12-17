import type { LimitPreset } from "./limits";

// The control plane HTTP client, split out from cp.ts (which carries the
// "server-only" guard) so this module stays importable by cp.test.ts: the
// "server-only" package throws the instant it is imported outside a Server
// Component, which would break a plain node --test import. Same reason
// members.ts stays free of it (see that file's header comment). cp.ts
// re-exports everything here; nothing outside cp.ts and cp.test.ts should
// import this file directly.

export class CellError extends Error {
  status?: number;
  code?: string;
  constructor(message: string, status?: number, code?: string) {
    super(message);
    this.name = "CellError";
    this.status = status;
    this.code = code;
  }
}

export interface CellKey {
  id: string;
  secret: string;
  role: string;
  kind: string;
}

interface KeyEnvelope {
  tenant: string;
  key: CellKey;
}

const TIMEOUT_MS = 10_000;

function unwrapKey(envelope: KeyEnvelope, context: string): CellKey {
  const key = envelope?.key;
  if (!key?.id || !key?.secret) {
    throw new CellError(
      `The control plane answered ${context} without key material; refusing to continue.`,
    );
  }
  return key;
}

// cpCall is the control plane's HTTP client (CP_URL / CP_TOKEN): it also
// parses the documented error envelope ({ error: { code, message, param,
// request_id } }, controlplane/server.go's writeError) when the control
// plane, or the cell behind it, refuses a request, so a caller can read
// err.code (a 409's already_exists, a 400's invalid_request, ...) rather
// than only prose.
async function cpCall<T>(
  method: string,
  path: string,
  body?: unknown,
  timeoutMs: number = TIMEOUT_MS,
): Promise<T> {
  const base = process.env.CP_URL;
  const token = process.env.CP_TOKEN;
  if (!base || !token) {
    throw new CellError(
      "The control plane is not configured (CP_URL / CP_TOKEN).",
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
    throw new CellError(`The control plane is unreachable (${detail}).`);
  }

  if (!res.ok) {
    let message = `The control plane answered ${res.status}`;
    let code: string | undefined;
    try {
      const text = await res.text();
      let parsed: { error?: { code?: string; message?: string } } | null =
        null;
      try {
        parsed = text ? JSON.parse(text) : null;
      } catch {
        parsed = null;
      }
      if (parsed?.error?.message) {
        code = parsed.error.code;
        message = parsed.error.message;
      } else if (text) {
        message += `: ${text.slice(0, 300)}`;
      }
    } catch {
      // body unavailable, keep the status (and message) alone
    }
    throw new CellError(message, res.status, code);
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

// listRegions reads the fleet's distinct regions (GET /cp/v1/fleet), for the
// create-environment form's region picker. Sorted for a stable menu order.
export async function listRegions(): Promise<string[]> {
  const res = await cpCall<{ cells?: { region?: string }[] }>(
    "GET",
    "/cp/v1/fleet",
  );
  const regions = new Set<string>();
  for (const cell of res.cells ?? []) {
    if (cell.region) regions.add(cell.region);
  }
  return [...regions].sort();
}

export interface EnvironmentKind {
  kind: "sandbox" | "production" | "staging";
  tier: "shared" | "dedicated";
  region: string;
}

// PlacedTenant is CellKey (the key material, unchanged shape so every
// existing caller that reads key.id/key.secret/key.role/key.kind keeps
// compiling) widened with the placement response's own answer to "where did
// you actually put this": the cell id and region the control plane chose,
// which provision.ts persists on the environment row.
export interface PlacedTenant extends CellKey {
  cellId: string;
  region: string;
}

// Placing the environment (creating it on a cell, as a tenant, in the
// control plane's own vocabulary) mints its first admin key in the same
// call; that secret is shown once to the user and stored nowhere. kind
// defaults to "sandbox" (the only kind this dashboard creates today) and
// tier to "shared" unless the caller (the operator admin's provisioning
// form) asks for "dedicated"; region defaults to the fleet's first region
// when the caller has none to offer (a recreate, or a path with no picker),
// so every existing call site keeps compiling.
export async function createTenant(
  id: string,
  opts?: Partial<EnvironmentKind>,
): Promise<PlacedTenant> {
  const kind = opts?.kind ?? "sandbox";
  const tier = opts?.tier ?? "shared";
  let region = opts?.region;
  if (!region) {
    const regions = await listRegions();
    if (regions.length === 0) {
      throw new CellError(
        "The control plane has no cells in its fleet; cannot place an environment.",
      );
    }
    region = regions[0];
  }
  const res = await cpCall<{
    env_id: string;
    cell_id: string;
    region: string;
    key: CellKey;
  }>("POST", "/cp/v1/environments", { env_id: id, kind, tier, region });
  if (!res.key?.id || !res.key?.secret) {
    throw new CellError(
      "The control plane answered environment creation without key material; refusing to continue.",
    );
  }
  return { ...res.key, cellId: res.cell_id, region: res.region };
}

export async function createKey(
  cellTenantId: string,
  role: "admin" | "trading" | "read_only",
  kind: "test" | "live",
): Promise<CellKey> {
  const envelope = await cpCall<KeyEnvelope>(
    "POST",
    `/cp/v1/environments/${encodeURIComponent(cellTenantId)}/keys`,
    { role, kind },
  );
  return unwrapKey(envelope, "key creation");
}

// A publishable key (pk_test_...) for the browser: public by design, its own
// admin route because pk_ is a shape, not a role.
export async function createPublishableKey(
  cellTenantId: string,
): Promise<CellKey> {
  const envelope = await cpCall<KeyEnvelope>(
    "POST",
    `/cp/v1/environments/${encodeURIComponent(cellTenantId)}/publishable_keys`,
    {},
  );
  return unwrapKey(envelope, "publishable key creation");
}

export async function revokeKey(
  cellTenantId: string,
  keyId: string,
): Promise<void> {
  await cpCall<{ id: string; revoked: boolean }>(
    "DELETE",
    `/cp/v1/environments/${encodeURIComponent(cellTenantId)}/keys/${encodeURIComponent(keyId)}`,
  );
}

// One usage_minutes row (controlplane/usage.go's usageMinuteDTO), off GET
// /cp/v1/environments/{env}/usage. Field names are camelCased here, once, at
// this boundary; commandsByKind is dropped because usage.ts's pure helpers
// (W7-D4) do not need it yet.
export interface UsageMinuteRow {
  minute: string; // RFC3339, UTC, on the minute
  cellId: string;
  commands: number;
  refusals: number;
  engineNanos: number;
  priceLevels: number;
  restingOrders: number;
  reset: boolean;
}

// environmentUsage reads the last granularity=minute window [from, to) for tenant, per the
// card's usage endpoint (W6-B5): capped at 24h by the control plane, so the overview's "last
// hour" query is well inside it. A row the control plane never wrote (the cell did not answer
// that minute) is simply absent from the result; usage.ts treats a missing minute as a gap, not
// a zero.
export async function environmentUsage(
  tenant: string,
  from: Date,
  to: Date,
): Promise<UsageMinuteRow[]> {
  const qs = new URLSearchParams({
    from: from.toISOString(),
    to: to.toISOString(),
    granularity: "minute",
  });
  const res = await cpCall<{
    minutes?: {
      minute: string;
      cell_id: string;
      commands: number;
      refusals: number;
      engine_nanos: number;
      price_levels: number;
      resting_orders: number;
      reset: boolean;
    }[];
  }>("GET", `/cp/v1/environments/${encodeURIComponent(tenant)}/usage?${qs.toString()}`);
  return (res.minutes ?? []).map((m) => ({
    minute: m.minute,
    cellId: m.cell_id,
    commands: m.commands,
    refusals: m.refusals,
    engineNanos: m.engine_nanos,
    priceLevels: m.price_levels,
    restingOrders: m.resting_orders,
    reset: m.reset,
  }));
}

// One usage_daily row (controlplane/usage.go's usageDailyDTO), off the same
// endpoint with granularity=day. The daily rollup is what an invoice is built
// from, and it is the only read that answers "what has this environment used"
// over a window longer than the 24h the minute rows are capped at.
//
// It holds COMPLETE UTC days only: controlplane/usage.go's maybeRollUsageDaily
// rolls the most recently finished day, so today never has a row here. Callers
// say so on screen rather than presenting a partial day as a whole one.
export interface UsageDailyRow {
  day: string; // RFC3339, UTC, midnight
  commands: number;
  trades: number;
  refusals: number;
  engineNanos: number;
  maxRestingOrders: number;
  maxPriceLevels: number;
}

// environmentUsageDaily reads [from, to) at granularity=day. The control plane
// caps the range at 400 days.
export async function environmentUsageDaily(
  tenant: string,
  from: Date,
  to: Date,
): Promise<UsageDailyRow[]> {
  const qs = new URLSearchParams({
    from: from.toISOString(),
    to: to.toISOString(),
    granularity: "day",
  });
  const res = await cpCall<{
    days?: {
      day: string;
      commands: number;
      trades: number;
      refusals: number;
      engine_nanos: number;
      max_resting_orders: number;
      max_price_levels: number;
    }[];
  }>("GET", `/cp/v1/environments/${encodeURIComponent(tenant)}/usage?${qs.toString()}`);
  return (res.days ?? []).map((d) => ({
    day: d.day,
    commands: d.commands,
    trades: d.trades,
    refusals: d.refusals,
    engineNanos: d.engine_nanos,
    maxRestingOrders: d.max_resting_orders,
    maxPriceLevels: d.max_price_levels,
  }));
}

// The tenant's admission caps, off the admin tenants listing / the control
// plane's limits proxy. Shared with cp.ts's CELL_ADMIN-backed listTenants
// and tenantLimits (the same shape, on the cell's own wire).
export interface TenantLimits {
  max_markets: number;
  max_accounts: number;
  max_open_orders: number;
  max_open_orders_per_market: number;
}

// setTenantLimits swaps a tenant onto a named preset (gateway/admin.go's
// setLimits also takes four explicit caps, but this dashboard only ever
// offers the presets, per W5-D3: an explicit set is an operator decision,
// not a developer-facing one). Journaled on the cell; the caller re-reads
// tenantLimits after this to show the change.
export async function setTenantLimits(
  tenant: string,
  preset: LimitPreset,
): Promise<TenantLimits> {
  const res = await cpCall<{ tenant: string; limits: TenantLimits }>(
    "PUT",
    `/cp/v1/environments/${encodeURIComponent(tenant)}/limits`,
    { preset },
  );
  return res.limits;
}

// ---- the fleet (W7-D5, docs/BACKLOG.md; controlplane/cells.go's getFleet) ----

// FleetCapacity mirrors controlplane.Capacity (controlplane/scrape.go), camelCased at this
// boundary. null on the row that owns it means the cell has never been scraped, not a zero.
export interface FleetCapacity {
  ingressQueueDepthTotal: number;
  fsyncBatchSaturation: number;
  memoryHeadroomBytes: number;
  p99AckMsQuiet: number;
  journalSeq: number;
  shippedSeq: number;
}

// FleetCell is one row of GET /cp/v1/fleet (controlplane/cells.go's fleetCell), minus
// admin_token_ref: the control plane already zeroes that field before answering, per the card,
// so there is nothing to drop here.
export interface FleetCell {
  id: string;
  region: string;
  kind: string;
  apiUrl: string;
  routerUrl: string;
  feedUrl: string;
  tenantCount: number;
  // What placement will actually enforce (CLO-258), already resolved by the control plane: a
  // reader renders "6 of 100" without knowing that a stored 0 means the fleet default. Absent
  // for a cell somebody deliberately uncapped, which is the one case with no number to show.
  tenantCeiling?: number;
  reachable: boolean;
  scraped: boolean;
  lastScrapeAt: string | null;
  ageS: number | null;
  capacity: FleetCapacity | null;
  lastError: string;
}

interface FleetCellDTO {
  id: string;
  region: string;
  kind: string;
  api_url: string;
  router_url: string;
  feed_url: string;
  tenant_count: number;
  tenant_ceiling?: number;
  reachable?: boolean;
  scraped?: boolean;
  last_scrape_at?: string;
  age_s?: number | null;
  capacity?: {
    ingress_queue_depth_total: number;
    fsync_batch_saturation: number;
    memory_headroom_bytes: number;
    p99_ack_ms_quiet: number;
    journal_seq: number;
    shipped_seq: number;
  } | null;
  last_error?: string;
}

function fleetCellFromDTO(d: FleetCellDTO): FleetCell {
  return {
    id: d.id,
    region: d.region,
    kind: d.kind,
    apiUrl: d.api_url,
    routerUrl: d.router_url,
    feedUrl: d.feed_url,
    tenantCount: d.tenant_count,
    tenantCeiling: d.tenant_ceiling,
    reachable: d.reachable ?? false,
    scraped: d.scraped ?? false,
    lastScrapeAt: d.last_scrape_at ?? null,
    ageS: d.age_s ?? null,
    capacity: d.capacity
      ? {
          ingressQueueDepthTotal: d.capacity.ingress_queue_depth_total,
          fsyncBatchSaturation: d.capacity.fsync_batch_saturation,
          memoryHeadroomBytes: d.capacity.memory_headroom_bytes,
          p99AckMsQuiet: d.capacity.p99_ack_ms_quiet,
          journalSeq: d.capacity.journal_seq,
          shippedSeq: d.capacity.shipped_seq,
        }
      : null,
    lastError: d.last_error ?? "",
  };
}

export async function listFleet(): Promise<FleetCell[]> {
  const res = await cpCall<{ cells?: FleetCellDTO[] }>("GET", "/cp/v1/fleet");
  return (res.cells ?? []).map(fleetCellFromDTO);
}

// ---- migrations (W7-D5, docs/BACKLOG.md; controlplane/migrate.go) ----

export interface MigrationStepRow {
  step: string;
  startedAt: string | null;
  finishedAt: string | null;
  ok: boolean;
  detail: string;
}

export interface MigrationRow {
  id: string;
  env: string;
  sourceCell: string;
  targetCell: string;
  when: string;
  state: string;
  haltDurationMs: number;
  detail: string;
  createdAt: string;
  steps: MigrationStepRow[];
}

interface MigrationDTO {
  id: string;
  env: string;
  source_cell: string;
  target_cell: string;
  when: string;
  state: string;
  halt_duration_ms?: number;
  detail?: string;
  created_at: string;
  steps?: {
    step: string;
    started_at?: string;
    finished_at?: string;
    ok: boolean;
    detail?: string;
  }[];
}

function migrationFromDTO(d: MigrationDTO): MigrationRow {
  return {
    id: d.id,
    env: d.env,
    sourceCell: d.source_cell,
    targetCell: d.target_cell,
    when: d.when,
    state: d.state,
    haltDurationMs: d.halt_duration_ms ?? 0,
    detail: d.detail ?? "",
    createdAt: d.created_at,
    steps: (d.steps ?? []).map((s) => ({
      step: s.step,
      startedAt: s.started_at ?? null,
      finishedAt: s.finished_at ?? null,
      ok: s.ok,
      detail: s.detail ?? "",
    })),
  };
}

// listMigrations reads GET /cp/v1/migrations, optionally filtered to one environment.
export async function listMigrations(env?: string): Promise<MigrationRow[]> {
  const qs = env ? `?env=${encodeURIComponent(env)}` : "";
  const res = await cpCall<{ migrations?: MigrationDTO[] }>(
    "GET",
    `/cp/v1/migrations${qs}`,
  );
  return (res.migrations ?? []).map(migrationFromDTO);
}

export async function getMigration(id: string): Promise<MigrationRow> {
  const dto = await cpCall<MigrationDTO>(
    "GET",
    `/cp/v1/migrations/${encodeURIComponent(id)}`,
  );
  return migrationFromDTO(dto);
}

// createMigration runs POST /cp/v1/migrations: when "now" it answers the finished (or failed)
// row synchronously; when "window" it answers the row in state "scheduled".
export async function createMigration(
  env: string,
  targetCell: string,
  when: "now" | "window",
): Promise<MigrationRow> {
  const dto = await cpCall<MigrationDTO>("POST", "/cp/v1/migrations", {
    env,
    target_cell: targetCell,
    when,
  });
  return migrationFromDTO(dto);
}

// ---- rebalance proposals (W8-B7, docs/BACKLOG.md; being built alongside this card) ----
//
// That endpoint may not exist yet on a given control plane deployment: ProposalsUnavailableError
// is thrown in place of the ordinary CellError when the control plane answers 404, so a caller
// can render "not available yet" instead of a raw error.

export class ProposalsUnavailableError extends Error {
  constructor() {
    super("Rebalance proposals are not available yet.");
    this.name = "ProposalsUnavailableError";
  }
}

// tenant is the environment's cell tenant id (this dashboard's own vocabulary note at the top
// of cp.ts: one ENVIRONMENT is exactly one cell TENANT); targetCell is null until the rebalancer
// has chosen one. metrics is the rebalancer's own reading that justified the proposal (queue
// depth, fsync saturation, ...), opaque here: this screen shows reason, not metrics, today.
export interface RebalanceProposal {
  id: string;
  createdAt: string;
  cellId: string;
  tenant: string;
  targetCell: string | null;
  reason: string;
  metrics: Record<string, unknown> | null;
  state: string;
}

interface RebalanceProposalDTO {
  id: string;
  created_at: string;
  cell_id: string;
  tenant: string;
  target_cell: string | null;
  reason?: string;
  metrics?: Record<string, unknown>;
  state: string;
}

function proposalFromDTO(d: RebalanceProposalDTO): RebalanceProposal {
  return {
    id: d.id,
    createdAt: d.created_at,
    cellId: d.cell_id,
    tenant: d.tenant,
    targetCell: d.target_cell ?? null,
    reason: d.reason ?? "",
    metrics: d.metrics ?? null,
    state: d.state,
  };
}

async function rebalanceCall<T>(
  method: string,
  path: string,
  body?: unknown,
): Promise<T> {
  try {
    return await cpCall<T>(method, path, body);
  } catch (err) {
    if (err instanceof CellError && err.status === 404) {
      throw new ProposalsUnavailableError();
    }
    throw err;
  }
}

// listProposals reads GET /cp/v1/rebalance/proposals, optionally filtered by state
// ("proposed", "dismissed", "executed").
export async function listProposals(state?: string): Promise<RebalanceProposal[]> {
  const qs = state ? `?state=${encodeURIComponent(state)}` : "";
  const res = await rebalanceCall<{ proposals?: RebalanceProposalDTO[] }>(
    "GET",
    `/cp/v1/rebalance/proposals${qs}`,
  );
  return (res.proposals ?? []).map(proposalFromDTO);
}

// dismiss and execute carry no body: the id in the path is the whole request.
export async function dismissProposal(id: string): Promise<void> {
  await rebalanceCall<void>(
    "POST",
    `/cp/v1/rebalance/proposals/${encodeURIComponent(id)}/dismiss`,
  );
}

export async function executeProposal(id: string): Promise<void> {
  await rebalanceCall<void>(
    "POST",
    `/cp/v1/rebalance/proposals/${encodeURIComponent(id)}/execute`,
  );
}
