// Run with: npm test (node --test, type stripping, no runner to install).

import assert from "node:assert/strict";
import { test } from "node:test";
import {
  countByFilter,
  filterAndSortMarkets,
  isMarketStatusFilter,
  marketGroup,
  matchesFilter,
  sortMarkets,
} from "./marketFilters.ts";

const MARKETS = [
  { status: "resolved", symbol: "R1" },
  { status: "open", symbol: "O1" },
  { status: "closed", symbol: "C1" },
  { status: "halted", symbol: "H1" },
  { status: "open", symbol: "O2" },
  { status: "settled", symbol: "S1" },
  { status: "draft", symbol: "D1" },
];

test("marketGroup: open and halted are their own group, everything else settled", () => {
  assert.equal(marketGroup("open"), "open");
  assert.equal(marketGroup("halted"), "halted");
  for (const status of ["closed", "resolved", "settled", "draft"]) {
    assert.equal(marketGroup(status), "settled");
  }
});

test("matchesFilter: all matches everything, resolved matches resolved and settled", () => {
  assert.equal(matchesFilter("open", "all"), true);
  assert.equal(matchesFilter("closed", "all"), true);
  assert.equal(matchesFilter("resolved", "resolved"), true);
  assert.equal(matchesFilter("settled", "resolved"), true);
  assert.equal(matchesFilter("closed", "resolved"), false);
  assert.equal(matchesFilter("open", "halted"), false);
  assert.equal(matchesFilter("closed", "closed"), true);
});

test("isMarketStatusFilter rejects anything not a real chip", () => {
  assert.equal(isMarketStatusFilter("open"), true);
  assert.equal(isMarketStatusFilter("resolved"), true);
  assert.equal(isMarketStatusFilter("draft"), false);
  assert.equal(isMarketStatusFilter(undefined), false);
  assert.equal(isMarketStatusFilter(""), false);
});

test("countByFilter tallies each market into exactly one bucket, plus all", () => {
  assert.deepEqual(countByFilter(MARKETS), {
    all: 7,
    open: 2,
    halted: 1,
    closed: 1,
    resolved: 2,
  });
});

test("sortMarkets: open first, then halted, then settled, stable within a group", () => {
  const sorted = sortMarkets(MARKETS).map((m) => m.symbol);
  assert.deepEqual(sorted, ["O1", "O2", "H1", "R1", "C1", "S1", "D1"]);
});

test("filterAndSortMarkets narrows then orders", () => {
  const resolved = filterAndSortMarkets(MARKETS, "resolved").map((m) => m.symbol);
  assert.deepEqual(resolved, ["R1", "S1"]);

  const all = filterAndSortMarkets(MARKETS, "all").map((m) => m.symbol);
  assert.deepEqual(all, ["O1", "O2", "H1", "R1", "C1", "S1", "D1"]);
});

test("filterAndSortMarkets on an empty filter result", () => {
  assert.deepEqual(filterAndSortMarkets(MARKETS, "halted").map((m) => m.symbol), ["H1"]);
  assert.deepEqual(filterAndSortMarkets([], "open"), []);
});
