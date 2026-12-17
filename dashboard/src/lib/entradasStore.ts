import "server-only";
import crypto from "node:crypto";
import {
  ApiError,
  cancelOrder,
  createAccount,
  createCurrency,
  createMarket,
  creditAccount,
  getBalances,
  listAccounts,
  listAllMarkets,
  listFills,
  listOrders,
  placeOrder,
  type Order,
  type PlaceOrderBody,
} from "./api";
import { createTenant, setTenantLimits } from "./cp-client";
import { decryptSecret, encryptSecret } from "./crypto";
import { db } from "./db";
import {
  ARTIST,
  DEMO_MARKET,
  HOUSE_NAME,
  HOUSE_REF,
  MAX_PER_ORDER,
  QUOTE,
  ROYALTY,
  SECTION,
  TOUR,
  VENUE_NAME,
  fanName,
  formatUsd,
  houseTiers,
  validQty,
  windowSlots,
  type ActorKind,
  type Section,
  type Slot,
} from "./entradas";
import { nextMark, pageReachedStart, pruneHot, readFrom, tradeLines, type FillKind, type SeenFill } from "./reservasSync";

// The IO half of the concert tickets demo (CLO-289; the pure half is
// ./entradas). It is the reservations demo's store (reservasStore.ts) cut to a
// box office that only sells, with a quantity on every order: the tick route
// (the LAN box's cron) provisions the environment and keeps the window of
// shows open, the order route acts for a visitor, the state route reads the
// database and, when it is stale, syncs it from the cell first. The crowd is
// the sandbox fleet in flow mode, trading through the public API with its own
// accounts (cmd/clobbersim/flow.go); the trade classification and the sync's
// cursors are the reservations demo's, shared from ./reservasSync.
//
// The environment is its own, env_entradas: the demo's market maker quotes
// every open market of env_demo, and the reservations demo's crowd would buy
// tickets with money meant for tables.

export const ENTRADAS_ENV = process.env.ENTRADAS_ENV_ID ?? "env_entradas";
const CONFIG_ID = "main";
const VISITOR_USD = "10000";
const CREATES_PER_RUN = 12;
const OPEN_LEAD_MS = 30 * 60_000; // a show this close to closing is not worth opening

// ---------- the environment and its key ----------

let keyCache: string | null = null;

export async function adminKey(): Promise<string | null> {
  if (keyCache) return keyCache;
  const sql = await db();
  const [row] = await sql<{ env_id: string; admin_key_encrypted: string }[]>`
    select env_id, admin_key_encrypted from entradas_config where id = ${CONFIG_ID}`;
  if (!row) return null;
  keyCache = decryptSecret(row.admin_key_encrypted, row.env_id);
  return keyCache;
}

// provision places env_entradas on a cell through the control plane (the same
// call a signed in user's "create environment" makes), lifts it onto the basic
// caps (a sandbox holds 20 markets and the window is 60), and keeps its admin
// key encrypted. The secret is returned once, on the call that created it, for
// the operator's own copy; every later call answers created: false.
export async function provision(): Promise<{ created: boolean; secret?: string; log: string[] }> {
  const log: string[] = [];
  if (await adminKey()) return { created: false, log: ["already provisioned"] };
  const placed = await createTenant(ENTRADAS_ENV, { kind: "sandbox" });
  log.push(`environment ${ENTRADAS_ENV} placed on ${placed.cellId}`);
  try {
    await setTenantLimits(ENTRADAS_ENV, "basic");
    log.push("limits: basic");
  } catch (err) {
    log.push("limits not raised: " + (err instanceof Error ? err.message : String(err)));
  }
  const sql = await db();
  await sql`
    insert into entradas_config (id, env_id, admin_key_encrypted)
    values (${CONFIG_ID}, ${ENTRADAS_ENV}, ${encryptSecret(placed.secret, ENTRADAS_ENV)})
    on conflict (id) do nothing`;
  keyCache = placed.secret;
  return { created: true, secret: placed.secret, log };
}

export async function raiseLimits(preset: "basic" | "pro"): Promise<string> {
  const l = await setTenantLimits(ENTRADAS_ENV, preset);
  return `limits: ${preset}, max_markets ${l.max_markets}`;
}

// ---------- accounts ----------

// Who is who in the environment: the box office, the visitors (reference
// fan:..., which is also how an agent's account is made, and entradas_agents
// names those) and every other account, which is the sandbox fleet's crowd and
// gets a fan's name from its id.
interface Actors {
  house: string;
  fleet: string[];
  visitors: Set<string>;
  byId: Map<string, { name: string; kind: ActorKind }>;
}
let actorsCache: { at: number; actors: Actors } | null = null;
const ACTORS_TTL_MS = 5 * 60_000;
const ACTORS_MIN_REFRESH_MS = 30_000;

async function listAllAccounts(key: string) {
  const out: { id: string; reference: string }[] = [];
  let cursor: string | undefined;
  for (let i = 0; i < 50; i++) {
    const page = await listAccounts(key, { limit: 200, cursor });
    out.push(...page.data);
    if (!page.next_cursor) break;
    cursor = page.next_cursor;
  }
  return out;
}

async function actors(key: string, opts: { ensure?: boolean; refresh?: boolean } = {}): Promise<Actors> {
  const age = actorsCache ? Date.now() - actorsCache.at : Infinity;
  if (actorsCache && !opts.ensure && age < ACTORS_TTL_MS && !(opts.refresh && age >= ACTORS_MIN_REFRESH_MS)) {
    return actorsCache.actors;
  }
  const all = await listAllAccounts(key);
  const byRef = new Map(all.map((a) => [a.reference, a.id]));
  if (opts.ensure) {
    try {
      await createCurrency(key, { code: QUOTE, scale: 0, name: "US dollar (demo)" });
    } catch {
      // already configured
    }
    if (!byRef.has(HOUSE_REF)) {
      const acct = await createAccount(key, { reference: HOUSE_REF });
      byRef.set(HOUSE_REF, acct.id);
    }
  }
  const house = byRef.get(HOUSE_REF);
  if (!house) throw new Error("the box office account does not exist yet; the tick has not run");
  const byId = new Map<string, { name: string; kind: ActorKind }>();
  byId.set(house, { name: HOUSE_NAME, kind: "house" });
  const visitors = new Set<string>();
  const fleet: string[] = [];
  for (const acct of all) {
    if (acct.id === house) continue;
    if (acct.reference.startsWith("fan:")) visitors.add(acct.id);
    else fleet.push(acct.id);
  }
  const sql = await db();
  const agents = await sql<{ name: string; account: string }[]>`select name, account from entradas_agents`;
  for (const g of agents) byId.set(g.account, { name: g.name, kind: "agent" });
  const result = { house, fleet, visitors, byId };
  actorsCache = { at: Date.now(), actors: result };
  return result;
}

function knows(a: Actors, account: string): boolean {
  return a.byId.has(account) || a.visitors.has(account) || a.fleet.includes(account);
}

function whoIs(a: Actors, account: string | null): { name: string; kind: ActorKind } {
  if (!account) return { name: "Web fan", kind: "guest" };
  const known = a.byId.get(account);
  if (known) return known;
  if (a.visitors.has(account)) return { name: "Web fan", kind: "guest" };
  return { name: fanName(account), kind: "fan" };
}

// ---------- the book snapshot ----------

export interface RestingOrder {
  id: string;
  side: "buy" | "sell";
  price: number;
  qty: number; // remaining
  account: string;
  name: string;
  kind: ActorKind;
  at: string;
}

interface MarketRow {
  symbol: string;
  face: string;
  cap: string;
  closes_at: Date;
  orders: RestingOrder[];
  swept: boolean;
}

function resting(a: Actors, o: Order): RestingOrder {
  const w = whoIs(a, o.account);
  return {
    id: o.id,
    side: o.side === "buy" ? "buy" : "sell",
    price: Number(o.price ?? 0),
    qty: Number(o.remaining_qty),
    account: o.account,
    name: w.name,
    kind: w.kind,
    at: o.created_at,
  };
}

function isOpen(o: Order): boolean {
  return Number(o.remaining_qty) > 0 && (o.status === "open" || o.status === "partially_filled");
}

// refresh reads the open orders of one market right after this page wrote to
// it, so the writer sees its own order at once instead of at the next sync.
// GET /v1/orders reads the projection, which trails the engine, so the writer
// says what it already knows: the order it just rested, the one it cancelled.
const GONE_TTL_MS = 60_000;

async function refresh(
  key: string,
  a: Actors,
  symbol: string,
  known: { gone?: string[]; added?: RestingOrder } = {},
): Promise<RestingOrder[]> {
  const sql = await db();
  const now = Date.now();
  const [row] = await sql<{ gone: { id: string; at: number }[] }[]>`
    select gone from entradas_markets where symbol = ${symbol}`;
  const gone = [...(row?.gone ?? []).filter((g) => now - g.at < GONE_TTL_MS), ...(known.gone ?? []).map((id) => ({ id, at: now }))];
  const goneIds = new Set(gone.map((g) => g.id));
  const page = await listOrders(key, "", { market: symbol, status: "open", limit: 200 });
  const orders = page.data.filter(isOpen).map((o) => resting(a, o)).filter((o) => !goneIds.has(o.id));
  if (known.added && !orders.some((o) => o.id === known.added!.id)) orders.push(known.added);
  await sql`update entradas_markets set orders = ${sql.json(orders as never)}, gone = ${sql.json(gone as never)},
    updated_at = now() where symbol = ${symbol}`;
  return orders;
}

async function rowsFor(symbols: string[]): Promise<Map<string, MarketRow>> {
  if (symbols.length === 0) return new Map();
  const sql = await db();
  const rows = await sql<MarketRow[]>`
    select symbol, face, cap, closes_at, orders, swept from entradas_markets where symbol in ${sql(symbols)}`;
  return new Map(rows.map((r) => [r.symbol, r]));
}

// ---------- the sync from the cell ----------

// The same sync as the reservations demo's (reservasStore.ts, syncFromCell):
// throttled to one every SYNC_EVERY_MS, driven by page reads, one at a time
// under a transaction scoped advisory try-lock, the whole open book every
// RECONCILE_EVERY_MS and the fills and new orders in between. The difference
// is the quantity: a box office tier is one order of many tickets, so between
// reconciles a fill takes its quantity off the maker's order instead of
// removing it, and only for a trade the tape did not have yet (the read
// overlaps the last one by a minute, and a decrement is not idempotent).
const SYNC_EVERY_MS = 5_000;
const RECONCILE_EVERY_MS = 30_000;
const FILL_PAGES_MAX = 5;
const ORDER_PAGES_MAX = 5;
const OPEN_PAGES_MAX = 40;
const READ_CONCURRENCY = 6;
const SYNC_LOCK = 7412990329;

const lastBook = new Map<string, string>();

async function mapLimit<T, R>(items: T[], n: number, fn: (t: T) => Promise<R>): Promise<R[]> {
  const out: R[] = new Array(items.length);
  let next = 0;
  await Promise.all(
    Array.from({ length: Math.min(n, items.length) }, async () => {
      while (next < items.length) {
        const i = next++;
        out[i] = await fn(items[i]);
      }
    }),
  );
  return out;
}

async function allOpenOrders(key: string, account = ""): Promise<Order[]> {
  const out: Order[] = [];
  let cursor: string | undefined;
  for (let i = 0; i < OPEN_PAGES_MAX; i++) {
    const page = await listOrders(key, account, { status: "open", limit: 200, cursor });
    out.push(...page.data);
    if (!page.next_cursor) break;
    cursor = page.next_cursor;
  }
  return out;
}

async function ordersSince(key: string, from: number): Promise<Order[]> {
  const out: Order[] = [];
  let cursor: string | undefined;
  for (let i = 0; i < ORDER_PAGES_MAX; i++) {
    const page = await listOrders(key, "", { limit: 200, cursor });
    out.push(...page.data.filter((o) => Date.parse(o.created_at) >= from));
    if (pageReachedStart(page.data, from, page.next_cursor)) break;
    cursor = page.next_cursor;
  }
  return out;
}

async function fillsSince(key: string, account: string, from: number): Promise<SeenFill[]> {
  const out: SeenFill[] = [];
  const since = new Date(from).toISOString();
  let cursor: string | undefined;
  for (let i = 0; i < FILL_PAGES_MAX; i++) {
    const page = await listFills(key, account, { since, limit: 200, cursor });
    out.push(...page.data.map((f) => ({ ...f, account })));
    if (pageReachedStart(page.data, from, page.next_cursor)) break;
    cursor = page.next_cursor;
  }
  return out;
}

// The tape's kinds: a trade as the page tells it (the shared classification
// names them in the reservations demo's words), and what a fan put up.
export type TapeKind = "primary" | "resale" | "sold_to_bid" | "to_house" | "bid" | "list" | "cancel" | "open";
const KIND_OF: Record<FillKind, TapeKind> = { compra: "primary", reventa: "resale", venta: "sold_to_bid", devolucion: "to_house" };
const FILLS: TapeKind[] = ["primary", "resale", "sold_to_bid", "to_house"];
const RESALES: TapeKind[] = ["resale", "sold_to_bid"];

interface TapeRow {
  at: Date;
  symbol: string;
  kind: TapeKind;
  actor: string;
  actor_kind: string;
  account: string | null;
  counter: string | null;
  counter_kind: string | null;
  price: number;
  qty: number;
  ref: string;
}

interface SyncRow {
  synced_at: Date;
  reconciled_at: Date;
  fills_mark: string;
  orders_mark: string;
  owners: string[];
  hot: Record<string, number>;
}

export type FillLabels = Map<string, { counter: string; counterKind: ActorKind }>;

export async function syncIfStale(now = Date.now()): Promise<void> {
  try {
    const key = await adminKey();
    if (key) await syncFromCell(key, now);
  } catch (err) {
    console.error("entradas sync failed: " + (err instanceof Error ? err.message : String(err)));
  }
}

export async function syncFromCell(key: string, now: number, force = false): Promise<FillLabels | null> {
  const sql = await db();
  if (!force) {
    const [r] = await sql<{ synced_at: Date }[]>`select synced_at from entradas_sync where id = 'main'`;
    if (!r || now - r.synced_at.getTime() < SYNC_EVERY_MS) return null;
  }
  const out = await sql.begin(async (tx): Promise<FillLabels | null> => {
    await tx`set local statement_timeout = '30s'`;
    const [{ ok }] = await tx<{ ok: boolean }[]>`select pg_try_advisory_xact_lock(${SYNC_LOCK}) as ok`;
    if (!ok) return null;
    const [row] = await tx<SyncRow[]>`
      select synced_at, reconciled_at, fills_mark, orders_mark, owners, hot from entradas_sync where id = 'main'`;
    if (!row || (!force && now - row.synced_at.getTime() < SYNC_EVERY_MS)) return null;

    let a = await actors(key);
    const reconcile = now - row.reconciled_at.getTime() >= RECONCILE_EVERY_MS;
    const open = reconcile ? (await allOpenOrders(key)).filter((o) => DEMO_MARKET.test(o.market) && isOpen(o)) : null;
    const ordersFrom = readFrom(Number(row.orders_mark), now);
    const fresh = (await ordersSince(key, ordersFrom)).filter((o) => DEMO_MARKET.test(o.market));
    if ([...(open ?? []), ...fresh].some((o) => !knows(a, o.account))) a = await actors(key, { refresh: true });

    const fleet = new Set(a.fleet);
    const owners = open
      ? [...new Set(open.map((o) => o.account))].filter((x) => x !== a.house && !fleet.has(x))
      : (row.owners ?? []);
    const hot = pruneHot(row.hot, now);
    const watch = [...new Set([
      a.house,
      ...a.fleet,
      ...owners.filter((x) => a.byId.get(x)?.kind === "agent"),
      ...Object.keys(hot),
    ])];
    const fillsFrom = readFrom(Number(row.fills_mark), now);
    const fills = (await mapLimit(watch, READ_CONCURRENCY, (acct) => fillsSince(key, acct, fillsFrom)))
      .flat()
      .filter((f) => DEMO_MARKET.test(f.market));
    const lines = tradeLines(fills, a.house, now);

    const events: TapeRow[] = lines.map((l) => {
      const actor = whoIs(a, l.actor);
      const counter = whoIs(a, l.counter);
      return {
        at: new Date(l.at), symbol: l.market, kind: KIND_OF[l.kind], actor: actor.name, actor_kind: actor.kind,
        account: l.actor, counter: counter.name, counter_kind: counter.kind, price: l.price, qty: l.qty, ref: l.trade,
      };
    });
    // A resting order a fan or an agent put up is a bid or a listing; the box
    // office's tiers are the price list, not news.
    for (const o of fresh) {
      if (!isOpen(o) || o.account === a.house) continue;
      const w = whoIs(a, o.account);
      events.push({
        at: new Date(o.created_at), symbol: o.market, kind: o.side === "buy" ? "bid" : "list", actor: w.name,
        actor_kind: w.kind, account: o.account, counter: null, counter_kind: null,
        price: Number(o.price ?? 0), qty: Number(o.remaining_qty) || 1, ref: o.id,
      });
    }
    const inserted = new Set<string>();
    if (events.length) {
      const rows = (await tx`
        insert into entradas_events ${tx(events, "at", "symbol", "kind", "actor", "actor_kind", "account", "counter", "counter_kind", "price", "qty", "ref")}
        on conflict (ref) where ref is not null do nothing returning ref`) as unknown as { ref: string }[];
      for (const r of rows) inserted.add(r.ref);
    }

    const written = new Map<string, string>();
    if (open) {
      const bySymbol = new Map<string, RestingOrder[]>();
      for (const o of open) bySymbol.set(o.market, [...(bySymbol.get(o.market) ?? []), resting(a, o)]);
      const payload: { symbol: string; orders: RestingOrder[] }[] = [];
      for (const s of windowSlots(now)) {
        const orders = (bySymbol.get(s.symbol) ?? []).sort((x, y) => x.at.localeCompare(y.at) || x.id.localeCompare(y.id));
        const h = JSON.stringify(orders);
        if (lastBook.get(s.symbol) === h) continue;
        written.set(s.symbol, h);
        payload.push({ symbol: s.symbol, orders });
      }
      if (payload.length) {
        await tx`
          update entradas_markets m set orders = x.orders, updated_at = now()
          from jsonb_to_recordset(${tx.json(payload as never)}) as x(symbol text, orders jsonb)
          where m.symbol = x.symbol and not m.swept and m.orders is distinct from x.orders`;
      }
    } else {
      const taken = new Map<string, number>();
      for (const l of lines) {
        if (l.makerOrder && inserted.has(l.trade)) taken.set(l.makerOrder, (taken.get(l.makerOrder) ?? 0) + l.qty);
      }
      const added = fresh.filter((o) => isOpen(o) && inserted.has(o.id));
      const touched = [...new Set([
        ...lines.filter((l) => l.makerOrder && inserted.has(l.trade)).map((l) => l.market),
        ...added.map((o) => o.market),
      ])];
      if (touched.length) {
        const rows = await tx<{ symbol: string; orders: RestingOrder[] }[]>`
          select symbol, orders from entradas_markets where symbol in ${tx(touched)} and not swept`;
        const patched = rows.map((r) => {
          const orders = r.orders
            .map((o) => (taken.has(o.id) ? { ...o, qty: o.qty - taken.get(o.id)! } : o))
            .filter((o) => o.qty > 0);
          for (const o of added) {
            if (o.market === r.symbol && !orders.some((x) => x.id === o.id)) orders.push(resting(a, o));
          }
          return { symbol: r.symbol, orders };
        });
        if (patched.length) {
          await tx`
            update entradas_markets m set orders = x.orders, updated_at = now()
            from jsonb_to_recordset(${tx.json(patched as never)}) as x(symbol text, orders jsonb)
            where m.symbol = x.symbol`;
        }
      }
    }

    await tx`
      update entradas_sync set synced_at = ${new Date(now)},
        reconciled_at = ${reconcile ? new Date(now) : row.reconciled_at},
        fills_mark = ${nextMark(Number(row.fills_mark), fills.map((f) => f.created_at))},
        orders_mark = ${nextMark(Number(row.orders_mark), fresh.map((o) => o.created_at))},
        owners = ${tx.json(owners as never)}, hot = ${tx.json(hot as never)}
      where id = 'main'`;

    for (const [k, v] of written) lastBook.set(k, v);

    const labels: FillLabels = new Map();
    const byTrade = new Map<string, SeenFill[]>();
    for (const f of fills) byTrade.set(f.trade, [...(byTrade.get(f.trade) ?? []), f]);
    for (const [, group] of byTrade) {
      for (const f of group) {
        const other = group.find((x) => x.account !== f.account)?.account ?? null;
        const w = whoIs(a, other);
        labels.set(f.id, { counter: w.name, counterKind: w.kind });
      }
    }
    return labels;
  });
  return out as FillLabels | null;
}

async function markHot(account: string, now: number): Promise<void> {
  const sql = await db();
  await sql`update entradas_sync set hot = hot || ${sql.json({ [account]: now } as never)} where id = 'main'`;
}

// ---------- writing, and telling what happened ----------

interface Actor {
  account: string;
  name: string;
  kind: ActorKind;
}

export interface Outcome {
  order: Order | null;
  filled: { price: number; qty: number; counter: string; counterKind: ActorKind }[];
  rested: number; // how many units rest on the book
  error?: string;
}

const none = (error?: string): Outcome => ({ order: null, filled: [], rested: 0, error });

// place sends one order for a visitor or an agent. The tape is the sync's; a
// listing or a bid that rested is written here, with the order id as its ref,
// so the sync does not write it twice, and a fill runs a sync at once (forced
// past the throttle, still under the lock) to tell the caller whom it traded with.
async function place(key: string, a: Actors, actor: Actor, symbol: string, body: Omit<PlaceOrderBody, "market" | "type">): Promise<Outcome> {
  let order: Order;
  try {
    order = await placeOrder(key, actor.account, { market: symbol, type: "limit", ...body });
  } catch (err) {
    return none(err instanceof ApiError ? err.message : String(err));
  }
  const now = Date.now();
  await markHot(actor.account, now);
  const left = Number(order.remaining_qty);
  const rested = left > 0 && !["expired", "canceled", "cancelled", "rejected"].includes(order.status) ? left : 0;
  await refresh(key, a, symbol, {
    added: rested
      ? { id: order.id, side: body.side === "buy" ? "buy" : "sell", price: Number(body.price), qty: rested, account: actor.account, name: actor.name, kind: actor.kind, at: order.created_at }
      : undefined,
  });
  if (rested) {
    const sql = await db();
    await sql`insert into entradas_events (symbol, kind, actor, actor_kind, account, price, qty, ref)
      values (${symbol}, ${body.side === "buy" ? "bid" : "list"}, ${actor.name}, ${actor.kind},
        ${actor.account}, ${Number(body.price)}, ${rested}, ${order.id})
      on conflict (ref) where ref is not null do nothing`;
  }
  let labels: FillLabels | null = null;
  if ((order.fills ?? []).length) {
    try {
      labels = await syncFromCell(key, now, true);
    } catch (err) {
      console.error("entradas sync after an order failed: " + (err instanceof Error ? err.message : String(err)));
    }
  }
  const filled: Outcome["filled"] = (order.fills ?? []).map((f) => {
    const l = labels?.get(f.id);
    return { price: Number(f.price), qty: Number(f.qty), counter: l?.counter ?? "", counterKind: l?.counterKind ?? "guest" };
  });
  return { order, filled, rested };
}

// ---------- the window of shows (the cron's maintenance pass) ----------

async function openMarket(key: string, a: Actors, s: Slot, log: string[]): Promise<void> {
  const info = SECTION[s.section];
  try {
    await createCurrency(key, { code: s.currency, scale: 0, name: `${info.name} ${info.unit}, ${s.day}` });
  } catch {
    // configured by an earlier, interrupted pass
  }
  await createMarket(key, {
    symbol: s.symbol,
    kind: "pair",
    tick_size: String(s.tick),
    lot_size: "1",
    min_price: String(s.tick),
    max_price: String(s.cap),
    settlement_currency: QUOTE,
    base_currency: s.currency,
    closes_at: new Date(s.closesAt).toISOString(),
    metadata: { artist: ARTIST, tour: TOUR, venue: VENUE_NAME, day: s.day, section: s.section, face: String(s.face) },
  });
  const sql = await db();
  await sql`
    insert into entradas_markets (symbol, currency, day, section, allocation, face, cap, closes_at)
    values (${s.symbol}, ${s.currency}, ${s.day}, ${s.section}, ${s.allocation}, ${s.face}, ${s.cap}, ${new Date(s.closesAt)})
    on conflict (symbol) do nothing`;
  await creditAccount(key, a.house, { currency: s.currency, amount: String(s.allocation), reason: "the box office's allocation" });
  for (const t of houseTiers(s)) {
    await placeOrder(key, a.house, { market: s.symbol, side: "sell", type: "limit", price: String(t.price), qty: String(t.qty) });
  }
  await refresh(key, a, s.symbol);
  await sql`insert into entradas_events (symbol, kind, actor, actor_kind, price, qty)
    values (${s.symbol}, 'open', ${HOUSE_NAME}, 'house', ${s.face}, ${s.allocation})`;
  log.push(`${s.symbol} opened with ${s.allocation} from ${s.face}`);
}

// maintain opens the window's missing markets (a few per pass, so the first
// passes after provisioning fill it over some minutes rather than timing out),
// releases the orders left in markets that closed, and prunes the tape of
// shows long gone. The box office never buys back: a sold ticket comes back
// to the market only as a fan's resale.
export async function maintain(key: string, now: number): Promise<string[]> {
  const log: string[] = [];
  const a = await actors(key, { ensure: true });
  const existing = new Set((await listAllMarkets(key, { limit: 200 })).map((m) => m.symbol));
  const sql = await db();

  let created = 0;
  for (const s of windowSlots(now)) {
    if (existing.has(s.symbol) || s.closesAt < now + OPEN_LEAD_MS) continue;
    if (created >= CREATES_PER_RUN) break;
    await openMarket(key, a, s, log);
    created++;
  }

  const closed = await sql<{ symbol: string }[]>`
    select symbol from entradas_markets where not swept and closes_at <= ${new Date(now)}`;
  for (const r of closed) {
    const left = (await listOrders(key, "", { market: r.symbol, status: "open", limit: 200 })).data;
    for (const o of left) {
      try {
        await cancelOrder(key, o.account, o.id);
      } catch {
        // already gone
      }
    }
    await sql`update entradas_markets set swept = true, orders = '[]' where symbol = ${r.symbol}`;
    log.push(`${r.symbol} closed, ${left.length} orders released`);
  }

  if (new Date(now).getUTCMinutes() === 11) {
    const gone = await sql`
      with old as (select symbol from entradas_markets where closes_at < now() - interval '3 days' and swept)
      , ev as (delete from entradas_events where symbol in (select symbol from old) returning 1)
      delete from entradas_markets where symbol in (select symbol from old) returning symbol`;
    if (gone.length) log.push(`pruned ${gone.length} markets closed more than three days ago`);
  }
  return log;
}

// ---------- the visitor ----------

const COOKIE = "tix_acct";
export const VISITOR_COOKIE = COOKIE;

function sign(accountId: string): string {
  const secret = process.env.DEMO_SESSION_SECRET ?? process.env.AUTH_SECRET ?? "";
  return crypto.createHmac("sha256", secret).update("entradas:" + accountId).digest("base64url");
}
export function visitorCookieValue(accountId: string): string {
  return accountId + "." + sign(accountId);
}
export function visitorFromCookie(value: string | undefined): string | null {
  if (!value) return null;
  const i = value.lastIndexOf(".");
  if (i <= 0) return null;
  const id = value.slice(0, i);
  const mac = value.slice(i + 1);
  const want = sign(id);
  if (mac.length !== want.length || !crypto.timingSafeEqual(Buffer.from(mac), Buffer.from(want))) return null;
  return id;
}

export async function createVisitor(key: string): Promise<string> {
  const acct = await createAccount(key, { reference: "fan:" + crypto.randomUUID() });
  await creditAccount(key, acct.id, { currency: QUOTE, amount: VISITOR_USD, reason: "concert demo visitor" });
  return acct.id;
}

// What a visitor's own tickets need to be managed from anywhere on the page,
// whatever show the map is on: the section and what its book says right now.
export interface TicketInfo {
  symbol: string;
  day: string;
  dow: number;
  section: Section;
  face: number;
  cap: number;
  closesAt: number;
  housePrice: number | null;
  bestResale: number | null; // the cheapest listing that is not the visitor's
  bestBid: number | null; // the best bid that is not the visitor's
  last: number | null;
}

export interface VisitorView {
  account: string;
  cash: { available: number; held: number };
  holdings: { symbol: string; qty: number; listed: number }[];
  orders: { id: string; symbol: string; side: string; price: number; qty: number }[];
  tickets: Record<string, TicketInfo>;
  paid: Record<string, number>; // average paid per unit, from the visitor's own buys on the tape
}

export async function visitorView(key: string, account: string, now: number): Promise<VisitorView> {
  const slots = windowSlots(now);
  const byCurrency = new Map(slots.map((s) => [s.currency, s]));
  const bySymbol = new Map(slots.map((s) => [s.symbol, s]));
  const [bal, open] = await Promise.all([
    getBalances(key, account),
    listOrders(key, account, { status: "open", limit: 100 }),
  ]);
  const cash = bal.balances.find((b) => b.currency === QUOTE);
  const holdings = bal.balances.flatMap((b) => {
    const s = byCurrency.get(b.currency);
    const qty = Number(b.total);
    return s && qty > 0 && s.closesAt > now ? [{ symbol: s.symbol, qty, listed: Number(b.held) }] : [];
  });
  const orders = open.data
    .filter((o) => Number(o.remaining_qty) > 0 && bySymbol.has(o.market))
    .map((o) => ({ id: o.id, symbol: o.market, side: o.side, price: Number(o.price ?? 0), qty: Number(o.remaining_qty) }));

  const symbols = [...new Set([...holdings.map((h) => h.symbol), ...orders.map((o) => o.symbol)])];
  const tickets: Record<string, TicketInfo> = {};
  const paid: Record<string, number> = {};
  if (symbols.length) {
    const sql = await db();
    const [rows, lastRows, paidRows] = await Promise.all([
      rowsFor(symbols),
      sql<{ symbol: string; price: string }[]>`
        select distinct on (symbol) symbol, price from entradas_events
        where symbol in ${sql(symbols)} and kind in ${sql(FILLS)} order by symbol, id desc`,
      sql<{ symbol: string; avg: number }[]>`
        select symbol, (sum(price * qty)::float8 / nullif(sum(qty), 0)) as avg from entradas_events
        where account = ${account} and symbol in ${sql(symbols)} and kind in ('primary', 'resale')
        group by symbol`,
    ]);
    const last = new Map(lastRows.map((r) => [r.symbol, Number(r.price)]));
    for (const r of paidRows) if (r.avg !== null) paid[r.symbol] = Math.round(r.avg);
    const mine = new Set(orders.map((o) => o.id));
    for (const sym of symbols) {
      const s = bySymbol.get(sym);
      const row = rows.get(sym);
      if (!s || !row) continue;
      const asks = row.orders.filter((o) => o.side === "sell").sort((x, y) => x.price - y.price);
      const bids = row.orders.filter((o) => o.side === "buy").sort((x, y) => y.price - x.price);
      tickets[sym] = {
        symbol: sym, day: s.day, dow: s.dow, section: s.section, face: Number(row.face), cap: Number(row.cap),
        closesAt: s.closesAt,
        housePrice: asks.find((o) => o.kind === "house")?.price ?? null,
        bestResale: asks.find((o) => o.kind !== "house" && !mine.has(o.id))?.price ?? null,
        bestBid: bids.find((o) => !mine.has(o.id))?.price ?? null,
        last: last.get(sym) ?? null,
      };
    }
  }
  return {
    account,
    cash: { available: Number(cash?.available ?? 0), held: Number(cash?.held ?? 0) },
    holdings,
    orders,
    tickets,
    paid,
  };
}

export type VisitorAction =
  | { action: "buy"; symbol: string; qty: number; price: number }
  | { action: "bid"; symbol: string; qty: number; price: number }
  | { action: "sell"; symbol: string; qty: number; price: number }
  | { action: "cancel"; symbol: string; orderId: string };

export async function visitorAct(
  key: string,
  account: string,
  act: VisitorAction,
  now: number,
  who: { name: string; kind: ActorKind } = { name: "Web fan", kind: "guest" },
): Promise<Outcome> {
  const slot = windowSlots(now).find((s) => s.symbol === act.symbol);
  if (!slot) return none("That show and section is not on sale here.");
  const row = (await rowsFor([slot.symbol])).get(slot.symbol);
  if (!row) return none("The box office has not opened that show yet.");
  if (slot.closesAt <= now) return none("Sales for that show have closed.");
  const cap = Number(row.cap);
  const sql = await db();
  const [{ n }] = await sql<{ n: number }[]>`
    select count(*)::int as n from entradas_events where account = ${account} and at > now() - interval '1 minute'`;
  if (n >= 20) return none("Too many orders in a minute. Give it a moment.");
  const a = await actors(key);
  const actor: Actor = { account, name: who.name, kind: who.kind };
  if (act.action === "cancel") {
    try {
      await cancelOrder(key, account, act.orderId);
      await refresh(key, a, act.symbol, { gone: [act.orderId] });
      await sql`insert into entradas_events (symbol, kind, actor, actor_kind, account)
        values (${act.symbol}, 'cancel', ${actor.name}, ${actor.kind}, ${account})`;
      return none();
    } catch (err) {
      await refresh(key, a, act.symbol);
      return none(err instanceof Error ? err.message : String(err));
    }
  }
  if (!validQty(act.qty)) return none(`Between 1 and ${MAX_PER_ORDER} per order.`);
  if (!Number.isFinite(act.price) || act.price <= 0 || act.price % slot.tick !== 0) {
    return none(`Prices go in steps of ${formatUsd(slot.tick)}.`);
  }
  // A buy limit above the cap is a limit nothing can reach past: nobody may sell
  // above it, so it is the cap. A listing or a bid above it is a mistake to say.
  if (act.action === "buy" && act.price > cap) act = { ...act, price: cap };
  if (act.price > cap) return none(`Resale is capped at ${formatUsd(cap)} for this section.`);
  return place(key, a, actor, act.symbol, {
    side: act.action === "sell" ? "sell" : "buy",
    price: String(act.price),
    qty: String(act.qty),
    time_in_force: act.action === "buy" ? "ioc" : "gtc",
  });
}

// ---------- the page's read ----------

export interface MarketView {
  symbol: string;
  day: string;
  dow: number;
  dayIndex: number;
  section: Section;
  allocation: number;
  face: number;
  cap: number;
  closesAt: number;
  closed: boolean;
  orders: RestingOrder[];
  last: number | null;
  prices: number[]; // the last fills, oldest first
  sold: number; // units the box office sold
  resold: number; // units that changed hands between fans
}

export interface TapeEvent {
  id: number;
  at: string;
  symbol: string;
  kind: string;
  actor: string;
  actorKind: string;
  counter: string | null;
  counterKind: string | null;
  price: number | null;
  qty: number;
}

export interface StateView {
  now: number;
  ready: boolean;
  markets: MarketView[];
  tape: TapeEvent[];
  kpis: {
    primaryTickets: number;
    primaryRevenue: number;
    resaleTickets: number;
    resaleValue: number;
    royalty: number;
    premiumAvg: number | null; // resale price over face, averaged per ticket
    agentBuys: number;
    fanBuys: number;
    guestBuys: number;
    actionsLastHour: number;
    openMarkets: number;
    houseLeft: number;
  };
}

const KPI_TTL_MS = 15_000;
let kpiCache: { at: number; kpis: StateView["kpis"] } | null = null;

async function windowKpis(now: number, symbols: string[]): Promise<StateView["kpis"]> {
  if (kpiCache && now - kpiCache.at < KPI_TTL_MS) return kpiCache.kpis;
  const sql = await db();
  const [groups, [{ n: actionsLastHour }], [open]] = await Promise.all([
    sql<{ kind: string; actor_kind: string; n: number; total: number; prem: number }[]>`
      select e.kind, e.actor_kind, coalesce(sum(e.qty), 0)::int as n, coalesce(sum(e.price * e.qty), 0)::float8 as total,
        coalesce(sum(e.qty * e.price::float8 / nullif(m.face, 0)), 0)::float8 as prem
      from entradas_events e join entradas_markets m on m.symbol = e.symbol
      where e.symbol in ${sql(symbols)} and e.kind in ${sql(FILLS)}
      group by e.kind, e.actor_kind`,
    sql<{ n: number }[]>`select count(*)::int as n from entradas_events where at > now() - interval '1 hour'`,
    sql<{ markets: number; left: number }[]>`
      select count(*)::int as markets,
        coalesce(sum((select sum((o->>'qty')::int) from jsonb_array_elements(orders) o
          where o->>'kind' = 'house' and o->>'side' = 'sell')), 0)::int as left
      from entradas_markets where symbol in ${sql(symbols)} and closes_at > now()`,
  ]);
  const k: StateView["kpis"] = {
    primaryTickets: 0, primaryRevenue: 0, resaleTickets: 0, resaleValue: 0, royalty: 0, premiumAvg: null,
    agentBuys: 0, fanBuys: 0, guestBuys: 0, actionsLastHour,
    openMarkets: open?.markets ?? 0, houseLeft: open?.left ?? 0,
  };
  let premSum = 0;
  for (const g of groups) {
    if (g.kind === "primary") { k.primaryTickets += g.n; k.primaryRevenue += g.total; }
    else if (g.kind === "to_house") { k.primaryTickets -= g.n; k.primaryRevenue -= g.total; }
    else {
      k.resaleTickets += g.n; k.resaleValue += g.total; premSum += g.prem;
    }
    if (g.kind === "primary" || g.kind === "resale") {
      if (g.actor_kind === "agent") k.agentBuys += g.n;
      else if (g.actor_kind === "guest") k.guestBuys += g.n;
      else k.fanBuys += g.n;
    }
  }
  k.royalty = Math.round(k.resaleValue * ROYALTY);
  k.premiumAvg = k.resaleTickets ? premSum / k.resaleTickets : null;
  kpiCache = { at: now, kpis: k };
  return k;
}

export async function stateView(now: number): Promise<StateView> {
  const slots = windowSlots(now);
  const rows = await rowsFor(slots.map((s) => s.symbol));
  const sql = await db();
  const kpis = await windowKpis(now, slots.map((s) => s.symbol));
  const symbols = [...rows.keys()];
  const [recent, counts, tape] = await Promise.all([
    symbols.length
      ? sql<{ symbol: string; price: string }[]>`
          select symbol, price from (
            select symbol, price, id, row_number() over (partition by symbol order by id desc) as rn
            from entradas_events where symbol in ${sql(symbols)} and kind in ${sql(FILLS)}
          ) x where rn <= 24 order by id asc`
      : Promise.resolve([]),
    symbols.length
      ? sql<{ symbol: string; sold: number; resold: number }[]>`
          select symbol, coalesce(sum(qty) filter (where kind = 'primary'), 0)::int as sold,
            coalesce(sum(qty) filter (where kind in ${sql(RESALES)}), 0)::int as resold
          from entradas_events where symbol in ${sql(symbols)} and kind in ${sql(FILLS)}
          group by symbol`
      : Promise.resolve([]),
    sql<{ id: string; at: Date; symbol: string; kind: string; actor: string; actor_kind: string; counter: string | null; counter_kind: string | null; price: string | null; qty: number }[]>`
      select id, at, symbol, kind, actor, actor_kind, counter, counter_kind, price, qty from entradas_events
      where kind not in ('cancel') order by at desc, id desc limit 60`,
  ]);
  const prices = new Map<string, number[]>();
  for (const r of recent) prices.set(r.symbol, [...(prices.get(r.symbol) ?? []), Number(r.price)]);
  const count = new Map(counts.map((c) => [c.symbol, c]));

  const markets: MarketView[] = slots.flatMap((s) => {
    const r = rows.get(s.symbol);
    if (!r) return [];
    const p = prices.get(s.symbol) ?? [];
    const closed = s.closesAt <= now;
    return [{
      symbol: s.symbol, day: s.day, dow: s.dow, dayIndex: s.dayIndex, section: s.section, allocation: s.allocation,
      face: Number(r.face), cap: Number(r.cap), closesAt: s.closesAt, closed,
      orders: closed ? [] : r.orders,
      last: p.length ? p[p.length - 1] : null,
      prices: p, sold: count.get(s.symbol)?.sold ?? 0, resold: count.get(s.symbol)?.resold ?? 0,
    }];
  });
  return {
    now, ready: rows.size > 0, markets, kpis,
    tape: tape.map((t) => ({
      id: Number(t.id), at: t.at.toISOString(), symbol: t.symbol, kind: t.kind, actor: t.actor,
      actorKind: t.actor_kind, counter: t.counter, counterKind: t.counter_kind,
      price: t.price === null ? null : Number(t.price), qty: t.qty,
    })),
  };
}

// ---------- the agents' door ----------

const AGENT_NAME = /^[A-Za-z0-9][A-Za-z0-9 ._-]{1,39}$/;
const AGENT_MINTS_PER_HOUR = 60;

function tokenHash(token: string): string {
  return crypto.createHash("sha256").update(token).digest("hex");
}

// registerAgent mints a demo account and a bearer token for an AI agent. The
// token is shown once; the database keeps its hash. A global hourly ceiling
// bounds how many accounts the door can mint, since agents share addresses.
export async function registerAgent(
  key: string,
  name: string,
): Promise<{ token: string; account: string; name: string } | { error: string; status: number }> {
  const clean = name.trim();
  if (!AGENT_NAME.test(clean)) {
    return { error: "name is 2 to 40 characters: letters, digits, spaces, dots, dashes, underscores.", status: 400 };
  }
  if (/box office|meridian|juniper|web fan/i.test(clean)) {
    return { error: "Pick a name that does not read as the box office, the artist or a web fan.", status: 400 };
  }
  const sql = await db();
  const [{ n }] = await sql<{ n: number }[]>`
    select count(*)::int as n from entradas_agents where created_at > now() - interval '1 hour'`;
  if (n >= AGENT_MINTS_PER_HOUR) return { error: "The door is busy: try again within the hour.", status: 429 };
  const account = await createVisitor(key);
  const token = "tix_" + crypto.randomBytes(24).toString("base64url");
  await sql`insert into entradas_agents (token_hash, name, account) values (${tokenHash(token)}, ${clean}, ${account})`;
  actorsCache = null;
  return { token, account, name: clean };
}

export async function agentFromToken(header: string | null): Promise<{ name: string; account: string } | null> {
  const token = (header ?? "").replace(/^Bearer\s+/i, "").trim();
  if (!token.startsWith("tix_")) return null;
  const sql = await db();
  const [row] = await sql<{ name: string; account: string }[]>`
    select name, account from entradas_agents where token_hash = ${tokenHash(token)}`;
  return row ?? null;
}

export interface AgentListing {
  symbol: string;
  date: string;
  weekday: string;
  section: Section;
  section_name: string;
  unit: string;
  status: "open";
  box_office_price: number | null;
  box_office_left: number;
  cheapest_resale: number | null;
  resale_available: number;
  best_bid: number | null;
  face_value: number;
  resale_cap: number;
  sales_close_at: string;
}

const WEEKDAYS = ["Sunday", "Monday", "Tuesday", "Wednesday", "Thursday", "Friday", "Saturday"];

// agentListings is the window as data, from the snapshot the page reads too,
// filtered by what an agent usually asks: a date, a section, a budget.
export async function agentListings(
  now: number,
  f: { date?: string; section?: Section; maxPrice?: number; limit?: number },
): Promise<AgentListing[]> {
  const slots = windowSlots(now).filter(
    (s) => (!f.date || s.day === f.date) && (!f.section || s.section === f.section) && s.closesAt > now,
  );
  const rows = await rowsFor(slots.map((s) => s.symbol));
  const out: AgentListing[] = [];
  for (const s of slots) {
    const r = rows.get(s.symbol);
    if (!r) continue;
    const asks = r.orders.filter((o) => o.side === "sell").sort((x, y) => x.price - y.price);
    const house = asks.filter((o) => o.kind === "house");
    const resale = asks.filter((o) => o.kind !== "house");
    const bid = r.orders.filter((o) => o.side === "buy").sort((x, y) => y.price - x.price)[0];
    const t: AgentListing = {
      symbol: s.symbol,
      date: s.day,
      weekday: WEEKDAYS[s.dow],
      section: s.section,
      section_name: SECTION[s.section].name,
      unit: SECTION[s.section].unit,
      status: "open",
      box_office_price: house[0]?.price ?? null,
      box_office_left: house.reduce((n, o) => n + o.qty, 0),
      cheapest_resale: resale[0]?.price ?? null,
      resale_available: resale.reduce((n, o) => n + o.qty, 0),
      best_bid: bid?.price ?? null,
      face_value: Number(r.face),
      resale_cap: Number(r.cap),
      sales_close_at: new Date(s.closesAt).toISOString(),
    };
    const cheapest = Math.min(t.box_office_price ?? Infinity, t.cheapest_resale ?? Infinity);
    if (f.maxPrice && !(cheapest <= f.maxPrice)) continue;
    out.push(t);
    if (out.length >= (f.limit ?? 60)) break;
  }
  return out;
}
