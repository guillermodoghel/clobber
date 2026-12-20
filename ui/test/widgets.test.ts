/**
 * @vitest-environment happy-dom
 *
 * The widgets as DOM: what a host actually sees. These are the properties that a screenshot
 * cannot check and that broke at least once while the kit was being written: a row the widget
 * retires has to leave the screen (a display rule beats the hidden attribute, which kept stale
 * levels visible), totals have to be cumulative and exact, the ticket has to refuse before the
 * network does, and destroy() has to leave the page as it was found.
 *
 * The candle widget is not here: lightweight-charts needs a canvas with a real 2D context, and
 * happy-dom has none. Its contract is checked by scripts/live-check.mjs against a real cell.
 */
import { beforeEach, describe, expect, it, vi } from "vitest";
import { CSS as STYLESHEET } from "../src/styles/css.js";
import type { BookState, Trade } from "../src/core/feed.js";
import { mountOrderBook } from "../src/vanilla/orderbook.js";
import { mountTradeTape } from "../src/vanilla/tape.js";
import { mountMarketSummary } from "../src/vanilla/summary.js";
import { mountOrderTicket } from "../src/vanilla/ticket.js";
import { mountTickerBanner } from "../src/vanilla/ticker.js";
import { mountDepthChart } from "../src/vanilla/depth.js";

let host: HTMLElement;

beforeEach(() => {
  document.body.innerHTML = "";
  host = document.createElement("div");
  document.body.appendChild(host);
});

const book = (bids: [string, string][], asks: [string, string][]): BookState => ({
  seq: 10,
  bids: bids.map(([price, size]) => ({ price, size })),
  asks: asks.map(([price, size]) => ({ price, size })),
});

const visible = (root: HTMLElement, selector: string): HTMLElement[] =>
  Array.from(root.querySelectorAll<HTMLElement>(selector)).filter((n) => !n.hidden);

describe("order book", () => {
  it("draws both sides with cumulative totals and the spread between them", () => {
    const w = mountOrderBook({ target: host, depth: 3 });
    w.update(book([["0.60", "10"], ["0.59", "5"]], [["0.62", "8"], ["0.63", "2"]]));

    const bids = visible(w.el, '.clb-row[data-side="bid"]');
    expect(bids.map((r) => r.textContent)).toEqual(["0.601010", "0.59515"]);

    // Asks read outward from the touch, so the nearest level is the last row of the block.
    const asks = visible(w.el, '.clb-row[data-side="ask"]');
    expect(asks.map((r) => r.textContent)).toEqual(["0.63210", "0.6288"]);

    const spread = w.el.querySelector(".clb-spread")?.textContent ?? "";
    expect(spread).toContain("0.02");
    expect(spread).toContain("mid 0.610");
  });

  it("retires a level that left the book instead of leaving it on screen", () => {
    const w = mountOrderBook({ target: host, depth: 5 });
    w.update(book([["0.60", "10"], ["0.59", "5"]], []));
    expect(visible(w.el, '.clb-row[data-side="bid"]')).toHaveLength(2);
    w.update(book([["0.60", "10"]], []));
    expect(visible(w.el, '.clb-row[data-side="bid"]')).toHaveLength(1);
  });

  it("hands a clicked level back with its side", () => {
    const picked: unknown[] = [];
    const w = mountOrderBook({ target: host, depth: 2, onPrice: (l) => picked.push(l) });
    w.update(book([["0.60", "10"]], [["0.62", "8"]]));
    visible(w.el, '.clb-row[data-side="ask"]')[0].click();
    expect(picked).toEqual([{ price: "0.62", size: "8", side: "ask" }]);
  });

  it("says so when there is no two sided market", () => {
    const w = mountOrderBook({ target: host });
    w.update(book([["0.60", "10"]], []));
    expect(w.el.querySelector(".clb-spread")?.textContent).toContain("no two sided market");
  });
});

describe("trade tape", () => {
  const trade = (seq: number, price: string, side: "buy" | "sell"): Trade => ({
    market: "MKT",
    seq,
    price,
    qty: "3",
    takerSide: side,
    ts: "2026-09-14T05:07:09.100Z",
  });

  it("renders newest first with the taker's side and the wall clock", () => {
    const w = mountTradeTape({ target: host, rows: 3 });
    w.update([trade(3, "0.61", "buy"), trade(2, "0.60", "sell")]);
    const rows = visible(w.el, ".clb-tape-row").slice(1); // the first row is the header
    expect(rows[0].dataset.side).toBe("buy");
    expect(rows[0].textContent).toContain("0.61");
    expect(rows[0].textContent).toContain("05:07:09");
    expect(rows[1].dataset.side).toBe("sell");
  });

  it("keeps the window at the row count it was given", () => {
    const w = mountTradeTape({ target: host, rows: 2 });
    w.update([trade(3, "0.61", "buy"), trade(2, "0.60", "buy"), trade(1, "0.59", "buy")]);
    expect(visible(w.el, ".clb-tape-row").slice(1)).toHaveLength(2);
  });
});

describe("market summary", () => {
  const ticker = (last: string) => ({
    market: "MKT",
    seq: 1,
    bestBid: "0.60",
    bestAsk: "0.62",
    lastPrice: last,
    volume24h: "18250",
    ts: "t",
  });

  it("shows the change against the reference it was given", () => {
    const w = mountMarketSummary({ target: host, market: "MKT" });
    w.update({ ticker: ticker("0.61"), reference: "0.58" });
    expect(w.el.textContent).toContain("+5.17%");
    expect(w.el.textContent).toContain("18,250");
  });

  it("does not invent a change with no reference", () => {
    const w = mountMarketSummary({ target: host, market: "MKT" });
    w.update({ ticker: ticker("0.61") });
    expect(w.el.textContent).not.toContain("%");
  });

  it("says a halted market is halted instead of rendering it as live", () => {
    const w = mountMarketSummary({ target: host, market: "MKT" });
    w.update({
      ticker: ticker("0.61"),
      event: { market: "MKT", event: "market.settled", status: "settled", outcome: "yes", ts: "t" },
    });
    const badge = w.el.querySelector<HTMLElement>(".clb-badge");
    expect(badge?.hidden).toBe(false);
    expect(badge?.textContent).toBe("settled: yes");
  });
});

describe("order ticket", () => {
  const mount = (submit = vi.fn(async () => ({ ok: true as const }))) => {
    const w = mountOrderTicket({
      target: host,
      market: {
        symbol: "MKT",
        kind: "binary",
        tickSize: "0.01",
        lotSize: "1",
        settlementCurrency: "USDC",
      },
      submit,
    });
    const inputs = w.el.querySelectorAll<HTMLInputElement>(".clb-field input");
    return { w, submit, price: inputs[0], qty: inputs[1], form: w.el.querySelector("form")! };
  };

  it("prices the collateral a binary buyer posts, and what a short posts", () => {
    const { w, price, qty } = mount();
    price.value = "0.61";
    qty.value = "25";
    price.dispatchEvent(new Event("input"));
    const lines = () => Array.from(w.el.querySelectorAll(".clb-line")).map((l) => l.textContent);
    expect(lines()).toContain("collateral15.25 USDC");
    w.setSide("sell");
    expect(lines()).toContain("collateral9.75 USDC");
  });

  it("refuses a price off the tick before the network does", async () => {
    const { w, submit, price, qty, form } = mount();
    price.value = "0.615";
    qty.value = "25";
    form.dispatchEvent(new Event("submit"));
    expect(submit).not.toHaveBeenCalled();
    expect(w.el.querySelector(".clb-note")?.textContent).toBe("price must be a multiple of 0.01");
  });

  it("hands the host a whole order and reports what came back", async () => {
    const submit = vi.fn(async () => ({ ok: true as const, orderId: "ord_1" }));
    const { w, price, qty, form } = mount(submit);
    price.value = "0.61";
    qty.value = "25";
    form.dispatchEvent(new Event("submit"));
    expect(submit).toHaveBeenCalledWith({
      market: "MKT",
      side: "buy",
      type: "limit",
      price: "0.61",
      qty: "25",
      timeInForce: "gtc",
      postOnly: false,
    });
    await vi.waitFor(() => {
      expect(w.el.querySelector(".clb-note")?.textContent).toBe("placed ord_1");
    });
  });
});

describe("ticker banner", () => {
  it("holds two copies of the strip so the loop has nothing to snap back from", () => {
    const w = mountTickerBanner({ target: host });
    w.update([
      { symbol: "A", last: "1.00", direction: "up", referenceKind: "given", changePct: "+2.00" },
      { symbol: "B", last: "2.00", direction: "down", referenceKind: "session", changePct: "-1.00" },
    ]);
    const quotes = w.el.querySelectorAll(".clb-quote");
    expect(quotes).toHaveLength(4);
    expect(quotes[0].textContent).toContain("+2.00%");
    expect(quotes[1].textContent).toContain("▼ -1.00%");
  });

  it("dims a market that is not open", () => {
    const w = mountTickerBanner({ target: host });
    w.update([{ symbol: "A", last: "1.00", direction: "flat", referenceKind: "none", status: "halted" }]);
    expect(w.el.querySelector(".clb-quote")?.classList.contains("clb-quote-halt")).toBe(true);
  });
});

describe("lifecycle", () => {
  it("leaves the page as it found it", () => {
    const widgets = [
      mountOrderBook({ target: host }),
      mountTradeTape({ target: host }),
      mountMarketSummary({ target: host, market: "MKT" }),
      mountDepthChart({ target: host }),
      mountTickerBanner({ target: host }),
    ];
    expect(host.childElementCount).toBe(5);
    for (const w of widgets) w.destroy();
    expect(host.childElementCount).toBe(0);
  });

  it("injects the stylesheet once, however many widgets mount", () => {
    mountOrderBook({ target: host });
    mountTradeTape({ target: host });
    expect(document.querySelectorAll("#clobber-ui-styles")).toHaveLength(1);
  });

  it("draws a depth chart with no 2D context rather than throwing", () => {
    const w = mountDepthChart({ target: host });
    expect(() => w.update(book([["0.60", "10"]], [["0.62", "8"]]))).not.toThrow();
    w.destroy();
  });
});

// happy-dom has no layout, so this pins the rules rather than the pixels. In flow, the canvas and
// the box it is fitted to grow each other without end on a host that sets no height (0.2.1 did).
describe("canvas boxes", () => {
  it("keeps the depth canvas and the chart out of flow", () => {
    expect(STYLESHEET).toMatch(/\.clb-canvas-wrap canvas \{[^}]*position: absolute/);
    expect(STYLESHEET).toMatch(/\.clb-chart-body > \.tv-lightweight-charts \{[^}]*position: absolute/);
  });
});
