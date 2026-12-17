// The venue feed, which is the banner's whole model: one subscription with no market filter, a
// reference price that is labelled for what it is, and a change measured from it.
import { describe, expect, it } from "vitest";
import { VenueFeed } from "../src/core/venue.js";
import type { WebSocketLike } from "../src/core/feed.js";

class FakeWS implements WebSocketLike {
  sent: string[] = [];
  onopen: ((ev?: unknown) => void) | null = null;
  onmessage: ((ev: { data: unknown }) => void) | null = null;
  onclose: ((ev?: { code?: number }) => void) | null = null;
  onerror: ((ev?: unknown) => void) | null = null;
  send(data: string): void {
    this.sent.push(data);
  }
  close(): void {
    this.onclose?.({ code: 1000 });
  }
  open(): void {
    this.onopen?.();
  }
  frame(obj: unknown): void {
    this.onmessage?.({ data: JSON.stringify(obj) });
  }
}

function venue(references?: Record<string, string>) {
  const sockets: FakeWS[] = [];
  const feed = new VenueFeed({
    url: "wss://feed.test",
    credential: { publishableKey: "pk_test_abc" },
    references,
    webSocket: () => {
      const ws = new FakeWS();
      sockets.push(ws);
      return ws;
    },
  });
  feed.connect();
  return { feed, sockets };
}

describe("VenueFeed", () => {
  it("subscribes with no market filter, which is what makes it venue wide", async () => {
    const { sockets } = venue();
    sockets[0].open();
    await Promise.resolve();
    const frames = sockets[0].sent.map((s) => JSON.parse(s));
    const sub = frames.find((f) => f.op === "subscribe");
    expect(sub.channels).toEqual(["ticker", "trades", "markets"]);
    expect(sub.markets).toBeUndefined();
  });

  it("measures the change from the host's reference and says so", async () => {
    const { feed, sockets } = venue({ "WILL-IT-RAIN-BA": "0.58" });
    sockets[0].open();
    await Promise.resolve();
    sockets[0].frame({ channel: "ticker", market: "WILL-IT-RAIN-BA", seq: 5, last_price: "0.61", ts: "t" });
    const m = feed.market("WILL-IT-RAIN-BA");
    expect(m?.changePct).toBe("+5.17");
    expect(m?.referenceKind).toBe("given");
  });

  it("falls back to the first price it saw and labels that a session, never a 24h", async () => {
    const { feed, sockets } = venue();
    sockets[0].open();
    await Promise.resolve();
    sockets[0].frame({ channel: "ticker", market: "SOL-USDC", seq: 5, last_price: "140.00", ts: "t" });
    sockets[0].frame({ channel: "trades", market: "SOL-USDC", seq: 6, prev: 5, price: "142.10", qty: "1", taker_side: "buy", ts: "t" });
    const m = feed.market("SOL-USDC");
    expect(m?.referenceKind).toBe("session");
    expect(m?.reference).toBe("140.00");
    expect(m?.changePct).toBe("+1.50");
    expect(m?.direction).toBe("up");
  });

  it("takes a reference handed over later and flips the label without reconnecting", async () => {
    const { feed, sockets } = venue();
    sockets[0].open();
    await Promise.resolve();
    sockets[0].frame({ channel: "ticker", market: "FED-CUTS-MAR", seq: 5, last_price: "0.72", ts: "t" });
    feed.setReference("FED-CUTS-MAR", "0.60");
    const m = feed.market("FED-CUTS-MAR");
    expect(m?.referenceKind).toBe("given");
    expect(m?.changePct).toBe("+20.00");
  });

  it("keeps the venue in the order markets first appeared", async () => {
    const { feed, sockets } = venue();
    sockets[0].open();
    await Promise.resolve();
    for (const market of ["B", "A", "C"]) {
      sockets[0].frame({ channel: "ticker", market, seq: 1, last_price: "1.00", ts: "t" });
    }
    expect(feed.markets().map((m) => m.symbol)).toEqual(["B", "A", "C"]);
  });
});
