"use client";

import { useCallback, useEffect, useMemo, useRef, useState } from "react";
import {
  ARTIST,
  CAP_X,
  MAX_PER_ORDER,
  ROYALTY,
  SECTION,
  SECTIONS,
  TIER_STEP,
  TOUR,
  TZ,
  VENUE_NAME,
  formatUsd as fmt,
  houseTiers,
  sectionOfSymbol,
  type Section,
} from "@/lib/entradas";
import type { MarketView, RestingOrder, StateView, TapeEvent, TicketInfo, VisitorView } from "@/lib/entradasStore";

const DOW = ["Sun", "Mon", "Tue", "Wed", "Thu", "Fri", "Sat"];
const DOW_L = ["Sunday", "Monday", "Tuesday", "Wednesday", "Thursday", "Friday", "Saturday"];
const MON = ["Jan", "Feb", "Mar", "Apr", "May", "Jun", "Jul", "Aug", "Sep", "Oct", "Nov", "Dec"];
const STATE_EVERY_MS = 4000;
const ME_EVERY_MS = 6000;

const dayNum = (day: string) => Number(day.slice(8, 10));
const monOf = (day: string) => MON[Number(day.slice(5, 7)) - 1];
const dowOf = (day: string) => new Date(day + "T12:00:00Z").getUTCDay();
const dayShort = (day: string) => `${DOW[dowOf(day)]} ${monOf(day)} ${dayNum(day)}`;
const dayLong = (day: string) => `${DOW_L[dowOf(day)]}, ${monOf(day)} ${dayNum(day)}`;
const localHM = (ms: number) => new Date(ms).toLocaleTimeString("en-US", { timeZone: TZ, hour: "numeric", minute: "2-digit" });
const plural = (n: number, unit: string) => `${n} ${unit}${n === 1 ? "" : "s"}`;
const unitOf = (s: Section) => SECTION[s].unit;
const dayOfSymbol = (sym: string) => {
  const m = /^GLASS-(\d{2})(\d{2})(\d{2})-/.exec(sym);
  return m ? `20${m[1]}-${m[2]}-${m[3]}` : "";
};

function book(m: MarketView, mine: Set<string>) {
  const asks = m.orders.filter((o) => o.side === "sell").sort((a, b) => a.price - b.price || a.at.localeCompare(b.at));
  const bids = m.orders.filter((o) => o.side === "buy").sort((a, b) => b.price - a.price || a.at.localeCompare(b.at));
  const house = asks.filter((o) => o.kind === "house");
  const resale = asks.filter((o) => o.kind !== "house");
  const houseLeft = house.reduce((n, o) => n + o.qty, 0);
  const resaleLeft = resale.reduce((n, o) => n + o.qty, 0);
  const takeable = asks.filter((o) => !mine.has(o.id));
  return { asks, bids, house, resale, houseLeft, resaleLeft, takeable };
}

// sweep is what buying qty right now would cost: the book walked cheapest first,
// the visitor's own listings left out (self-trade prevention would cancel them).
function sweep(asks: RestingOrder[], qty: number) {
  let left = qty;
  let cost = 0;
  let top = 0;
  for (const o of asks) {
    if (left <= 0) break;
    const take = Math.min(left, o.qty);
    cost += take * o.price;
    top = o.price;
    left -= take;
  }
  return { got: qty - left, cost, top };
}

type Status = "house" | "resale" | "out" | "closed";
function statusOf(m: MarketView | undefined, mine: Set<string>): Status {
  if (!m) return "out";
  if (m.closed) return "closed";
  const b = book(m, mine);
  if (b.houseLeft > 0) return "house";
  if (b.takeable.length > 0) return "resale";
  return "out";
}

type View = "tickets" | "mine" | "how";
type Toast = { msg: string; id: number } | null;
type Fill = { price: number; qty: number; counter: string; counterKind: string };

function fillsSentence(fills: Fill[], s: Section): string {
  const total = fills.reduce((n, f) => n + f.qty, 0);
  const parts = fills.map((f) => `${f.qty} from ${f.counterKind === "house" ? "the box office" : f.counter || "a fan"} at ${fmt(f.price)}`);
  return `You got ${plural(total, SECTION[s].name + " " + unitOf(s))}: ${parts.join(", ")}.`;
}

export function EntradasApp({ initial, initialError }: { initial: StateView | null; initialError: string | null }) {
  const [state, setState] = useState<StateView | null>(initial);
  const [err, setErr] = useState<string | null>(initialError);
  const [me, setMe] = useState<VisitorView | null>(null);
  const [view, setView] = useState<View>("tickets");
  const [day, setDay] = useState<string | null>(null);
  const [section, setSection] = useState<Section>("FLR");
  const [qty, setQty] = useState(2);
  const [bid, setBid] = useState("");
  const [drafts, setDrafts] = useState<Record<string, { qty: string; price: string }>>({});
  const [busy, setBusy] = useState(false);
  const [toast, setToast] = useState<Toast>(null);
  const cancelled = useRef(new Set<string>());
  const prevSells = useRef<Map<string, { symbol: string; price: number; qty: number }>>(new Map());

  const say = useCallback((msg: string) => setToast({ msg, id: Date.now() }), []);
  useEffect(() => {
    if (!toast) return;
    const t = setTimeout(() => setToast(null), 5200);
    return () => clearTimeout(t);
  }, [toast]);

  const loadState = useCallback(async () => {
    try {
      const r = await fetch("/demoEntradasReventa/api/state", { cache: "no-store" });
      const j = await r.json();
      if (!r.ok) throw new Error(j.error ?? `HTTP ${r.status}`);
      setState(j);
      setErr(null);
    } catch (e) {
      setErr(e instanceof Error ? e.message : String(e));
    }
  }, []);

  const acceptMe = useCallback(
    (next: VisitorView | null) => {
      if (next?.account) {
        const now = new Map(next.orders.filter((o) => o.side === "sell").map((o) => [o.id, { symbol: o.symbol, price: o.price, qty: o.qty }]));
        for (const [id, o] of prevSells.current) {
          const still = now.get(id);
          const sold = still ? o.qty - still.qty : o.qty;
          if (sold > 0 && !cancelled.current.has(id)) {
            const s = sectionOfSymbol(o.symbol);
            say(`Sold: ${sold} of your ${s ? SECTION[s].name : ""} listing at ${fmt(o.price)}. The money is in your balance.`);
          }
        }
        prevSells.current = now;
      }
      setMe(next);
    },
    [say],
  );

  const loadMe = useCallback(async () => {
    try {
      const r = await fetch("/demoEntradasReventa/api/me", { cache: "no-store" });
      if (!r.ok) return;
      const j = await r.json();
      acceptMe(j.account ? j : null);
    } catch {
      // the next poll will try again
    }
  }, [acceptMe]);

  useEffect(() => {
    // A hidden tab does not poll: every state read can sync the demo from the
    // cell, and nobody is looking. Coming back reads at once.
    loadMe();
    const a = setInterval(() => { if (!document.hidden) loadState(); }, STATE_EVERY_MS);
    const b = setInterval(() => { if (!document.hidden) loadMe(); }, ME_EVERY_MS);
    const onVisible = () => {
      if (!document.hidden) { loadState(); loadMe(); }
    };
    document.addEventListener("visibilitychange", onVisible);
    return () => {
      clearInterval(a);
      clearInterval(b);
      document.removeEventListener("visibilitychange", onVisible);
    };
  }, [loadState, loadMe]);

  const markets = useMemo(() => state?.markets ?? [], [state]);
  const mine = useMemo(() => new Set(me?.orders.map((o) => o.id) ?? []), [me]);
  const shows = useMemo(() => {
    const by = new Map<string, MarketView[]>();
    for (const m of markets) by.set(m.day, [...(by.get(m.day) ?? []), m]);
    return [...by.entries()]
      .sort(([a], [b]) => a.localeCompare(b))
      .map(([d, ms]) => {
        const open = ms.filter((m) => !m.closed);
        const alloc = ms.reduce((n, m) => n + m.allocation, 0);
        const left = open.reduce((n, m) => n + book(m, mine).houseLeft, 0);
        const cheapest = Math.min(...open.filter((m) => m.section !== "STE").flatMap((m) => book(m, mine).takeable.slice(0, 1).map((o) => o.price)));
        return { day: d, markets: ms, closed: open.length === 0, alloc, left, from: Number.isFinite(cheapest) ? cheapest : null, startsAt: ms[0].closesAt + 3600_000 };
      });
  }, [markets, mine]);

  const show = shows.find((s) => s.day === day) ?? shows.find((s) => !s.closed) ?? shows[0] ?? null;
  const bySection = useMemo(() => new Map((show?.markets ?? []).map((m) => [m.section, m])), [show]);
  const market = bySection.get(section) ?? null;
  const mb = market ? book(market, mine) : null;
  const est = mb ? sweep(mb.takeable, qty) : { got: 0, cost: 0, top: 0 };
  const held = useMemo(() => new Map((me?.holdings ?? []).map((h) => [h.symbol, h])), [me]);
  const myCount = (me?.holdings.reduce((n, h) => n + h.qty, 0) ?? 0);

  async function act(body: Record<string, unknown>, ok: (j: { filled: Fill[]; rested: number; fresh: boolean }) => string) {
    if (busy) return;
    setBusy(true);
    try {
      const r = await fetch("/demoEntradasReventa/api/order", {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify(body),
      });
      const j = await r.json();
      if (j.me) acceptMe(j.me);
      if (!r.ok) say(j.error ?? "That did not go through.");
      else say((j.fresh ? "We opened a demo wallet for you with $10,000 of play money. " : "") + ok(j));
      loadState();
    } catch (e) {
      say(e instanceof Error ? e.message : String(e));
    } finally {
      setBusy(false);
    }
  }

  function buy() {
    if (!market || !mb) return;
    if (est.got === 0) return say("Nothing is for sale in this section right now. Place a bid and a fan may sell to you.");
    const s = market.section;
    act({ action: "buy", symbol: market.symbol, qty: est.got, price: est.top }, (j) =>
      j.filled.length ? fillsSentence(j.filled, s) : "Someone got there first: the price moved. Try again.",
    );
  }

  function placeBid() {
    if (!market) return;
    const p = Math.round(Number(bid.replace(/[^0-9.]/g, "")) / SECTION[market.section].tick) * SECTION[market.section].tick;
    if (!(p > 0)) return say("Type the price you would pay per " + unitOf(market.section) + ".");
    const s = market.section;
    act({ action: "bid", symbol: market.symbol, qty, price: p }, (j) =>
      j.filled.length
        ? fillsSentence(j.filled, s) + (j.rested ? ` ${j.rested} more wait on the book at ${fmt(p)}.` : "")
        : `Your bid for ${plural(qty, unitOf(s))} at ${fmt(p)} is on the book. ${fmt(p * qty)} is held until it fills or you cancel.`,
    );
    setBid("");
  }

  function list(symbol: string, s: Section, cap: number) {
    const h = held.get(symbol);
    const d = drafts[symbol] ?? { qty: "1", price: "" };
    const q = Math.floor(Number(d.qty));
    const tick = SECTION[s].tick;
    const p = Math.round(Number(d.price.replace(/[^0-9.]/g, "")) / tick) * tick;
    const free = (h?.qty ?? 0) - (h?.listed ?? 0);
    if (!(q >= 1 && q <= free)) return say(`You have ${plural(free, unitOf(s))} free to list.`);
    if (!(p > 0)) return say("Type your asking price per " + unitOf(s) + ".");
    if (p > cap) return say(`Resale is capped at ${fmt(cap)} (${CAP_X}x face) for this section.`);
    act({ action: "sell", symbol, qty: q, price: p }, (j) =>
      j.filled.length
        ? `Sold ${j.filled.reduce((n, f) => n + f.qty, 0)} straight into a bid.` + (j.rested ? ` ${j.rested} listed at ${fmt(p)}.` : "")
        : `Listed ${plural(q, unitOf(s))} at ${fmt(p)}. You get paid the moment a fan buys.`,
    );
    setDrafts((x) => ({ ...x, [symbol]: { qty: "1", price: "" } }));
  }

  function cancel(symbol: string, orderId: string) {
    cancelled.current.add(orderId);
    act({ action: "cancel", symbol, orderId }, () => "Withdrawn.");
  }

  const k = state?.kpis;

  return (
    <div className="wrap">
      <header className="hero">
        <div className="hero-copy">
          <p className="eyebrow">{VENUE_NAME} · New York</p>
          <h1>{ARTIST}</h1>
          <p className="tour">{TOUR}</p>
          <p className="when">Every Friday and Saturday · doors 6:30 PM · show 8 PM</p>
        </div>
        <nav className="tabs" role="tablist" aria-label="Sections of the page">
          {([["tickets", "Tickets"], ["mine", `My tickets${myCount ? ` (${myCount})` : ""}`], ["how", "How it works"]] as const).map(([v, label]) => (
            <button key={v} role="tab" aria-selected={view === v} onClick={() => setView(v)}>{label}</button>
          ))}
        </nav>
      </header>

      {k && (
        <section className="kpis" aria-label="The residency in numbers">
          <div><span className="num">{k.primaryTickets.toLocaleString("en-US")}</span><small>sold by the box office</small></div>
          <div><span className="num">{k.houseLeft.toLocaleString("en-US")}</span><small>still at the box office</small></div>
          <div><span className="num">{k.resaleTickets.toLocaleString("en-US")}</span><small>resold fan to fan</small></div>
          <div><span className="num">{k.premiumAvg === null ? "none yet" : `${k.premiumAvg.toFixed(2)}x`}</span><small>resale price over face</small></div>
          <div><span className="num">{fmt(k.royalty)}</span><small>{Math.round(ROYALTY * 100)}% of resale to artist and venue</small></div>
          <div><span className="num">{k.actionsLastHour.toLocaleString("en-US")}</span><small>orders in the last hour</small></div>
        </section>
      )}

      {err && <p className="warn">Could not reach the demo: {err}</p>}
      {state && !state.ready && <p className="note">The box office is opening the first shows. Give it a couple of minutes.</p>}

      {view === "tickets" && show && (
        <>
          <section className="shows" aria-label="Shows">
            {shows.map((s) => {
              const soldPct = s.alloc ? Math.round(100 * (1 - s.left / s.alloc)) : 0;
              return (
                <button key={s.day} className="show" aria-pressed={s.day === show.day} onClick={() => setDay(s.day)} disabled={s.closed}>
                  <span className="show-dow">{DOW[dowOf(s.day)]}</span>
                  <span className="show-date">{monOf(s.day)} {dayNum(s.day)}</span>
                  <span className="show-from">{s.closed ? "Sales closed" : s.from === null ? "Sold out" : `from ${fmt(s.from)}`}</span>
                  <span className="meter" aria-label={`${soldPct}% sold by the box office`}><i style={{ width: `${soldPct}%` }} /></span>
                </button>
              );
            })}
          </section>

          <div className="stage-grid">
            <section className="map-card" aria-label="Stadium map">
              <div className="map-head">
                <h2>{dayLong(show.day)}</h2>
                <p className="muted">Sales close at {localHM(show.startsAt - 3600_000)} New York time</p>
              </div>
              <StadiumMap bySection={bySection} mine={mine} selected={section} onPick={setSection} />
              <ul className="legend">
                <li><i className="sw house" /> Box office</li>
                <li><i className="sw resale" /> Fan resale only</li>
                <li><i className="sw out" /> Nothing for sale</li>
              </ul>
              <div className="section-list" role="listbox" aria-label="Sections">
                {SECTIONS.map((s) => {
                  const m = bySection.get(s);
                  const b = m ? book(m, mine) : null;
                  const st = statusOf(m, mine);
                  const cheapest = b?.takeable[0]?.price ?? null;
                  return (
                    <button key={s} role="option" aria-selected={s === section} className={`sec ${st}`} onClick={() => setSection(s)}>
                      <span className="sec-name">{SECTION[s].name}</span>
                      <span className="num">{cheapest === null ? (st === "closed" ? "closed" : "sold out") : fmt(cheapest)}</span>
                    </button>
                  );
                })}
              </div>
            </section>

            <section className="panel" aria-label="Section">
              {!market || !mb ? (
                <p className="muted">The box office has not opened this section yet.</p>
              ) : (
                <>
                  <div className="panel-head">
                    <div>
                      <h2>{SECTION[market.section].name}</h2>
                      <p className="muted">{SECTION[market.section].blurb}</p>
                    </div>
                    <div className="facts">
                      <span>Face <b className="num">{fmt(market.face)}</b></span>
                      <span>Resale cap <b className="num">{fmt(market.cap)}</b></span>
                    </div>
                  </div>

                  {market.closed ? (
                    <p className="note">Sales for this show have closed. See you at the gate.</p>
                  ) : (
                    <div className="buy">
                      <div className="qty" role="group" aria-label="How many">
                        <button onClick={() => setQty((q) => Math.max(1, q - 1))} aria-label="One fewer" disabled={qty <= 1}>−</button>
                        <span className="num">{qty}</span>
                        <button onClick={() => setQty((q) => Math.min(MAX_PER_ORDER, q + 1))} aria-label="One more" disabled={qty >= MAX_PER_ORDER}>+</button>
                        <small>{qty === 1 ? unitOf(market.section) : unitOf(market.section) + "s"}</small>
                      </div>
                      <button className="primary" onClick={buy} disabled={busy || est.got === 0}>
                        {est.got === 0
                          ? "Sold out"
                          : `Buy ${est.got < qty ? `the last ${est.got}` : est.got} for ${fmt(est.cost)}`}
                      </button>
                      {est.got > 0 && (
                        <p className="muted small">
                          {est.got < qty ? `Only ${est.got} for sale right now. ` : ""}
                          Cheapest first, up to {fmt(est.top)} each. The price is the book: nothing is added at checkout.
                        </p>
                      )}
                      <form className="bid" onSubmit={(e) => { e.preventDefault(); placeBid(); }}>
                        <label>
                          <span>Or bid for {plural(qty, unitOf(market.section))} at</span>
                          <input inputMode="numeric" placeholder={String(Math.round(market.face * 0.9))} value={bid} onChange={(e) => setBid(e.target.value)} aria-label="Bid price per ticket" />
                        </label>
                        <button type="submit" disabled={busy}>Place bid</button>
                      </form>
                    </div>
                  )}

                  <div className="books">
                    <div>
                      <h3>Box office</h3>
                      <Tiers market={market} house={mb.house} />
                    </div>
                    <div>
                      <h3>Fan resale</h3>
                      {mb.resale.length === 0 ? (
                        <p className="muted small">No fan is selling here right now.</p>
                      ) : (
                        <ol className="orders">
                          {mb.resale.slice(0, 8).map((o) => (
                            <li key={o.id} className={mine.has(o.id) ? "mine" : ""}>
                              <span className="num ask">{fmt(o.price)}</span>
                              <span className="who"><Who name={mine.has(o.id) ? "You" : o.name} kind={o.kind} /></span>
                              <span className="num">×{o.qty}</span>
                            </li>
                          ))}
                        </ol>
                      )}
                      <h3 className="gap">Bids</h3>
                      {mb.bids.length === 0 ? (
                        <p className="muted small">No bids. Yours would be the first.</p>
                      ) : (
                        <ol className="orders">
                          {mb.bids.slice(0, 6).map((o) => (
                            <li key={o.id} className={mine.has(o.id) ? "mine" : ""}>
                              <span className="num bidc">{fmt(o.price)}</span>
                              <span className="who"><Who name={mine.has(o.id) ? "You" : o.name} kind={o.kind} /></span>
                              <span className="num">×{o.qty}</span>
                            </li>
                          ))}
                        </ol>
                      )}
                    </div>
                  </div>

                  <div className="trend">
                    <h3>Last trades</h3>
                    <Spark prices={market.prices} face={market.face} cap={market.cap} />
                    <p className="muted small">
                      <i className="dash face" /> face <i className="dash cap" /> resale cap
                    </p>
                    <p className="muted small">
                      {market.sold} sold by the box office · {market.resold} resold · last {market.last === null ? "none yet" : fmt(market.last)}
                    </p>
                  </div>
                </>
              )}
            </section>
          </div>

          <Tape tape={state?.tape ?? []} />
        </>
      )}

      {view === "mine" && (
        <section className="mine-view">
          {!me ? (
            <p className="note">Buy a ticket and a demo wallet with $10,000 of play money opens for you here. No sign up.</p>
          ) : (
            <>
              <p className="wallet">
                Wallet <b className="num">{fmt(me.cash.available)}</b>
                {me.cash.held > 0 && <span className="muted"> · {fmt(me.cash.held)} held by your bids</span>}
              </p>
              {me.holdings.length === 0 && me.orders.length === 0 && <p className="muted">No tickets yet.</p>}
              <div className="cards">
                {me.holdings.map((h) => {
                  const t: TicketInfo | undefined = me.tickets[h.symbol];
                  const s = t?.section ?? sectionOfSymbol(h.symbol);
                  if (!s) return null;
                  const d = drafts[h.symbol] ?? { qty: "1", price: "" };
                  const listings = me.orders.filter((o) => o.symbol === h.symbol);
                  const free = h.qty - h.listed;
                  return (
                    <article key={h.symbol} className="ticket">
                      <div className="stub">
                        <span className="stub-sec">{SECTION[s].name}</span>
                        <span className="stub-day">{dayShort(t?.day ?? dayOfSymbol(h.symbol))} · 8 PM</span>
                        <span className="stub-qty num">×{h.qty}</span>
                      </div>
                      <dl className="ticket-facts">
                        <div><dt>You paid</dt><dd className="num">{me.paid[h.symbol] ? `${fmt(me.paid[h.symbol])} avg` : "n/a"}</dd></div>
                        <div><dt>Face</dt><dd className="num">{t ? fmt(t.face) : "n/a"}</dd></div>
                        <div><dt>Best bid</dt><dd className="num">{t?.bestBid ? fmt(t.bestBid) : "none"}</dd></div>
                        <div><dt>Cheapest now</dt><dd className="num">{t?.bestResale ?? t?.housePrice ? fmt((t?.bestResale ?? t?.housePrice) as number) : "sold out"}</dd></div>
                      </dl>
                      {listings.map((o) => (
                        <p key={o.id} className="listing">
                          {o.side === "sell" ? "Listed" : "Bid"} {o.qty} at <b className="num">{fmt(o.price)}</b>
                          <button className="link" onClick={() => cancel(o.symbol, o.id)} disabled={busy}>Withdraw</button>
                        </p>
                      ))}
                      {free > 0 && t && (
                        <form className="list-form" onSubmit={(e) => { e.preventDefault(); list(h.symbol, s, t.cap); }}>
                          <label><span>Sell</span>
                            <input inputMode="numeric" value={d.qty} onChange={(e) => setDrafts((x) => ({ ...x, [h.symbol]: { ...d, qty: e.target.value } }))} aria-label="How many to sell" />
                          </label>
                          <label><span>at</span>
                            <input inputMode="numeric" placeholder={String(Math.min(t.cap, Math.round(t.face * 1.3)))} value={d.price} onChange={(e) => setDrafts((x) => ({ ...x, [h.symbol]: { ...d, price: e.target.value } }))} aria-label="Asking price" />
                          </label>
                          <button type="submit" disabled={busy}>List</button>
                          <small className="muted">cap {fmt(t.cap)}</small>
                        </form>
                      )}
                    </article>
                  );
                })}
                {me.orders.filter((o) => o.side === "buy").map((o) => {
                  const s = sectionOfSymbol(o.symbol);
                  if (!s) return null;
                  return (
                    <article key={o.id} className="ticket pending">
                      <div className="stub">
                        <span className="stub-sec">{SECTION[s].name}</span>
                        <span className="stub-day">{dayShort(dayOfSymbol(o.symbol))} · 8 PM</span>
                        <span className="stub-qty num">bid</span>
                      </div>
                      <p className="listing">
                        Bidding {fmt(o.price)} for {plural(o.qty, unitOf(s))}
                        <button className="link" onClick={() => cancel(o.symbol, o.id)} disabled={busy}>Withdraw</button>
                      </p>
                    </article>
                  );
                })}
              </div>
            </>
          )}
        </section>
      )}

      {view === "how" && (
        <section className="how">
          <div>
            <h2>One book per section, per night</h2>
            <p>
              Every section of every show is a market on a live Clobber order book. The box office rests its
              allocation in five tiers, each {Math.round(TIER_STEP * 100)}% dearer than the last, so the price rises
              as the cheap tickets go, with no queue and no algorithm deciding what you see: the next tier is simply
              the next order on the book.
            </p>
          </div>
          <div>
            <h2>Resale on the same book, under a cap</h2>
            <p>
              A fan who cannot go lists tickets on the same book, at most {CAP_X}x face: the matching engine refuses
              anything above, so there is nothing to scalp. A buyer gets the cheapest ticket first, whoever sells it,
              and {Math.round(ROYALTY * 100)}% of every resale goes back to the artist and the venue.
            </p>
          </div>
          <div>
            <h2>People and agents, one queue</h2>
            <p>
              A crowd of simulated fans trades here around the clock, and AI agents can buy through a documented API
              with the same book, cap and fees as everyone else. Read <a href="/concert-demo/llms.txt">llms.txt</a>.
            </p>
          </div>
          <p className="note">
            A demo by <a href="https://clobberhq.com">Clobber</a>. {ARTIST}, {TOUR} and {VENUE_NAME} are fictional.
            Every order is real, on a real cell; the money is play money.
          </p>
        </section>
      )}

      {toast && <div className="toast" role="status" key={toast.id}>{toast.msg}</div>}
    </div>
  );
}

function Who({ name, kind }: { name: string; kind: string }) {
  return (
    <>
      {name}
      {kind === "agent" && <span className="tag agent">AI agent</span>}
      {kind === "house" && <span className="tag house">official</span>}
    </>
  );
}

function Tiers({ market, house }: { market: MarketView; house: RestingOrder[] }) {
  const tiers = houseTiers({ allocation: market.allocation, face: market.face, cap: market.cap, tick: SECTION[market.section].tick });
  const left = new Map<number, number>();
  for (const o of house) left.set(o.price, (left.get(o.price) ?? 0) + o.qty);
  const current = tiers.findIndex((t) => (left.get(t.price) ?? 0) > 0);
  return (
    <ol className="tiers">
      {tiers.map((t, i) => {
        const l = Math.min(t.qty, left.get(t.price) ?? 0);
        const state = l === 0 ? "gone" : i === current ? "now" : "next";
        return (
          <li key={i} className={state}>
            <span className="num">{fmt(t.price)}</span>
            <span className="bar" aria-hidden><i style={{ width: `${(100 * l) / t.qty}%` }} /></span>
            <span className="num small">{state === "gone" ? "sold out" : `${l} left`}</span>
          </li>
        );
      })}
    </ol>
  );
}

function Spark({ prices, face, cap }: { prices: number[]; face: number; cap: number }) {
  const W = 320;
  const H = 64;
  if (prices.length < 2) return <p className="muted small">Not enough trades yet for a line.</p>;
  const lo = Math.min(face * 0.9, ...prices);
  const hi = Math.max(cap, ...prices);
  const y = (p: number) => H - 4 - ((p - lo) / (hi - lo || 1)) * (H - 8);
  const x = (i: number) => (i / (prices.length - 1)) * W;
  return (
    <svg className="spark" viewBox={`0 0 ${W} ${H}`} preserveAspectRatio="none" role="img" aria-label={`Last ${prices.length} trades, from ${fmt(prices[0])} to ${fmt(prices[prices.length - 1])}`}>
      <line x1="0" x2={W} y1={y(face)} y2={y(face)} className="face" />
      <line x1="0" x2={W} y1={y(cap)} y2={y(cap)} className="cap" />
      <polyline points={prices.map((p, i) => `${x(i)},${y(p)}`).join(" ")} />
    </svg>
  );
}

// The stadium, drawn as bands open toward the stage: each band is one section,
// filled by what is for sale in it right now.
function StadiumMap({ bySection, mine, selected, onPick }: {
  bySection: Map<Section, MarketView>;
  mine: Set<string>;
  selected: Section;
  onPick: (s: Section) => void;
}) {
  const u = (l: number, r: number, top: number, bottom: number, rad: number) =>
    `M ${l} ${top} L ${l} ${bottom - rad} Q ${l} ${bottom} ${l + rad} ${bottom} L ${r - rad} ${bottom} Q ${r} ${bottom} ${r} ${bottom - rad} L ${r} ${top}`;
  const bands: { s: Section; d: string; w: number; lx: number; ly: number }[] = [
    { s: "UPR", d: u(18, 342, 26, 280, 60), w: 26, lx: 180, ly: 284 },
    { s: "STE", d: u(37, 323, 40, 254, 50), w: 8, lx: 180, ly: 257 },
    { s: "CLB", d: u(52, 308, 40, 238, 44), w: 18, lx: 180, ly: 242 },
    { s: "LWR", d: u(84, 276, 40, 206, 30), w: 30, lx: 180, ly: 210 },
  ];
  const cls = (s: Section) => `${statusOf(bySection.get(s), mine)}${s === selected ? " sel" : ""}`;
  const pick = (s: Section) => ({
    role: "button" as const,
    tabIndex: 0,
    "aria-label": SECTION[s].name,
    onClick: () => onPick(s),
    onKeyDown: (e: React.KeyboardEvent) => { if (e.key === "Enter" || e.key === " ") { e.preventDefault(); onPick(s); } },
  });
  return (
    <svg className="stadium" viewBox="0 0 360 300" aria-label="Stadium map: pick a section">
      {bands.map((b) => (
        <g key={b.s} {...pick(b.s)} className={`zone ${cls(b.s)}`}>
          <path d={b.d} strokeWidth={b.w} fill="none" />
          <text x={b.lx} y={b.ly} textAnchor="middle" dominantBaseline="middle">{b.s === "STE" ? "" : SECTION[b.s].name.toUpperCase()}</text>
        </g>
      ))}
      <rect className="stage" x="128" y="12" width="104" height="26" rx="3" />
      <text className="stage-t" x="180" y="26" textAnchor="middle" dominantBaseline="middle">STAGE</text>
      <g {...pick("PIT")} className={`zone ${cls("PIT")}`}>
        <rect x="140" y="48" width="80" height="30" rx="3" />
        <text x="180" y="64" textAnchor="middle" dominantBaseline="middle">PIT</text>
      </g>
      <g {...pick("FLR")} className={`zone ${cls("FLR")}`}>
        <rect x="112" y="86" width="136" height="92" rx="4" />
        <text x="180" y="133" textAnchor="middle" dominantBaseline="middle">FLOOR</text>
      </g>
      <text className="ste-t" x="344" y="150" textAnchor="middle" dominantBaseline="middle" transform="rotate(90 344 150)">SUITES</text>
    </svg>
  );
}

const SEC_NAME = (sym: string) => {
  const s = sectionOfSymbol(sym);
  return s ? SECTION[s].name : sym;
};

function Tape({ tape }: { tape: TapeEvent[] }) {
  const lines = tape.slice(0, 24);
  if (lines.length === 0) return null;
  const who = (name: string, kind: string) => (kind === "house" ? "the box office" : name);
  const unit = (sym: string, q: number) => {
    const s = sectionOfSymbol(sym);
    return s ? `${q} ${SECTION[s].name} ${unitOf(s)}${q === 1 ? "" : "s"}` : `${q}`;
  };
  return (
    <section className="tape" aria-label="Live activity">
      <h3>Live on the book</h3>
      <ol>
        {lines.map((t) => {
          const p = t.price === null ? "" : fmt(t.price);
          const d = dayShort(dayOfSymbol(t.symbol));
          let text: React.ReactNode;
          switch (t.kind) {
            case "primary":
              text = <><Who name={t.actor} kind={t.actorKind} /> bought {unit(t.symbol, t.qty)} from the box office</>;
              break;
            case "resale":
              text = <><Who name={t.actor} kind={t.actorKind} /> bought {unit(t.symbol, t.qty)} resold by {who(t.counter ?? "a fan", t.counterKind ?? "")}</>;
              break;
            case "sold_to_bid":
              text = <><Who name={t.actor} kind={t.actorKind} /> sold {unit(t.symbol, t.qty)} into {who(t.counter ?? "a fan", t.counterKind ?? "")}&apos;s bid</>;
              break;
            case "list":
              text = <><Who name={t.actor} kind={t.actorKind} /> listed {unit(t.symbol, t.qty)} for resale</>;
              break;
            case "bid":
              text = <><Who name={t.actor} kind={t.actorKind} /> bid for {unit(t.symbol, t.qty)}</>;
              break;
            case "open":
              text = <>The box office opened {SEC_NAME(t.symbol)}: {t.qty} from</>;
              break;
            default:
              text = <>{t.actor} {t.kind}</>;
          }
          return (
            <li key={t.id} className={`k-${t.kind}`}>
              <time className="num">{new Date(t.at).toLocaleTimeString("en-US", { timeZone: TZ, hour: "numeric", minute: "2-digit", second: "2-digit" })}</time>
              <span className="what">{text} <span className="muted">· {d}</span></span>
              <span className="num price">{p}</span>
            </li>
          );
        })}
      </ol>
    </section>
  );
}
