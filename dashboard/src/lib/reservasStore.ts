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
  patchMarketStatus,
  placeOrder,
  type Order,
  type PlaceOrderBody,
} from "./api";
import { createTenant, setTenantLimits } from "./cp-client";
import { decryptSecret, encryptSecret } from "./crypto";
import { db } from "./db";
import {
  COMMISSION,
  QUOTE,
  WEEK_COUNT,
  WEEK_DAYS,
  SIM_ACTORS,
  VENUE_NAME,
  VENUE_REF,
  dinerName,
  formatUsd,
  tickFor,
  resalePrice,
  roundTick,
  venueLadder,
  validOpening,
  windowSlots,
  withPrice,
  AUTO_OPEN_DAYS,
  type ActorKind,
  type Slot,
} from "./reservas";
import { nextMark, pageReachedStart, pruneHot, readFrom, tradeLines, type SeenFill } from "./reservasSync";

// The IO half of the reservations demo (CLO-283; the pure half and the model
// are in ./reservas and ./reservasSync). Three callers: the tick route (the
// box's cron, which provisions and keeps the window of markets open), the
// order route (a visitor's own reservations), and the state route (a page
// view, which reads the database and, when it is stale, syncs it from the
// cell first). The crowd is not played here since CLO-287: the sandbox fleet
// trades in the environment through the public API with its own accounts.
//
// The environment is the demo's own, env_reservas, never env_demo: the demo's
// market maker quotes every open market of its environment, and it would fill
// a restaurant's books with a ladder of synthetic reservations.

export const RESERVAS_ENV = process.env.RESERVAS_ENV_ID ?? "env_reservas";
const CONFIG_ID = "main";
const VENUE_USD = "50000000";
const VENUE_TOPUP_BELOW = 1_000_000;
const VISITOR_USD = "25000";
const CREATES_PER_RUN = 15;
const OPEN_LEAD_MS = 15 * 60_000; // a slot this close to closing is not worth opening

// ---------- the environment and its key ----------

let keyCache: string | null = null;

export async function adminKey(): Promise<string | null> {
  if (keyCache) return keyCache;
  const sql = await db();
  const [row] = await sql<{ env_id: string; admin_key_encrypted: string }[]>`
    select env_id, admin_key_encrypted from reservas_config where id = ${CONFIG_ID}`;
  if (!row) return null;
  keyCache = decryptSecret(row.admin_key_encrypted, row.env_id);
  return keyCache;
}

// provision places env_reservas on a cell through the control plane (the same
// call a signed in user's "create environment" makes), lifts it onto the basic
// caps (a sandbox holds 20 markets and the window is 65), and keeps its admin
// key encrypted. The secret is returned once, on the call that created it, for
// the operator's own copy; every later call answers created: false.
// retirePrefix closes a batch of the markets an earlier version of the demo
// opened under another symbol prefix (the Buenos Aires one, LUMBRE-), marks
// them swept and drops their tape, so the environment and the page carry only
// the current restaurant. Batched, because a month of them is 400 markets.
export async function retirePrefix(key: string, prefix: string, batch = 60): Promise<string[]> {
  if (!/^[A-Z]{3,12}$/.test(prefix) || prefix === "CINDER") return [`refusing to retire ${prefix}`];
  const sql = await db();
  const rows = await sql<{ symbol: string }[]>`
    select symbol from reservas_markets where symbol like ${prefix + "-%"} and not swept limit ${batch}`;
  const log: string[] = [];
  for (const r of rows) {
    try {
      await patchMarketStatus(key, r.symbol, "closed");
    } catch (err) {
      log.push(`${r.symbol}: ${err instanceof ApiError ? err.message : String(err)}`);
    }
    await sql`update reservas_markets set swept = true, orders = '[]', closes_at = least(closes_at, now())
      where symbol = ${r.symbol}`;
    await sql`delete from reservas_events where symbol = ${r.symbol}`;
  }
  const [{ n }] = await sql<{ n: number }[]>`
    select count(*)::int as n from reservas_markets where symbol like ${prefix + "-%"} and not swept`;
  log.push(`retired ${rows.length} ${prefix} markets, ${n} left`);
  return log;
}

// raiseLimits moves the environment onto another caps preset: a month of
// slots is about 400 open markets plus 13 closed ones a day, which basic's
// 1,000 holds for weeks and pro's 8,000 for over a year.
export async function raiseLimits(preset: "basic" | "pro"): Promise<string> {
  const l = await setTenantLimits(RESERVAS_ENV, preset);
  return `limits: ${preset}, max_markets ${l.max_markets}`;
}

export async function provision(): Promise<{ created: boolean; secret?: string; log: string[] }> {
  const log: string[] = [];
  if (await adminKey()) return { created: false, log: ["already provisioned"] };
  const placed = await createTenant(RESERVAS_ENV, { kind: "sandbox" });
  log.push(`environment ${RESERVAS_ENV} placed on ${placed.cellId}`);
  try {
    await setTenantLimits(RESERVAS_ENV, "basic");
    log.push("limits: basic");
  } catch (err) {
    log.push("limits not raised: " + (err instanceof Error ? err.message : String(err)));
  }
  const sql = await db();
  await sql`
    insert into reservas_config (id, env_id, admin_key_encrypted)
    values (${CONFIG_ID}, ${RESERVAS_ENV}, ${encryptSecret(placed.secret, RESERVAS_ENV)})
    on conflict (id) do nothing`;
  keyCache = placed.secret;
  return { created: true, secret: placed.secret, log };
}

// ---------- accounts ----------

// Who is who in the environment. The demo creates three kinds of account: the
// venue, the visitors (reference visita:..., which is also how an agent's
// account is made, and reservas_agents names those) and, until CLO-287, its
// own crowd (SIM_ACTORS). Every other account is the sandbox fleet's crowd,
// which trades here through the public API and gets a diner's name from its id.
interface Actors {
  venue: string;
  sims: string[];
  fleet: string[];
  visitors: Set<string>;
  byId: Map<string, { name: string; kind: ActorKind }>;
}
let actorsCache: { at: number; actors: Actors } | null = null;
const ACTORS_TTL_MS = 5 * 60_000;
// An account the cache does not know (a fleet account or a visitor created
// since) refreshes it, at most this often.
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
    if (!byRef.has(VENUE_REF)) {
      const acct = await createAccount(key, { reference: VENUE_REF });
      byRef.set(VENUE_REF, acct.id);
      await creditAccount(key, acct.id, { currency: QUOTE, amount: VENUE_USD, reason: "reservations demo funding" });
    }
  }
  const venue = byRef.get(VENUE_REF);
  if (!venue) throw new Error("the venue account does not exist yet; the tick has not run");
  const simRefs = new Set(SIM_ACTORS.map((s) => s.ref));
  const byId = new Map<string, { name: string; kind: ActorKind }>();
  byId.set(venue, { name: VENUE_NAME, kind: "lumbre" });
  const sims: string[] = [];
  for (const actor of SIM_ACTORS) {
    const id = byRef.get(actor.ref);
    if (!id) continue;
    sims.push(id);
    byId.set(id, { name: actor.name, kind: actor.kind });
  }
  const visitors = new Set<string>();
  const fleet: string[] = [];
  for (const acct of all) {
    if (acct.id === venue || simRefs.has(acct.reference)) continue;
    if (acct.reference.startsWith("visita:")) visitors.add(acct.id);
    else fleet.push(acct.id);
  }
  // Agents that came in through the door carry the name they registered with,
  // so their orders read as theirs on every book.
  const sql = await db();
  const agents = await sql<{ name: string; account: string }[]>`select name, account from reservas_agents`;
  for (const g of agents) byId.set(g.account, { name: g.name, kind: "agente" });
  const result = { venue, sims, fleet, visitors, byId };
  actorsCache = { at: Date.now(), actors: result };
  return result;
}

function knows(a: Actors, account: string): boolean {
  return a.byId.has(account) || a.visitors.has(account) || a.fleet.includes(account);
}

function whoIs(a: Actors, account: string | null): { name: string; kind: ActorKind } {
  if (!account) return { name: "Web guest", kind: "visita" };
  const known = a.byId.get(account);
  if (known) return known;
  if (a.visitors.has(account)) return { name: "Web guest", kind: "visita" };
  return { name: dinerName(account), kind: "persona" };
}

// ---------- the book snapshot ----------

// A resting order as the page needs it: every order in this demo is for one
// reservation, so an order is a unit and the book is the list of them.
export interface RestingOrder {
  id: string;
  side: "buy" | "sell";
  price: number;
  account: string;
  name: string;
  kind: ActorKind;
  at: string;
}

interface MarketRow {
  symbol: string;
  currency: string;
  day: string;
  slot_time: string;
  size: number;
  tables: number;
  face: string;
  cap: string;
  buyback: string;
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
// it (an admin key without a Clobber-Account header lists across accounts, per
// the contract), so the writer sees its own order at once instead of at the
// next sync. The writer can say what it already knows: the order it just
// rested, the one it just cancelled.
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
    select gone from reservas_markets where symbol = ${symbol}`;
  const gone = [...(row?.gone ?? []).filter((g) => now - g.at < GONE_TTL_MS), ...(known.gone ?? []).map((id) => ({ id, at: now }))];
  const goneIds = new Set(gone.map((g) => g.id));
  const page = await listOrders(key, "", { market: symbol, status: "open", limit: 200 });
  const orders = page.data.filter(isOpen).map((o) => resting(a, o)).filter((o) => !goneIds.has(o.id));
  if (known.added && !orders.some((o) => o.id === known.added!.id)) orders.push(known.added);
  await sql`update reservas_markets set orders = ${sql.json(orders as never)}, gone = ${sql.json(gone as never)},
    updated_at = now() where symbol = ${symbol}`;
  return orders;
}

// effective is the slot as it was opened: the owner's price, not the suggestion.
function effective(s: Slot, row: { face: string }): Slot {
  return withPrice(s, Number(row.face));
}

async function rowsFor(symbols: string[]): Promise<Map<string, MarketRow>> {
  if (symbols.length === 0) return new Map();
  const sql = await db();
  const rows = await sql<MarketRow[]>`
    select symbol, currency, to_char(day, 'YYYY-MM-DD') as day, slot_time, size, tables, face, cap,
      buyback, closes_at, orders, swept
    from reservas_markets where symbol in ${sql(symbols)}`;
  return new Map(rows.map((r) => [r.symbol, r]));
}

// ---------- the sync from the cell (CLO-287) ----------

// The page's books and tape come from the cell, whoever traded: the visitors
// and agents through this page, the sandbox fleet's crowd through the public
// API. reservas_markets and reservas_events stay the page's read model, and a
// read brings them up to date when they are older than SYNC_EVERY_MS: nobody
// watching is no work at all. One sync at a time, under a transaction scoped
// advisory try-lock (the pooler is in transaction mode, so a session lock
// could be released on another connection); a reader that finds it taken
// serves what is there.
//
// Per sync, at N fleet accounts: one fills read per watched account (the
// venue, the fleet, agents with resting orders, whoever acted through the
// page in the last HOT_MS), one page of new orders, and every RECONCILE_EVERY_MS
// the whole open book in pages of 200 (about 2,300 orders, 12 pages, at a full
// month of 400 markets). Between reconciles the books follow the fills (the
// maker's order goes) and the new orders (a resting one appears).
const SYNC_EVERY_MS = 5_000;
const RECONCILE_EVERY_MS = 30_000;
const FILL_PAGES_MAX = 5;
const ORDER_PAGES_MAX = 5;
const OPEN_PAGES_MAX = 40;
const READ_CONCURRENCY = 6;
const DEMO_MARKET = /^CINDER-/;

// The books this instance last wrote on a reconcile, by symbol, so the next
// one sends only what changed; a cold instance sends them all once.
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

// Orders created since `from`, every status, across accounts, newest first.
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

interface TapeRow {
  at: Date;
  symbol: string;
  kind: string;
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

// What a fill meant to its account: whom it traded with. The order route
// reads it to tell a visitor who took the other side.
export type FillLabels = Map<string, { counter: string; counterKind: ActorKind }>;

// syncIfStale is what a page read calls. Failures are logged and swallowed:
// the read then serves the model as it is.
export async function syncIfStale(now = Date.now()): Promise<void> {
  try {
    const key = await adminKey();
    if (key) await syncFromCell(key, now);
  } catch (err) {
    console.error("reservas sync failed: " + (err instanceof Error ? err.message : String(err)));
  }
}

export async function syncFromCell(key: string, now: number, force = false): Promise<FillLabels | null> {
  const sql = await db();
  if (!force) {
    const [r] = await sql<{ synced_at: Date }[]>`select synced_at from reservas_sync where id = 'main'`;
    if (!r || now - r.synced_at.getTime() < SYNC_EVERY_MS) return null;
  }
  const out = await sql.begin(async (tx): Promise<FillLabels | null> => {
    await tx`set local statement_timeout = '30s'`;
    const [{ ok }] = await tx<{ ok: boolean }[]>`select pg_try_advisory_xact_lock(7412990322) as ok`;
    if (!ok) return null;
    const [row] = await tx<SyncRow[]>`
      select synced_at, reconciled_at, fills_mark, orders_mark, owners, hot from reservas_sync where id = 'main'`;
    if (!row || (!force && now - row.synced_at.getTime() < SYNC_EVERY_MS)) return null;

    let a = await actors(key);
    const reconcile = now - row.reconciled_at.getTime() >= RECONCILE_EVERY_MS;
    const open = reconcile ? (await allOpenOrders(key)).filter((o) => DEMO_MARKET.test(o.market) && isOpen(o)) : null;
    const ordersFrom = readFrom(Number(row.orders_mark), now);
    const fresh = (await ordersSince(key, ordersFrom)).filter((o) => DEMO_MARKET.test(o.market));
    if ([...(open ?? []), ...fresh].some((o) => !knows(a, o.account))) a = await actors(key, { refresh: true });

    const fleet = new Set(a.fleet);
    const owners = open
      ? [...new Set(open.map((o) => o.account))].filter((x) => x !== a.venue && !fleet.has(x))
      : (row.owners ?? []);
    const hot = pruneHot(row.hot, now);
    const watch = [...new Set([
      a.venue,
      ...a.fleet,
      ...owners.filter((x) => a.byId.get(x)?.kind === "agente"),
      ...Object.keys(hot),
    ])];
    const fillsFrom = readFrom(Number(row.fills_mark), now);
    const fills = (await mapLimit(watch, READ_CONCURRENCY, (acct) => fillsSince(key, acct, fillsFrom)))
      .flat()
      .filter((f) => DEMO_MARKET.test(f.market));
    const lines = tradeLines(fills, a.venue, now);

    // The tape: one line per trade, told from the side that is not the venue.
    const events: TapeRow[] = lines.map((l) => {
      const actor = whoIs(a, l.actor);
      const counter = whoIs(a, l.counter);
      return {
        at: new Date(l.at), symbol: l.market, kind: l.kind, actor: actor.name, actor_kind: actor.kind,
        account: l.actor, counter: counter.name, counter_kind: counter.kind, price: l.price, qty: l.qty, ref: l.trade,
      };
    });
    // A resting order a diner or an agent put up is an offer (a bid) or a
    // listing; the venue's own quotes are the calendar, not news.
    for (const o of fresh) {
      if (!isOpen(o) || o.account === a.venue) continue;
      const w = whoIs(a, o.account);
      events.push({
        at: new Date(o.created_at), symbol: o.market, kind: o.side === "buy" ? "oferta" : "publica", actor: w.name,
        actor_kind: w.kind, account: o.account, counter: null, counter_kind: null,
        price: Number(o.price ?? 0), qty: 1, ref: o.id,
      });
    }
    if (events.length) {
      await tx`insert into reservas_events ${tx(events, "at", "symbol", "kind", "actor", "actor_kind", "account", "counter", "counter_kind", "price", "qty", "ref")}
        on conflict (ref) where ref is not null do nothing`;
    }

    // The books.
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
          update reservas_markets m set orders = x.orders, updated_at = now()
          from jsonb_to_recordset(${tx.json(payload as never)}) as x(symbol text, orders jsonb)
          where m.symbol = x.symbol and not m.swept and m.orders is distinct from x.orders`;
      }
    } else {
      const goneIds = new Set(lines.flatMap((l) => (l.makerOrder ? [l.makerOrder] : [])));
      const added = fresh.filter(isOpen);
      const touched = [...new Set([
        ...lines.filter((l) => l.makerOrder).map((l) => l.market),
        ...added.map((o) => o.market),
      ])];
      if (touched.length) {
        const rows = await tx<{ symbol: string; orders: RestingOrder[] }[]>`
          select symbol, orders from reservas_markets where symbol in ${tx(touched)} and not swept`;
        const patched = rows.map((r) => {
          const orders = r.orders.filter((o) => !goneIds.has(o.id));
          for (const o of added) {
            if (o.market === r.symbol && !orders.some((x) => x.id === o.id)) orders.push(resting(a, o));
          }
          return { symbol: r.symbol, orders };
        });
        if (patched.length) {
          await tx`
            update reservas_markets m set orders = x.orders, updated_at = now()
            from jsonb_to_recordset(${tx.json(patched as never)}) as x(symbol text, orders jsonb)
            where m.symbol = x.symbol`;
        }
      }
    }

    await tx`
      update reservas_sync set synced_at = ${new Date(now)},
        reconciled_at = ${reconcile ? new Date(now) : row.reconciled_at},
        fills_mark = ${nextMark(Number(row.fills_mark), fills.map((f) => f.created_at))},
        orders_mark = ${nextMark(Number(row.orders_mark), fresh.map((o) => o.created_at))},
        owners = ${tx.json(owners as never)}, hot = ${tx.json(hot as never)}
      where id = 'main'`;

    for (const [k, v] of written) lastBook.set(k, v);

    // Each fill read, labelled with whom it traded.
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

// markHot puts an account that just acted through the page on the sync's
// watch list, so its fills are read although it holds no resting order.
async function markHot(account: string, now: number): Promise<void> {
  const sql = await db();
  await sql`update reservas_sync set hot = hot || ${sql.json({ [account]: now } as never)} where id = 'main'`;
}

// ---------- writing, and telling what happened ----------

interface Actor {
  account: string;
  name: string;
  kind: ActorKind;
}

export interface Outcome {
  order: Order | null;
  filled: { price: number; counter: string; counterKind: ActorKind }[];
  rested: boolean;
  error?: string;
}

// place sends one order for a visitor or an agent. The tape is the sync's: it
// reads the fills from the cell, both sides, so this function only runs one
// right away (forced past the throttle, still under the lock) to tell the
// caller whom it traded with. A listing or a bid that rested is written to the
// tape here, with the order id as its ref, so the sync does not write it twice.
async function place(key: string, a: Actors, actor: Actor, symbol: string, body: Omit<PlaceOrderBody, "market" | "type" | "qty">): Promise<Outcome> {
  let order: Order;
  try {
    order = await placeOrder(key, actor.account, { market: symbol, type: "limit", qty: "1", ...body });
  } catch (err) {
    return { order: null, filled: [], rested: false, error: err instanceof ApiError ? err.message : String(err) };
  }
  const now = Date.now();
  await markHot(actor.account, now);
  const rested = Number(order.remaining_qty) > 0 && !["expired", "canceled", "cancelled", "rejected"].includes(order.status);
  await refresh(key, a, symbol, {
    added: rested
      ? { id: order.id, side: body.side === "buy" ? "buy" : "sell", price: Number(body.price), account: actor.account, name: actor.name, kind: actor.kind, at: order.created_at }
      : undefined,
  });
  if (rested) {
    const sql = await db();
    await sql`insert into reservas_events (symbol, kind, actor, actor_kind, account, price, ref)
      values (${symbol}, ${body.side === "buy" ? "oferta" : "publica"}, ${actor.name}, ${actor.kind},
        ${actor.account}, ${Number(body.price)}, ${order.id})
      on conflict (ref) where ref is not null do nothing`;
  }
  let labels: FillLabels | null = null;
  if ((order.fills ?? []).length) {
    try {
      labels = await syncFromCell(key, now, true);
    } catch (err) {
      console.error("reservas sync after an order failed: " + (err instanceof Error ? err.message : String(err)));
    }
  }
  const filled: Outcome["filled"] = (order.fills ?? []).map((f) => {
    const l = labels?.get(f.id);
    return { price: Number(f.price), counter: l?.counter ?? "", counterKind: l?.counterKind ?? "visita" };
  });
  return { order, filled, rested };
}

async function cancel(key: string, a: Actors, actor: Actor, symbol: string, orderId: string, log = true): Promise<void> {
  await cancelOrder(key, actor.account, orderId);
  await refresh(key, a, symbol, { gone: [orderId] });
  if (log) {
    const sql = await db();
    await sql`insert into reservas_events (symbol, kind, actor, actor_kind, account)
      values (${symbol}, 'retira', ${actor.name}, ${actor.kind}, ${actor.account})`;
  }
}

// ---------- the window of markets (the cron's maintenance pass) ----------

async function openMarket(key: string, a: Actors, s: Slot, log: string[]): Promise<void> {
  try {
    await createCurrency(key, { code: s.currency, scale: 0, name: `Reservation ${s.day} ${s.time} for ${s.size}` });
  } catch {
    // configured by an earlier, interrupted pass
  }
  await createMarket(key, {
    symbol: s.symbol,
    kind: "pair",
    tick_size: String(roundTick(1)),
    lot_size: "1",
    min_price: String(roundTick(1)),
    max_price: String(s.cap),
    settlement_currency: QUOTE,
    base_currency: s.currency,
    closes_at: new Date(s.closesAt).toISOString(),
    metadata: { venue: VENUE_NAME, day: s.day, time: s.time, size: String(s.size), face: String(s.face) },
  });
  const sql = await db();
  await sql`
    insert into reservas_markets (symbol, currency, day, slot_time, size, tables, face, cap, buyback, closes_at)
    values (${s.symbol}, ${s.currency}, ${s.day}, ${s.time}, ${s.size}, ${s.tables}, ${s.face}, ${s.cap},
      ${s.buyback}, ${new Date(s.closesAt)})
    on conflict (symbol) do nothing`;
  await creditAccount(key, a.venue, { currency: s.currency, amount: String(s.tables), reason: "the venue's tables" });
  for (const p of venueLadder(s)) {
    await placeOrder(key, a.venue, { market: s.symbol, side: "sell", type: "limit", price: String(p), qty: "1" });
  }
  await refresh(key, a, s.symbol);
  await sql`insert into reservas_events (symbol, kind, actor, actor_kind, price)
    values (${s.symbol}, 'abre', ${VENUE_NAME}, 'lumbre', ${s.face})`;
  log.push(`${s.symbol} opened with ${s.tables} tables from ${s.face}`);
}

// maintain opens the window's missing markets (a few per pass, so the first
// passes after provisioning fill it over some minutes rather than timing out),
// relists what the venue bought back, keeps the venue's buyback bids standing
// and releases the orders left in markets that closed. It reads the venue's
// own orders from the cell and only the light columns of the model, never the
// books: those are the sync's, and a minute of cron is not a viewer.
export async function maintain(key: string, now: number): Promise<string[]> {
  const log: string[] = [];
  const a = await actors(key, { ensure: true });
  const existing = new Set((await listAllMarkets(key, { limit: 200 })).map((m) => m.symbol));
  const slots = windowSlots(now);
  const sql = await db();

  let created = 0;
  for (const s of slots) {
    if (existing.has(s.symbol) || s.closesAt < now + 15 * 60_000 || s.dayIndex >= AUTO_OPEN_DAYS) continue;
    if (created >= CREATES_PER_RUN) break;
    await openMarket(key, a, s, log);
    created++;
  }
  const rows = new Map(
    (await sql<{ symbol: string; face: string; closes_at: Date; swept: boolean }[]>`
      select symbol, face, closes_at, swept from reservas_markets where not swept`).map((r) => [r.symbol, r]),
  );
  const live = slots
    .filter((s) => rows.has(s.symbol) && s.closesAt > now + 60_000)
    .map((s) => effective(s, rows.get(s.symbol)!));

  // The venue relists returned tables and keeps two buyback bids per market.
  const [bal, venueOrders] = await Promise.all([getBalances(key, a.venue), allOpenOrders(key, a.venue)]);
  const avail = new Map(bal.balances.map((b) => [b.currency, Math.floor(Number(b.available))]));
  const bids = new Map<string, number>();
  for (const o of venueOrders) if (o.side === "buy" && isOpen(o)) bids.set(o.market, (bids.get(o.market) ?? 0) + 1);
  for (const s of live) {
    let touched = false;
    for (let i = 0; i < (avail.get(s.currency) ?? 0) && i < 3; i++) {
      await placeOrder(key, a.venue, { market: s.symbol, side: "sell", type: "limit", price: String(roundTick(s.face * 1.1, s.size)), qty: "1" });
      touched = true;
    }
    for (let i = bids.get(s.symbol) ?? 0; i < 2; i++) {
      await placeOrder(key, a.venue, { market: s.symbol, side: "buy", type: "limit", price: String(s.buyback), qty: "1" });
      touched = true;
    }
    if (touched) {
      await refresh(key, a, s.symbol);
      log.push(`${s.symbol}: venue quotes restored`);
    }
  }

  // Orders resting in a market that closed hold money nobody can use.
  const closed = [...rows.values()].filter((r) => r.closes_at.getTime() <= now);
  for (const r of closed) {
    const left = (await listOrders(key, "", { market: r.symbol, status: "open", limit: 200 })).data;
    for (const o of left) {
      try {
        await cancelOrder(key, o.account, o.id);
      } catch {
        // already gone
      }
    }
    await sql`update reservas_markets set swept = true, orders = '[]' where symbol = ${r.symbol}`;
    log.push(`${r.symbol} closed, ${left.length} orders released`);
  }

  // The tape of markets that closed days ago is history nobody reads, and at a
  // month of markets it is most of the table: pruned once an hour.
  if (new Date(now).getUTCMinutes() === 7) {
    const gone = await sql`
      with old as (select symbol from reservas_markets where closes_at < now() - interval '3 days' and swept)
      , ev as (delete from reservas_events where symbol in (select symbol from old) returning 1)
      delete from reservas_markets where symbol in (select symbol from old) returning symbol`;
    if (gone.length) log.push(`pruned ${gone.length} markets closed more than three days ago`);
  }

  if (new Date(now).getUTCMinutes() % 5 === 0) {
    const v = (await getBalances(key, a.venue)).balances.find((x) => x.currency === QUOTE);
    if (!v || Number(v.available) < VENUE_TOPUP_BELOW) {
      await creditAccount(key, a.venue, { currency: QUOTE, amount: VENUE_USD, reason: "reservations demo venue top up" });
    }
  }

  // The crowd the dashboard used to play (retired by CLO-287) releases what it
  // left resting, a batch every ten minutes, once the last sync saw it there.
  if (new Date(now).getUTCMinutes() % 10 === 3) {
    const [sync] = await sql<{ owners: string[] }[]>`select owners from reservas_sync where id = 'main'`;
    const owners = new Set(sync?.owners ?? []);
    let released = 0;
    for (const id of a.sims.filter((x) => owners.has(x))) {
      for (const o of (await listOrders(key, id, { status: "open", limit: 50 })).data) {
        // Their tables listed for resale stay: that inventory is the market's
        // (relistRetired put it there). Only bids, which hold idle cash, go.
        if (o.side !== "buy") continue;
        try {
          await cancelOrder(key, id, o.id);
          released++;
        } catch {
          // already gone
        }
      }
    }
    if (released) log.push(`released ${released} orders of the retired crowd`);
  }
  return log;
}

// relistRetired puts the tables the retired crowd still holds up for resale,
// one order per table, so the fleet's traders have something to buy from
// someone other than the venue. Available balance is what is not already
// listed, so running it again continues where the last run stopped; a run
// stops at a budget of orders to stay inside the route's time limit.
export async function relistRetired(key: string, now: number, budget = 250, rnd: () => number = Math.random): Promise<string[]> {
  const a = await actors(key);
  const open = new Map(windowSlots(now).filter((s) => s.closesAt > now + 60 * 60_000).map((s) => [s.currency, s]));
  const sql = await db();
  const faces = new Map(
    (await sql<{ symbol: string; face: string }[]>`
      select symbol, face from reservas_markets where closes_at > now() and not swept`).map((r) => [r.symbol, Number(r.face)]),
  );
  let placed = 0;
  let left = 0;
  let refused = 0;
  for (const id of a.sims) {
    const bal = await getBalances(key, id);
    for (const b of bal.balances) {
      const s = open.get(b.currency);
      const face = s ? faces.get(s.symbol) : undefined;
      if (!s || face === undefined) continue;
      const slot = withPrice(s, face);
      const n = Math.floor(Number(b.available));
      for (let i = 0; i < n; i++) {
        if (placed >= budget) {
          left += n - i;
          break;
        }
        try {
          await placeOrder(key, id, {
            market: slot.symbol, side: "sell", type: "limit", qty: "1",
            price: String(resalePrice(slot.face, slot.cap, slot.size, rnd())),
          });
          placed++;
        } catch {
          refused++;
          break;
        }
      }
    }
  }
  return [`relisted ${placed} tables of the retired crowd, ${left} left for the next run, ${refused} refused`];
}

// ---------- the owner ----------

// ownerOpen opens one day and time at the owner's prices, one per party size;
// sizes already open are left alone, and a price out of bounds is refused
// before anything is created. Anyone on the page can play the owner: what
// they can open is bounded by the window, so the market count is too.
export async function ownerOpen(
  key: string,
  day: string,
  time: string,
  prices: Record<string, number>,
  now: number,
): Promise<{ opened: string[]; errors: string[] }> {
  const slots = windowSlots(now).filter((s) => s.day === day && s.time === time && prices[String(s.size)] !== undefined);
  if (slots.length === 0) return { opened: [], errors: ["That seating is not on the calendar."] };
  const rows = await rowsFor(slots.map((s) => s.symbol));
  const errors: string[] = [];
  const todo: Slot[] = [];
  for (const s of slots) {
    if (rows.has(s.symbol)) continue;
    if (s.closesAt <= now + OPEN_LEAD_MS) { errors.push(`Party of ${s.size}: that seating closes too soon to open.`); continue; }
    const price = Math.round(prices[String(s.size)]);
    const bad = validOpening(s, price);
    if (bad) { errors.push(`Party of ${s.size}: ${bad}`); continue; }
    todo.push(withPrice(s, price));
  }
  if (errors.length) return { opened: [], errors };
  const a = await actors(key, { ensure: true });
  const opened: string[] = [];
  for (const s of todo) {
    try {
      await openMarket(key, a, s, []);
      opened.push(s.symbol);
    } catch (err) {
      errors.push(`Party of ${s.size}: ${err instanceof ApiError ? err.message : String(err)}`);
    }
  }
  return { opened, errors };
}

// ---------- the visitor ----------

const COOKIE = "rsv_acct";
export const VISITOR_COOKIE = COOKIE;

function sign(accountId: string): string {
  const secret = process.env.DEMO_SESSION_SECRET ?? process.env.AUTH_SECRET ?? "";
  return crypto.createHmac("sha256", secret).update("reservas:" + accountId).digest("base64url");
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
  const acct = await createAccount(key, { reference: "visita:" + crypto.randomUUID() });
  await creditAccount(key, acct.id, { currency: QUOTE, amount: VISITOR_USD, reason: "reservations demo visitor" });
  return acct.id;
}

// What a visitor's own reservation needs to be managed from anywhere on the
// page, whatever week the calendar is showing: the table itself and what its
// book says right now.
export interface TableInfo {
  symbol: string;
  day: string;
  dow: number;
  time: string;
  size: number;
  face: number;
  cap: number;
  buyback: number;
  closesAt: number;
  housePrice: number | null; // the house's cheapest table still on sale
  bestResale: number | null; // the cheapest resale listing
  bestBid: number | null; // the best bid from anyone but the house
  houseBid: number | null; // the house's buyback bid, when it stands
  last: number | null; // the last trade
}

export interface VisitorView {
  account: string;
  cash: { available: number; held: number };
  holdings: { symbol: string; qty: number }[];
  orders: { id: string; symbol: string; side: string; price: number }[];
  tables: Record<string, TableInfo>;
  // What the visitor paid for the reservation they hold, the latest purchase
  // per table, from the demo's own tape.
  paid: Record<string, number>;
}

export async function visitorView(key: string, account: string, now: number): Promise<VisitorView> {
  const slots = windowSlots(now);
  const byCurrency = new Map(slots.map((s) => [s.currency, s]));
  const bySymbol = new Map(slots.map((s) => [s.symbol, s]));
  const [bal, open] = await Promise.all([
    getBalances(key, account),
    listOrders(key, account, { status: "open", limit: 100 }),
  ]);
  let cash = bal.balances.find((b) => b.currency === QUOTE);
  if (!cash) {
    // An account from the Buenos Aires days holds pesos and no dollars: it gets
    // the visitor's dollars once, the first time it is read.
    const c = await creditAccount(key, account, { currency: QUOTE, amount: VISITOR_USD, reason: "reservations demo visitor" });
    cash = c.balance;
  }
  const holdings = bal.balances.flatMap((b) => {
    const s = byCurrency.get(b.currency);
    const qty = Number(b.total);
    return s && qty > 0 && s.closesAt > now ? [{ symbol: s.symbol, qty }] : [];
  });
  const orders = open.data
    .filter((o) => Number(o.remaining_qty) > 0 && bySymbol.has(o.market))
    .map((o) => ({ id: o.id, symbol: o.market, side: o.side, price: Number(o.price ?? 0) }));

  const symbols = [...new Set([...holdings.map((h) => h.symbol), ...orders.map((o) => o.symbol)])];
  const tables: Record<string, TableInfo> = {};
  const paid: Record<string, number> = {};
  if (symbols.length) {
    const sql = await db();
    const [rows, lastRows, paidRows] = await Promise.all([
      rowsFor(symbols),
      sql<{ symbol: string; price: string }[]>`
        select distinct on (symbol) symbol, price from reservas_events
        where symbol in ${sql(symbols)} and kind in ${sql(FILLS)} order by symbol, id desc`,
      sql<{ symbol: string; price: string }[]>`
        select distinct on (symbol) symbol, price from reservas_events
        where account = ${account} and symbol in ${sql(symbols)} and kind in ('compra', 'reventa')
        order by symbol, id desc`,
    ]);
    const last = new Map(lastRows.map((r) => [r.symbol, Number(r.price)]));
    for (const r of paidRows) paid[r.symbol] = Number(r.price);
    for (const sym of symbols) {
      const base = bySymbol.get(sym);
      const row = rows.get(sym);
      if (!base || !row) continue;
      const s = effective(base, row);
      const mine = new Set(orders.map((o) => o.id));
      const asks = row.orders.filter((o) => o.side === "sell").sort((x, y) => x.price - y.price);
      const bids = row.orders.filter((o) => o.side === "buy").sort((x, y) => y.price - x.price);
      tables[sym] = {
        symbol: sym, day: s.day, dow: s.dow, time: s.time, size: s.size, face: s.face, cap: s.cap,
        buyback: s.buyback, closesAt: s.closesAt,
        housePrice: asks.find((o) => o.kind === "lumbre")?.price ?? null,
        bestResale: asks.find((o) => o.kind !== "lumbre" && !mine.has(o.id))?.price ?? null,
        bestBid: bids.find((o) => o.kind !== "lumbre" && !mine.has(o.id))?.price ?? null,
        houseBid: bids.find((o) => o.kind === "lumbre")?.price ?? null,
        last: last.get(sym) ?? null,
      };
    }
  }
  return {
    account,
    cash: { available: Number(cash?.available ?? 0), held: Number(cash?.held ?? 0) },
    holdings,
    orders,
    tables,
    paid,
  };
}

export type VisitorAction =
  | { action: "buy"; symbol: string; price: number }
  | { action: "bid"; symbol: string; price: number }
  | { action: "sell"; symbol: string; price: number }
  | { action: "return"; symbol: string }
  | { action: "cancel"; symbol: string; orderId: string };

export async function visitorAct(
  key: string,
  account: string,
  act: VisitorAction,
  now: number,
  who: { name: string; kind: ActorKind } = { name: "Web guest", kind: "visita" },
): Promise<Outcome> {
  const base = windowSlots(now).find((s) => s.symbol === act.symbol);
  if (!base) return { order: null, filled: [], rested: false, error: "That table is not on the calendar." };
  const row = (await rowsFor([base.symbol])).get(base.symbol);
  if (!row) return { order: null, filled: [], rested: false, error: "The restaurant has not opened that table yet." };
  const slot = effective(base, row);
  if (slot.closesAt <= now) return { order: null, filled: [], rested: false, error: "Resale for that table has closed." };
  const sql = await db();
  const [{ n }] = await sql<{ n: number }[]>`
    select count(*)::int as n from reservas_events where account = ${account} and at > now() - interval '1 minute'`;
  if (n >= 20) return { order: null, filled: [], rested: false, error: "Too many orders in a minute. Give it a moment." };
  const a = await actors(key);
  const actor: Actor = { account, name: who.name, kind: who.kind };
  if (act.action === "cancel") {
    try {
      await cancel(key, a, actor, act.symbol, act.orderId);
      return { order: null, filled: [], rested: false };
    } catch (err) {
      await refresh(key, a, act.symbol);
      return { order: null, filled: [], rested: false, error: err instanceof Error ? err.message : String(err) };
    }
  }
  if (act.action === "return") {
    // Cancelling is selling the reservation back to the house at its buyback
    // price, immediately or not at all: a refund that rests on the book would
    // just be a cheap listing.
    const r = await place(key, a, actor, act.symbol, { side: "sell", price: String(slot.buyback), time_in_force: "ioc" });
    if (!r.error && r.filled.length === 0) {
      return { ...r, error: "The house has no refund open on this table right now. Try again in a minute." };
    }
    return r;
  }
  if (!Number.isFinite(act.price) || act.price <= 0 || act.price % tickFor(slot.size) !== 0) {
    return { order: null, filled: [], rested: false, error: `Prices go in steps of ${formatUsd(tickFor(slot.size))}.` };
  }
  // A buy limit above the cap is a limit nothing can reach past: nobody may sell
  // above it, so it is the cap. A listing or a bid above it is a mistake to say.
  if (act.action === "buy" && act.price > slot.cap) act = { ...act, price: slot.cap };
  if (act.price > slot.cap) {
    return { order: null, filled: [], rested: false, error: `The resale cap for this table is ${formatUsd(slot.cap)}.` };
  }
  return place(key, a, actor, act.symbol, {
    side: act.action === "sell" ? "sell" : "buy",
    price: String(act.price),
    time_in_force: act.action === "buy" ? "ioc" : "gtc",
  });
}

// ---------- the page's read ----------

export interface MarketView {
  symbol: string;
  day: string;
  dow: number;
  dayIndex: number;
  time: string;
  size: number;
  tables: number;
  face: number;
  cap: number;
  buyback: number;
  closesAt: number;
  closed: boolean;
  orders: RestingOrder[];
  last: number | null;
  prices: number[]; // the last fills, oldest first
  resales: number;
  primary: number;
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
}

export interface PendingSlot {
  symbol: string;
  day: string;
  dow: number;
  dayIndex: number;
  time: string;
  size: number;
  suggested: number;
  closesAt: number;
}

export interface StateView {
  now: number;
  ready: boolean;
  // The week the markets and the pending slots belong to (0 is this one); the
  // tape and the numbers are the whole window's.
  week: number;
  weekCount: number;
  markets: MarketView[];
  pending: PendingSlot[];
  tape: TapeEvent[];
  kpis: {
    primaryCount: number;
    primaryRevenue: number;
    buybacks: number;
    resales: number;
    resaleValue: number;
    commission: number;
    premiumAvg: number | null;
    agentBuys: number;
    personBuys: number;
    visitorBuys: number;
    actionsLastHour: number;
    openMarkets: number;
    venueTables: number;
  };
}

const FILLS = ["compra", "reventa", "venta", "devolucion"];
const KPI_TTL_MS = 15_000;
let kpiCache: { at: number; kpis: StateView["kpis"] } | null = null;

// The window's numbers, aggregated in the database: a month of markets at a
// thousand actions an hour is a tape nobody should read whole on every poll.
// Cached for a few seconds per instance, since every viewer asks the same thing.
async function windowKpis(now: number, symbols: string[]): Promise<StateView["kpis"]> {
  if (kpiCache && now - kpiCache.at < KPI_TTL_MS) return kpiCache.kpis;
  const sql = await db();
  const [groups, [{ n: actionsLastHour }], [open]] = await Promise.all([
    sql<{ kind: string; actor_kind: string; n: number; total: number; prem: number }[]>`
      select e.kind, e.actor_kind, count(*)::int as n, coalesce(sum(e.price), 0)::float8 as total,
        coalesce(sum(e.price::float8 / nullif(m.face, 0)), 0)::float8 as prem
      from reservas_events e join reservas_markets m on m.symbol = e.symbol
      where e.symbol in ${sql(symbols)} and e.kind in ${sql(FILLS)}
      group by e.kind, e.actor_kind`,
    sql<{ n: number }[]>`select count(*)::int as n from reservas_events where at > now() - interval '1 hour'`,
    sql<{ markets: number; tables: number }[]>`
      select count(*)::int as markets,
        coalesce(sum((select count(*) from jsonb_array_elements(orders) o
          where o->>'kind' = 'lumbre' and o->>'side' = 'sell')), 0)::int as tables
      from reservas_markets where symbol in ${sql(symbols)} and closes_at > now()`,
  ]);
  const k: StateView["kpis"] = {
    primaryCount: 0, primaryRevenue: 0, buybacks: 0, resales: 0, resaleValue: 0, commission: 0,
    premiumAvg: null, agentBuys: 0, personBuys: 0, visitorBuys: 0, actionsLastHour,
    openMarkets: open?.markets ?? 0, venueTables: open?.tables ?? 0,
  };
  let premSum = 0;
  for (const g of groups) {
    if (g.kind === "compra") { k.primaryCount += g.n; k.primaryRevenue += g.total; }
    else if (g.kind === "devolucion") { k.buybacks += g.n; k.primaryRevenue -= g.total; }
    else {
      k.resales += g.n; k.resaleValue += g.total; premSum += g.prem;
      if (g.kind === "reventa") {
        if (g.actor_kind === "agente") k.agentBuys += g.n;
        else if (g.actor_kind === "visita") k.visitorBuys += g.n;
        else k.personBuys += g.n;
      }
    }
  }
  k.commission = Math.round(k.resaleValue * COMMISSION);
  k.premiumAvg = k.resales ? premSum / k.resales : null;
  kpiCache = { at: now, kpis: k };
  return k;
}

export async function stateView(now: number, week = 0): Promise<StateView> {
  const w = Math.max(0, Math.min(WEEK_COUNT - 1, Math.floor(week) || 0));
  const all = windowSlots(now);
  const slots = all.filter((s) => s.dayIndex >= w * WEEK_DAYS && s.dayIndex < (w + 1) * WEEK_DAYS);
  const rows = await rowsFor(slots.map((s) => s.symbol));
  const pending = slots
    .filter((s) => !rows.has(s.symbol) && s.closesAt > now + OPEN_LEAD_MS)
    .map((s) => ({ symbol: s.symbol, day: s.day, dow: s.dow, dayIndex: s.dayIndex, time: s.time, size: s.size, suggested: s.face, closesAt: s.closesAt }));
  const sql = await db();
  const kpis = await windowKpis(now, all.map((s) => s.symbol));
  const symbols = [...rows.keys()];
  const [recent, counts, tape] = await Promise.all([
    symbols.length
      ? sql<{ symbol: string; price: string }[]>`
          select symbol, price from (
            select symbol, price, id, row_number() over (partition by symbol order by id desc) as rn
            from reservas_events where symbol in ${sql(symbols)} and kind in ${sql(FILLS)}
          ) x where rn <= 16 order by id asc`
      : Promise.resolve([]),
    symbols.length
      ? sql<{ symbol: string; primary_n: number; resale_n: number }[]>`
          select symbol, count(*) filter (where kind = 'compra')::int as primary_n,
            count(*) filter (where kind in ('reventa', 'venta'))::int as resale_n
          from reservas_events where symbol in ${sql(symbols)} and kind in ${sql(FILLS)}
          group by symbol`
      : Promise.resolve([]),
    sql<{ id: string; at: Date; symbol: string; kind: string; actor: string; actor_kind: string; counter: string | null; counter_kind: string | null; price: string | null }[]>`
      select id, at, symbol, kind, actor, actor_kind, counter, counter_kind, price from reservas_events
      where kind <> 'retira' order by at desc, id desc limit 60`,
  ]);
  const prices = new Map<string, number[]>();
  for (const r of recent) prices.set(r.symbol, [...(prices.get(r.symbol) ?? []), Number(r.price)]);
  const count = new Map(counts.map((c) => [c.symbol, c]));

  const markets: MarketView[] = slots.flatMap((base) => {
    const r = rows.get(base.symbol);
    if (!r) return [];
    const s = effective(base, r);
    const p = prices.get(s.symbol) ?? [];
    const closed = s.closesAt <= now;
    return [{
      symbol: s.symbol, day: s.day, dow: s.dow, dayIndex: s.dayIndex, time: s.time, size: s.size,
      tables: s.tables, face: s.face, cap: s.cap, buyback: s.buyback, closesAt: s.closesAt, closed,
      orders: closed ? [] : r.orders,
      last: p.length ? p[p.length - 1] : null,
      prices: p, resales: count.get(s.symbol)?.resale_n ?? 0, primary: count.get(s.symbol)?.primary_n ?? 0,
    }];
  });
  return {
    now, ready: rows.size > 0 || pending.length > 0 || kpis.openMarkets > 0, week: w, weekCount: WEEK_COUNT,
    markets, pending, kpis,
    tape: tape.map((t) => ({
      id: Number(t.id), at: t.at.toISOString(), symbol: t.symbol, kind: t.kind, actor: t.actor,
      actorKind: t.actor_kind, counter: t.counter, counterKind: t.counter_kind, price: t.price === null ? null : Number(t.price),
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
  if (/cinder|house|visitor|guest/i.test(clean)) {
    return { error: "Pick a name that does not read as the house or a web guest.", status: 400 };
  }
  const sql = await db();
  const [{ n }] = await sql<{ n: number }[]>`
    select count(*)::int as n from reservas_agents where created_at > now() - interval '1 hour'`;
  if (n >= AGENT_MINTS_PER_HOUR) return { error: "The door is busy: try again within the hour.", status: 429 };
  const account = await createVisitor(key);
  const token = "rsv_" + crypto.randomBytes(24).toString("base64url");
  await sql`insert into reservas_agents (token_hash, name, account) values (${tokenHash(token)}, ${clean}, ${account})`;
  actorsCache = null;
  return { token, account, name: clean };
}

export async function agentFromToken(header: string | null): Promise<{ name: string; account: string } | null> {
  const token = (header ?? "").replace(/^Bearer\s+/i, "").trim();
  if (!token.startsWith("rsv_")) return null;
  const sql = await db();
  const [row] = await sql<{ name: string; account: string }[]>`
    select name, account from reservas_agents where token_hash = ${tokenHash(token)}`;
  return row ?? null;
}

export interface AgentTable {
  symbol: string;
  date: string;
  weekday: string;
  time: string;
  party_size: number;
  status: "open" | "closed";
  house_price: number | null;
  house_tables_left: number;
  cheapest_resale: number | null;
  best_bid: number | null;
  face_value: number;
  resale_cap: number;
  house_refund: number;
  resale_closes_at: string;
}

const WEEKDAYS = ["Sunday", "Monday", "Tuesday", "Wednesday", "Thursday", "Friday", "Saturday"];

// agentTables is the calendar as data, from the database snapshot the page
// reads too, filtered by what an agent usually asks: a date, a party size, a
// time, a budget.
export async function agentTables(
  now: number,
  f: { date?: string; party?: number; time?: string; maxPrice?: number; limit?: number },
): Promise<AgentTable[]> {
  const slots = windowSlots(now).filter(
    (s) =>
      (!f.date || s.day === f.date) &&
      (!f.party || s.size === f.party) &&
      (!f.time || s.time === f.time) &&
      s.closesAt > now,
  );
  const rows = await rowsFor(slots.map((s) => s.symbol));
  const out: AgentTable[] = [];
  for (const base of slots) {
    const r = rows.get(base.symbol);
    if (!r) continue;
    const s = effective(base, r);
    const asks = r.orders.filter((o) => o.side === "sell").sort((x, y) => x.price - y.price);
    const house = asks.filter((o) => o.kind === "lumbre");
    const resale = asks.filter((o) => o.kind !== "lumbre");
    const bid = r.orders.filter((o) => o.side === "buy" && o.kind !== "lumbre").sort((x, y) => y.price - x.price)[0];
    const t: AgentTable = {
      symbol: s.symbol,
      date: s.day,
      weekday: WEEKDAYS[s.dow],
      time: s.time,
      party_size: s.size,
      status: "open",
      house_price: house[0]?.price ?? null,
      house_tables_left: house.length,
      cheapest_resale: resale[0]?.price ?? null,
      best_bid: bid?.price ?? null,
      face_value: s.face,
      resale_cap: s.cap,
      house_refund: s.buyback,
      resale_closes_at: new Date(s.closesAt).toISOString(),
    };
    const cheapest = Math.min(t.house_price ?? Infinity, t.cheapest_resale ?? Infinity);
    if (f.maxPrice && !(cheapest <= f.maxPrice)) continue;
    out.push(t);
    if (out.length >= (f.limit ?? 50)) break;
  }
  return out;
}
