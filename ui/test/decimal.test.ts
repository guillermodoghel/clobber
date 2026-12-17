// The arithmetic the widgets do on money. Every case here is one a float gets wrong or one the
// gateway would reject, which is the reason this module exists at all.
import { describe, expect, it } from "vitest";
import {
  addDec,
  changePct,
  compactSize,
  decimals,
  groupThousands,
  isMultipleOf,
  isZeroDec,
  mulDec,
  parseDec,
  subDec,
  toNumber,
} from "../src/core/decimal.js";

describe("parsing", () => {
  it("reads the wire's shapes and refuses everything else", () => {
    expect(parseDec("0.61")).toEqual({ units: 61n, scale: 2 });
    expect(parseDec("-12")).toEqual({ units: -12n, scale: 0 });
    expect(parseDec("1e3")).toBeNull();
    expect(parseDec("")).toBeNull();
    expect(parseDec(undefined)).toBeNull();
    expect(parseDec("0.6 1")).toBeNull();
  });

  it("reports the market's own scale from the string", () => {
    expect(decimals("0.610")).toBe(3);
    expect(decimals("142")).toBe(0);
  });
});

describe("arithmetic", () => {
  it("multiplies exactly where a float would not", () => {
    // 0.61 * 3 is 1.8299999999999998 in IEEE 754.
    expect(mulDec("0.61", "3", 2, "nearest")).toBe("1.83");
    expect(mulDec("0.1", "0.2", 2, "nearest")).toBe("0.02");
  });

  it("rounds a hold up, because the platform never escrows less than the fill can cost", () => {
    expect(mulDec("0.615", "3", 2, "up")).toBe("1.85");
    expect(mulDec("0.615", "3", 2, "down")).toBe("1.84");
    expect(mulDec("0.615", "3", 2, "nearest")).toBe("1.85");
  });

  it("adds and subtracts across scales", () => {
    expect(addDec("0.1", "0.20")).toBe("0.30");
    expect(subDec("1", "0.61")).toBe("0.39");
    expect(subDec("142.30", "142.29")).toBe("0.01");
    expect(addDec("x", "1")).toBeNull();
  });

  it("answers the tick and lot question", () => {
    expect(isMultipleOf("0.61", "0.01")).toBe(true);
    expect(isMultipleOf("0.615", "0.01")).toBe(false);
    expect(isMultipleOf("25", "1")).toBe(true);
    expect(isMultipleOf("0.5", "0")).toBeNull();
  });

  it("measures a change in scaled integers", () => {
    expect(changePct("0.58", "0.61")).toBe("+5.17");
    expect(changePct("0.61", "0.58")).toBe("-4.92");
    expect(changePct("100", "100")).toBe("0.00");
    expect(changePct("0", "1")).toBeNull();
  });

  it("formats for the eye without changing the value", () => {
    expect(groupThousands("1234567.89")).toBe("1,234,567.89");
    expect(compactSize("12400")).toBe("12K");
    expect(compactSize("1240")).toBe("1.2K");
    expect(compactSize("940")).toBe("940");
    expect(isZeroDec("0.00")).toBe(true);
    expect(isZeroDec("0.01")).toBe(false);
    expect(toNumber("0.61")).toBeCloseTo(0.61);
  });
});
