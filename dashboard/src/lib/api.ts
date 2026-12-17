import "server-only";
import crypto from "node:crypto";
import { API_BASE_URL } from "./types.ts";
import {
  collectPages,
  marketListQuery,
  type MarketListQuery,
  type MarketStatus,
} from "./marketQuery.ts";

// The client for the PUBLIC documented API. Every management screen in this
// dashboard goes through here with the environment's own management key: no
// private backdoor into the cell, exactly as CLAUDE.md M5.1 requires. The admin
// listener (src/lib/cell.ts) is used only to create environments and keys,
// which is control-plane work with no public equivalent yet.
//
// Errors are surfaced as they arrive: the API's own code, message, param and
// request_id, never a friendly rewrite and never a swallowed failure.

const BASE = (process.env.CELL_API_URL ?? API_BASE_URL).replace(/\/$/, "");
const TIMEOUT_MS = 10_000;

export class ApiError extends Error {
  code: string;
  status: number;
  param?: string;
  requestId?: string;

  constructor(init: {
    code: string;
    message: string;
    status: number;
    param?: string;
    requestId?: string;
  }) {
    super(init.message);
    this.name = "ApiError";
    this.code = init.code;
    this.status = init.status;
    this.param = init.param;
    this.requestId = init.requestId;
  }
}

// describeApiError renders an API failure the way a developer needs to read it:
// the machine-readable code, the message the API wrote, the offending param and
// the request id to quote in support.
export function describeApiError(err: unknown): string {
  if (err instanceof ApiError) {
    const bits = [`${err.code}: ${err.message}`];
    if (err.param) bits.push(`param ${err.param}`);
    if (err.requestId) bits.push(`request ${err.requestId}`);
    return bits.length > 1
      ? `${bits[0]} (${bits.slice(1).join(", ")})`
      : bits[0];
  }
  if (err instanceof Error) return err.message;
  return String(err);
}

interface ErrorEnvelope {
  error?: {
    code?: string;
    message?: string;
    param?: string;
    request_id?: string;
  };
}

// Options for the two things a call can need beyond method and path. noIdempotencyKey is not a
// preference: two documented POSTs REFUSE the header with invalid_request, because neither one
// journals a command the record machinery could replay (the batch, which journals one command
// per entry, and the delivery retry, which journals none and is self arbitrating). Sending it
// there is not a harmless extra, it is a 400, so the call site that hits such an endpoint says
// so here rather than every call site guessing.
interface RequestOpts {
  account?: string;
  noIdempotencyKey?: boolean;
}

async function request<T>(
  secret: string,
  method: string,
  path: string,
  body?: unknown,
  opts: RequestOpts = {},
): Promise<T> {
  const headers: Record<string, string> = {
    Authorization: `Bearer ${secret}`,
    "Content-Type": "application/json",
  };
  if (opts.account) {
    headers["Clobber-Account"] = opts.account;
  }
  // Every mutating POST carries an idempotency key, as the documented API asks
  // callers to do; a retried server action then replays instead of duplicating.
  if (method === "POST" && !opts.noIdempotencyKey) {
    headers["Idempotency-Key"] = crypto.randomUUID();
  }

  let res: Response;
  try {
    res = await fetch(`${BASE}/v1${path}`, {
      method,
      headers,
      body: body === undefined ? undefined : JSON.stringify(body),
      cache: "no-store",
      signal: AbortSignal.timeout(TIMEOUT_MS),
    });
  } catch (err) {
    const detail = err instanceof Error ? err.message : String(err);
    throw new ApiError({
      code: "unreachable",
      message: `The sandbox API at ${BASE} is unreachable (${detail}).`,
      status: 0,
    });
  }

  const text = await res.text();
  let parsed: unknown;
  if (text) {
    try {
      parsed = JSON.parse(text);
    } catch {
      parsed = undefined;
    }
  }

  if (!res.ok) {
    const envelope = (parsed ?? {}) as ErrorEnvelope;
    throw new ApiError({
      code: envelope.error?.code ?? `http_${res.status}`,
      message:
        envelope.error?.message ??
        (text ? text.slice(0, 300) : `The API answered ${res.status}.`),
      param: envelope.error?.param,
      requestId: envelope.error?.request_id,
      status: res.status,
    });
  }
  return parsed as T;
}

// The documented shapes, as gateway/endpoints.go and gateway/reads.go serialise
// them. Optional fields are the ones the gateway marks omitempty.

export interface ListEnvelope<T> {
  data: T[];
  next_cursor?: string;
}

export interface Currency {
  code: string;
  scale: number;
  name?: string;
  created_at: string;
}

export interface Market {
  id: string;
  symbol: string;
  kind: string;
  status: string;
  tick_size: string;
  lot_size: string;
  min_price: string;
  max_price: string;
  settlement_currency: string;
  base_currency?: string;
  maker_fee_bps: number;
  taker_fee_bps: number;
  created_at: string;
  metadata: Record<string, string>;
  // Set when the M5.3 circuit breaker auto-halted the market (MILESTONES.md,
  // "Circuit breaker"); empty or absent for an open market, or one an
  // operator halted by hand. See src/lib/halts.ts for the classification.
  halt_reason?: string;
}

// GET /v1/markets/{symbol} adds the top of book, plus last_price and
// volume_24h on cells with a projection; the list endpoint carries none.
export interface MarketDetail extends Market {
  best_bid?: string;
  best_ask?: string;
  last_price?: string;
  volume_24h?: string;
}

export interface Account {
  id: string;
  reference: string;
  created_at: string;
}

export interface Balance {
  currency: string;
  total: string;
  held: string;
  available: string;
}

export interface BalancesResponse {
  account: string;
  balances: Balance[];
}

export interface Position {
  market: string;
  qty: string;
  avg_price: string;
  unrealized_pnl?: string;
  currency: string;
}

export interface PositionsResponse {
  account: string;
  positions: Position[];
}

export interface LedgerRow {
  seq: number;
  market?: string;
  event: string;
  currency: string;
  delta: string;
  held_delta: string;
  total: string;
  held: string;
  available: string;
  note?: string;
  created_at: string;
}

/** The account listing (published 2026-08-16): sorted by id, cursor paginated; `reference`
 * resolves the platform's own user id to at most one row. */
export function listAccounts(
  secret: string,
  opts: { reference?: string; limit?: number; cursor?: string } = {},
) {
  const q = new URLSearchParams();
  if (opts.reference) q.set("reference", opts.reference);
  if (opts.limit) q.set("limit", String(opts.limit));
  if (opts.cursor) q.set("cursor", opts.cursor);
  const suffix = q.toString() ? `?${q.toString()}` : "";
  return request<ListEnvelope<Account>>(secret, "GET", `/accounts${suffix}`);
}

export function getPositions(secret: string, accountId: string) {
  return request<PositionsResponse>(
    secret,
    "GET",
    `/accounts/${encodeURIComponent(accountId)}/positions`,
  );
}

export function getLedger(
  secret: string,
  accountId: string,
  opts: { limit?: number; cursor?: string } = {},
) {
  const q = new URLSearchParams();
  if (opts.limit) q.set("limit", String(opts.limit));
  if (opts.cursor) q.set("cursor", opts.cursor);
  const suffix = q.toString() ? `?${q.toString()}` : "";
  return request<ListEnvelope<LedgerRow>>(
    secret,
    "GET",
    `/accounts/${encodeURIComponent(accountId)}/ledger${suffix}`,
  );
}

export function listCurrencies(secret: string) {
  return request<ListEnvelope<Currency>>(secret, "GET", "/currencies");
}

export function createCurrency(
  secret: string,
  body: { code: string; scale: number; name?: string },
) {
  return request<Currency>(secret, "POST", "/currencies", body);
}

export function listMarkets(secret: string, opts: MarketListQuery = {}) {
  return request<ListEnvelope<Market>>(
    secret,
    "GET",
    `/markets${marketListQuery(opts)}`,
  );
}

// Every market, not the first page of them. Markets are listed in symbol
// order, so a caller that needs the whole symbol space (the demo's daily turn
// needs the settled ones too, or it opens a duplicate of a symbol it cannot
// see) reads to the end rather than raising the limit and waiting for the same
// cliff further out. CLO-254.
export async function listAllMarkets(
  secret: string,
  opts: { limit?: number; status?: MarketStatus } = {},
): Promise<Market[]> {
  return collectPages<Market>(async (cursor) => {
    const page = await listMarkets(secret, { ...opts, cursor });
    return { data: page.data, next_cursor: page.next_cursor };
  });
}

export function getMarket(secret: string, symbol: string) {
  return request<MarketDetail>(
    secret,
    "GET",
    `/markets/${encodeURIComponent(symbol)}`,
  );
}

export interface CreateMarketBody {
  symbol: string;
  kind: string;
  tick_size: string;
  settlement_currency: string;
  base_currency?: string;
  lot_size?: string;
  min_price?: string;
  max_price?: string;
  maker_fee_bps?: number;
  taker_fee_bps?: number;
  // Both documented on create (docs/api-contract.md, markets): closes_at stops
  // trading by itself, metadata is the caller's own labels.
  closes_at?: string;
  metadata?: Record<string, string>;
}

export function createMarket(secret: string, body: CreateMarketBody) {
  return request<Market>(secret, "POST", "/markets", body);
}

export function patchMarketStatus(
  secret: string,
  symbol: string,
  status: string,
) {
  return request<Market>(
    secret,
    "PATCH",
    `/markets/${encodeURIComponent(symbol)}`,
    { status },
  );
}

export function resolveMarket(
  secret: string,
  symbol: string,
  body: { outcome: string },
) {
  return request<Market>(
    secret,
    "POST",
    `/markets/${encodeURIComponent(symbol)}/resolve`,
    body,
  );
}

export interface Candle {
  time: string;
  open: string;
  high: string;
  low: string;
  close: string;
  volume: string;
  trades: number;
  closed: boolean;
}

export interface CandlesResponse {
  market: string;
  interval: string;
  candles: Candle[];
}

export function getCandles(
  secret: string,
  symbol: string,
  interval: string,
  opts: { from?: string; to?: string } = {},
) {
  const q = new URLSearchParams({ interval });
  if (opts.from) q.set("from", opts.from);
  if (opts.to) q.set("to", opts.to);
  return request<CandlesResponse>(
    secret,
    "GET",
    `/markets/${encodeURIComponent(symbol)}/candles?${q.toString()}`,
  );
}

export interface Trade {
  id: string;
  price: string;
  qty: string;
  side: string;
  seq: number;
  created_at: string;
}

export function getTrades(secret: string, symbol: string, limit = 50) {
  return request<ListEnvelope<Trade>>(
    secret,
    "GET",
    `/markets/${encodeURIComponent(symbol)}/trades?limit=${limit}`,
  );
}

// GET /v1/markets/{symbol}/book: the same shape the feed's book snapshot
// carries, field for field, so one parser serves both. Levels are
// [price, qty] decimal strings, best first.
export interface BookResponse {
  symbol: string;
  seq: number;
  bids: [string, string][];
  asks: [string, string][];
  as_of: string;
}

export function getBook(secret: string, symbol: string, depth = 10) {
  return request<BookResponse>(
    secret,
    "GET",
    `/markets/${encodeURIComponent(symbol)}/book?depth=${depth}`,
  );
}

export function createAccount(secret: string, body: { reference: string }) {
  return request<Account>(secret, "POST", "/accounts", body);
}

export function creditAccount(
  secret: string,
  accountId: string,
  body: { currency: string; amount: string; reason?: string },
) {
  return request<{
    account: string;
    currency: string;
    amount: string;
    reason?: string;
    balance: Balance;
    created_at: string;
  }>(secret, "POST", `/accounts/${encodeURIComponent(accountId)}/credits`, body);
}

export interface OrderFill {
  id: string;
  price: string;
  qty: string;
  liquidity: string;
}

export interface Order {
  id: string;
  account: string;
  market: string;
  side: string;
  type: string;
  price?: string;
  qty: string;
  filled_qty: string;
  remaining_qty: string;
  avg_fill_price?: string;
  status: string;
  time_in_force: string;
  fees_paid: string;
  created_at: string;
  fills: OrderFill[];
}

export interface PlaceOrderBody {
  market: string;
  side: string;
  type: string;
  price?: string;
  qty: string;
  time_in_force?: string;
  max_slippage_bps?: number;
}

// Orders act as an account, named by the Clobber-Account header per the
// contract; the demo's order proxy is the caller.
export function placeOrder(secret: string, account: string, body: PlaceOrderBody) {
  return request<Order>(secret, "POST", "/orders", body, { account });
}

export function listOrders(
  secret: string,
  account: string,
  opts: { market?: string; status?: string; limit?: number; cursor?: string } = {},
) {
  const q = new URLSearchParams();
  if (opts.market) q.set("market", opts.market);
  if (opts.status) q.set("status", opts.status);
  if (opts.limit) q.set("limit", String(opts.limit));
  if (opts.cursor) q.set("cursor", opts.cursor);
  const suffix = q.toString() ? `?${q.toString()}` : "";
  return request<ListEnvelope<Order>>(secret, "GET", `/orders${suffix}`, undefined, { account });
}

// GET /v1/fills: the account's own side of the tape, newest first, one row per
// execution with the fee it paid and the order and trade it belongs to.
export interface Fill {
  id: string;
  trade: string;
  order: string;
  market: string;
  side: string;
  price: string;
  qty: string;
  liquidity: string;
  fee: string;
  seq: number;
  created_at: string;
}

export function listFills(
  secret: string,
  account: string,
  opts: { market?: string; order?: string; limit?: number; cursor?: string; since?: string } = {},
) {
  const q = new URLSearchParams();
  if (opts.market) q.set("market", opts.market);
  if (opts.order) q.set("order", opts.order);
  if (opts.since) q.set("since", opts.since);
  if (opts.limit) q.set("limit", String(opts.limit));
  if (opts.cursor) q.set("cursor", opts.cursor);
  const suffix = q.toString() ? `?${q.toString()}` : "";
  return request<ListEnvelope<Fill>>(secret, "GET", `/fills${suffix}`, undefined, { account });
}

export function cancelOrder(secret: string, account: string, orderId: string) {
  return request<Order>(
    secret,
    "DELETE",
    `/orders/${encodeURIComponent(orderId)}`,
    undefined,
    { account },
  );
}

export function getBalances(secret: string, accountId: string) {
  return request<BalancesResponse>(
    secret,
    "GET",
    `/accounts/${encodeURIComponent(accountId)}/balances`,
  );
}

// Webhooks: the registration surface the contract publishes, plus the delivery listing
// (CLO-217) that answers "was it ever sent". The secret comes back once, on create.
export interface Webhook {
  id: string;
  url: string;
  events: string[];
  // enabled, suspended (the cell stopped queueing for it) or disabled (deleted).
  status: string;
  description?: string;
  secret?: string;
  created_at: string;
  suspended_at?: string;
  suspended_reason?: string;
  dropped_events?: number;
}

export interface WebhookDelivery {
  event: string;
  type: string;
  status: string;
  attempts: number;
  created_at: string;
  next_attempt?: string;
  delivered_at?: string;
  // What the endpoint answered on the last attempt that reached it. last_status is null while
  // nothing has been attempted and 0 when the request never got a response, in which case
  // last_error carries the failure. last_body is the first 512 bytes the endpoint wrote back.
  last_status?: number | null;
  last_duration_ms?: number | null;
  last_error?: string;
  last_body?: string;
}

export function listWebhooks(secret: string) {
  return request<ListEnvelope<Webhook>>(secret, "GET", "/webhooks");
}

export function createWebhook(
  secret: string,
  body: { url: string; events: string[]; description?: string },
) {
  return request<Webhook>(secret, "POST", "/webhooks", body);
}

export function deleteWebhook(secret: string, id: string) {
  return request<Webhook>(secret, "DELETE", `/webhooks/${encodeURIComponent(id)}`);
}

// Putting a suspended endpoint back in service. Idempotent, so the button needs no state
// machine of its own: the answer is the registration as it now stands.
export function resumeWebhook(secret: string, id: string) {
  return request<Webhook>(secret, "POST", `/webhooks/${encodeURIComponent(id)}/resume`);
}

// One delivery by its event id. The listing is ordered newest first, so a row queued yesterday
// is pages deep: this is how the panel follows the delivery somebody just resent without walking
// anything. Answers 404 when the registration or the delivery is not this environment's.
export function getWebhookDelivery(secret: string, id: string, event: string) {
  return request<WebhookDelivery>(
    secret,
    "GET",
    `/webhooks/${encodeURIComponent(id)}/deliveries/${encodeURIComponent(event)}`,
  );
}

// Sending one finished delivery again (CLO-267). Admin only, no body, and the answer is the
// delivery in its new state. A delivery that is already pending answers 400: the API arbitrates
// that, not this client.
//
// No Idempotency-Key, and the endpoint refuses one rather than ignoring it: it journals no
// command, so there is nothing to record against a key, and a second call is answered by the
// row's own state ("already pending"). The blanket key this client puts on every other POST is
// what made the Resend button answer invalid_request for its whole life.
export function retryWebhookDelivery(secret: string, id: string, event: string) {
  return request<WebhookDelivery>(
    secret,
    "POST",
    `/webhooks/${encodeURIComponent(id)}/deliveries/${encodeURIComponent(event)}/retry`,
    undefined,
    { noIdempotencyKey: true },
  );
}

// The delivery listing takes every filter the contract publishes: status and since to narrow,
// cursor and limit to walk. The cursor is opaque and belongs to the API, so it is passed back
// exactly as next_cursor handed it over, never parsed here.
export function listWebhookDeliveries(
  secret: string,
  id: string,
  opts: { limit?: number; status?: string; since?: string; cursor?: string } = {},
) {
  const q = new URLSearchParams();
  if (opts.limit) q.set("limit", String(opts.limit));
  if (opts.status) q.set("status", opts.status);
  if (opts.since) q.set("since", opts.since);
  if (opts.cursor) q.set("cursor", opts.cursor);
  const suffix = q.toString() ? `?${q.toString()}` : "";
  return request<ListEnvelope<WebhookDelivery>>(
    secret,
    "GET",
    `/webhooks/${encodeURIComponent(id)}/deliveries${suffix}`,
  );
}
