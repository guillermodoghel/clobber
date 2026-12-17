// The reservations demo (/demoReservasReventa, CLO-283): a restaurant, Cinder & Rye,
// sells its tables through Clobber and lets them be resold on the same book.
// Every table slot (a night, a time, a party size) is its own pair market in a
// dedicated environment: the base asset is the reservation itself (one unit per
// table), quoted in USD. The venue is an account that holds the tables and
// rests one ask per table on a rising ladder, so the "dynamic price" is simply
// the book: the cheapest table goes first. The resale cap is the market's
// max_price, so the engine refuses a listing above it, and the market closes
// by itself two hours before the slot (closes_at).
//
// This file is the pure half: the schedule, the prices and the names, free of
// imports so node:test drives it. The IO half is reservasStore.ts.

// New York, with its daylight saving: the window of a month can cross the
// change (the first Sunday of November), so offsets come from the zone
// database per instant, never from a constant.
export const TZ = "America/New_York";
// A month ahead, every slot open (2026-09-23).
export const WINDOW_DAYS = 31;
export const WEEK_DAYS = 7;
export const WEEK_COUNT = Math.ceil(WINDOW_DAYS / WEEK_DAYS);
export const SIZES = [2, 4, 6, 10, 50] as const;
export type Size = (typeof SIZES)[number];
export const SIZE_LABEL: Record<Size, string> = {
  2: "For two",
  4: "Table",
  6: "Large table",
  10: "Long table",
  50: "Private room",
};
const SIZE_CODE: Record<Size, string> = { 2: "A", 4: "B", 6: "C", 10: "D", 50: "E" };
export const TIMES = ["18:30", "20:00", "21:30"] as const;
export const TIMES_50 = ["19:30"] as const;
export const TABLES: Record<Size, number> = { 2: 6, 4: 5, 6: 3, 10: 1, 50: 1 };
// The reservation fee, in dollars, credited against the bill on the night.
const BASE: Record<Size, number> = { 2: 75, 4: 150, 6: 250, 10: 450, 50: 12000 };
const DAY_MUL = [1.1, 0.75, 0.8, 0.9, 1.05, 1.45, 1.65]; // sun..sat
const TIME_MUL: Record<string, number> = { "18:30": 0.85, "19:30": 1, "20:00": 1.3, "21:30": 1.0 };

export const QUOTE = "USD";
export const TICK = 5;
export const CAP_X = 2.5; // the resale ceiling, as a multiple of face value
export const BUYBACK_X = 0.8; // what the venue refunds on a cancellation
export const COMMISSION = 0.1; // the venue's cut of every resale, reported, not charged by the engine
export const LADDER_STEP = 0.12; // each table the venue sells costs 12% of face more than the last
export const CLOSE_BEFORE_MS = 2 * 3600_000;

export const VENUE_NAME = "Cinder & Rye";
export const VENUE_REF = "cinder-rye";
// The codes that name a market and its asset: a fresh prefix, because the
// assets of the earlier Buenos Aires demo (R...) are still configured on the
// environment and a code cannot be reused for a different market.
const SYMBOL_PREFIX = "CINDER";
const ASSET_PREFIX = "C";
export const AGENTS = ["ConciergeAI", "TableScout", "Tripmate", "Maitre.ai", "Palate Agent"];
export const PEOPLE = ["Olivia R.", "James P.", "Sophie L.", "Ethan G.", "Maya C.", "Noah B.", "Chloe F."];
// The kinds are data codes, stored on every tape row; the page labels them.
export type ActorKind = "agente" | "persona" | "visita" | "lumbre";
export interface SimActor {
  ref: string;
  name: string;
  kind: ActorKind;
}
// The crowd the dashboard used to play itself, retired by CLO-287: the sandbox
// fleet trades here now with its own accounts. The list stays so the old
// accounts keep their names and the maintenance pass can release what they
// left resting.
export const SIM_ACTORS: SimActor[] = [
  ...AGENTS.map((n) => ({ ref: "agent:" + n, name: n, kind: "agente" as const })),
  ...PEOPLE.map((n) => ({ ref: "guest:" + n, name: n, kind: "persona" as const })),
];
export function actorOfRef(ref: string): SimActor | null {
  if (ref === VENUE_REF) return { ref, name: VENUE_NAME, kind: "lumbre" };
  return SIM_ACTORS.find((a) => a.ref === ref) ?? null;
}

export function tickFor(size?: number): number {
  return size === 50 ? 100 : TICK;
}

export function roundTick(n: number, size?: number): number {
  const step = tickFor(size);
  return Math.max(step, Math.round(n / step) * step);
}

export interface Slot {
  symbol: string; // CINDER-0926-2000-P4
  currency: string; // C09262000B, the reservation asset (10 chars max)
  day: string; // 2026-09-26, local
  dow: number; // 0 = sunday
  dayIndex: number; // 0 = today
  time: string; // 20:00
  size: Size;
  tables: number;
  face: number; // USD
  cap: number; // max_price
  buyback: number;
  startsAt: number; // epoch ms
  closesAt: number; // epoch ms
}

const PARTS = new Intl.DateTimeFormat("en-US", {
  timeZone: TZ, hourCycle: "h23", year: "numeric", month: "2-digit", day: "2-digit", hour: "2-digit", minute: "2-digit",
});

// wallClock is the New York calendar and clock at an instant.
function wallClock(ms: number): { y: number; m: number; d: number; hh: number; mm: number } {
  const p = Object.fromEntries(PARTS.formatToParts(new Date(ms)).map((x) => [x.type, x.value]));
  return { y: +p.year, m: +p.month, d: +p.day, hh: +p.hour, mm: +p.minute };
}

// zoneOffsetMs is local minus UTC at an instant (-4 h in summer, -5 h in winter).
export function zoneOffsetMs(ms: number): number {
  const w = wallClock(ms);
  return Date.UTC(w.y, w.m - 1, w.d, w.hh, w.mm) - Math.floor(ms / 60_000) * 60_000;
}

// localToUtc is the instant a New York wall time names; the second pass settles
// the offset on the far side of a change.
export function localToUtc(y: number, m: number, d: number, hh: number, mm: number): number {
  const wall = Date.UTC(y, m - 1, d, hh, mm);
  const first = wall - zoneOffsetMs(wall);
  return wall - zoneOffsetMs(first);
}

// localDay is the New York calendar day `offset` days from `now`.
export function localDay(now: number, offset: number): { y: number; m: number; d: number; dow: number } {
  const w = wallClock(now);
  const t = new Date(Date.UTC(w.y, w.m - 1, w.d + offset));
  return { y: t.getUTCFullYear(), m: t.getUTCMonth() + 1, d: t.getUTCDate(), dow: t.getUTCDay() };
}

const p2 = (n: number) => String(n).padStart(2, "0");

export function timesFor(size: Size): readonly string[] {
  return size === 50 ? TIMES_50 : TIMES;
}

export function makeSlot(now: number, dayIndex: number, time: string, size: Size): Slot {
  const { y, m, d, dow } = localDay(now, dayIndex);
  const [hh, mm] = time.split(":").map(Number);
  const startsAt = localToUtc(y, m, d, hh, mm);
  const face = roundTick(BASE[size] * DAY_MUL[dow] * TIME_MUL[time], size);
  const hhmm = p2(hh) + p2(mm);
  return {
    symbol: `${SYMBOL_PREFIX}-${p2(m)}${p2(d)}-${hhmm}-P${size}`,
    currency: `${ASSET_PREFIX}${p2(m)}${p2(d)}${hhmm}${SIZE_CODE[size]}`,
    day: `${y}-${p2(m)}-${p2(d)}`,
    dow,
    dayIndex,
    time,
    size,
    tables: TABLES[size],
    face,
    cap: roundTick(face * CAP_X, size),
    buyback: roundTick(face * BUYBACK_X, size),
    startsAt,
    closesAt: startsAt - CLOSE_BEFORE_MS,
  };
}

// windowSlots is every slot from today to WINDOW_DAYS-1 days ahead, whether or
// not it has closed yet (tonight's early slots close during the afternoon).
export function windowSlots(now: number): Slot[] {
  const out: Slot[] = [];
  for (let d = 0; d < WINDOW_DAYS; d++) {
    for (const size of SIZES) {
      for (const t of timesFor(size)) out.push(makeSlot(now, d, t, size));
    }
  }
  return out;
}

const SYMBOL = /^CINDER-(\d{2})(\d{2})-(\d{2})(\d{2})-P(2|4|6|10|50)$/;

// slotOfSymbol finds the window slot a symbol names, or null: a visitor's
// order is only accepted for a market this page itself shows.
export function slotOfSymbol(now: number, symbol: string): Slot | null {
  if (!SYMBOL.test(symbol)) return null;
  return windowSlots(now).find((s) => s.symbol === symbol) ?? null;
}

// venueLadder is the venue's asks when a market opens: one table per price,
// each LADDER_STEP of face above the last, never above the cap.
export function venueLadder(slot: Slot): number[] {
  return Array.from({ length: slot.tables }, (_, k) =>
    Math.min(slot.cap, roundTick(slot.face * (1 + LADDER_STEP * k), slot.size)),
  );
}

// dinerName is the stable name of an account the demo did not create (the
// sandbox fleet's crowd, CLO-287): an FNV-1a hash of the account id into the
// diners' list, so the same account reads as the same person on every book and
// every tape line, on every instance, with nothing stored.
export function dinerName(account: string): string {
  let h = 0x811c9dc5;
  for (let i = 0; i < account.length; i++) {
    h ^= account.charCodeAt(i);
    h = Math.imul(h, 0x01000193) >>> 0;
  }
  return PEOPLE[h % PEOPLE.length];
}

// resalePrice is what a holder asks when it lists a table: face plus a markup
// of 5 to 50%, on the market's tick, never above the cap and never under face.
export function resalePrice(face: number, cap: number, size: Size, r: number): number {
  const p = roundTick(face * (1.05 + 0.45 * Math.min(1, Math.max(0, r))), size);
  return Math.min(cap, Math.max(roundTick(face, size), p));
}

export function formatUsd(n: number): string {
  return "$" + Math.round(n).toLocaleString("en-US");
}

// The dashboard's own record of the demo, next to the cell's. reservas_config
// holds the environment's admin key, encrypted like every other key this
// dashboard keeps. reservas_markets is the last snapshot of each book (the
// resting orders with their owners) and reservas_events the tape, both kept
// up to date from the cell by the sync a page read runs (CLO-287, see
// reservasSync.ts), so a page view reads the database and only the sync reads
// the cell.
export function reservasMigrationSQL(): string[] {
  return [
    `create table if not exists reservas_config (
      id text primary key,
      env_id text not null,
      admin_key_encrypted text not null,
      created_at timestamptz not null default now()
    )`,
    `create table if not exists reservas_markets (
      symbol text primary key,
      currency text not null,
      day date not null,
      slot_time text not null,
      size int not null,
      tables int not null,
      face bigint not null,
      cap bigint not null,
      buyback bigint not null,
      closes_at timestamptz not null,
      orders jsonb not null default '[]',
      swept boolean not null default false,
      updated_at timestamptz not null default now()
    )`,
    `create table if not exists reservas_events (
      id bigserial primary key,
      at timestamptz not null default now(),
      symbol text not null,
      kind text not null,
      actor text not null,
      actor_kind text not null,
      account text,
      counter text,
      counter_kind text,
      price bigint,
      qty int not null default 1
    )`,
    `create index if not exists reservas_events_by_at on reservas_events (at desc)`,
    `create index if not exists reservas_events_by_account on reservas_events (account, at desc)`,
  ];
}

// The orders a writer knows are gone while the projection still lists them
// (reservasStore.ts, refresh), and the one-off correction of the tape recorded
// before that was known: its buys were attributed to nobody, which made every
// purchase from the venue read as a resale.
// The agents' door (CLO-283): an AI agent registers under a name of its own and
// gets a bearer token, kept here only as its sha256, bound to one demo account.
export function reservasAgentsMigrationSQL(): string[] {
  return [
    `create table if not exists reservas_agents (
      token_hash text primary key,
      name text not null,
      account text not null,
      created_at timestamptz not null default now()
    )`,
    `create index if not exists reservas_agents_by_created on reservas_agents (created_at desc)`,
  ];
}

export function reservasMonthMigrationSQL(): string[] {
  return [
    `create index if not exists reservas_events_by_symbol on reservas_events (symbol, id desc)`,
  ];
}

// The sync from the cell (CLO-287): one row of cursors, and a ref on every
// tape line that came from the cell (the trade id of a fill, the order id of an
// offer), unique, so a sync that reads the same fill twice writes it once.
export function reservasSyncMigrationSQL(): string[] {
  return [
    `create table if not exists reservas_sync (
      id text primary key,
      synced_at timestamptz not null default 'epoch',
      reconciled_at timestamptz not null default 'epoch',
      fills_mark bigint not null default 0,
      orders_mark bigint not null default 0,
      owners jsonb not null default '[]',
      hot jsonb not null default '{}'
    )`,
    `insert into reservas_sync (id) values ('main') on conflict (id) do nothing`,
    `alter table reservas_events add column if not exists ref text`,
    `create unique index if not exists reservas_events_ref on reservas_events (ref) where ref is not null`,
  ];
}

export function reservasGoneMigrationSQL(): string[] {
  return [
    `alter table reservas_markets add column if not exists gone jsonb not null default '[]'`,
    `delete from reservas_events where kind in ('compra', 'reventa', 'venta', 'devolucion') and counter is null`,
  ];
}

// ---------- the owner's opening price ----------

// Every slot of the window opens by itself at the suggested price, so the
// calendar is full a month ahead; the owner's panel opens, at a price of their
// own, only what the maintenance pass has not reached yet (it opens
// CREATES_PER_RUN a minute, so a new window fills in about half an hour, and
// afterwards the one new day a day).
export const AUTO_OPEN_DAYS = WINDOW_DAYS;

// withPrice is the slot as the owner opened it: the opening price is the first
// table's, and the cap and the buyback follow it.
export function withPrice(slot: Slot, face: number): Slot {
  return {
    ...slot,
    face,
    cap: roundTick(face * CAP_X, slot.size),
    buyback: roundTick(face * BUYBACK_X, slot.size),
  };
}

// openingBounds keeps an opening price sane: from a third of the suggestion to
// four times it, on the slot's tick.
export function openingBounds(slot: Slot): { min: number; max: number; step: number } {
  return {
    min: roundTick(slot.face * 0.3, slot.size),
    max: roundTick(slot.face * 4, slot.size),
    step: tickFor(slot.size),
  };
}

export function validOpening(slot: Slot, price: number): string | null {
  const b = openingBounds(slot);
  if (!Number.isInteger(price) || price % b.step !== 0) return `Prices go in steps of ${formatUsd(b.step)}.`;
  if (price < b.min || price > b.max) return `For this table, between ${formatUsd(b.min)} and ${formatUsd(b.max)}.`;
  return null;
}
