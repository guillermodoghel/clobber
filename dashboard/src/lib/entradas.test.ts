// Run with: npm test (node --test, type stripping, no runner to install).

import assert from "node:assert/strict";
import { test } from "node:test";
import {
  CAP_X,
  FANS,
  SECTION,
  SECTIONS,
  TIERS,
  fanName,
  houseTiers,
  makeSlot,
  sectionOfSymbol,
  slotOfSymbol,
  validQty,
  windowShows,
  windowSlots,
} from "./entradas.ts";

// 2026-09-27 12:00 in New York (EDT, UTC-4) is 16:00 UTC, a Sunday.
const NOW = Date.UTC(2026, 8, 27, 16, 0);

test("the window is five weeks of friday and saturday shows", () => {
  const shows = windowShows(NOW);
  assert.equal(shows.length, 10);
  assert.ok(shows.every((s) => s.dow === 5 || s.dow === 6));
  assert.equal(shows[0].day, "2026-10-02");
  assert.equal(shows[shows.length - 1].day, "2026-10-31");
});

test("every slot has a unique symbol and a valid asset code", () => {
  const w = windowSlots(NOW);
  assert.equal(w.length, 10 * SECTIONS.length);
  assert.equal(new Set(w.map((s) => s.symbol)).size, w.length);
  assert.equal(new Set(w.map((s) => s.currency)).size, w.length);
  for (const s of w) {
    assert.match(s.currency, /^[A-Z0-9]{3,10}$/);
    assert.match(s.symbol, /^[A-Z0-9-]{3,48}$/);
  }
  const first = w[0];
  assert.equal(first.symbol, "GLASS-261002-PIT");
  assert.equal(first.currency, "G61002PIT");
});

test("a show starts at 8 PM New York time and resale closes an hour before", () => {
  const [fri] = windowShows(NOW);
  // 2026-10-02 20:00 EDT is 2026-10-03 00:00 UTC.
  assert.equal(fri.startsAt, Date.UTC(2026, 9, 3, 0, 0));
  assert.equal(fri.closesAt, fri.startsAt - 3600_000);
  // After the clocks change: 2026-11-06 20:00 EST is 2026-11-07 01:00 UTC.
  const later = windowShows(Date.UTC(2026, 10, 1, 16, 0)).find((s) => s.day === "2026-11-06");
  assert.equal(later?.startsAt, Date.UTC(2026, 10, 7, 1, 0));
});

test("saturday costs more, and the cap is twice face on the section's tick", () => {
  const [fri, sat] = windowShows(NOW);
  const f = makeSlot(fri, "LWR");
  const s = makeSlot(sat, "LWR");
  assert.equal(f.face, SECTION.LWR.base);
  assert.ok(s.face > f.face);
  assert.equal(f.cap, f.face * CAP_X);
  const suite = makeSlot(sat, "STE");
  assert.equal(suite.face % 50, 0);
  assert.equal(suite.cap % 50, 0);
});

test("the box office's tiers hold the whole allocation, rising, under the cap", () => {
  for (const sec of SECTIONS) {
    const slot = makeSlot(windowShows(NOW)[0], sec);
    const tiers = houseTiers(slot);
    assert.equal(tiers.reduce((n, t) => n + t.qty, 0), slot.allocation, sec);
    assert.ok(tiers.length <= TIERS);
    assert.equal(tiers[0].price, slot.face);
    for (let i = 1; i < tiers.length; i++) assert.ok(tiers[i].price > tiers[i - 1].price, sec);
    assert.ok(tiers.every((t) => t.price <= slot.cap && t.price % slot.tick === 0 && t.qty > 0));
  }
});

test("a symbol is only accepted when the window shows it", () => {
  assert.equal(slotOfSymbol(NOW, "GLASS-261002-FLR")?.section, "FLR");
  assert.equal(slotOfSymbol(NOW, "GLASS-261001-FLR"), null); // a thursday
  assert.equal(slotOfSymbol(NOW, "GLASS-261002-VIP"), null);
  assert.equal(slotOfSymbol(NOW, "CINDER-1002-2000-P4"), null);
  assert.equal(sectionOfSymbol("GLASS-261002-STE"), "STE");
});

test("a fan's name is stable and from the list", () => {
  assert.equal(fanName("acct_1"), fanName("acct_1"));
  assert.ok(FANS.includes(fanName("acct_2")));
});

test("quantities are whole, one to eight", () => {
  assert.ok(validQty(1) && validQty(8));
  assert.ok(!validQty(0) && !validQty(9) && !validQty(1.5));
});
