// Decimal strings, exactly as they arrive on the wire, with the arithmetic done in BigInt.
//
// The engine's rule (integers only, decimal strings at the boundary) does not stop at the
// gateway: a widget that shows a buyer what a hold will cost is doing the same sum the ledger
// will do, and 0.61 * 3 in IEEE 754 is 1.8299999999999998. Every number a component computes
// from wire values goes through here, and everything here is scaled integers.
//
// Wire shape: an optional sign, digits, an optional fraction. No exponent, ever: the contract's
// decimal strings are plain, and a value this parser cannot read is reported as null rather
// than guessed at, because a guessed price is worse than a blank cell.

export interface Dec {
  /** Value as an integer count of 10^-scale units, sign included. */
  units: bigint;
  scale: number;
}

const DEC = /^[+-]?\d+(\.\d+)?$/;

export function parseDec(s: string | undefined | null): Dec | null {
  if (typeof s !== "string") return null;
  const t = s.trim();
  if (t === "" || !DEC.test(t)) return null;
  const neg = t.startsWith("-");
  const body = t.replace(/^[+-]/, "");
  const dot = body.indexOf(".");
  const digits = dot < 0 ? body : body.slice(0, dot) + body.slice(dot + 1);
  const scale = dot < 0 ? 0 : body.length - dot - 1;
  const units = BigInt(digits) * (neg ? -1n : 1n);
  return { units, scale };
}

/** decimals reports how many fraction digits a wire value carries, which is the market's own
 * scale: the gateway formats every price at the market's tick and every size at its lot, so the
 * string itself is the authority on how a column should be aligned. */
export function decimals(s: string | undefined | null): number {
  const d = parseDec(s);
  return d ? d.scale : 0;
}

export function formatDec(d: Dec, scale?: number): string {
  const target = scale ?? d.scale;
  const v = rescale(d, target);
  const neg = v.units < 0n;
  const digits = (neg ? -v.units : v.units).toString().padStart(target + 1, "0");
  const int = digits.slice(0, digits.length - target) || "0";
  const frac = target > 0 ? "." + digits.slice(digits.length - target) : "";
  return (neg ? "-" : "") + int + frac;
}

/** rescale moves a value to another scale. Widening is exact; narrowing truncates toward zero,
 * so callers that must not lose value (a hold, a cost) round away from zero themselves. */
export function rescale(d: Dec, scale: number): Dec {
  if (scale === d.scale) return d;
  if (scale > d.scale) {
    return { units: d.units * 10n ** BigInt(scale - d.scale), scale };
  }
  return { units: d.units / 10n ** BigInt(d.scale - scale), scale };
}

function align(a: Dec, b: Dec): [bigint, bigint, number] {
  const scale = Math.max(a.scale, b.scale);
  return [rescale(a, scale).units, rescale(b, scale).units, scale];
}

export function addDec(a: string, b: string): string | null {
  const x = parseDec(a);
  const y = parseDec(b);
  if (!x || !y) return null;
  const [u, v, scale] = align(x, y);
  return formatDec({ units: u + v, scale });
}

export function subDec(a: string, b: string): string | null {
  const x = parseDec(a);
  const y = parseDec(b);
  if (!x || !y) return null;
  const [u, v, scale] = align(x, y);
  return formatDec({ units: u - v, scale });
}

/** mulDec multiplies exactly, then presents at `scale`. A hold rounds up (the platform never
 * escrows less than the fill can cost), which is why the rounding mode is a parameter and not a
 * detail: the same product shown as an estimate rounds to nearest instead. */
export function mulDec(
  a: string,
  b: string,
  scale: number,
  rounding: "up" | "nearest" | "down" = "up",
): string | null {
  const x = parseDec(a);
  const y = parseDec(b);
  if (!x || !y) return null;
  const product: Dec = { units: x.units * y.units, scale: x.scale + y.scale };
  if (scale >= product.scale) return formatDec(product, scale);
  const div = 10n ** BigInt(product.scale - scale);
  const neg = product.units < 0n;
  const mag = neg ? -product.units : product.units;
  let q = mag / div;
  const rem = mag % div;
  if (rem !== 0n) {
    if (rounding === "up") q += 1n;
    else if (rounding === "nearest" && rem * 2n >= div) q += 1n;
  }
  return formatDec({ units: neg ? -q : q, scale });
}

export function cmpDec(a: string, b: string): number | null {
  const x = parseDec(a);
  const y = parseDec(b);
  if (!x || !y) return null;
  const [u, v] = align(x, y);
  return u < v ? -1 : u > v ? 1 : 0;
}

export function isZeroDec(s: string | undefined | null): boolean {
  const d = parseDec(s);
  return d ? d.units === 0n : false;
}

/** toNumber is the one place a decimal string becomes a float, and it exists because pixels are
 * floats: a canvas coordinate and a bar width cannot be BigInt. Never feed its result back into
 * a displayed value. */
export function toNumber(s: string | undefined | null): number {
  const d = parseDec(s);
  if (!d) return NaN;
  return Number(d.units) / 10 ** d.scale;
}

/** changePct is the banner's number: (to - from) / from, as a signed percentage with two
 * fraction digits, computed in scaled integers so a long price does not drift. */
export function changePct(from: string, to: string): string | null {
  const a = parseDec(from);
  const b = parseDec(to);
  if (!a || !b || a.units === 0n) return null;
  const scale = Math.max(a.scale, b.scale);
  const u = rescale(a, scale).units;
  const v = rescale(b, scale).units;
  // Four extra digits: two for the percent, two kept for the fraction, rounded to nearest.
  const scaled = ((v - u) * 1000000n) / u;
  const hundredths = (scaled + (scaled >= 0n ? 50n : -50n)) / 100n;
  const s = formatDec({ units: hundredths, scale: 2 });
  return hundredths > 0n ? "+" + s : s;
}

/** groupThousands puts separators in the integer part of an already formatted value. Display
 * only: the grouped string never goes back on the wire. */
export function groupThousands(s: string, separator = ","): string {
  const d = parseDec(s);
  if (!d) return s;
  const [int, frac] = s.replace(/^[+-]/, "").split(".");
  const grouped = int.replace(/\B(?=(\d{3})+(?!\d))/g, separator);
  return (s.startsWith("-") ? "-" : "") + grouped + (frac ? "." + frac : "");
}

/** compactSize renders a size for a column that has to hold a whole venue: 12,400 becomes
 * 12.4K. Ladders keep the full number; the banner and the tape do not have the width. */
export function compactSize(s: string): string {
  const n = toNumber(s);
  if (!isFinite(n)) return s;
  const abs = Math.abs(n);
  if (abs >= 1000000) return (n / 1000000).toFixed(abs >= 10000000 ? 0 : 1) + "M";
  if (abs >= 1000) return (n / 1000).toFixed(abs >= 10000 ? 0 : 1) + "K";
  return groupThousands(s);
}

/** isMultipleOf answers the tick and lot question exactly. A price of 0.615 on a market whose
 * tick is 0.01 is refused by the gateway, and a ticket that can say so before the round trip is
 * the difference between a validation error and a rejected order. */
export function isMultipleOf(value: string, step: string): boolean | null {
  const v = parseDec(value);
  const s = parseDec(step);
  if (!v || !s || s.units === 0n) return null;
  const scale = Math.max(v.scale, s.scale);
  const a = rescale(v, scale).units;
  const b = rescale(s, scale).units;
  return a % b === 0n;
}
