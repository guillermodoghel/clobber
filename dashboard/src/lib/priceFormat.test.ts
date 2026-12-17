// Run with: npm test (node --test, type stripping, no runner to install).

import assert from "node:assert/strict";
import { test } from "node:test";
import {
  decimalsFromTick,
  formatDecimal,
  formatVolume,
  NO_READING,
} from "./priceFormat.ts";

test("decimalsFromTick reads precision, not scale", () => {
  assert.equal(decimalsFromTick("0.01"), 2);
  assert.equal(decimalsFromTick("0.001"), 3);
  assert.equal(decimalsFromTick("1"), 0);
  // The corridor's own tick, written at the settlement currency's scale: the
  // trailing zeros are the wire format, not six decimals worth reading.
  assert.equal(decimalsFromTick("0.010000"), 2);
  assert.equal(decimalsFromTick(undefined), 2);
  assert.equal(decimalsFromTick("nonsense"), 2);
});

test("formatDecimal keeps a column the same width as the value moves", () => {
  // SOL-ADA as it actually arrives on the feed, against its own tick.
  assert.equal(formatDecimal("4850.290000", 2), "4850.29");
  assert.equal(formatDecimal("4850.3", 2), "4850.30");
  // A binary market at tick 0.01: 0.5 is 0.50, so the column does not jump
  // between three and four characters on every trade.
  assert.equal(formatDecimal("0.5", 2), "0.50");
  assert.equal(formatDecimal("28.5", 2), "28.50");
});

test("formatDecimal says nothing rather than zero when there is no reading", () => {
  assert.equal(formatDecimal(undefined, 2), NO_READING);
  assert.equal(formatDecimal(null, 2), NO_READING);
  assert.equal(formatDecimal("", 2), NO_READING);
  // A zero that WAS read is a zero.
  assert.equal(formatDecimal("0", 2), "0.00");
});

test("formatDecimal hands back anything a float would mangle", () => {
  const huge = "12345678901234567890.5";
  assert.equal(formatDecimal(huge, 2), huge);
  assert.equal(formatDecimal("not a number", 2), "not a number");
});

test("formatVolume puts the digits where a volume is read", () => {
  assert.equal(formatVolume("37680"), "37,680");
  assert.equal(formatVolume("37680.4"), "37,680");
  // A market that trades fractions must not read as zero.
  assert.equal(formatVolume("36.851"), "36.85");
  assert.equal(formatVolume("0"), "0");
  assert.equal(formatVolume(undefined), NO_READING);
});
