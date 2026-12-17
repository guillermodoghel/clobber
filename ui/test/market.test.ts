/**
 * @vitest-environment happy-dom
 *
 * mountMarket as a page rather than as a widget: which panels it draws, and what it asks the
 * venue for once it has drawn them. The subscription is the interesting half, because a panel
 * that is not on screen has no business costing a channel.
 *
 * Every case here leaves the chart out on purpose: lightweight-charts wants a real 2D context
 * and happy-dom has none, which is the same reason the candle widget is missing from
 * widgets.test.ts. The chart's own contract is checked by scripts/live-check.mjs against a real
 * cell. Leaving it out is not a workaround here, it is the feature: a page without a chart is
 * exactly what `panels` exists to allow.
 */
import { beforeEach, describe, expect, it } from "vitest";
import type { WebSocketLike } from "../src/core/feed.js";
import { mountMarket } from "../src/vanilla/market.js";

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
  frames(op: string): Record<string, unknown>[] {
    return this.sent.map((s) => JSON.parse(s) as Record<string, unknown>).filter((f) => f.op === op);
  }
}

const tick = () => new Promise((r) => setTimeout(r, 0));

let host: HTMLElement;
let sockets: FakeWS[];

beforeEach(() => {
  document.body.innerHTML = "";
  host = document.createElement("div");
  document.body.appendChild(host);
  sockets = [];
});

function page(panels: ("summary" | "chart" | "book" | "depth" | "tape" | "ticket")[], extra = {}) {
  return mountMarket({
    target: host,
    url: "wss://feed.test",
    credential: { publishableKey: "pk_test_abc" },
    market: "MKT",
    panels,
    webSocket: () => {
      const ws = new FakeWS();
      sockets.push(ws);
      return ws;
    },
    ...extra,
  });
}

const drawn = (root: HTMLElement): string[] =>
  Array.from(root.querySelectorAll<HTMLElement>("[data-clobber]"))
    .map((n) => n.dataset.clobber ?? "")
    .filter((k) => k !== "market");

const channels = async (ws: FakeWS): Promise<string[]> => {
  ws.onopen?.();
  await tick();
  return (ws.frames("subscribe")[0]?.channels as string[]) ?? [];
};

describe("market page panels", () => {
  it("draws the panels it was given and nothing else", () => {
    const p = page(["summary", "book"]);
    expect(drawn(p.el)).toEqual(["market-summary", "order-book"]);
    expect(p.panels()).toEqual(["summary", "book"]);
  });

  it("asks only for the channels the drawn panels need", async () => {
    const p = page(["book", "tape"]);
    expect(await channels(sockets[0])).toEqual(["markets", "book", "trades"]);
    p.destroy();
  });

  it("does not draw a ticket without a submit adapter, whatever the list says", () => {
    const p = page(["book", "ticket"]);
    expect(drawn(p.el)).toEqual(["order-book"]);
    expect(p.el.dataset.ticket).toBe("0");
  });

  it("keeps the page's own order when a panel is turned on later", () => {
    const p = page(["tape"]);
    p.setPanels(["summary", "book", "tape"]);
    expect(drawn(p.el)).toEqual(["market-summary", "order-book", "trade-tape"]);
  });

  it("resubscribes when the new panels need other channels, and not when they do not", async () => {
    const p = page(["book", "depth", "tape"]);
    expect(await channels(sockets[0])).toEqual(["markets", "book", "trades"]);

    // depth and book read the same channel, so dropping one of them changes nothing on the wire.
    p.setPanels(["book", "tape"]);
    expect(sockets).toHaveLength(1);

    // the tape was the only reader of trades: its channel goes with it.
    p.setPanels(["book"]);
    expect(sockets).toHaveLength(2);
    expect(await channels(sockets[1])).toEqual(["markets", "book"]);
    p.destroy();
  });

  it("gives the column its width back when nothing is left in it", () => {
    const p = page(["summary", "book", "depth", "tape"]);
    const cols = p.el.querySelector<HTMLElement>(".clb-market-cols");
    expect(cols?.dataset.main).toBe("0");
    expect(cols?.dataset.side).toBe("1");
  });

  it("paints a panel that arrives after the book did", async () => {
    const p = page(["book"]);
    const ws = sockets[0];
    ws.onopen?.();
    await tick();
    ws.onmessage?.({
      data: JSON.stringify({
        type: "snapshot", channel: "book", market: "MKT", seq: 7,
        bids: [["0.40", "10"]], asks: [["0.60", "5"]],
      }),
    });
    p.setPanels(["book", "depth"]);
    await new Promise((r) => setTimeout(r, 20));
    const depth = p.el.querySelector<HTMLElement>('[data-clobber="depth-chart"]');
    expect(depth).not.toBeNull();
    expect(p.book()?.seq).toBe(7);
    p.destroy();
  });

  it("leaves the host as it found it", () => {
    const p = page(["summary", "book"]);
    p.destroy();
    expect(host.innerHTML).toBe("");
  });

  it("takes a baseline the host learns late, without remounting", async () => {
    const p = page(["summary"]);
    const ws = sockets[0];
    ws.onopen?.();
    await tick();
    ws.onmessage?.({
      data: JSON.stringify({
        channel: "ticker", market: "MKT", seq: 9,
        best_bid: "0.60", best_ask: "0.62", last_price: "0.61", volume_24h: "100", ts: "t",
      }),
    });
    await new Promise((r) => setTimeout(r, 20));
    const summary = p.el.querySelector<HTMLElement>('[data-clobber="market-summary"]');
    expect(summary?.textContent).not.toContain("%");
    // A publishable key cannot fetch an open, so the page hands over the first price it saw.
    p.setReference("0.58");
    await new Promise((r) => setTimeout(r, 20));
    expect(summary?.textContent).toContain("+5.17%");
    p.destroy();
  });
});
