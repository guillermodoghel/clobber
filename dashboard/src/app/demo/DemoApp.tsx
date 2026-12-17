"use client";

// The demo's client side, one component on purpose: identity, faucet,
// balances, and one live market panel at a time. Reads ride the feed with the
// publishable key (the same src/lib/feed.ts the dashboard uses); writes go
// through the /demo/api routes, which hold the real credentials server-side.

import { useCallback, useEffect, useMemo, useState } from "react";
import type { Balance, Candle, Market, Trade } from "@/lib/api";
import { INTERVALS, type Interval } from "@/lib/candles";
import {
  ACCOUNT_VIEW,
  EXAMPLE_PARAM,
  type ExampleContext,
  examplePath,
  resolveExample,
} from "@/lib/demoExample";
import { useMarketFeed } from "@/lib/useMarketFeed";
import { CandleChart } from "@/components/CandleChart";
import {
  CORRIDOR_SEED_URL,
  SOLADA_MARKET,
  SOLADA_SETTLEMENT_CURRENCY,
} from "@/lib/solada";
import { SoladaPanel } from "./SoladaPanel";
import { TapeHistory } from "./TapeHistory";
import { AccountPanel } from "./AccountPanel";

const ANCHOR_KEY = "clobber_demo_anchor";
// The pair market is the one market the daily reset never touches (pair
// markets never resolve), so it is the one whose command log is worth showing
// as history: it runs from the day the demo opened.
const HISTORY_MARKET = "GEMS-PLAY";

// The intervals the candles endpoint and the feed both publish (lib/candles.ts
// holds the table). The demo subscribes to all of them on one connection so
// switching is a repaint, not a reconnect.

interface SessionState {
  account: string;
}

// What the server resolved about the Solada corridor (src/lib/corridor.ts). The
// corridor is a different environment from the demo, so it comes with its own
// publishable key and its own market object; null means this deployment has no
// corridor to show.
export interface CorridorProps {
  publishableKey: string;
  market: Market | null;
  healthy: boolean;
}

// The channels the corridor's panel consumes: its chart is 1m only.
const CORRIDOR_CHANNELS = [
  "ticker",
  "book",
  "trades",
  "markets",
  "candles.1m",
];

// A tab is an anchor, so the browser's own affordances work on it: copy link
// address, middle click, open in a new tab. Only the plain left click is taken
// over, and it moves the tab without leaving the page.
function isPlainClick(e: {
  defaultPrevented: boolean;
  button: number;
  metaKey: boolean;
  ctrlKey: boolean;
  shiftKey: boolean;
  altKey: boolean;
}): boolean {
  return (
    !e.defaultPrevented &&
    e.button === 0 &&
    !e.metaKey &&
    !e.ctrlKey &&
    !e.shiftKey &&
    !e.altKey
  );
}

function randomAnchor(): string {
  const bytes = new Uint8Array(24);
  crypto.getRandomValues(bytes);
  return (
    "tok:" +
    Array.from(bytes, (b) => b.toString(16).padStart(2, "0")).join("")
  );
}

// createPasskeyAnchor asks the platform for a passkey and uses its credential
// id as the identity anchor. The visitor who declines (or a browser without
// WebAuthn) falls back to an opaque token in localStorage: a weaker identity
// for the same play money.
async function createPasskeyAnchor(): Promise<string> {
  try {
    const cred = (await navigator.credentials.create({
      publicKey: {
        challenge: crypto.getRandomValues(new Uint8Array(32)),
        rp: { name: "Clobber demo" },
        user: {
          id: crypto.getRandomValues(new Uint8Array(16)),
          name: "demo-visitor",
          displayName: "Demo visitor",
        },
        pubKeyCredParams: [
          { type: "public-key", alg: -7 },
          { type: "public-key", alg: -257 },
        ],
        authenticatorSelection: {
          residentKey: "preferred",
          userVerification: "preferred",
        },
        timeout: 30_000,
      },
    })) as PublicKeyCredential | null;
    if (cred?.id) return "pk:" + cred.id;
  } catch {
    // declined or unsupported; the fallback below is fine for play money
  }
  return randomAnchor();
}

async function restorePasskeyAnchor(): Promise<string | null> {
  try {
    const cred = (await navigator.credentials.get({
      publicKey: {
        challenge: crypto.getRandomValues(new Uint8Array(32)),
        userVerification: "preferred",
        timeout: 30_000,
      },
    })) as PublicKeyCredential | null;
    return cred?.id ? "pk:" + cred.id : null;
  } catch {
    return null;
  }
}

export function DemoApp({
  markets,
  feedUrl,
  feedKey,
  solada,
  example,
}: {
  markets: Market[];
  feedUrl: string;
  feedKey: string;
  solada: CorridorProps | null;
  // The `example` search parameter, resolved by the server so the permalinked
  // tab is the one the first frame paints.
  example: string | null;
}) {
  const [session, setSession] = useState<SessionState | null>(null);
  const [busy, setBusy] = useState(false);
  const [notice, setNotice] = useState<{ ok: boolean; text: string } | null>(
    null,
  );
  const [balances, setBalances] = useState<Balance[]>([]);
  // Bumped after every action that can move the account (order, cancel,
  // faucet), so the account panel refetches without owning those actions.
  const [refreshKey, setRefreshKey] = useState(0);

  // SOL-ADA is the testnet corridor's market: it trades in currencies the
  // faucet does not hand out, so it gets the Solada view instead of a tab in
  // the play money set. Since 2026-08-25 it lives in its own environment and
  // arrives as `solada`, never in the demo's own list. The filter below is the
  // guard, not a fallback: a market under that symbol inside the demo tenant is
  // a DIFFERENT book, quoted by the play money bots at a price that has nothing
  // to do with the corridor's, and it must never render as either one.
  const playMarkets = useMemo(
    () => markets.filter((m) => m.symbol !== SOLADA_MARKET),
    [markets],
  );
  const hasSolada = solada !== null;
  // What the URL can name and what each tab's permalink looks like, in one
  // place (src/lib/demoExample.ts). The kinds are the stable names: the day's
  // binary and scalar symbols carry a date and turn over every morning.
  const examples: ExampleContext = useMemo(
    () => ({
      markets: playMarkets,
      corridor: hasSolada ? SOLADA_MARKET : null,
    }),
    [playMarkets, hasSolada],
  );
  const [selected, setSelected] = useState(() =>
    resolveExample(example, examples),
  );

  // Selecting a tab writes that tab's permalink into the address bar. Plain
  // pushState rather than the router: the tab is client state, and a navigation
  // would refetch a force-dynamic page and remount the feed connection for what
  // is a repaint.
  const select = useCallback(
    (view: string) => {
      setSelected(view);
      window.history.pushState(null, "", examplePath(view, examples));
    },
    [examples],
  );

  // Because every tab pushed a URL, back and forward move between them.
  useEffect(() => {
    function onPop() {
      const param = new URLSearchParams(window.location.search).get(
        EXAMPLE_PARAM,
      );
      setSelected(resolveExample(param, examples));
    }
    window.addEventListener("popstate", onPop);
    return () => window.removeEventListener("popstate", onPop);
  }, [examples]);

  const feed = useMarketFeed({
    url: feedUrl,
    feedKey,
    channels: [
      "ticker",
      "book",
      "trades",
      "markets",
      ...INTERVALS.map((i) => `candles.${i}`),
    ],
    markets: markets.map((m) => m.symbol),
  });

  // The corridor is a second environment, so it needs a second connection: a
  // credential reads exactly one environment, and the demo's publishable key
  // cannot see SOL-ADA at all. With no corridor configured the hook is handed
  // an empty url and never dials.
  const corridorFeed = useMarketFeed({
    url: solada ? feedUrl : "",
    feedKey: solada?.publishableKey ?? "",
    channels: CORRIDOR_CHANNELS,
    markets: [SOLADA_MARKET],
  });

  const refreshBalances = useCallback(async () => {
    setRefreshKey((k) => k + 1);
    const res = await fetch("/demo/api/balances");
    if (res.ok) {
      const body = (await res.json()) as { balances: Balance[] };
      setBalances(body.balances ?? []);
    }
  }, []);

  // A session from before a cell reset is remapped onto a fresh account by
  // whichever read notices first; the header follows the account panel's
  // answer so the id it shows is the one the orders actually carry.
  const adoptAccount = useCallback((id: string) => {
    setSession((prev) => (prev && prev.account !== id ? { account: id } : prev));
  }, []);

  // A returning browser re-attaches silently with its stored anchor.
  useEffect(() => {
    const anchor = localStorage.getItem(ANCHOR_KEY);
    if (!anchor) return;
    void (async () => {
      const res = await fetch("/demo/api/session", {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({ anchor }),
      });
      if (res.ok) {
        const body = (await res.json()) as { account: string };
        setSession({ account: body.account });
        void refreshBalances();
      }
    })();
  }, [refreshBalances]);

  async function attach(anchor: string) {
    const res = await fetch("/demo/api/session", {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({ anchor }),
    });
    const body = (await res.json()) as { account?: string; error?: string };
    if (!res.ok || !body.account) {
      setNotice({ ok: false, text: body.error ?? "Could not start a session." });
      return;
    }
    localStorage.setItem(ANCHOR_KEY, anchor);
    setSession({ account: body.account });
    setNotice({ ok: true, text: "You are in. Claim the faucet and trade." });
    void refreshBalances();
  }

  async function start() {
    setBusy(true);
    setNotice(null);
    try {
      await attach(await createPasskeyAnchor());
    } finally {
      setBusy(false);
    }
  }

  async function restore() {
    setBusy(true);
    setNotice(null);
    try {
      const anchor = await restorePasskeyAnchor();
      if (!anchor) {
        setNotice({
          ok: false,
          text: "No passkey came back; use Start trading instead.",
        });
        return;
      }
      await attach(anchor);
    } finally {
      setBusy(false);
    }
  }

  async function claimFaucet() {
    setBusy(true);
    setNotice(null);
    try {
      const res = await fetch("/demo/api/faucet", { method: "POST" });
      const body = (await res.json()) as { error?: string };
      setNotice(
        res.ok
          ? { ok: true, text: "Play money delivered. Place an order below." }
          : { ok: false, text: body.error ?? "The faucet refused." },
      );
      void refreshBalances();
    } finally {
      setBusy(false);
    }
  }

  const market = useMemo(
    () => playMarkets.find((m) => m.symbol === selected) ?? playMarkets[0],
    [playMarkets, selected],
  );
  const showSolada = hasSolada && selected === SOLADA_MARKET;
  const showAccount = session !== null && selected === ACCOUNT_VIEW;
  const showMarket = !showSolada && !showAccount;
  // The market object comes from the corridor's environment, which is the only
  // one that holds it. When only the publishable key is configured there is no
  // object to read (REST refuses a pk_), and the corridor spec's own settlement
  // currency stands in.
  const soladaMarket = solada?.market ?? null;

  return (
    <div>
      <div className="panel mt-6 flex flex-wrap items-center justify-between gap-4 p-4">
        {session ? (
          <>
            <div className="text-sm">
              <span className="text-dim">Trading as</span>{" "}
              <button
                type="button"
                className="font-mono text-xs underline decoration-dotted underline-offset-2 hover:text-accent"
                onClick={() => select(ACCOUNT_VIEW)}
                title="Open your account"
              >
                {session.account}
              </button>
              <div className="mt-1 flex flex-wrap gap-3 font-mono text-xs">
                {balances.length === 0 ? (
                  <span className="text-dim">No balance yet: claim the faucet.</span>
                ) : (
                  balances.map((b) => (
                    <span key={b.currency}>
                      {b.available}{" "}
                      <span className="text-dim">{b.currency}</span>
                    </span>
                  ))
                )}
              </div>
            </div>
            <div className="flex gap-2">
              <button
                type="button"
                className="btn"
                onClick={() => select(ACCOUNT_VIEW)}
                aria-current={showAccount ? "page" : undefined}
              >
                My account
              </button>
              <button
                type="button"
                className="btn btn-primary"
                onClick={claimFaucet}
                disabled={busy}
              >
                Claim today&apos;s faucet
              </button>
            </div>
          </>
        ) : (
          <>
            <p className="text-sm text-dim">
              Create a passkey to get a trading identity. No email, no form, no
              company. Your browser is your account.
            </p>
            <div className="flex gap-2">
              <button
                type="button"
                className="btn btn-primary"
                onClick={start}
                disabled={busy}
              >
                {busy ? "Working..." : "Start trading"}
              </button>
              <button
                type="button"
                className="btn"
                onClick={restore}
                disabled={busy}
              >
                I have a passkey
              </button>
            </div>
          </>
        )}
      </div>
      {notice ? (
        <p
          className={
            notice.ok ? "mt-2 text-sm text-accent" : "mt-2 text-sm text-danger"
          }
        >
          {notice.text}
        </p>
      ) : null}

      <nav className="mt-6 flex flex-wrap gap-1 border-b border-edge text-sm">
        {playMarkets.map((m) => (
          <a
            key={m.symbol}
            href={examplePath(m.symbol, examples)}
            onClick={(e) => {
              if (!isPlainClick(e)) return;
              e.preventDefault();
              select(m.symbol);
            }}
            aria-current={
              showMarket && m.symbol === (market?.symbol ?? "")
                ? "page"
                : undefined
            }
            className={
              showMarket && m.symbol === (market?.symbol ?? "")
                ? "-mb-px border-b-2 border-accent px-4 py-2 font-mono text-xs font-medium text-fg"
                : "-mb-px border-b-2 border-transparent px-4 py-2 font-mono text-xs text-dim hover:text-fg"
            }
          >
            {m.symbol}
            <span className="ml-2 text-dim">{m.kind}</span>
          </a>
        ))}
        {hasSolada ? (
          <a
            href={examplePath(SOLADA_MARKET, examples)}
            onClick={(e) => {
              if (!isPlainClick(e)) return;
              e.preventDefault();
              select(SOLADA_MARKET);
            }}
            aria-current={showSolada ? "page" : undefined}
            className={
              showSolada
                ? "-mb-px border-b-2 border-accent px-4 py-2 font-mono text-xs font-medium text-fg"
                : "-mb-px border-b-2 border-transparent px-4 py-2 font-mono text-xs text-dim hover:text-fg"
            }
          >
            {SOLADA_MARKET}
            <span className="ml-2 text-dim">testnet corridor</span>
          </a>
        ) : null}
        {session ? (
          <a
            href={examplePath(ACCOUNT_VIEW, examples)}
            onClick={(e) => {
              if (!isPlainClick(e)) return;
              e.preventDefault();
              select(ACCOUNT_VIEW);
            }}
            aria-current={showAccount ? "page" : undefined}
            className={
              showAccount
                ? "-mb-px ml-auto border-b-2 border-accent px-4 py-2 text-xs font-medium text-fg"
                : "-mb-px ml-auto border-b-2 border-transparent px-4 py-2 text-xs text-dim hover:text-fg"
            }
          >
            My account
          </a>
        ) : null}
      </nav>

      {showAccount ? (
        <AccountPanel
          markets={playMarkets}
          refreshKey={refreshKey}
          busy={busy}
          onClaimFaucet={claimFaucet}
          onChanged={refreshBalances}
          onAccount={adoptAccount}
          onFollowSwap={hasSolada ? () => select(SOLADA_MARKET) : null}
        />
      ) : showSolada ? (
        <SoladaPanel
          symbol={SOLADA_MARKET}
          settlementCurrency={
            soladaMarket?.settlement_currency ?? SOLADA_SETTLEMENT_CURRENCY
          }
          seedUrl={CORRIDOR_SEED_URL}
          feed={corridorFeed}
        />
      ) : market ? (
        <DemoMarketPanel
          key={market.symbol}
          market={market}
          feed={feed}
          canTrade={session !== null}
          onTraded={refreshBalances}
          busy={busy}
        />
      ) : null}
    </div>
  );
}

interface OpenOrder {
  id: string;
  side: string;
  type: string;
  price?: string;
  qty: string;
  filled_qty: string;
  remaining_qty: string;
  status: string;
  time_in_force: string;
}

function DemoMarketPanel({
  market,
  feed,
  canTrade,
  onTraded,
  busy,
}: {
  market: Market;
  feed: ReturnType<typeof useMarketFeed>;
  canTrade: boolean;
  onTraded: () => Promise<void> | void;
  busy: boolean;
}) {
  const [history, setHistory] = useState<Candle[]>([]);
  const [interval, setChartInterval] = useState<Interval>("1m");
  const [switching, setSwitching] = useState(false);
  const [seedTrades, setSeedTrades] = useState<Trade[]>([]);
  const [price, setPrice] = useState("");
  const [qty, setQty] = useState("1");
  const [orderType, setOrderType] = useState<"limit" | "market">("limit");
  const [tif, setTif] = useState<"gtc" | "ioc" | "fok">("gtc");
  const [openOrders, setOpenOrders] = useState<OpenOrder[]>([]);
  const [orderNotice, setOrderNotice] = useState<
    { ok: boolean; text: string } | null
  >(null);
  const [placing, setPlacing] = useState(false);

  const loadOrders = useCallback(async () => {
    if (!canTrade) return;
    const res = await fetch(
      `/demo/api/orders?market=${encodeURIComponent(market.symbol)}`,
    );
    if (res.ok) {
      const body = (await res.json()) as { orders?: OpenOrder[] };
      setOpenOrders(body.orders ?? []);
    }
  }, [canTrade, market.symbol]);

  // The private orders channel needs a credential the browser must not hold,
  // so the open orders panel polls: after every action, and on a slow tick to
  // catch resting orders that the bots fill.
  useEffect(() => {
    void loadOrders();
    if (!canTrade) return;
    const t = window.setInterval(() => void loadOrders(), 4000);
    return () => window.clearInterval(t);
  }, [loadOrders, canTrade]);

  // History is per interval, so switching refetches. The chart keeps the bars
  // it has until the new ones land, and a switch that is overtaken by another
  // one is dropped rather than allowed to paint the wrong interval.
  useEffect(() => {
    let cancelled = false;
    setSwitching(true);
    void (async () => {
      try {
        const res = await fetch(
          `/demo/api/market-data?market=${encodeURIComponent(market.symbol)}&interval=${interval}`,
        );
        if (!res.ok || cancelled) return;
        const body = (await res.json()) as {
          candles?: Candle[];
          trades?: Trade[];
        };
        if (cancelled) return;
        setHistory(body.candles ?? []);
        setSeedTrades(body.trades ?? []);
      } finally {
        if (!cancelled) setSwitching(false);
      }
    })();
    return () => {
      cancelled = true;
    };
  }, [market.symbol, interval]);

  const ticker = feed.tickers[market.symbol];
  const book = feed.books[market.symbol];
  const liveCandle = feed.candles[`${market.symbol}|candles.${interval}`];
  const liveEvent = feed.marketEvents[market.symbol];

  const tape = useMemo(() => {
    const live = (feed.trades[market.symbol] ?? []).map((t) => ({
      seq: t.seq,
      price: t.price,
      qty: t.qty,
      side: t.taker_side,
      ts: t.ts,
    }));
    const seen = new Set(live.map((t) => t.seq));
    const seeded = seedTrades
      .filter((t) => !seen.has(t.seq))
      .map((t) => ({
        seq: t.seq,
        price: t.price,
        qty: t.qty,
        side: t.side,
        ts: t.created_at,
      }));
    return [...live, ...seeded].sort((a, b) => b.seq - a.seq).slice(0, 20);
  }, [feed.trades, market.symbol, seedTrades]);

  async function place(side: "buy" | "sell") {
    setPlacing(true);
    setOrderNotice(null);
    try {
      const res = await fetch("/demo/api/orders", {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({
          market: market.symbol,
          side,
          type: orderType,
          price: orderType === "limit" ? price : undefined,
          qty,
          time_in_force: orderType === "limit" ? tif : undefined,
        }),
      });
      const body = (await res.json()) as {
        status?: string;
        filled_qty?: string;
        error?: string;
      };
      if (!res.ok) {
        setOrderNotice({ ok: false, text: body.error ?? "Order refused." });
        return;
      }
      const filled = Number(body.filled_qty ?? "0") > 0;
      setOrderNotice({
        ok: true,
        text: filled
          ? `Filled ${body.filled_qty} at once: your balance just moved.`
          : body.status === "open"
            ? "Order resting on the book below; cancel it any time."
            : `Order ${body.status}.`,
      });
      await onTraded();
      await loadOrders();
    } finally {
      setPlacing(false);
    }
  }

  async function cancel(id: string) {
    setOrderNotice(null);
    const res = await fetch(`/demo/api/orders/${encodeURIComponent(id)}`, {
      method: "DELETE",
    });
    const body = (await res.json()) as { status?: string; error?: string };
    setOrderNotice(
      res.ok
        ? { ok: true, text: `Order ${body.status}.` }
        : { ok: false, text: body.error ?? "Cancel refused." },
    );
    await onTraded();
    await loadOrders();
  }

  const bids = (book?.bids ?? []).slice(0, 8);
  const asks = (book?.asks ?? []).slice(0, 8);

  return (
    <div className="mt-4">
      <div className="flex flex-wrap items-center gap-6 text-sm">
        <span className="font-mono">
          Last{" "}
          <span className="text-fg">{ticker?.last_price ?? "-"}</span>
        </span>
        <span className="font-mono text-accent">
          Bid {ticker?.best_bid ?? "-"}
        </span>
        <span className="font-mono text-danger">
          Ask {ticker?.best_ask ?? "-"}
        </span>
        <span className="font-mono text-dim">
          Vol 24h {ticker?.volume_24h ?? "-"}
        </span>
        {liveEvent?.outcome ? (
          <span className="text-accent">
            Resolved: {liveEvent.outcome}
          </span>
        ) : null}
        <span
          className={
            feed.status === "live" ? "text-xs text-accent" : "text-xs text-dim"
          }
        >
          {feed.status === "live" ? "● live" : `○ ${feed.status}`}
        </span>
      </div>

      <div className="panel mt-3 p-4">
        <CandleChart
          history={history}
          live={liveCandle}
          interval={interval}
          onIntervalChange={setChartInterval}
          busy={switching}
        />
      </div>

      <div className="mt-4 grid gap-4 lg:grid-cols-3">
        <div className="panel p-4">
          <h3 className="text-sm font-semibold">Book</h3>
          <div className="mt-3 grid grid-cols-2 gap-3 font-mono text-xs">
            <div>
              {bids.map(([p, s]) => (
                <div key={p} className="flex justify-between py-0.5">
                  <span>{s}</span>
                  <span className="text-accent">{p}</span>
                </div>
              ))}
            </div>
            <div>
              {asks.map(([p, s]) => (
                <div key={p} className="flex justify-between py-0.5">
                  <span className="text-danger">{p}</span>
                  <span>{s}</span>
                </div>
              ))}
            </div>
          </div>
        </div>

        <div className="panel p-4">
          <h3 className="text-sm font-semibold">Tape</h3>
          <div className="mt-3 font-mono text-xs">
            {tape.map((t) => (
              <div key={t.seq} className="flex justify-between py-0.5">
                <span
                  className={t.side === "buy" ? "text-accent" : "text-danger"}
                >
                  {t.price}
                </span>
                <span>{t.qty}</span>
                <span className="text-dim">{t.ts.slice(11, 19)}</span>
              </div>
            ))}
          </div>
        </div>

        <div className="panel p-4">
          <h3 className="text-sm font-semibold">Trade</h3>
          {canTrade ? (
            <div className="mt-3 flex flex-col gap-2">
              <div className="flex gap-2">
                <label className="flex-1 text-xs text-dim">
                  Type
                  <select
                    className="input mt-1 w-full"
                    value={orderType}
                    onChange={(e) =>
                      setOrderType(e.target.value as "limit" | "market")
                    }
                  >
                    <option value="limit">limit</option>
                    <option value="market">market</option>
                  </select>
                </label>
                {orderType === "limit" ? (
                  <label className="flex-1 text-xs text-dim">
                    Time in force
                    <select
                      className="input mt-1 w-full"
                      value={tif}
                      onChange={(e) =>
                        setTif(e.target.value as "gtc" | "ioc" | "fok")
                      }
                    >
                      <option value="gtc">gtc (rests)</option>
                      <option value="ioc">ioc</option>
                      <option value="fok">fok</option>
                    </select>
                  </label>
                ) : null}
              </div>
              {orderType === "limit" ? (
                <label className="text-xs text-dim">
                  Price ({market.settlement_currency})
                  <input
                    className="input mt-1 w-full"
                    value={price}
                    onChange={(e) => setPrice(e.target.value)}
                    placeholder={ticker?.last_price ?? "0.50"}
                  />
                </label>
              ) : (
                <p className="text-xs text-dim">
                  A market order takes the book up to 2% past the top; any
                  remainder past that cancels instead of paying through.
                </p>
              )}
              <label className="text-xs text-dim">
                Quantity
                <input
                  className="input mt-1 w-full"
                  value={qty}
                  onChange={(e) => setQty(e.target.value)}
                />
              </label>
              <div className="mt-1 flex gap-2">
                <button
                  type="button"
                  className="btn btn-primary flex-1"
                  disabled={placing || busy}
                  onClick={() => place("buy")}
                >
                  Buy
                </button>
                <button
                  type="button"
                  className="btn btn-danger flex-1"
                  disabled={placing || busy}
                  onClick={() => place("sell")}
                >
                  Sell
                </button>
              </div>
              {orderNotice ? (
                <p
                  className={
                    orderNotice.ok
                      ? "text-xs text-accent"
                      : "text-xs text-danger"
                  }
                >
                  {orderNotice.text}
                </p>
              ) : null}
            </div>
          ) : (
            <p className="mt-3 text-sm text-dim">
              Create your identity above to place orders. Reading is free; you
              are watching the real book right now.
            </p>
          )}
        </div>
      </div>

      {canTrade ? (
        <div className="panel mt-4 p-4">
          <h3 className="text-sm font-semibold">Your open orders</h3>
          {openOrders.length === 0 ? (
            <p className="mt-3 text-sm text-dim">
              Nothing resting. A gtc limit order away from the touch will sit
              here until it fills or you cancel it.
            </p>
          ) : (
            <table className="mt-3 w-full text-left font-mono text-xs">
              <thead>
                <tr className="border-b border-edge text-dim">
                  <th className="py-2 pr-4 font-medium">Side</th>
                  <th className="py-2 pr-4 font-medium">Type</th>
                  <th className="py-2 pr-4 font-medium">Price</th>
                  <th className="py-2 pr-4 font-medium">Qty</th>
                  <th className="py-2 pr-4 font-medium">Filled</th>
                  <th className="py-2 pr-4 font-medium">Status</th>
                  <th className="py-2" />
                </tr>
              </thead>
              <tbody>
                {openOrders.map((o) => (
                  <tr key={o.id} className="border-b border-edge/50">
                    <td
                      className={
                        o.side === "buy"
                          ? "py-2 pr-4 text-accent"
                          : "py-2 pr-4 text-danger"
                      }
                    >
                      {o.side}
                    </td>
                    <td className="py-2 pr-4 text-dim">
                      {o.type} {o.time_in_force}
                    </td>
                    <td className="py-2 pr-4">{o.price ?? "-"}</td>
                    <td className="py-2 pr-4">{o.qty}</td>
                    <td className="py-2 pr-4">
                      {o.filled_qty}
                      <span className="text-dim"> / {o.qty}</span>
                    </td>
                    <td className="py-2 pr-4 text-dim">{o.status}</td>
                    <td className="py-2 text-right">
                      <button
                        type="button"
                        className="btn px-2 py-0.5 text-xs"
                        onClick={() => void cancel(o.id)}
                      >
                        Cancel
                      </button>
                    </td>
                  </tr>
                ))}
              </tbody>
            </table>
          )}
        </div>
      ) : null}

      {market.symbol === HISTORY_MARKET ? <TapeHistory market={market} /> : null}
    </div>
  );
}
