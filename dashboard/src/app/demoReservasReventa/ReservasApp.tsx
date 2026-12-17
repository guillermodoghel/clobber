"use client";

import { useCallback, useEffect, useMemo, useRef, useState } from "react";
import {
  BUYBACK_X,
  CAP_X,
  COMMISSION,
  SIZES,
  SIZE_LABEL,
  TZ,
  VENUE_NAME,
  formatUsd as fmt,
  roundTick,
  type Size,
} from "@/lib/reservas";
import type { MarketView, PendingSlot, RestingOrder, StateView, TableInfo, TapeEvent, VisitorView } from "@/lib/reservasStore";

const DOW = ["Sun", "Mon", "Tue", "Wed", "Thu", "Fri", "Sat"];
const DOW_L = ["Sunday", "Monday", "Tuesday", "Wednesday", "Thursday", "Friday", "Saturday"];
const MON = ["Jan", "Feb", "Mar", "Apr", "May", "Jun", "Jul", "Aug", "Sep", "Oct", "Nov", "Dec"];
const STATE_EVERY_MS = 4000;
const ME_EVERY_MS = 6000;

const fmtX = (x: number) => x.toLocaleString("en-US", { minimumFractionDigits: 2, maximumFractionDigits: 2 }) + "×";
const dayNum = (day: string) => Number(day.slice(8, 10));
const monOf = (day: string) => MON[Number(day.slice(5, 7)) - 1];
const dayShort = (m: { day: string; dow: number }) => `${DOW[m.dow]} ${dayNum(m.day)}`;
// hm12 renders a slot's 24 hour label the way a New York menu prints it: 8:00 PM.
const hm12 = (t: string) => {
  const [h, mi] = t.split(":").map(Number);
  return `${((h + 11) % 12) + 1}:${String(mi).padStart(2, "0")} ${h < 12 ? "AM" : "PM"}`;
};
const dayLong = (m: { day: string; dow: number }) => `${DOW_L[m.dow]}, ${monOf(m.day)} ${dayNum(m.day)}`;
const localHM = (ms: number) =>
  new Date(ms).toLocaleTimeString("en-US", { timeZone: TZ, hour: "numeric", minute: "2-digit" });
const sizeName = (s: number) => (s === 50 ? "Private room for 50" : `Table for ${s}`);
const sizeShort = (s: number) => (s === 50 ? "room" : `${s}p`);

function book(m: MarketView) {
  const asks = m.orders.filter((o) => o.side === "sell").sort((a, b) => a.price - b.price || a.at.localeCompare(b.at));
  const bids = m.orders.filter((o) => o.side === "buy").sort((a, b) => b.price - a.price || a.at.localeCompare(b.at));
  const venueAsks = asks.filter((o) => o.kind === "lumbre");
  const resaleAsks = asks.filter((o) => o.kind !== "lumbre");
  return { asks, bids, venueAsks, resaleAsks };
}

type Toast = { msg: string; id: number } | null;
type View = "reservar" | "mine" | "panel";

export function ReservasApp({ initial, initialError }: { initial: StateView | null; initialError: string | null }) {
  const [state, setState] = useState<StateView | null>(initial);
  const [err, setErr] = useState<string | null>(initialError);
  const [me, setMe] = useState<VisitorView | null>(null);
  const [view, setView] = useState<View>("reservar");
  const [size, setSize] = useState<Size>(4);
  const [sel, setSel] = useState<{ day: string; time: string } | null>(null);
  const [offer, setOffer] = useState("");
  const [drafts, setDrafts] = useState<Record<string, string>>({});
  const [busy, setBusy] = useState(false);
  const [openDay, setOpenDay] = useState<string | null>(null);
  const [week, setWeekState] = useState(0);
  const weekRef = useRef(0);
  const [toast, setToast] = useState<Toast>(null);
  const cancelled = useRef(new Set<string>());
  const prevSells = useRef<Map<string, { symbol: string; price: number }>>(new Map());

  const say = useCallback((msg: string) => setToast({ msg, id: Date.now() }), []);
  useEffect(() => {
    if (!toast) return;
    const t = setTimeout(() => setToast(null), 4800);
    return () => clearTimeout(t);
  }, [toast]);

  useEffect(() => {
    if (typeof window !== "undefined" && window.location.hash === "#panel") setView("panel");
  }, []);

  const loadState = useCallback(async () => {
    try {
      const asked = weekRef.current;
      const r = await fetch(`/demoReservasReventa/api/state?week=${asked}`, { cache: "no-store" });
      const j = await r.json();
      if (!r.ok) throw new Error(j.error ?? `HTTP ${r.status}`);
      if (asked !== weekRef.current) return; // the viewer moved on while this was in flight
      setState(j);
      setErr(null);
    } catch (e) {
      setErr(e instanceof Error ? e.message : String(e));
    }
  }, []);

  const acceptMe = useCallback(
    (next: VisitorView | null) => {
      if (next?.account) {
        const nowSells = new Map(next.orders.filter((o) => o.side === "sell").map((o) => [o.id, { symbol: o.symbol, price: o.price }]));
        for (const [id, o] of prevSells.current) {
          if (!nowSells.has(id) && !cancelled.current.has(id)) {
            say(`Your reservation sold for ${fmt(o.price)}. The money is in your balance.`);
          }
        }
        prevSells.current = nowSells;
      }
      setMe(next);
    },
    [say],
  );

  const loadMe = useCallback(async () => {
    try {
      const r = await fetch("/demoReservasReventa/api/me", { cache: "no-store" });
      if (!r.ok) return;
      const j = await r.json();
      acceptMe(j.account ? j : null);
    } catch {
      // the next poll will try again
    }
  }, [acceptMe]);

  useEffect(() => {
    // A hidden tab does not poll: every state read can sync the demo from the
    // cell, and nobody is looking (CLO-287). Coming back reads at once.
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

  const setWeek = useCallback(
    (w: number) => {
      weekRef.current = w;
      setWeekState(w);
      setSel(null);
      setOpenDay(null);
      void loadState();
    },
    [loadState],
  );
  const loadingWeek = state !== null && state.week !== week;

  const markets = useMemo(() => state?.markets ?? [], [state]);
  const pending = useMemo(() => state?.pending ?? [], [state]);
  const pendingByKey = useMemo(() => new Map(pending.map((p) => [`${p.day}|${p.time}|${p.size}`, p])), [pending]);
  const byKey = useMemo(() => new Map(markets.map((m) => [`${m.day}|${m.time}|${m.size}`, m])), [markets]);
  const bySymbol = useMemo(() => new Map(markets.map((m) => [m.symbol, m])), [markets]);
  const days = useMemo(() => {
    const seen = new Map<string, { day: string; dow: number; dayIndex: number }>();
    for (const m of [...markets, ...pending]) if (!seen.has(m.day)) seen.set(m.day, m);
    return [...seen.values()].sort((a, b) => a.day.localeCompare(b.day));
  }, [markets, pending]);
  const timesOf = useCallback(
    (s: number) => [...new Set([...markets, ...pending].filter((m) => m.size === s).map((m) => m.time))].sort(),
    [markets, pending],
  );
  const myIds = useMemo(() => new Set(me?.orders.map((o) => o.id) ?? []), [me]);
  const owned = useMemo(() => new Set(me?.holdings.map((h) => h.symbol) ?? []), [me]);
  const mineCount = (me?.holdings.reduce((n, h) => n + h.qty, 0) ?? 0) + (me?.orders.filter((o) => o.side === "buy").length ?? 0);

  // The selection defaults to the busiest open slot of the chosen size.
  const selected: MarketView | null = useMemo(() => {
    const pick = sel ? byKey.get(`${sel.day}|${sel.time}|${size}`) : undefined;
    if (pick) return pick;
    const open = markets.filter((m) => m.size === size && !m.closed);
    return open.sort((a, b) => b.resales + b.primary - (a.resales + a.primary))[0] ?? markets.find((m) => m.size === size) ?? null;
  }, [sel, byKey, size, markets]);

  async function act(body: Record<string, unknown>, ok: (j: { filled: { price: number; counter: string; counterKind: string }[]; rested: boolean; fresh: boolean }) => string) {
    if (busy) return;
    setBusy(true);
    try {
      const r = await fetch("/demoReservasReventa/api/order", {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify(body),
      });
      const j = await r.json();
      if (j.me) acceptMe(j.me);
      if (!r.ok) {
        say(j.error ?? "That did not go through.");
      } else {
        say((j.fresh ? "We opened a demo account for you with $25,000. " : "") + ok(j));
      }
      loadState();
    } catch (e) {
      say(e instanceof Error ? e.message : String(e));
    } finally {
      setBusy(false);
    }
  }

  const parsePrice = (raw: string, size: number) => {
    const n = Number(raw.replace(/[^0-9.]/g, ""));
    return n > 0 ? roundTick(n, size) : 0;
  };

  function reserveDirect(m: MarketView) {
    const v = book(m).venueAsks[0];
    if (!v) return;
    act({ action: "buy", symbol: m.symbol, price: v.price }, (j) =>
      j.filled.length ? `Booked: ${dayLong(m)} at ${hm12(m.time)} for ${fmt(j.filled[0].price)}, credited against your bill.` : "Someone booked it first. Try the next one.",
    );
  }
  function buyResale(m: MarketView) {
    const r = book(m).resaleAsks.find((o) => !myIds.has(o.id));
    if (!r) return;
    act({ action: "buy", symbol: m.symbol, price: r.price }, (j) =>
      j.filled.length ? `You bought the resale at ${fmt(j.filled[0].price)}. The reservation is in your name.` : "That resale is already gone.",
    );
  }
  function placeBid(m: MarketView) {
    const p = parsePrice(offer, m.size);
    if (!p) return say("Enter an amount to bid.");
    if (p > m.cap) return say(`The resale cap for this table is ${fmt(m.cap)}. Bid that or less.`);
    const v = book(m).venueAsks[0];
    if (v && p >= v.price) return say(`The house sells it for ${fmt(v.price)}: book it directly.`);
    setOffer("");
    act({ action: "bid", symbol: m.symbol, price: p }, (j) =>
      j.filled.length ? `Your bid met a resale: you bought at ${fmt(j.filled[0].price)}.` : `Bid of ${fmt(p)} posted. If someone resells at that price, it is yours.`,
    );
  }
  function refund(t: TableInfo) {
    act({ action: "return", symbol: t.symbol }, (j) =>
      j.filled.length ? `Cancelled. The house refunded ${fmt(j.filled[0].price)} to your balance.` : "Cancelled.",
    );
  }
  function resell(m: { symbol: string; face: number; size: number; cap: number }) {
    const p = parsePrice(drafts[m.symbol] ?? String(roundTick(m.face * 1.3, m.size)), m.size);
    if (!p) return say("Enter a price.");
    if (p > m.cap) return say(`The resale cap is ${fmt(m.cap)}. Lower the price.`);
    act({ action: "sell", symbol: m.symbol, price: p }, (j) =>
      j.filled.length
        ? `There was a bid: sold at ${fmt(j.filled[0].price)}${j.filled[0].counterKind === "lumbre" ? " (the house bought it back)" : ""}.`
        : `Listed for resale at ${fmt(p)}. It is on that table's book now.`,
    );
  }
  function withdraw(symbol: string, orderId: string) {
    cancelled.current.add(orderId);
    act({ action: "cancel", symbol, orderId }, () => "Withdrawn.");
  }

  if (!state || !state.ready) {
    return (
      <div className="wrap">
        <Header view={view} setView={setView} mineCount={mineCount} />
        <section className="panel" style={{ marginTop: 24 }}>
          <h2>The demo is getting ready</h2>
          <p className="fine">
            {err ? `Could not read the state: ${err}` : "The restaurant is still opening its tables. Come back in a minute."}
          </p>
        </section>
      </div>
    );
  }

  return (
    <div className="wrap">
      <Header view={view} setView={setView} mineCount={mineCount} />
      <p className="demo-note">
        A demo on a live Clobber matching engine. Every table (night, seating and party size) is its own market on an order
        book: the house sells direct, resale runs through the same book under a price cap, and a simulated crowd of guests and
        AI agents trades about {Math.max(1, Math.round(state.kpis.actionsLastHour / 60))} times a minute. The money is play money.
        {err ? <span className="warn"> Offline, retrying: {err}</span> : null}
      </p>

      {view === "mine" ? (
        <MyReservations
          me={me}
          drafts={drafts}
          setDrafts={setDrafts}
          busy={busy}
          onResell={resell}
          onRefund={refund}
          onWithdraw={withdraw}
          onBrowse={() => setView("reservar")}
          onView={(t) => { setSize(t.size as Size); setSel({ day: t.day, time: t.time }); setView("reservar"); }}
        />
      ) : view === "reservar" ? (
        <section>
          <div className="guest">
            <div>
              <WeekNav week={week} count={state.weekCount} days={days} loading={loadingWeek} onChange={setWeek} />
              <h3>Party size</h3>
              <div className="sizes">
                {SIZES.map((s) => (
                  <button key={s} className="size" aria-pressed={s === size} onClick={() => { setSize(s); setSel(null); setOffer(""); }}>
                    <b>{s}</b>
                    <span>{SIZE_LABEL[s]}</span>
                  </button>
                ))}
              </div>
              <div className="cal-scroll">
                <table className="cal">
                  <thead>
                    <tr>
                      <th />
                      {days.map((d) => (
                        <th key={d.day} className="day">
                          <b>{d.dayIndex === 0 ? "Today" : DOW[d.dow]}</b>
                          {monOf(d.day)} {dayNum(d.day)}
                        </th>
                      ))}
                    </tr>
                  </thead>
                  <tbody>
                    {timesOf(size).map((t) => (
                      <tr key={t}>
                        <th className="time">{hm12(t)}</th>
                        {days.map((d) => {
                          const m = byKey.get(`${d.day}|${t}|${size}`);
                          const p = pendingByKey.get(`${d.day}|${t}|${size}`);
                          return (
                            <td key={d.day}>
                              {m ? (
                                <Cell m={m} pressed={selected?.symbol === m.symbol} mine={owned.has(m.symbol)} onClick={() => { setSel({ day: m.day, time: m.time }); setOffer(""); }} />
                              ) : p ? (
                                <button className="cell closed-yet" onClick={() => { setOpenDay(p.day); setView("panel"); }} aria-label={`${dayLong(p)} ${hm12(t)}: not open yet, open it from the dashboard`}>
                                  <span className="p">Not open</span><span className="s">open it in the dashboard</span>
                                </button>
                              ) : (
                                <div className="cell so"><span className="p">Closed</span><span className="s">seating passed</span></div>
                              )}
                            </td>
                          );
                        })}
                      </tr>
                    ))}
                  </tbody>
                </table>
              </div>
              <div className="legend">
                <span><i />House price</span>
                <span><i className="l-rs" />Sold out, resale available</span>
                <span><i className="l-so" />Sold out or closed</span>
                <span><i className="l-mine" />Your reservation</span>
                <span><i className="l-open" />Not open yet</span>
              </div>
            </div>

            {selected ? (
              <Detail
                m={selected}
                myIds={myIds}
                busy={busy}
                offer={offer}
                setOffer={setOffer}
                onReserve={() => reserveDirect(selected)}
                onBuyResale={() => buyResale(selected)}
                onBid={() => placeBid(selected)}
              />
            ) : null}
          </div>

          <div className="lower">
            <section>
              <h3>My reservations</h3>
              <MinePreview me={me} onManage={() => setView("mine")} />
            </section>
            <section className="panel">
              <h3>Live activity</h3>
              <Tape events={state.tape.slice(0, 10)} bySymbol={bySymbol} />
            </section>
          </div>
        </section>
      ) : (
        <Dashboard
          state={state}
          weekNav={<WeekNav week={week} count={state.weekCount} days={days} loading={loadingWeek} onChange={setWeek} />}
          openDay={openDay}
          setOpenDay={setOpenDay}
          say={say}
          reload={loadState}
          goTo={(m) => { setSize(m.size as Size); setSel({ day: m.day, time: m.time }); setView("reservar"); }}
        />
      )}

      <footer>
        Reservations engine: Clobber, one order book per table with price-time priority. The resale cap is the market&apos;s
        max price, so the engine enforces it, and each market closes by itself two hours before the seating. {VENUE_NAME}, its
        tables and its guests are fictional. AI agents can book and resell too: start at{" "}
        <a href="/reservations-demo/llms.txt">/reservations-demo/llms.txt</a>.
      </footer>
      {toast ? <div className="toast" role="status" key={toast.id}>{toast.msg}</div> : null}
    </div>
  );
}

function Header({ view, setView, mineCount }: { view: string; setView: (v: View) => void; mineCount: number }) {
  return (
    <header className="top">
      <div className="brand">
        <h1>{VENUE_NAME}</h1>
        <p>Wood-fired tasting room · Tribeca, New York</p>
      </div>
      <div className="tabs" role="tablist" aria-label="View">
        <button role="tab" aria-selected={view === "reservar"} onClick={() => setView("reservar")}>Reserve</button>
        <button role="tab" aria-selected={view === "mine"} onClick={() => setView("mine")}>
          My reservations{mineCount ? <span className="count-badge">{mineCount}</span> : null}
        </button>
        <button role="tab" aria-selected={view === "panel"} onClick={() => setView("panel")}>Restaurant dashboard</button>
      </div>
    </header>
  );
}

function Cell({ m, pressed, mine, onClick }: { m: MarketView; pressed: boolean; mine: boolean; onClick: () => void }) {
  const { venueAsks, resaleAsks, bids } = book(m);
  let cls = "cell";
  let p: string;
  let s: string;
  if (m.closed) {
    cls += " so";
    p = "Closed";
    s = "resale closed";
  } else if (venueAsks.length) {
    p = fmt(venueAsks[0].price);
    const n = venueAsks.length;
    s = m.tables === 1 ? "available" : n <= 2 ? `last ${n}` : `${n} left`;
    if (n <= 2 && m.tables > 2) cls += " last";
    if (resaleAsks[0] && resaleAsks[0].price < venueAsks[0].price) s = `resale ${fmt(resaleAsks[0].price)}`;
  } else if (resaleAsks.length) {
    cls += " rs";
    p = fmt(resaleAsks[0].price);
    s = "sold out · resale";
  } else {
    cls += " so";
    p = "Sold out";
    s = bids.length ? `bid ${fmt(bids[0].price)}` : "no resales";
  }
  return (
    <button className={cls} aria-pressed={pressed} onClick={onClick} aria-label={`${dayLong(m)} ${hm12(m.time)}: ${p}, ${s}`}>
      {mine ? <span className="mine" /> : null}
      <span className="p">{p}</span>
      <span className="s">{s}</span>
    </button>
  );
}

function Chip({ kind, mine }: { kind: string; mine?: boolean }) {
  if (mine) return <span className="chip vos">you</span>;
  const label = kind === "lumbre" ? "house" : kind === "agente" ? "AI agent" : kind === "visita" ? "visitor" : "guest";
  return <span className={`chip ${kind}`}>{label}</span>;
}

function BookRow({ o, side, mine }: { o: RestingOrder; side: "ask" | "bid"; mine: boolean }) {
  const label = o.kind === "lumbre" ? (side === "ask" ? "The house, direct" : "House buyback") : mine ? "You" : o.name;
  return (
    <div className={`row ${side}`}>
      <span className="who">{mine ? <b>{label}</b> : label} <Chip kind={o.kind} mine={mine} /></span>
      <span className="num">{fmt(o.price)}</span>
    </div>
  );
}

function Detail(props: {
  m: MarketView;
  myIds: Set<string>;
  busy: boolean;
  offer: string;
  setOffer: (v: string) => void;
  onReserve: () => void;
  onBuyResale: () => void;
  onBid: () => void;
}) {
  const { m, myIds, busy } = props;
  const { asks, bids, venueAsks, resaleAsks } = book(m);
  const buyable = resaleAsks.find((o) => !myIds.has(o.id));
  const shownAsks = asks.slice(0, 6).reverse();
  return (
    <aside className="panel detail" aria-live="polite">
      <p className="eyebrow">{dayLong(m)} · {hm12(m.time)}</p>
      <h2>{sizeName(m.size)}</h2>
      <p className="fine">The price is a reservation fee, credited in full against your bill that night.</p>
      <div className="direct">
        <div>
          <div className="fine flat">From the house</div>
          <div className="big">{m.closed ? "Closed" : venueAsks[0] ? fmt(venueAsks[0].price) : "Sold out"}</div>
          <div className="fine flat">
            {m.closed ? `Resale closed at ${localHM(m.closesAt)}` : venueAsks.length ? (m.tables === 1 ? "The only one" : `${venueAsks.length} of ${m.tables} left`) : `The house sold ${m.tables === 1 ? "its only table" : "all " + m.tables + " tables"}`}
          </div>
        </div>
        <button className="btn" disabled={busy || m.closed || !venueAsks[0]} onClick={props.onReserve}>
          {venueAsks[0] && !m.closed ? "Reserve" : "No tables"}
        </button>
      </div>
      <div className="book">
        <h3 className="flat">This table&apos;s book</h3>
        {shownAsks.length ? shownAsks.map((o) => <BookRow key={o.id} o={o} side="ask" mine={myIds.has(o.id)} />) : <div className="empty">Nobody is selling this table right now.</div>}
        <div className="mid">
          <span>Face {fmt(m.face)}</span>
          <span>Cap {fmt(m.cap)}</span>
          <span>Last {m.last ? fmt(m.last) : "no trades"}</span>
        </div>
        {bids.length ? bids.slice(0, 5).map((o) => <BookRow key={o.id} o={o} side="bid" mine={myIds.has(o.id)} />) : <div className="empty">No bids.</div>}
      </div>
      {!m.closed ? (
        <div className="actions">
          <button className="btn brass" disabled={busy || !buyable} onClick={props.onBuyResale}>
            {buyable ? `Buy resale · ${fmt(buyable.price)}` : "No resales to buy"}
          </button>
          <form className="offer" onSubmit={(e) => { e.preventDefault(); props.onBid(); }}>
            <label className="field" htmlFor="rsv-offer">
              <span>$</span>
              <input id="rsv-offer" inputMode="numeric" autoComplete="off" placeholder={`Your bid, up to ${m.cap.toLocaleString("en-US")}`} value={props.offer} onChange={(e) => props.setOffer(e.target.value)} />
            </label>
            <button className="btn ghost" type="submit" disabled={busy}>Bid</button>
          </form>
          <p className="fine flat">If someone resells at your price or lower, the table is yours instantly. Your bid stays on the book until you withdraw it.</p>
        </div>
      ) : null}
      <div className="marketid">market {m.symbol} · max_price {m.cap} · closes {localHM(m.closesAt)} ET</div>
    </aside>
  );
}

function tableTitle(t: { day: string; dow: number; time: string }) {
  return `${dayLong(t)} · ${hm12(t.time)}`;
}

function MinePreview({ me, onManage }: { me: VisitorView | null; onManage: () => void }) {
  if (!me || (me.holdings.length === 0 && me.orders.length === 0)) {
    return <p className="fine">No reservations yet. Your first booking opens a demo account with $25,000 of play money.</p>;
  }
  const items = me.holdings.flatMap((h) => (me.tables[h.symbol] ? [{ h, t: me.tables[h.symbol] }] : []));
  return (
    <div className="preview">
      {items.slice(0, 3).map(({ h, t }) => {
        const listed = me.orders.some((o) => o.symbol === h.symbol && o.side === "sell");
        return (
          <button key={h.symbol} className="preview-row" onClick={onManage}>
            <span><b>{tableTitle(t)}</b> <span className="dim">· {sizeName(t.size).toLowerCase()}</span></span>
            <span className={listed ? "status listed" : "status ok"}>{listed ? "Listed" : "Confirmed"}</span>
          </button>
        );
      })}
      <button className="btn ghost" onClick={onManage}>Manage my reservations</button>
    </div>
  );
}

function MyReservations(props: {
  me: VisitorView | null;
  drafts: Record<string, string>;
  setDrafts: (f: (d: Record<string, string>) => Record<string, string>) => void;
  busy: boolean;
  onResell: (t: TableInfo) => void;
  onRefund: (t: TableInfo) => void;
  onWithdraw: (symbol: string, orderId: string) => void;
  onBrowse: () => void;
  onView: (t: TableInfo) => void;
}) {
  const { me, drafts, busy } = props;
  if (!me || (me.holdings.length === 0 && me.orders.length === 0)) {
    return (
      <section className="mine-empty panel">
        <h2>No reservations yet</h2>
        <p className="fine">
          Book a table from the house or buy one on resale. Your first booking opens a demo account with $25,000 of play money.
        </p>
        <button className="btn" onClick={props.onBrowse}>Browse tables</button>
      </section>
    );
  }
  const sells = me.orders.filter((o) => o.side === "sell");
  const bids = me.orders.filter((o) => o.side === "buy");
  const held = me.holdings.filter((h) => me.tables[h.symbol]).sort((a, b) => me.tables[a.symbol].closesAt - me.tables[b.symbol].closesAt);

  return (
    <section className="mine">
      <div className="wallet">
        <div>
          <div className="k">Demo balance</div>
          <div className="v num">{fmt(me.cash.available)}</div>
        </div>
        {me.cash.held ? (
          <div>
            <div className="k">Held in bids</div>
            <div className="v num dim">{fmt(me.cash.held)}</div>
          </div>
        ) : null}
        <div>
          <div className="k">Reservations</div>
          <div className="v num">{held.reduce((n, h) => n + h.qty, 0)}</div>
        </div>
      </div>

      <div className="tickets">
        {held.map((h) => {
          const t = me.tables[h.symbol];
          const listings = sells.filter((o) => o.symbol === h.symbol);
          const free = h.qty - listings.length;
          const paid = me.paid[h.symbol];
          const dv = drafts[h.symbol] ?? String(roundTick(t.face * 1.3, t.size));
          const pv = Number(dv.replace(/[^0-9.]/g, ""));
          const suggestions = [
            { label: "Face", price: t.face },
            { label: "+25%", price: roundTick(t.face * 1.25, t.size) },
            { label: "+50%", price: roundTick(t.face * 1.5, t.size) },
            ...(t.bestResale ? [{ label: "Match cheapest", price: t.bestResale }] : []),
          ].filter((x) => x.price <= t.cap);
          return (
            <article className={listings.length ? "ticket listed" : "ticket"} key={h.symbol}>
              <div className="stub" aria-hidden="true">
                <span className="dow">{DOW[t.dow]}</span>
                <span className="dnum">{dayNum(t.day)}</span>
                <span className="mon">{monOf(t.day)}</span>
              </div>
              <div className="body">
                <header className="t-head">
                  <div>
                    <h3 className="t-title">{tableTitle(t)}</h3>
                    <p className="t-sub">{sizeName(t.size)} · {VENUE_NAME}, Tribeca{h.qty > 1 ? ` · ${h.qty} reservations` : ""}</p>
                  </div>
                  <span className={listings.length && free === 0 ? "status listed" : "status ok"}>
                    {listings.length && free === 0 ? "Listed for resale" : "Confirmed"}
                  </span>
                </header>

                <dl className="facts">
                  <div><dt>You paid</dt><dd className="num">{paid ? fmt(paid) : "n/a"}</dd></div>
                  <div><dt>Face value</dt><dd className="num">{fmt(t.face)}</dd></div>
                  <div><dt>Best bid</dt><dd className="num">{t.bestBid ? fmt(t.bestBid) : "none"}</dd></div>
                  <div><dt>Last trade</dt><dd className="num">{t.last ? fmt(t.last) : "none"}</dd></div>
                  <div><dt>Resale cap</dt><dd className="num">{fmt(t.cap)}</dd></div>
                </dl>

                {listings.map((o) => (
                  <div className="listing" key={o.id}>
                    <span>
                      Listed at <b className="num">{fmt(o.price)}</b>. If it sells you get{" "}
                      <b className="num">{fmt(o.price * (1 - COMMISSION))}</b>.
                    </span>
                    <button className="btn ghost" disabled={busy} onClick={() => props.onWithdraw(o.symbol, o.id)}>Withdraw listing</button>
                  </div>
                ))}

                {free > 0 ? (
                  <div className="resell">
                    <div className="resell-row">
                      <label className="field" htmlFor={`rs-${h.symbol}`}>
                        <span>$</span>
                        <input
                          id={`rs-${h.symbol}`}
                          inputMode="numeric"
                          autoComplete="off"
                          value={dv}
                          onChange={(e) => props.setDrafts((d) => ({ ...d, [h.symbol]: e.target.value }))}
                        />
                      </label>
                      <button className="btn brass" disabled={busy || !pv || pv > t.cap} onClick={() => props.onResell(t)}>
                        List for resale
                      </button>
                    </div>
                    <div className="chips">
                      {suggestions.map((x) => (
                        <button key={x.label} className="fchip" onClick={() => props.setDrafts((d) => ({ ...d, [h.symbol]: String(x.price) }))}>
                          {x.label} {fmt(x.price)}
                        </button>
                      ))}
                    </div>
                    <p className="fine flat">
                      {!pv
                        ? "Enter a price."
                        : pv > t.cap
                          ? `Above the ${fmt(t.cap)} cap the engine enforces (${CAP_X}× face).`
                          : `You would get ${fmt(pv * (1 - COMMISSION))} after the ${Math.round(COMMISSION * 100)}% house fee.`}
                    </p>
                  </div>
                ) : null}

                <footer className="t-foot">
                  <button className="linkish" onClick={() => props.onView(t)}>View this table&apos;s book</button>
                  {free > 0 ? (
                    <button className="linkish danger" disabled={busy || !t.houseBid} onClick={() => props.onRefund(t)}>
                      {t.houseBid ? `Cancel for a ${fmt(t.buyback)} refund` : "Refund window closed right now"}
                    </button>
                  ) : null}
                  <span className="dim">Resale closes {localHM(t.closesAt)} ET</span>
                </footer>
              </div>
            </article>
          );
        })}
      </div>

      {bids.length ? (
        <section className="bids">
          <h3>Your bids</h3>
          {bids.map((o) => {
            const t = me.tables[o.symbol];
            if (!t) return null;
            return (
              <div className="bid-row" key={o.id}>
                <span><b>{tableTitle(t)}</b> <span className="dim">· {sizeName(t.size).toLowerCase()}</span></span>
                <span className="num bidc">{fmt(o.price)}</span>
                <span className="dim">{t.bestResale ? `cheapest resale ${fmt(t.bestResale)}` : "no resale listed yet"}</span>
                <button className="btn ghost" disabled={busy} onClick={() => props.onWithdraw(o.symbol, o.id)}>Withdraw bid</button>
              </div>
            );
          })}
        </section>
      ) : null}
    </section>
  );
}

function tapeLine(e: TapeEvent, m: MarketView | undefined) {
  const what = m ? `${m.size === 50 ? "the private room" : "a table for " + m.size} · ${dayShort(m)} ${hm12(m.time)}` : e.symbol;
  const who = <><b>{e.actor}</b> <Chip kind={e.actorKind} /></>;
  const price = e.price !== null ? <span className="num">{fmt(e.price)}</span> : null;
  switch (e.kind) {
    case "abre": return <>{who} opened {what} at {price}</>;
    case "compra": return <>{who} booked {what} at {price} <span className="who">from the house</span></>;
    case "reventa": return <>{who} bought {what} on resale at {price}{e.counter ? <span className="who"> from {e.counter}</span> : null}</>;
    case "venta": return <>{who} sold {what} at {price}{e.counter ? <span className="who"> to {e.counter}</span> : null}</>;
    case "devolucion": return <>{who} cancelled {what}: the house bought it back at {price}</>;
    case "publica": return <>{who} listed {what} for resale at {price}</>;
    case "oferta": return <>{who} bid {price} for {what}</>;
    default: return <>{who} {e.kind} {what}</>;
  }
}

function Tape({ events, bySymbol }: { events: TapeEvent[]; bySymbol: Map<string, MarketView> }) {
  if (!events.length) return <p className="fine">No activity yet.</p>;
  return (
    <div className="tape">
      {events.map((e) => (
        <div className="t" key={e.id}>
          <span className="ts">{new Date(e.at).toLocaleTimeString("en-US", { timeZone: TZ })}</span>
          <span>{tapeLine(e, bySymbol.get(e.symbol))}</span>
        </div>
      ))}
    </div>
  );
}

// ---------- the restaurant's panel ----------

type SortKey = "when" | "face" | "direct" | "left" | "bid" | "ask" | "last" | "prem" | "vol";

function Spark({ prices }: { prices: number[] }) {
  if (prices.length < 2) return <span className="dim">·</span>;
  const w = 64, h = 18;
  const mn = Math.min(...prices), mx = Math.max(...prices);
  const pts = prices.map((p, i) => [(i * (w - 4)) / (prices.length - 1) + 2, mx === mn ? h / 2 : h - 2 - ((p - mn) / (mx - mn)) * (h - 4)]);
  const [lx, ly] = pts[pts.length - 1];
  return (
    <svg className="spark" width={w} height={h} viewBox={`0 0 ${w} ${h}`} aria-hidden="true">
      <polyline points={pts.map(([x, y]) => `${x.toFixed(1)},${y.toFixed(1)}`).join(" ")} fill="none" stroke="var(--brass)" strokeWidth="1.5" />
      <circle cx={lx} cy={ly} r="2" fill="var(--brass)" />
    </svg>
  );
}

function premStyle(x: number | null): React.CSSProperties | undefined {
  if (x === null) return undefined;
  const f = Math.max(0, Math.min(1, (x - 1) / (CAP_X - 1)));
  return {
    background: `color-mix(in srgb, var(--brass) ${Math.round(8 + f * 72)}%, var(--surface))`,
    color: f > 0.55 ? "var(--surface)" : "var(--ink)",
  };
}

function Dashboard({ state, goTo, openDay, setOpenDay, say, reload, weekNav }: {
  state: StateView;
  weekNav: React.ReactNode;
  goTo: (m: MarketView) => void;
  openDay: string | null;
  setOpenDay: (d: string) => void;
  say: (msg: string) => void;
  reload: () => void;
}) {
  const [heatSize, setHeatSize] = useState<Size>(4);
  const [fSize, setFSize] = useState<number | "all">("all");
  const [fDay, setFDay] = useState<string | "all">("all");
  const [sort, setSort] = useState<{ key: SortKey; dir: 1 | -1 }>({ key: "vol", dir: -1 });
  const k = state.kpis;
  const bySymbol = new Map(state.markets.map((m) => [m.symbol, m]));
  const rows = state.markets.map((m) => {
    const b = book(m);
    const resaleRef = b.resaleAsks[0]?.price ?? null;
    const lastResale = m.resales ? m.last : null;
    const ref = lastResale ?? resaleRef;
    return {
      m,
      when: m.closesAt,
      face: m.face,
      direct: b.venueAsks[0]?.price ?? null,
      left: b.venueAsks.length,
      bid: b.bids[0]?.price ?? null,
      ask: resaleRef,
      last: m.last,
      prem: ref !== null ? ref / m.face : null,
      vol: m.resales + m.primary,
    };
  });
  const days = [...new Map(state.markets.map((m) => [m.day, m])).values()].sort((a, b) => a.day.localeCompare(b.day));
  const allDays = [...new Map([...state.markets, ...state.pending].map((m) => [m.day, { day: m.day, dow: m.dow, dayIndex: m.dayIndex }])).values()].sort((a, b) => a.day.localeCompare(b.day));
  const openAsks = state.markets.reduce((n, m) => n + book(m).resaleAsks.length, 0);
  const openBids = state.markets.reduce((n, m) => n + book(m).bids.filter((o) => o.kind !== "lumbre").length, 0);
  const buyers = k.agentBuys + k.personBuys + k.visitorBuys;
  const agentShare = buyers ? k.agentBuys / buyers : 0;

  const list = rows
    .filter((r) => (fSize === "all" || r.m.size === fSize) && (fDay === "all" || r.m.day === fDay))
    .sort((a, b) => {
      const x = a[sort.key], y = b[sort.key];
      if (x === null && y === null) return a.when - b.when;
      if (x === null) return 1;
      if (y === null) return -1;
      return ((x as number) - (y as number)) * sort.dir || a.when - b.when;
    });
  const cols: [SortKey | null, string][] = [
    ["when", "Table"], ["face", "Face"], ["direct", "Direct"], ["left", "Left"], ["bid", "Best bid"], ["ask", "Best resale"],
    ["last", "Last"], ["prem", "Premium"], ["vol", "Trades"], [null, "Trend"],
  ];
  const heatTimes = [...new Set(state.markets.filter((m) => m.size === heatSize).map((m) => m.time))].sort();

  return (
    <section>
      {weekNav}
      <Opening state={state} days={allDays} openDay={openDay} setOpenDay={setOpenDay} say={say} reload={reload} />
      <div className="kpis">
        {[
          ["Direct bookings", String(k.primaryCount), `${k.venueTables} house tables on sale across ${k.openMarkets} seatings`],
          ["Direct revenue", fmt(k.primaryRevenue), k.buybacks ? `net of ${k.buybacks} buybacks` : "reservation fees collected"],
          ["Resales", String(k.resales), `${openAsks} listed · ${openBids} open bids`],
          ["Resale commission", fmt(k.commission), `${Math.round(COMMISSION * 100)}% of every resale`],
          ["Average premium", k.premiumAvg ? fmtX(k.premiumAvg) : "no resales", "resale price over face value"],
          ["Bought by AI agents", buyers ? `${Math.round(agentShare * 100)}%` : "no data", "of resale purchases"],
        ].map(([a, b, c]) => (
          <div className="kpi" key={a}>
            <div className="k">{a}</div>
            <div className="v">{b}</div>
            <div className="d">{c}</div>
          </div>
        ))}
      </div>

      <div className="dash-grid">
        <section className="panel">
          <h3>Resale premium by night</h3>
          <p className="fine flat" style={{ marginBottom: 12 }}>Last resale (or the best listed) over face value. Click a cell to open that table.</p>
          <div className="filters tight">
            <span className="lbl">Party</span>
            {SIZES.map((s) => (
              <button key={s} className="fchip" aria-pressed={s === heatSize} onClick={() => setHeatSize(s)}>{s}</button>
            ))}
          </div>
          <div className="heat">
            <table>
              <thead>
                <tr><th />{days.map((d) => <th key={d.day}>{dayShort(d)}</th>)}</tr>
              </thead>
              <tbody>
                {heatTimes.map((t) => (
                  <tr key={t}>
                    <th className="time">{t}</th>
                    {days.map((d) => {
                      const r = rows.find((x) => x.m.day === d.day && x.m.time === t && x.m.size === heatSize);
                      if (!r) return <td key={d.day} className="none">·</td>;
                      return r.prem === null ? (
                        <td key={d.day} className="none" onClick={() => goTo(r.m)} title="No resales">{r.m.closed ? "×" : r.left ? "·" : "–"}</td>
                      ) : (
                        <td key={d.day} style={premStyle(r.prem)} onClick={() => goTo(r.m)} title={fmt(r.m.face * r.prem)}>{fmtX(r.prem)}</td>
                      );
                    })}
                  </tr>
                ))}
              </tbody>
            </table>
          </div>
          <div className="scale"><span>1.00×</span><span className="bar" /><span>{CAP_X}× (cap)</span></div>
        </section>
        <section className="panel">
          <h3>Who buys on resale</h3>
          <div className="mix">
            <span className="a" style={{ width: `${(agentShare * 100).toFixed(1)}%` }} />
            <span className="p" style={{ width: `${((1 - agentShare) * 100).toFixed(1)}%` }} />
          </div>
          <div className="mixlegend">
            <span><span className="chip agente">AI agents</span> {k.agentBuys}</span>
            <span>{k.personBuys + k.visitorBuys} <span className="chip persona">guests</span></span>
          </div>
          <p className="fine">AI agents come in through the same book as people: same cap, same commission, no scraping.</p>
          <h3 style={{ marginTop: 22 }}>Resale rules</h3>
          <ul className="rules">
            <li>Price cap <b>{CAP_X}× face, in the engine</b></li>
            <li>House commission <b>{Math.round(COMMISSION * 100)}%</b></li>
            <li>Cancellation buyback <b>{Math.round(BUYBACK_X * 100)}% of face</b></li>
            <li>Priority <b>price, then time of arrival</b></li>
            <li>Market close <b>2 h before the seating</b></li>
          </ul>
        </section>
      </div>

      <div className="filters">
        <span className="lbl">Party</span>
        {(["all", ...SIZES] as const).map((v) => (
          <button key={String(v)} className="fchip" aria-pressed={fSize === v} onClick={() => setFSize(v)}>{v === "all" ? "All" : v}</button>
        ))}
        <span className="lbl gap">Day</span>
        <button className="fchip" aria-pressed={fDay === "all"} onClick={() => setFDay("all")}>All</button>
        {days.map((d) => (
          <button key={d.day} className="fchip" aria-pressed={fDay === d.day} onClick={() => setFDay(d.day)}>{dayShort(d)}</button>
        ))}
      </div>
      <div className="mkts">
        <table className="mt">
          <thead>
            <tr>
              {cols.map(([key, label]) => (
                <th key={label}>
                  {key ? (
                    <button data-active={sort.key === key ? "" : undefined} onClick={() => setSort((s) => (s.key === key ? { key, dir: (s.dir * -1) as 1 | -1 } : { key, dir: key === "when" ? 1 : -1 }))}>
                      {label}{sort.key === key ? (sort.dir < 0 ? " ↓" : " ↑") : ""}
                    </button>
                  ) : label}
                </th>
              ))}
            </tr>
          </thead>
          <tbody>
            {list.map((r) => (
              <tr key={r.m.symbol} onClick={() => goTo(r.m)}>
                <td>{dayShort(r.m)} · {hm12(r.m.time)} · <b>{sizeShort(r.m.size)}</b>{r.m.closed ? <span className="full"> cerrado</span> : null}</td>
                <td className="dim">{fmt(r.face)}</td>
                <td>{r.direct !== null ? fmt(r.direct) : <span className="full">agotado</span>}</td>
                <td>{r.left}/{r.m.tables}</td>
                <td className="bidc">{r.bid !== null ? fmt(r.bid) : <span className="dim">–</span>}</td>
                <td className="askc">{r.ask !== null ? fmt(r.ask) : <span className="dim">–</span>}</td>
                <td>{r.last !== null ? fmt(r.last) : <span className="dim">–</span>}</td>
                <td>{r.prem !== null ? <span className="prem" style={premStyle(r.prem)}>{fmtX(r.prem)}</span> : <span className="dim">–</span>}</td>
                <td>{r.vol}</td>
                <td><Spark prices={r.m.prices} /></td>
              </tr>
            ))}
          </tbody>
        </table>
      </div>
      <p className="count">{list.length} markets, one per night, seating and party size. Click a row to open it as a guest.</p>

      <section className="panel" style={{ marginTop: 24 }}>
        <h3>Trades</h3>
        <Tape events={state.tape.slice(0, 30)} bySymbol={bySymbol} />
      </section>
    </section>
  );
}

// ---------- the owner opens a night ----------

function Opening({ state, days, openDay, setOpenDay, say, reload }: {
  state: StateView;
  days: { day: string; dow: number; dayIndex: number }[];
  openDay: string | null;
  setOpenDay: (d: string) => void;
  say: (msg: string) => void;
  reload: () => void;
}) {
  const withPending = days.filter((d) => state.pending.some((p) => p.day === d.day));
  const day = openDay && days.some((d) => d.day === openDay) ? openDay : (withPending[0]?.day ?? days[0]?.day ?? null);
  const [prices, setPrices] = useState<Record<string, string>>({});
  const [busyRow, setBusyRow] = useState<string | null>(null);
  if (!day) return null;
  const d = days.find((x) => x.day === day)!;
  const cells = [...state.markets.filter((m) => m.day === day), ...state.pending.filter((p) => p.day === day)];
  const times = [...new Set(cells.map((c) => c.time))].sort();
  const find = (t: string, s: number) => cells.find((c) => c.time === t && c.size === s);
  const isOpen = (c: MarketView | PendingSlot): c is MarketView => "orders" in c;
  const val = (p: PendingSlot) => prices[p.symbol] ?? String(p.suggested);

  async function open(t: string) {
    const rowPending = SIZES.map((s) => find(t, s)).filter((c): c is PendingSlot => !!c && !isOpen(c));
    if (!rowPending.length) return;
    const body = { day, time: t, prices: Object.fromEntries(rowPending.map((p) => [String(p.size), Number(val(p).replace(/\D/g, ""))])) };
    setBusyRow(t);
    try {
      const r = await fetch("/demoReservasReventa/api/open", { method: "POST", headers: { "Content-Type": "application/json" }, body: JSON.stringify(body) });
      const j = await r.json();
      if (j.errors?.length) say(j.errors.join(" "));
      else if (j.error) say(j.error);
      else say(`Opened ${dayLong(d)} at ${hm12(t)}: ${j.opened.length} ${j.opened.length === 1 ? "market" : "markets"} at your prices.`);
      reload();
    } catch (e) {
      say(e instanceof Error ? e.message : String(e));
    } finally {
      setBusyRow(null);
    }
  }

  return (
    <section className="panel opening">
      <div className="op-hd">
        <div>
          <h3>Open reservations</h3>
          <p className="fine flat">
            Pick the night and the opening price of each table. It is the price of the first table: each one that sells
            costs 12% more, the resale cap sits at {CAP_X}× and the buyback at {Math.round(BUYBACK_X * 100)}%. Seatings the
            house has not opened by hand open by themselves at the suggested price.
          </p>
        </div>
      </div>
      <div className="filters tight">
        {days.map((x) => {
          const n = state.pending.filter((p) => p.day === x.day).length;
          return (
            <button key={x.day} className="fchip" aria-pressed={x.day === day} onClick={() => setOpenDay(x.day)}>
              {x.dayIndex === 0 ? "Today" : dayShort(x)}{n ? ` · ${n} not open` : ""}
            </button>
          );
        })}
      </div>
      <div className="mkts">
        <table className="mt op">
          <thead>
            <tr>
              <th>Seating</th>
              {SIZES.map((s) => <th key={s}>{s === 50 ? "Room for 50" : `Party of ${s}`}</th>)}
              <th />
            </tr>
          </thead>
          <tbody>
            {times.map((t) => {
              const anyPending = SIZES.some((s) => { const c = find(t, s); return c && !isOpen(c); });
              return (
                <tr key={t} className="static">
                  <td><b>{hm12(t)}</b></td>
                  {SIZES.map((s) => {
                    const c = find(t, s);
                    if (!c) return <td key={s} className="dim">·</td>;
                    if (isOpen(c)) {
                      return <td key={s}><span className="opened">{c.closed ? "closed" : "open"}</span> {fmt(c.face)}</td>;
                    }
                    return (
                      <td key={s}>
                        <label className="field small" htmlFor={`op-${c.symbol}`}>
                          <span>$</span>
                          <input id={`op-${c.symbol}`} inputMode="numeric" autoComplete="off" value={val(c)} onChange={(e) => setPrices((p) => ({ ...p, [c.symbol]: e.target.value }))} />
                        </label>
                      </td>
                    );
                  })}
                  <td>
                    {anyPending ? (
                      <button className="btn" disabled={busyRow !== null} onClick={() => open(t)}>{busyRow === t ? "Opening…" : `Open ${hm12(t)}`}</button>
                    ) : <span className="dim">open</span>}
                  </td>
                </tr>
              );
            })}
          </tbody>
        </table>
      </div>
    </section>
  );
}

// ---------- a month, a week at a time ----------

function WeekNav({ week, count, days, loading, onChange }: {
  week: number;
  count: number;
  days: { day: string; dow: number }[];
  loading: boolean;
  onChange: (w: number) => void;
}) {
  const first = days[0];
  const last = days[days.length - 1];
  const label = first && last
    ? `${monOf(first.day)} ${dayNum(first.day)} to ${monOf(last.day)} ${dayNum(last.day)}`
    : "";
  return (
    <div className="weeknav">
      <button className="btn ghost" disabled={week === 0} onClick={() => onChange(week - 1)} aria-label="Previous week">‹</button>
      <div className="wk">
        <b>{week === 0 ? "This week" : week === 1 ? "Next week" : `In ${week} weeks`}</b>
        <span>{loading ? "loading…" : label}</span>
      </div>
      <button className="btn ghost" disabled={week >= count - 1} onClick={() => onChange(week + 1)} aria-label="Next week">›</button>
    </div>
  );
}
