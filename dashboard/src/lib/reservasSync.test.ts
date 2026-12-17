// Run with: npm test (node --test, type stripping, no runner to install).

import assert from "node:assert/strict";
import { test } from "node:test";
import {
  HOT_MS,
  MAX_LOOKBACK_MS,
  OVERLAP_MS,
  SETTLE_MS,
  classifyTrade,
  nextMark,
  pageReachedStart,
  pruneHot,
  readFrom,
  tradeLines,
  type SeenFill,
} from "./reservasSync.ts";

const VENUE = "acc_venue";
const T0 = Date.UTC(2026, 8, 27, 20, 0);

function fill(p: Partial<SeenFill> & { account: string; side: string; liquidity: string }): SeenFill {
  return {
    id: "fil_" + p.account + p.side,
    trade: "trd_1",
    order: "ord_" + p.account,
    market: "CINDER-0927-2000-P4",
    price: "150",
    qty: "1",
    created_at: new Date(T0).toISOString(),
    ...p,
  };
}

test("buying from the venue is a purchase, whoever rested", () => {
  const taker = classifyTrade([
    fill({ account: "acc_a", side: "buy", liquidity: "taker" }),
    fill({ account: VENUE, side: "sell", liquidity: "maker" }),
  ], VENUE);
  assert.equal(taker?.kind, "compra");
  assert.equal(taker?.actor, "acc_a");
  assert.equal(taker?.counter, VENUE);
  assert.equal(taker?.makerOrder, "ord_" + VENUE);
  // The venue's relisted ask crossing a resting bid is still a purchase.
  const maker = classifyTrade([
    fill({ account: "acc_a", side: "buy", liquidity: "maker" }),
    fill({ account: VENUE, side: "sell", liquidity: "taker" }),
  ], VENUE);
  assert.equal(maker?.kind, "compra");
  assert.equal(maker?.actor, "acc_a");
});

test("selling into the venue's buyback bid is a return", () => {
  const l = classifyTrade([
    fill({ account: "acc_a", side: "sell", liquidity: "taker" }),
    fill({ account: VENUE, side: "buy", liquidity: "maker" }),
  ], VENUE);
  assert.equal(l?.kind, "devolucion");
  assert.equal(l?.actor, "acc_a");
  assert.equal(l?.counter, VENUE);
});

test("between diners the taker's side decides", () => {
  const buy = classifyTrade([
    fill({ account: "acc_b", side: "buy", liquidity: "taker" }),
    fill({ account: "acc_s", side: "sell", liquidity: "maker" }),
  ], VENUE);
  assert.deepEqual([buy?.kind, buy?.actor, buy?.counter], ["reventa", "acc_b", "acc_s"]);
  const sell = classifyTrade([
    fill({ account: "acc_b", side: "buy", liquidity: "maker" }),
    fill({ account: "acc_s", side: "sell", liquidity: "taker" }),
  ], VENUE);
  assert.deepEqual([sell?.kind, sell?.actor, sell?.counter], ["venta", "acc_s", "acc_b"]);
});

test("one side read still classifies; the unread side is unknown", () => {
  const makerOnly = classifyTrade([fill({ account: "acc_s", side: "sell", liquidity: "maker" })], VENUE);
  assert.deepEqual([makerOnly?.kind, makerOnly?.actor, makerOnly?.counter], ["reventa", null, "acc_s"]);
  const takerOnly = classifyTrade([fill({ account: "acc_s", side: "sell", liquidity: "taker" })], VENUE);
  assert.deepEqual([takerOnly?.kind, takerOnly?.actor, takerOnly?.counter], ["venta", "acc_s", null]);
  assert.equal(classifyTrade([], VENUE), null);
});

test("tradeLines pairs by trade, drops duplicate reads, holds back a fresh one-sided trade", () => {
  const a = fill({ account: "acc_b", side: "buy", liquidity: "taker", trade: "trd_1" });
  const b = fill({ account: VENUE, side: "sell", liquidity: "maker", trade: "trd_1" });
  const lone = fill({ account: "acc_c", side: "buy", liquidity: "taker", trade: "trd_2", created_at: new Date(T0 + 5_000).toISOString() });
  const lines = tradeLines([a, b, a, lone], VENUE, T0 + 5_000 + SETTLE_MS - 1);
  assert.equal(lines.length, 1);
  assert.equal(lines[0].trade, "trd_1");
  const later = tradeLines([a, b, lone], VENUE, T0 + 5_000 + SETTLE_MS);
  assert.deepEqual(later.map((l) => l.trade), ["trd_1", "trd_2"]);
});

test("the read starts an overlap before the mark and never further back than the lookback", () => {
  const now = T0 + 3600_000;
  assert.equal(readFrom(now - 10_000, now), now - 10_000 - OVERLAP_MS);
  assert.equal(readFrom(0, now), now - MAX_LOOKBACK_MS);
  assert.equal(readFrom(now - 5 * 3600_000, now), now - MAX_LOOKBACK_MS);
});

test("the mark only moves forward", () => {
  const iso = (ms: number) => new Date(ms).toISOString();
  assert.equal(nextMark(T0, [iso(T0 - 1000), iso(T0 + 2000), iso(T0 + 1000)]), T0 + 2000);
  assert.equal(nextMark(T0, [iso(T0 - 1000)]), T0);
  assert.equal(nextMark(T0, ["not a date"]), T0);
  assert.equal(nextMark(0, []), 0);
});

test("a newest-first walk stops at the read's start or the last page", () => {
  const rows = (ms: number[]) => ms.map((m) => ({ created_at: new Date(m).toISOString() }));
  assert.equal(pageReachedStart(rows([T0 + 3, T0 + 2]), T0, "cur_x"), false);
  assert.equal(pageReachedStart(rows([T0 + 3, T0 - 1]), T0, "cur_x"), true);
  assert.equal(pageReachedStart(rows([T0 + 3]), T0, undefined), true);
  assert.equal(pageReachedStart([], T0, "cur_x"), true);
});

test("hot accounts expire", () => {
  const now = T0 + HOT_MS;
  assert.deepEqual(pruneHot({ a: now - 1000, b: T0 }, now), { a: now - 1000 });
  assert.deepEqual(pruneHot(undefined as never, now), {});
});
