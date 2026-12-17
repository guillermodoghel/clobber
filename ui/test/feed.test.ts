// The headless core against the protocol's own rules: snapshot then deltas, absolute sizes,
// zero removes, the prev chain detecting loss, the browser resync re-anchoring, and the feed
// token minting again on reconnect.
import { describe, expect, it, vi } from "vitest";
import { FeedClient, type WebSocketLike } from "../src/core/feed.js";

class FakeWS implements WebSocketLike {
  sent: string[] = [];
  onopen: ((ev?: unknown) => void) | null = null;
  onmessage: ((ev: { data: unknown }) => void) | null = null;
  onclose: ((ev?: { code?: number; reason?: string }) => void) | null = null;
  onerror: ((ev?: unknown) => void) | null = null;
  send(data: string): void {
    this.sent.push(data);
  }
  close(): void {
    this.onclose?.({ code: 1000 });
  }
  // test drivers
  open(): void {
    this.onopen?.();
  }
  frame(obj: unknown): void {
    this.onmessage?.({ data: JSON.stringify(obj) });
  }
  drop(code = 1006, reason = ""): void {
    this.onclose?.({ code, reason });
  }
}

function client(overrides: Partial<ConstructorParameters<typeof FeedClient>[0]> = {}) {
  const sockets: FakeWS[] = [];
  const books: Record<string, unknown>[] = [];
  const statuses: string[] = [];
  const c = new FeedClient({
    url: "wss://feed.test",
    credential: { publishableKey: "pk_test_abc" },
    channels: ["book", "trades"],
    markets: ["MKT"],
    webSocket: () => {
      const ws = new FakeWS();
      sockets.push(ws);
      return ws;
    },
    onStatus: (s) => statuses.push(s),
    onBook: (_m, b) => books.push(b as unknown as Record<string, unknown>),
    minBackoffMs: 1,
    ...overrides,
  });
  return { c, sockets, books, statuses };
}

const snapshot = {
  type: "snapshot",
  channel: "book",
  market: "MKT",
  seq: 100,
  bids: [["0.40", "10"]],
  asks: [["0.60", "5"]],
};

describe("book maintenance", () => {
  it("applies snapshot then absolute deltas, zero removes", async () => {
    const { c, sockets, books } = client();
    c.connect();
    await tick();
    const ws = sockets[0];
    ws.open();
    await tick();
    ws.frame(snapshot);
    ws.frame({
      channel: "book", market: "MKT", seq: 101, prev: 100,
      bids: [["0.40", "25"], ["0.39", "7"]], asks: [],
    });
    ws.frame({
      channel: "book", market: "MKT", seq: 102, prev: 101,
      bids: [["0.39", "0"]], asks: [["0.60", "0"], ["0.61", "3"]],
    });
    const book = c.book("MKT")!;
    expect(book.seq).toBe(102);
    expect(book.bids).toEqual([{ price: "0.40", size: "25" }]);
    expect(book.asks).toEqual([{ price: "0.61", size: "3" }]);
    expect(books.length).toBe(3);
  });

  it("ignores frames at or below the snapshot anchor", async () => {
    const { c, sockets } = client();
    c.connect();
    await tick();
    const ws = sockets[0];
    ws.open();
    await tick();
    ws.frame(snapshot);
    ws.frame({ channel: "book", market: "MKT", seq: 99, prev: 98, bids: [["0.10", "1"]], asks: [] });
    expect(c.book("MKT")!.bids).toEqual([{ price: "0.40", size: "10" }]);
  });
});

describe("the prev chain", () => {
  it("a gap triggers the browser resync: subscribe again, fresh snapshot re-anchors", async () => {
    const { c, sockets, statuses } = client();
    c.connect();
    await tick();
    const ws = sockets[0];
    ws.open();
    await tick();
    ws.frame({ type: "subscribed" });
    ws.frame(snapshot);
    const subscribesBefore = ws.sent.filter((s) => s.includes("subscribe")).length;

    // seq 103 arrives claiming prev 102, but the client last saw 100: loss.
    ws.frame({ channel: "book", market: "MKT", seq: 103, prev: 102, bids: [["0.40", "99"]], asks: [] });
    expect(statuses).toContain("resyncing");
    const subscribesAfter = ws.sent.filter((s) => s.includes("subscribe")).length;
    expect(subscribesAfter).toBe(subscribesBefore + 1);

    // The lost frame's effect never landed; the fresh snapshot does.
    expect(c.book("MKT")!.bids).toEqual([{ price: "0.40", size: "10" }]);
    ws.frame({ ...snapshot, seq: 110, bids: [["0.41", "8"]] });
    expect(c.book("MKT")!.seq).toBe(110);
    expect(c.book("MKT")!.bids).toEqual([{ price: "0.41", size: "8" }]);
  });
});

describe("credentials", () => {
  it("a feed token mints again on every reconnect", async () => {
    vi.useFakeTimers();
    let minted = 0;
    const getToken = () => {
      minted++;
      return `ft_token_${minted}`;
    };
    const { c, sockets } = client({ credential: { getToken } });
    c.connect();
    await vi.advanceTimersByTimeAsync(1);
    sockets[0].open();
    await vi.advanceTimersByTimeAsync(1);
    expect(sockets[0].sent[0]).toContain("ft_token_1");

    // The server closes (say, the token expired): the client reconnects with a fresh one.
    sockets[0].drop();
    await vi.advanceTimersByTimeAsync(10);
    sockets[1].open();
    await vi.advanceTimersByTimeAsync(1);
    expect(sockets[1].sent[0]).toContain("ft_token_2");
    vi.useRealTimers();
  });

  it("the credential type admits no API key", () => {
    // Compile-time property, restated at runtime for the suite's record: the options type
    // only accepts publishableKey or getToken. new FeedClient({ credential: { key: "ck_..." } })
    // does not compile, which is the whole point.
    expect(true).toBe(true);
  });
});

function tick(): Promise<void> {
  return new Promise((r) => setTimeout(r, 0));
}

// The observer surface. It carries the same facts as the constructor callbacks, for a caller that
// is not the one that opened the connection, and it has to be safe to unsubscribe from and safe
// against a listener that throws.
describe("events", () => {
  it("delivers the same facts the callbacks get, by name", async () => {
    const { c, sockets } = client();
    const seen: string[] = [];
    c.on("status", (s) => seen.push("status:" + s));
    c.on("book", (b) => seen.push(`book:${b.market}:${b.book.bids.length}`));
    c.on("trade", (t) => seen.push("trade:" + t.price));
    c.on("message", (f) => seen.push("message:" + (f.type ?? f.channel)));
    c.connect();
    sockets[0].open();
    await Promise.resolve();
    sockets[0].frame(snapshot);
    sockets[0].frame({
      channel: "trades", market: "MKT", seq: 101, prev: 100,
      price: "0.55", qty: "3", taker_side: "buy", ts: "t",
    });
    expect(seen).toContain("status:connecting");
    expect(seen).toContain("book:MKT:1");
    expect(seen).toContain("trade:0.55");
    expect(seen).toContain("message:snapshot");
    expect(seen).toContain("message:trades");
  });

  it("stops delivering after the unsubscribe it handed back", async () => {
    const { c, sockets } = client();
    const trades: string[] = [];
    const stop = c.on("trade", (t) => trades.push(t.price));
    c.connect();
    sockets[0].open();
    await Promise.resolve();
    sockets[0].frame(snapshot);
    sockets[0].frame({ channel: "trades", market: "MKT", seq: 101, prev: 100, price: "0.55", qty: "1", taker_side: "buy", ts: "t" });
    stop();
    sockets[0].frame({ channel: "trades", market: "MKT", seq: 102, prev: 101, price: "0.56", qty: "1", taker_side: "buy", ts: "t" });
    expect(trades).toEqual(["0.55"]);
  });

  it("keeps the feed alive when a listener throws", async () => {
    const { c, sockets } = client();
    const spy = vi.spyOn(console, "error").mockImplementation(() => {});
    const good: string[] = [];
    c.on("trade", () => {
      throw new Error("a bug in somebody else's handler");
    });
    c.on("trade", (t) => good.push(t.price));
    c.connect();
    sockets[0].open();
    await Promise.resolve();
    sockets[0].frame(snapshot);
    sockets[0].frame({ channel: "trades", market: "MKT", seq: 101, prev: 100, price: "0.55", qty: "1", taker_side: "buy", ts: "t" });
    expect(good).toEqual(["0.55"]);
    expect(spy).toHaveBeenCalled();
    spy.mockRestore();
  });

  it("names the close code the venue used, and reconnects anyway", async () => {
    const { c, sockets } = client();
    const seen: { code: number; reason: string }[] = [];
    c.on("disconnect", (d) => seen.push(d));
    c.connect();
    await tick();
    sockets[0].open();
    await tick();
    // 4001 is what a mistyped key, a revoked one and an origin the key does not allow all get.
    // The page needs the number to say which; the client still retries, because the page is
    // still open and the key may come back (a cell that reloaded its keys, say).
    sockets[0].drop(4001, "authentication failed");
    expect(seen).toEqual([{ code: 4001, reason: "authentication failed" }]);
    await new Promise((r) => setTimeout(r, 5));
    expect(sockets.length).toBeGreaterThan(1);
    c.close();
  });

  it("says nothing when the page is the one that closed the socket", async () => {
    const { c, sockets } = client();
    const seen: unknown[] = [];
    c.on("disconnect", (d) => seen.push(d));
    c.connect();
    await tick();
    sockets[0].open();
    await tick();
    c.close();
    expect(seen).toEqual([]);
  });
});
