// The concert tickets demo (/demoEntradasReventa, CLO-289), the sibling of the
// reservations demo: a fictional artist, Juniper Vale, plays a stadium
// residency (every Friday and Saturday night at Meridian Stadium, New York),
// and every show sells its tickets through Clobber and lets them be resold on
// the same book. Each section of each show is its own pair market in a
// dedicated environment: the base asset is a ticket for that section (one unit
// per ticket), quoted in USD. The box office is an account that holds the
// section's allocation and rests it in price tiers, a block of tickets per
// tier, each tier dearer than the last, so the "dynamic price" is the book: the
// cheapest block goes first and the next tier is the new price. The resale cap
// is the market's max_price, so the engine refuses a listing above it, and the
// market closes by itself an hour before the show (closes_at).
//
// Unlike a restaurant table, a ticket is fungible inside its section and a fan
// buys several at once: orders carry a quantity, up to MAX_PER_ORDER.
//
// This file is the pure half: the schedule, the prices and the names, with no
// imports but the zone arithmetic of ./reservas (pure too), so node:test drives
// it. The IO half is entradasStore.ts.

import { localDay, localToUtc } from "./reservas.ts";

export const TZ = "America/New_York";
// Five weeks of shows open at once, about ten nights.
export const WINDOW_DAYS = 35;
export const SHOW_DOWS = [5, 6]; // friday, saturday
export const SHOW_TIME = "20:00";
export const DOORS_TIME = "18:30";
export const CLOSE_BEFORE_MS = 3600_000; // resale closes an hour before the show

export const ARTIST = "Juniper Vale";
export const TOUR = "The Glasshouse Residency";
export const VENUE_NAME = "Meridian Stadium";
export const HOUSE_NAME = "Box office";
export const HOUSE_REF = "meridian-box-office";

export const QUOTE = "USD";
export const CAP_X = 2; // the resale ceiling, as a multiple of face value
export const ROYALTY = 0.1; // the artist's and the venue's cut of every resale, reported, not charged by the engine
export const TIERS = 5; // the box office releases each section in this many price tiers
export const TIER_STEP = 0.12; // each tier costs 12% of face more than the last
export const MAX_PER_ORDER = 8;

export const SECTIONS = ["PIT", "FLR", "LWR", "CLB", "UPR", "STE"] as const;
export type Section = (typeof SECTIONS)[number];

export interface SectionInfo {
  name: string;
  blurb: string;
  base: number; // face value on a friday, in dollars
  allocation: number; // tickets the box office sells per show
  tick: number;
  unit: string; // what one unit is
}

export const SECTION: Record<Section, SectionInfo> = {
  PIT: { name: "Floor pit", blurb: "Standing, against the stage", base: 245, allocation: 60, tick: 1, unit: "ticket" },
  FLR: { name: "Floor", blurb: "Standing, general admission", base: 159, allocation: 180, tick: 1, unit: "ticket" },
  LWR: { name: "Lower bowl", blurb: "Sections 101 to 136, reserved seats", base: 129, allocation: 300, tick: 1, unit: "ticket" },
  CLB: { name: "Club level", blurb: "Sections 201 to 230, lounge access", base: 209, allocation: 120, tick: 1, unit: "ticket" },
  UPR: { name: "Upper bowl", blurb: "Sections 301 to 346, the whole stage in view", base: 69, allocation: 360, tick: 1, unit: "ticket" },
  STE: { name: "Suite", blurb: "A private box for 12, catering included", base: 4800, allocation: 6, tick: 50, unit: "suite" },
};

const DOW_MUL: Record<number, number> = { 5: 1, 6: 1.1 };

export const FANS = [
  "Ava M.", "Liam K.", "Zoe T.", "Mateo R.", "Harper S.", "Eli W.", "Nora J.", "Caleb D.", "Ruby H.", "Owen F.",
];
export const AGENT_NAMES = ["TicketScout", "EncoreAI", "Setlist Agent", "FrontRow.ai"];

// The kinds are data codes, stored on every tape row; the page labels them.
export type ActorKind = "agent" | "fan" | "guest" | "house";

export function roundTick(n: number, tick: number): number {
  return Math.max(tick, Math.round(n / tick) * tick);
}

export interface Show {
  day: string; // 2026-10-09, local
  dow: number;
  dayIndex: number; // 0 = today
  startsAt: number; // epoch ms
  closesAt: number;
}

export interface Slot extends Show {
  symbol: string; // GLASS-261009-PIT
  currency: string; // G61009PIT, the ticket asset (10 chars max)
  section: Section;
  allocation: number;
  face: number;
  cap: number;
  tick: number;
}

const p2 = (n: number) => String(n).padStart(2, "0");

// windowShows is every show night from today to WINDOW_DAYS-1 days ahead,
// whether or not its resale has closed yet (tonight's closes at seven).
export function windowShows(now: number): Show[] {
  const out: Show[] = [];
  const [hh, mm] = SHOW_TIME.split(":").map(Number);
  for (let i = 0; i < WINDOW_DAYS; i++) {
    const { y, m, d, dow } = localDay(now, i);
    if (!SHOW_DOWS.includes(dow)) continue;
    const startsAt = localToUtc(y, m, d, hh, mm);
    out.push({ day: `${y}-${p2(m)}-${p2(d)}`, dow, dayIndex: i, startsAt, closesAt: startsAt - CLOSE_BEFORE_MS });
  }
  return out;
}

export function makeSlot(show: Show, section: Section): Slot {
  const info = SECTION[section];
  const face = roundTick(info.base * (DOW_MUL[show.dow] ?? 1), info.tick);
  const code = show.day.slice(3, 4) + show.day.slice(5, 7) + show.day.slice(8, 10); // 61009
  return {
    ...show,
    symbol: `GLASS-${show.day.slice(2, 4)}${show.day.slice(5, 7)}${show.day.slice(8, 10)}-${section}`,
    currency: `G${code}${section}`,
    section,
    allocation: info.allocation,
    face,
    cap: roundTick(face * CAP_X, info.tick),
    tick: info.tick,
  };
}

export function windowSlots(now: number): Slot[] {
  return windowShows(now).flatMap((s) => SECTIONS.map((sec) => makeSlot(s, sec)));
}

const SYMBOL = /^GLASS-\d{6}-(PIT|FLR|LWR|CLB|UPR|STE)$/;
export const DEMO_MARKET = /^GLASS-/;

// slotOfSymbol finds the window slot a symbol names, or null: a visitor's
// order is only accepted for a market this page itself shows.
export function slotOfSymbol(now: number, symbol: string): Slot | null {
  if (!SYMBOL.test(symbol)) return null;
  return windowSlots(now).find((s) => s.symbol === symbol) ?? null;
}

export function sectionOfSymbol(symbol: string): Section | null {
  const s = symbol.slice(symbol.lastIndexOf("-") + 1);
  return (SECTIONS as readonly string[]).includes(s) ? (s as Section) : null;
}

// houseTiers is the box office's asks when a market opens: the allocation cut
// into TIERS blocks (the remainder goes to the first ones), each TIER_STEP of
// face above the last, never above the cap.
export function houseTiers(slot: Pick<Slot, "allocation" | "face" | "cap" | "tick">): { price: number; qty: number }[] {
  const n = Math.min(TIERS, slot.allocation);
  const per = Math.floor(slot.allocation / n);
  const extra = slot.allocation - per * n;
  return Array.from({ length: n }, (_, k) => ({
    price: Math.min(slot.cap, roundTick(slot.face * (1 + TIER_STEP * k), slot.tick)),
    qty: per + (k < extra ? 1 : 0),
  }));
}

// fanName is the stable name of an account the demo did not create (the
// sandbox fleet's crowd): an FNV-1a hash of the account id into the fans'
// list, so the same account reads as the same person everywhere, on every
// instance, with nothing stored.
export function fanName(account: string): string {
  let h = 0x811c9dc5;
  for (let i = 0; i < account.length; i++) {
    h ^= account.charCodeAt(i);
    h = Math.imul(h, 0x01000193) >>> 0;
  }
  return FANS[h % FANS.length];
}

export function formatUsd(n: number): string {
  return "$" + Math.round(n).toLocaleString("en-US");
}

// validQty is the page's and the agents' rule on a quantity: a whole number of
// units, one to MAX_PER_ORDER.
export function validQty(q: number): boolean {
  return Number.isInteger(q) && q >= 1 && q <= MAX_PER_ORDER;
}

// The dashboard's own record of the demo, next to the cell's, in the shape of
// the reservations demo's (see reservasMigrationSQL): the environment's admin
// key encrypted, the last snapshot of each book with its owners, the tape, the
// sync's cursors and the agents' tokens (their sha256 only).
export function entradasMigrationSQL(): string[] {
  return [
    `create table if not exists entradas_config (
      id text primary key,
      env_id text not null,
      admin_key_encrypted text not null,
      created_at timestamptz not null default now()
    )`,
    `create table if not exists entradas_markets (
      symbol text primary key,
      currency text not null,
      day date not null,
      section text not null,
      allocation int not null,
      face bigint not null,
      cap bigint not null,
      closes_at timestamptz not null,
      orders jsonb not null default '[]',
      gone jsonb not null default '[]',
      swept boolean not null default false,
      updated_at timestamptz not null default now()
    )`,
    `create table if not exists entradas_events (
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
      qty int not null default 1,
      ref text
    )`,
    `create index if not exists entradas_events_by_at on entradas_events (at desc)`,
    `create index if not exists entradas_events_by_account on entradas_events (account, at desc)`,
    `create index if not exists entradas_events_by_symbol on entradas_events (symbol, id desc)`,
    `create unique index if not exists entradas_events_ref on entradas_events (ref) where ref is not null`,
    `create table if not exists entradas_sync (
      id text primary key,
      synced_at timestamptz not null default 'epoch',
      reconciled_at timestamptz not null default 'epoch',
      fills_mark bigint not null default 0,
      orders_mark bigint not null default 0,
      owners jsonb not null default '[]',
      hot jsonb not null default '{}'
    )`,
    `insert into entradas_sync (id) values ('main') on conflict (id) do nothing`,
    `create table if not exists entradas_agents (
      token_hash text primary key,
      name text not null,
      account text not null,
      created_at timestamptz not null default now()
    )`,
    `create index if not exists entradas_agents_by_created on entradas_agents (created_at desc)`,
  ];
}
