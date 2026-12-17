/**
 * The gallery's write side, which is demo code with two jobs that are not decoration: a grammar
 * that turns a text message into an order, and a simulated venue that crosses it. Both are what
 * the "Order channels" section claims are real on a page whose phones and bots are not, so both
 * get a test. This file is JavaScript rather than TypeScript because it imports ui/demo, which
 * ships as plain modules the page loads directly and tsc does not compile.
 */
import { describe, expect, it } from "vitest";
import { parseOrder, planOrder } from "../demo/channels.js";
import { createSimVenue } from "../demo/sim.js";

const MARKET = {
  symbol: "WILL-IT-RAIN-BA",
  kind: "binary",
  tickSize: "0.01",
  lotSize: "1",
  settlementCurrency: "USDC",
};

describe("parseOrder", () => {
  it("reads the shape people actually text", () => {
    const read = parseOrder("buy 25 @ 0.62", MARKET);
    expect(read.ok).toBe(true);
    expect(read.order).toMatchObject({
      market: "WILL-IT-RAIN-BA",
      side: "buy",
      type: "limit",
      price: "0.62",
      qty: "25",
      timeInForce: "ioc",
    });
  });

  it("takes the words a message carries: case, at, market, lifetimes, post only", () => {
    expect(parseOrder("SELL 10 AT 0.55", MARKET).order).toMatchObject({ side: "sell", price: "0.55" });
    expect(parseOrder("b 3 @ 0.10 fok", MARKET).order).toMatchObject({ side: "buy", timeInForce: "fok" });
    expect(parseOrder("buy 40 market", MARKET).order).toMatchObject({ type: "market", price: undefined });
    expect(parseOrder("buy 40 @ 0.30 post", MARKET).order).toMatchObject({ postOnly: true, timeInForce: "gtc" });
    expect(parseOrder("buy 1,000 @ 0.30", MARKET).order).toMatchObject({ qty: "1000" });
  });

  it("refuses rather than guesses, and says what would have worked", () => {
    expect(parseOrder("", MARKET).ok).toBe(false);
    expect(parseOrder("hello", MARKET).error).toMatch(/buy or sell/);
    expect(parseOrder("buy", MARKET).error).toMatch(/how many/);
    expect(parseOrder("buy 25", MARKET).error).toMatch(/what price/);
    expect(parseOrder("buy 25 @ 0.615", MARKET).error).toMatch(/steps of 0.01/);
    expect(parseOrder("buy 2.5 @ 0.61", MARKET).error).toMatch(/steps of 1/);
    expect(parseOrder("buy 25 @ 1.20", MARKET).error).toMatch(/between 0.01 and 0.99/);
    expect(parseOrder("buy 25 FED-CUTS-MAR @ 0.61", MARKET).error).toMatch(/WILL-IT-RAIN-BA only/);
  });

  it("checks the tick in decimal, where 0.62 is a multiple of 0.01", () => {
    // 0.62 / 0.01 is 61.99999999999999 in binary floating point, so the naive check refuses a
    // price the venue accepts, which is the worst kind of refusal: correct input, wrong answer.
    for (const price of ["0.01", "0.07", "0.29", "0.62", "0.83", "0.99"]) {
      expect(parseOrder(`buy 1 @ ${price}`, MARKET).ok).toBe(true);
    }
  });
});

describe("planOrder, the scripted agent", () => {
  const touch = { bid: "0.59", ask: "0.61" };

  it("reads the touch for the side it is taking", () => {
    expect(planOrder("buy 25 at the touch", MARKET, touch).order).toMatchObject({ side: "buy", price: "0.61", qty: "25" });
    expect(planOrder("sell 25 at the touch", MARKET, touch).order).toMatchObject({ side: "sell", price: "0.59" });
  });

  it("knows a limit is a ceiling on a buy and a floor on a sell", () => {
    expect(planOrder("buy 40 under 0.65", MARKET, touch).order).toMatchObject({ side: "buy", price: "0.65" });
    expect(planOrder("sell 40 over 0.55", MARKET, touch).order).toMatchObject({ side: "sell", price: "0.55" });
    // The two that mean the opposite of what they say. An agent that picks one anyway is an agent
    // that sells a position at a price nobody agreed to.
    expect(planOrder("sell 40 under 0.55", MARKET, touch)).toMatchObject({ ok: false, error: expect.stringContaining("floor") });
    expect(planOrder("buy 40 over 0.55", MARKET, touch)).toMatchObject({ ok: false, error: expect.stringContaining("ceiling") });
  });

  it("refuses an instruction with no size and one with no price", () => {
    expect(planOrder("buy some", MARKET, touch).ok).toBe(false);
    expect(planOrder("buy 100 if it is cheap", MARKET, touch)).toMatchObject({
      ok: false,
      error: expect.stringContaining("not a price"),
    });
  });
});

describe("the simulated venue's write side", () => {
  const venue = () => createSimVenue({ seed: 7 });

  it("crosses a marketable order and publishes the fill on the feed", () => {
    const v = venue();
    try {
      const frames = [];
      const socket = v.transport();
      socket.onmessage = (ev) => frames.push(JSON.parse(ev.data));
      socket.send(JSON.stringify({ op: "subscribe", channels: ["book", "trades"], markets: [MARKET.symbol] }));
      frames.length = 0;

      const ask = v.top(MARKET.symbol).ask;
      const result = v.submit({
        market: MARKET.symbol,
        side: "buy",
        type: "limit",
        price: ask,
        qty: "5",
        timeInForce: "ioc",
        postOnly: false,
      });

      expect(result.ok).toBe(true);
      expect(result.status).toBe("filled");
      expect(result.filledQty).toBe("5");
      expect(result.avgPrice).toBe(Number(ask).toFixed(2));

      const trades = frames.filter((f) => f.channel === "trades");
      expect(trades.length).toBeGreaterThan(0);
      expect(trades[0]).toMatchObject({ taker_side: "buy", price: ask });
      // The seq is the market's own, shared with the book delta that came with it, and it moves.
      const books = frames.filter((f) => f.channel === "book");
      expect(books.length).toBeGreaterThan(0);
      expect(trades[0].seq).toBeGreaterThan(books[0].seq);
      socket.close();
    } finally {
      v.stop();
    }
  });

  it("rests what a gtc limit cannot fill, and reports it as resting", () => {
    const v = venue();
    try {
      const bid = v.top(MARKET.symbol).bid;
      const result = v.submit({
        market: MARKET.symbol,
        side: "buy",
        type: "limit",
        price: bid,
        qty: "7",
        timeInForce: "gtc",
        postOnly: false,
      });
      expect(result).toMatchObject({ ok: true, status: "open", filledQty: "0", restingQty: "7" });
      expect(Number(v.top(MARKET.symbol).bidQty)).toBeGreaterThanOrEqual(7);
    } finally {
      v.stop();
    }
  });

  it("refuses a post only that would cross, and a fok with nothing behind it", () => {
    const v = venue();
    try {
      const { ask, askQty } = v.top(MARKET.symbol);
      const crossing = { market: MARKET.symbol, side: "buy", type: "limit", price: ask, qty: "1" };
      expect(v.submit({ ...crossing, timeInForce: "gtc", postOnly: true })).toMatchObject({
        ok: false,
        error: expect.stringContaining("would_take_liquidity"),
      });
      const tooBig = String(Number(askQty) + 100000);
      expect(v.submit({ ...crossing, qty: tooBig, timeInForce: "fok", postOnly: false }).ok).toBe(false);
    } finally {
      v.stop();
    }
  });

  it("refuses an order on a halted market", () => {
    const v = venue();
    try {
      v.halt(MARKET.symbol);
      const result = v.submit({
        market: MARKET.symbol,
        side: "buy",
        type: "market",
        qty: "1",
        timeInForce: "ioc",
        postOnly: false,
      });
      expect(result).toMatchObject({ ok: false, error: expect.stringContaining("halted") });
    } finally {
      v.stop();
    }
  });
});
