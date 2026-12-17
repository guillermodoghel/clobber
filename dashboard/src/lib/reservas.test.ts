// Run with: npm test (node --test, type stripping, no runner to install).

import assert from "node:assert/strict";
import { test } from "node:test";
import {
  CAP_X,
  WINDOW_DAYS,
  makeSlot,
  PEOPLE,
  dinerName,
  resalePrice,
  roundTick,
  tickFor,
  slotOfSymbol,
  validOpening,
  venueLadder,
  windowSlots,
  withPrice,
} from "./reservas.ts";

// 2026-09-23 18:00 in New York (EDT, UTC-4) is 22:00 UTC, a Wednesday.
const NOW = Date.UTC(2026, 8, 23, 22, 0);

test("the window is a month of thirteen slots a day", () => {
  const w = windowSlots(NOW);
  assert.equal(WINDOW_DAYS, 31);
  assert.equal(w.length, WINDOW_DAYS * 13);
  assert.equal(new Set(w.map((s) => s.symbol)).size, w.length);
  assert.equal(new Set(w.map((s) => s.currency)).size, w.length);
});

test("symbols and currencies fit the engine's shapes", () => {
  for (const s of windowSlots(NOW)) {
    assert.match(s.symbol, /^[A-Z0-9-]{3,48}$/);
    assert.match(s.currency, /^[A-Z0-9]{2,10}$/);
  }
});

test("the local day follows New York, not UTC", () => {
  // 02:00 UTC on the 24th is still the evening of the 23rd in New York.
  const late = Date.UTC(2026, 8, 24, 2, 0);
  const s = makeSlot(late, 0, "20:00", 4);
  assert.equal(s.day, "2026-09-23");
  assert.equal(s.symbol, "CINDER-0923-2000-P4");
  assert.equal(s.startsAt, Date.UTC(2026, 8, 24, 0, 0));
  assert.equal(s.closesAt, Date.UTC(2026, 8, 23, 22, 0));
});

test("across the end of daylight saving, 8 PM stays 8 PM", () => {
  // Sunday 2026-11-01 is the change: EDT (UTC-4) before, EST (UTC-5) after.
  // The window reaches it from the second week of October on.
  const before = makeSlot(NOW, 38, "20:00", 4);
  const after = makeSlot(NOW, 40, "20:00", 4);
  assert.equal(before.day, "2026-10-31");
  assert.equal(after.day, "2026-11-02");
  assert.equal(before.startsAt, Date.UTC(2026, 10, 1, 0, 0));
  assert.equal(after.startsAt, Date.UTC(2026, 10, 3, 1, 0));
});

test("a Saturday costs more than a Wednesday at the same time", () => {
  const wed = makeSlot(NOW, 0, "20:00", 4);
  const sat = makeSlot(NOW, 3, "20:00", 4);
  assert.equal(sat.dow, 6);
  assert.ok(sat.face > wed.face);
});

test("every price sits on the tick and the ladder never passes the cap", () => {
  for (const s of windowSlots(NOW)) {
    const step = tickFor(s.size);
    assert.equal(s.face % step, 0);
    assert.equal(s.cap, roundTick(s.face * CAP_X, s.size));
    const ladder = venueLadder(s);
    assert.equal(ladder.length, s.tables);
    for (let i = 0; i < ladder.length; i++) {
      assert.equal(ladder[i] % step, 0);
      assert.ok(ladder[i] <= s.cap);
      if (i > 0) assert.ok(ladder[i] >= ladder[i - 1]);
    }
    assert.ok(s.buyback < s.face);
  }
});

test("a symbol resolves only inside the window", () => {
  assert.equal(slotOfSymbol(NOW, "CINDER-0926-2000-P4")?.size, 4);
  assert.equal(slotOfSymbol(NOW, "CINDER-1020-2000-P4")?.size, 4);
  assert.equal(slotOfSymbol(NOW, "CINDER-1030-2000-P4"), null);
  assert.equal(slotOfSymbol(NOW, "LUMBRE-0926-2130-P4"), null);
});

test("an opening price moves the cap and the buyback with it", () => {
  const s = makeSlot(NOW, 3, "20:00", 4);
  const o = withPrice(s, 300);
  assert.equal(o.face, 300);
  assert.equal(o.cap, 750);
  assert.equal(o.buyback, 240);
  assert.equal(venueLadder(o)[0], 300);
});

test("an opening price is refused off the tick or far from the suggestion", () => {
  const s = makeSlot(NOW, 3, "20:00", 4);
  assert.equal(validOpening(s, s.face), null);
  assert.match(validOpening(s, s.face + 2) ?? "", /steps/);
  assert.match(validOpening(s, s.face * 10) ?? "", /between/);
  const room = makeSlot(NOW, 3, "19:30", 50);
  assert.match(validOpening(room, room.face + 5) ?? "", /steps/);
});

test("a fleet account gets a stable diner name from its id", () => {
  assert.equal(dinerName("acc_2fRk8Wq4vNc6"), dinerName("acc_2fRk8Wq4vNc6"));
  assert.ok(PEOPLE.includes(dinerName("acc_2fRk8Wq4vNc6")));
  // Across many ids the names spread over the whole list.
  const names = new Set(Array.from({ length: 200 }, (_, i) => dinerName("acc_" + i)));
  assert.equal(names.size, PEOPLE.length);
});

test("resalePrice marks up 5 to 50% on the tick, inside face and cap", () => {
  const s = makeSlot(NOW, 2, "20:00", 4);
  for (const r of [0, 0.3, 0.999, 1, -1, 2]) {
    const p = resalePrice(s.face, s.cap, s.size, r);
    assert.ok(p >= s.face && p <= s.cap, `price ${p} for r=${r}`);
    assert.equal(p % tickFor(s.size), 0);
  }
  assert.equal(resalePrice(100, 104, 4, 1), 104);
});
