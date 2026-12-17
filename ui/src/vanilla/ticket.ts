// The order ticket. It is the one component that can lose a customer money, so it is built
// around two refusals.
//
// It refuses a credential. There is no key option, no header option and no base URL: placing an
// order goes through a SubmitAdapter the host supplies, which runs on the host's own backend
// with the host's own key. A trading key in a browser is every account on the platform, and the
// only way to make that impossible rather than discouraged is to give the types nowhere to put
// one.
//
// It refuses to invent a number. The collateral line appears only when the host has told the
// ticket what kind of market this is, because the hold on a binary short is (1 - price) x qty
// and the hold on a pair sale is the asset itself: a component that guessed would be wrong on
// two market kinds out of three. Everything it does show is computed in scaled integers.

import { cmpDec, isMultipleOf, mulDec, parseDec, subDec } from "../core/decimal.js";
import { BaseOptions, Widget, el, panel } from "./base.js";

export type MarketKind = "binary" | "scalar" | "pair";

export interface TicketMarket {
  symbol: string;
  kind?: MarketKind;
  /** Scalar bounds. Binary is the [0, 1] case and needs neither. */
  minPrice?: string;
  maxPrice?: string;
  tickSize?: string;
  lotSize?: string;
  /** Labels for the collateral line: what a buyer posts, and what a pair seller must hold. */
  settlementCurrency?: string;
  baseCurrency?: string;
}

export interface SubmitOrder {
  market: string;
  side: "buy" | "sell";
  type: "limit" | "market";
  price?: string;
  qty: string;
  timeInForce: "gtc" | "ioc" | "fok";
  postOnly: boolean;
}

export type SubmitResult = { ok: true; orderId?: string } | { ok: false; error: string };

/** SubmitAdapter is the host's own function: it calls the host's backend, which signs with the
 * host's key. This type is the whole auth model of the write side. */
export type SubmitAdapter = (order: SubmitOrder) => Promise<SubmitResult>;

export interface OrderTicketOptions extends BaseOptions {
  market: TicketMarket | string;
  submit: SubmitAdapter;
  /** Prefill, and what a click on the book writes into the form. */
  defaults?: { side?: "buy" | "sell"; type?: "limit" | "market"; price?: string; qty?: string };
  /** Offer the post_only and time in force controls. Default true. */
  advanced?: boolean;
}

export interface OrderTicketWidget extends Widget<void> {
  /** Write a price into the form, which is how a click on the ladder reaches the ticket. */
  setPrice(price: string): void;
  setSide(side: "buy" | "sell"): void;
}

export function mountOrderTicket(opts: OrderTicketOptions): OrderTicketWidget {
  const market: TicketMarket = typeof opts.market === "string" ? { symbol: opts.market } : opts.market;
  const p = panel({ ...opts, title: opts.title ?? "Place order" }, "order-ticket", "clb-ticket-body");
  const doc = p.doc;
  const advanced = opts.advanced !== false;

  let side: "buy" | "sell" = opts.defaults?.side ?? "buy";
  let type: "limit" | "market" = opts.defaults?.type ?? "limit";

  const seg = (
    role: string,
    values: [string, string][],
    initial: string,
    onPick: (v: string) => void,
  ): { root: HTMLElement; set: (v: string) => void } => {
    const root = el(doc, "div", "clb-seg");
    root.dataset.role = role;
    const buttons: HTMLButtonElement[] = [];
    const set = (v: string): void => {
      for (const b of buttons) b.setAttribute("aria-pressed", String(b.value === v));
    };
    for (const [value, label] of values) {
      const b = el(doc, "button", undefined, label);
      b.type = "button";
      b.value = value;
      b.addEventListener("click", () => {
        set(value);
        onPick(value);
      });
      buttons.push(b);
      root.appendChild(b);
    }
    set(initial);
    return { root, set };
  };

  const sideSeg = seg(
    "side",
    [
      ["buy", "buy"],
      ["sell", "sell"],
    ],
    side,
    (v) => {
      side = v === "sell" ? "sell" : "buy";
      refresh();
    },
  );
  const typeSeg = seg(
    "type",
    [
      ["limit", "limit"],
      ["market", "market"],
    ],
    type,
    (v) => {
      type = v === "market" ? "market" : "limit";
      refresh();
    },
  );

  const field = (label: string, placeholder: string): { wrap: HTMLElement; input: HTMLInputElement } => {
    const wrap = el(doc, "label", "clb-field");
    wrap.appendChild(el(doc, "span", "clb-label", label));
    const input = el(doc, "input");
    input.type = "text";
    input.inputMode = "decimal";
    input.autocomplete = "off";
    input.placeholder = placeholder;
    wrap.appendChild(input);
    return { wrap, input };
  };
  const price = field("price", market.tickSize ?? "0.00");
  const qty = field("size", market.lotSize ?? "0");
  price.input.value = opts.defaults?.price ?? "";
  qty.input.value = opts.defaults?.qty ?? "";

  const optsRow = el(doc, "div", "clb-opts");
  const tif = el(doc, "select");
  for (const v of ["gtc", "ioc", "fok"]) {
    const o = el(doc, "option", undefined, v);
    o.value = v;
    tif.appendChild(o);
  }
  const postOnlyLabel = el(doc, "label", "clb-check");
  const postOnly = el(doc, "input");
  postOnly.type = "checkbox";
  postOnlyLabel.append(postOnly, el(doc, "span", undefined, "post only"));
  if (advanced) optsRow.append(tif, postOnlyLabel);

  const lines = el(doc, "div", "clb-lines");
  const notionalLine = line("notional");
  const collateralLine = line("collateral");
  function line(label: string): { row: HTMLElement; value: HTMLElement } {
    const row = el(doc, "div", "clb-line");
    const value = el(doc, "span", undefined, "");
    row.append(el(doc, "span", undefined, label), value);
    lines.appendChild(row);
    return { row, value };
  }

  const submit = el(doc, "button", "clb-submit");
  submit.type = "submit";
  const note = el(doc, "div", "clb-note");

  const form = el(doc, "form");
  form.style.display = "contents";
  form.append(sideSeg.root, typeSeg.root, price.wrap, qty.wrap);
  if (advanced) form.appendChild(optsRow);
  form.append(lines, submit, note);
  p.body.appendChild(form);

  /** The hold the platform will take, per market kind, exactly as the domain model states it:
   * a buyer posts price x qty of settlement currency, a short seller posts (max - price) x qty,
   * and a pair seller posts the asset instead of currency. */
  function collateral(): { text: string; label: string } | null {
    const pr = type === "limit" ? price.input.value.trim() : "";
    const q = qty.input.value.trim();
    if (!parseDec(q)) return null;
    if (market.kind === "pair") {
      if (side === "sell") {
        return { text: `${q} ${market.baseCurrency ?? ""}`.trim(), label: "you must hold" };
      }
      if (!parseDec(pr)) return null;
      const cost = mulDec(pr, q, 8, "up");
      return cost ? { text: `${trim(cost)} ${market.settlementCurrency ?? ""}`.trim(), label: "collateral" } : null;
    }
    if (market.kind === "binary" || market.kind === "scalar") {
      if (!parseDec(pr)) return null;
      const lo = market.kind === "binary" ? "0" : market.minPrice;
      const hi = market.kind === "binary" ? "1" : market.maxPrice;
      if (!lo || !hi) return null;
      const per = side === "buy" ? subDec(pr, lo) : subDec(hi, pr);
      if (!per) return null;
      const total = mulDec(per, q, 8, "up");
      return total
        ? { text: `${trim(total)} ${market.settlementCurrency ?? ""}`.trim(), label: "collateral" }
        : null;
    }
    return null;
  }

  function trim(v: string): string {
    return v.includes(".") ? v.replace(/0+$/, "").replace(/\.$/, "") : v;
  }

  /** validate says no before the network does, on the three rules a ticket can check locally:
   * a size, a price on a limit order, and the market's own tick and lot. */
  function validate(): string | null {
    const q = qty.input.value.trim();
    if (!parseDec(q)) return "size is required";
    if ((cmpDec(q, "0") ?? 0) <= 0) return "size must be positive";
    if (market.lotSize && isMultipleOf(q, market.lotSize) === false) {
      return `size must be a multiple of ${market.lotSize}`;
    }
    if (type === "market") return null;
    const pr = price.input.value.trim();
    if (!parseDec(pr)) return "price is required on a limit order";
    if (market.tickSize && isMultipleOf(pr, market.tickSize) === false) {
      return `price must be a multiple of ${market.tickSize}`;
    }
    const lo = market.kind === "binary" ? "0" : market.minPrice;
    const hi = market.kind === "binary" ? "1" : market.maxPrice;
    if (lo && (cmpDec(pr, lo) ?? 0) <= 0) return `price must be above ${lo}`;
    if (hi && (cmpDec(pr, hi) ?? 0) >= 0) return `price must be below ${hi}`;
    return null;
  }

  function refresh(): void {
    price.input.disabled = type === "market";
    submit.dataset.side = side;
    submit.textContent = `${side} ${market.symbol}`;
    const pr = price.input.value.trim();
    const q = qty.input.value.trim();
    const notional = type === "limit" && parseDec(pr) && parseDec(q) ? mulDec(pr, q, 8, "nearest") : null;
    notionalLine.value.textContent = notional ? trim(notional) : "";
    notionalLine.row.hidden = !notional;
    const col = collateral();
    collateralLine.value.textContent = col ? col.text : "";
    collateralLine.row.firstElementChild!.textContent = col ? col.label : "collateral";
    collateralLine.row.hidden = !col;
  }

  for (const input of [price.input, qty.input]) {
    input.addEventListener("input", () => {
      note.textContent = "";
      refresh();
    });
  }

  const onSubmit = (ev: Event): void => {
    ev.preventDefault();
    const problem = validate();
    if (problem) {
      note.dataset.kind = "error";
      note.textContent = problem;
      return;
    }
    const order: SubmitOrder = {
      market: market.symbol,
      side,
      type,
      price: type === "limit" ? price.input.value.trim() : undefined,
      qty: qty.input.value.trim(),
      timeInForce: advanced ? (tif.value as SubmitOrder["timeInForce"]) : "gtc",
      postOnly: advanced ? postOnly.checked : false,
    };
    submit.disabled = true;
    note.dataset.kind = "";
    note.textContent = "placing";
    void Promise.resolve(opts.submit(order))
      .then((r) => {
        note.dataset.kind = r.ok ? "ok" : "error";
        note.textContent = r.ok ? (r.orderId ? `placed ${r.orderId}` : "placed") : r.error;
      })
      .catch((e: unknown) => {
        note.dataset.kind = "error";
        note.textContent = e instanceof Error ? e.message : "submit failed";
      })
      .finally(() => {
        submit.disabled = false;
      });
  };
  form.addEventListener("submit", onSubmit);
  refresh();

  return {
    el: p.root,
    update() {},
    setPrice(v: string) {
      price.input.value = v;
      refresh();
    },
    setSide(v: "buy" | "sell") {
      side = v;
      sideSeg.set(v);
      refresh();
    },
    retheme() {},
    destroy() {
      form.removeEventListener("submit", onSubmit);
      p.root.remove();
    },
  };
}
