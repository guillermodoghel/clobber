"use client";

// The Solada corridor's page: the SOL-ADA book, tape and chart come from the
// corridor's own environment (its feed subscription and its seed route, both
// handed in from DemoApp), and the swap flow talks to soladad through
// /api/solada, which is the only thing that knows where the daemon lives.
//
// The corridor is permanent and runs continuously (its own environment since
// 2026-08-25, no longer the demo's): the only clock on the page is the per
// swap deposit window the daemon returns as expires_at, about thirty minutes.
//
// Two modes, and the page is worth reading in both. Live: the form mints a
// per swap deposit address and the timeline follows the swap through the
// states the orchestrator publishes. Paper: the corridor is not deployed here,
// so the swap form is replaced by a panel that says so and explains what the
// steps would be, while the book above it stays live, because the market is
// real either way.

import {
  useCallback,
  useEffect,
  useMemo,
  useRef,
  useState,
  type FormEvent,
} from "react";
import type { Candle, Trade } from "@/lib/api";
import { type Interval } from "@/lib/candles";
import type { MarketFeed } from "@/lib/useMarketFeed";
import { CandleChart } from "@/components/CandleChart";
import { CopyButton } from "@/components/CopyButton";
import { QrCode } from "@/components/QrCode";
import {
  DIRECTIONS,
  DIRECTION_LIST,
  SCALE_ADA,
  SWAP_STEPS,
  SWAP_STORAGE_KEY,
  TERMINAL_STATES,
  formatMinor,
  midPrice,
  spreadBps,
  stepIndexFor,
  type DirectionSpec,
  type SoladaQuote,
  type StoredSwap,
  type SwapCreated,
  type SwapDirection,
  type SwapStatus,
} from "@/lib/solada";

const STORAGE_KEY = SWAP_STORAGE_KEY;
const STATUS_POLL_MS = 4000;
const QUOTE_POLL_MS = 10000;

type Health = "checking" | "live" | "offline";

// errorText pulls a human message out of whatever the daemon answered with,
// falling back to something the visitor can act on.
function errorText(body: unknown, fallback: string): string {
  if (body && typeof body === "object") {
    const err = (body as { error?: unknown }).error;
    if (typeof err === "string" && err) return err;
    if (err && typeof err === "object") {
      const message = (err as { message?: unknown }).message;
      if (typeof message === "string" && message) return message;
    }
  }
  return fallback;
}

function isHttpUrl(value: string | undefined): value is string {
  return typeof value === "string" && /^https?:\/\//.test(value);
}

function countdown(expiresAt: string | undefined, now: number): string | null {
  if (!expiresAt) return null;
  const at = Date.parse(expiresAt);
  if (Number.isNaN(at)) return null;
  const left = Math.floor((at - now) / 1000);
  if (left <= 0) return "expired";
  const mm = Math.floor(left / 60);
  const ss = left % 60;
  return `${mm}:${ss.toString().padStart(2, "0")}`;
}

export function SoladaPanel({
  symbol,
  settlementCurrency,
  seedUrl,
  feed,
}: {
  symbol: string;
  // Where fees are charged: ADA, the settlement side of SOL-ADA, in both
  // directions.
  settlementCurrency: string;
  // The read-side route that seeds the chart and the tape, in the environment
  // that holds the market.
  seedUrl: string;
  feed: MarketFeed;
}) {
  const [health, setHealth] = useState<Health>("checking");
  const [quote, setQuote] = useState<SoladaQuote | null>(null);
  const [history, setHistory] = useState<Candle[]>([]);
  // One hour, not one minute, and the reason is the corridor's trade rate. The
  // candles endpoint serves the last 500 buckets of whatever interval it is
  // asked for, and empty buckets are omitted: at a handful of swaps a day, the
  // 1m window (about eight hours) is usually empty, and when it is not it is
  // three lonely bars hours apart. 1h is the finest timeframe that draws this
  // corridor as a market. The picker is right there for the other three.
  const [interval, setChartInterval] = useState<Interval>("1h");
  const [switching, setSwitching] = useState(false);
  const [seedTrades, setSeedTrades] = useState<Trade[]>([]);
  const [stored, setStored] = useState<StoredSwap | null>(null);
  const [status, setStatus] = useState<SwapStatus | null>(null);
  const [statusError, setStatusError] = useState<string | null>(null);
  const [now, setNow] = useState(() => Date.now());

  const probe = useCallback(async () => {
    setHealth("checking");
    try {
      const res = await fetch("/api/solada/healthz", { cache: "no-store" });
      setHealth(res.ok ? "live" : "offline");
    } catch {
      setHealth("offline");
    }
  }, []);

  useEffect(() => {
    void probe();
  }, [probe]);

  // The daemon's own view of the cross, next to the feed's. It carries the
  // reference price the market maker quotes around, which the book cannot say.
  useEffect(() => {
    if (health !== "live") return;
    let cancelled = false;
    const load = async () => {
      try {
        const res = await fetch("/api/solada/quote", { cache: "no-store" });
        if (!res.ok || cancelled) return;
        const body = (await res.json()) as SoladaQuote;
        if (!cancelled) setQuote(body);
      } catch {
        // The book above stays live; a missing quote is not worth a banner.
      }
    };
    void load();
    const t = window.setInterval(() => void load(), QUOTE_POLL_MS);
    return () => {
      cancelled = true;
      window.clearInterval(t);
    };
  }, [health]);

  // Seed history from the environment that holds the market, so the chart and
  // the tape are populated before the first frame arrives. A deployment that
  // reads the corridor over the feed alone has no seed route to answer, and
  // the panel simply fills in as frames land.
  //
  // History is per interval, so picking a timeframe refetches; a switch that is
  // overtaken by another one is dropped rather than allowed to paint the wrong
  // interval.
  useEffect(() => {
    let cancelled = false;
    setSwitching(true);
    void (async () => {
      try {
        const res = await fetch(
          `${seedUrl}?market=${encodeURIComponent(symbol)}&interval=${interval}`,
        );
        if (!res.ok || cancelled) return;
        const body = (await res.json()) as {
          candles?: Candle[];
          trades?: Trade[];
        };
        if (cancelled) return;
        setHistory(body.candles ?? []);
        setSeedTrades(body.trades ?? []);
      } catch {
        // Public data only; the feed fills the panel in a moment anyway.
      } finally {
        if (!cancelled) setSwitching(false);
      }
    })();
    return () => {
      cancelled = true;
    };
  }, [seedUrl, symbol, interval]);

  // A swap outlives a reload: the deposit address is on chain the moment it is
  // minted, so the page has to be able to come back to it.
  useEffect(() => {
    const raw = localStorage.getItem(STORAGE_KEY);
    if (!raw) return;
    try {
      const parsed = JSON.parse(raw) as StoredSwap;
      if (
        parsed?.swap?.swap_id &&
        typeof parsed.toAddress === "string" &&
        parsed.direction in DIRECTIONS
      ) {
        setStored(parsed);
      } else {
        localStorage.removeItem(STORAGE_KEY);
      }
    } catch {
      localStorage.removeItem(STORAGE_KEY);
    }
  }, []);

  const swapId = stored?.swap.swap_id;
  const finished = status !== null && TERMINAL_STATES.has(status.state);

  useEffect(() => {
    if (!swapId || finished) return;
    let cancelled = false;
    const load = async () => {
      try {
        const res = await fetch(
          `/api/solada/swaps/${encodeURIComponent(swapId)}`,
          { cache: "no-store" },
        );
        const body: unknown = await res.json().catch(() => ({}));
        if (cancelled) return;
        if (res.status === 404) {
          // The daemon does not know this id: a stale id in this browser, or
          // one minted against a different daemon. Nothing to follow, so drop
          // it rather than haunt the visitor with it.
          localStorage.removeItem(STORAGE_KEY);
          setStored(null);
          setStatus(null);
          setStatusError(
            "The corridor does not know that swap id. Start a new swap.",
          );
          return;
        }
        if (!res.ok) {
          setStatusError(
            errorText(body, "The corridor did not answer. Still trying."),
          );
          return;
        }
        setStatus(body as SwapStatus);
        setStatusError(null);
      } catch {
        if (!cancelled) {
          setStatusError("Lost contact with the corridor. Still trying.");
        }
      }
    };
    void load();
    const t = window.setInterval(() => void load(), STATUS_POLL_MS);
    return () => {
      cancelled = true;
      window.clearInterval(t);
    };
  }, [swapId, finished]);

  // One second tick, only while a deposit window is actually counting down.
  const counting = stored !== null && !finished;
  useEffect(() => {
    if (!counting) return;
    const t = window.setInterval(() => setNow(Date.now()), 1000);
    return () => window.clearInterval(t);
  }, [counting]);

  const startSwap = useCallback((next: StoredSwap) => {
    localStorage.setItem(STORAGE_KEY, JSON.stringify(next));
    setStored(next);
    setStatus(null);
    setStatusError(null);
    setNow(Date.now());
    // Recorded against the visitor's demo identity for the account view's
    // swap history. Best effort: a visitor without an identity answers 401
    // and the swap itself is unaffected, the deposit address is already
    // on chain.
    void fetch("/demo/api/swaps", {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify(next),
    }).catch(() => undefined);
  }, []);

  const clearSwap = useCallback(() => {
    localStorage.removeItem(STORAGE_KEY);
    setStored(null);
    setStatus(null);
    setStatusError(null);
  }, []);

  const ticker = feed.tickers[symbol];
  const book = feed.books[symbol];
  const liveCandle = feed.candles[`${symbol}|candles.${interval}`];

  const bestBid = ticker?.best_bid ?? book?.bids[0]?.[0];
  const bestAsk = ticker?.best_ask ?? book?.asks[0]?.[0];
  const cross = midPrice(bestBid, bestAsk);
  const spread = spreadBps(bestBid, bestAsk);

  const tape = useMemo(() => {
    const live = (feed.trades[symbol] ?? []).map((t) => ({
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
  }, [feed.trades, symbol, seedTrades]);

  const bids = (book?.bids ?? []).slice(0, 8);
  const asks = (book?.asks ?? []).slice(0, 8);

  return (
    <div className="mt-4">
      <div className="panel p-4">
        <h2 className="text-sm font-semibold">
          SOL to ADA, across two testnets, through one order book
        </h2>
        <p className="mt-2 max-w-3xl text-sm text-dim">
          This corridor moves native SOL on Solana devnet and native ADA on
          Cardano preprod. There is no wrapped token and no pool: a deposit is
          credited to a Clobber account, an order crosses the SOL-ADA book
          against a market maker, and the proceeds are paid out on the other
          chain. The price below is a real market, quoted around the live
          SOL/ADA cross and moved by whoever trades it.
        </p>
        <p className="mt-2 max-w-3xl text-sm text-dim">
          It is a live corridor on test networks, running continuously: SOL is
          Solana devnet, ADA is Cardano preprod, and the coins have no monetary
          value. The only clock is per swap: the deposit address you are given
          is good for about thirty minutes, and when that window closes you
          start another swap for a fresh one. Never send mainnet funds to an
          address on this page.
        </p>
      </div>

      <div className="mt-4 flex flex-wrap items-center gap-6 text-sm">
        <span className="font-mono">
          Cross <span className="text-fg">{cross ?? "-"}</span>
          <span className="text-dim"> ADA per SOL</span>
        </span>
        <span className="font-mono text-accent">Bid {bestBid ?? "-"}</span>
        <span className="font-mono text-danger">Ask {bestAsk ?? "-"}</span>
        <span className="font-mono text-dim">
          Spread {spread ? `${spread} bps` : "-"}
        </span>
        {quote?.ref_usdt ? (
          <span className="font-mono text-dim">
            Reference {quote.ref_usdt} (SOL/ADA from spot USDT pairs)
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
          unit={`${settlementCurrency} per SOL`}
        />
      </div>

      <div className="mt-4 grid gap-4 lg:grid-cols-2">
        <div className="panel p-4">
          <h3 className="text-sm font-semibold">Book</h3>
          <div className="mt-3 grid grid-cols-2 gap-3 font-mono text-xs">
            <div>
              {bids.length === 0 ? (
                <span className="text-dim">No bids yet.</span>
              ) : (
                bids.map(([p, s]) => (
                  <div key={p} className="flex justify-between py-0.5">
                    <span>{s}</span>
                    <span className="text-accent">{p}</span>
                  </div>
                ))
              )}
            </div>
            <div>
              {asks.length === 0 ? (
                <span className="text-dim">No asks yet.</span>
              ) : (
                asks.map(([p, s]) => (
                  <div key={p} className="flex justify-between py-0.5">
                    <span className="text-danger">{p}</span>
                    <span>{s}</span>
                  </div>
                ))
              )}
            </div>
          </div>
        </div>

        <div className="panel p-4">
          <h3 className="text-sm font-semibold">Tape</h3>
          <div className="mt-3 font-mono text-xs">
            {tape.length === 0 ? (
              <span className="text-dim">No trades yet.</span>
            ) : (
              tape.map((t) => (
                <div key={t.seq} className="flex justify-between py-0.5">
                  <span
                    className={t.side === "buy" ? "text-accent" : "text-danger"}
                  >
                    {t.price}
                  </span>
                  <span>{t.qty}</span>
                  <span className="text-dim">{t.ts.slice(11, 19)}</span>
                </div>
              ))
            )}
          </div>
        </div>
      </div>

      <div className="panel mt-4 p-4">
        {health === "checking" ? (
          <p className="text-sm text-dim">Checking the testnet corridor...</p>
        ) : health === "offline" ? (
          <OfflinePanel onRetry={probe} />
        ) : stored ? (
          <SwapProgress
            stored={stored}
            status={status}
            statusError={statusError}
            now={now}
            settlementCurrency={settlementCurrency}
            onClear={clearSwap}
          />
        ) : (
          <SwapForm onStarted={startSwap} />
        )}
      </div>
    </div>
  );
}

function OfflinePanel({ onRetry }: { onRetry: () => void }) {
  return (
    <div>
      <div className="flex flex-wrap items-center justify-between gap-3">
        <h3 className="text-sm font-semibold text-danger">
          Testnet corridor offline
        </h3>
        <button type="button" className="btn px-3 py-1 text-xs" onClick={onRetry}>
          Check again
        </button>
      </div>
      <p className="mt-2 max-w-3xl text-sm text-dim">
        The swap daemon is not reachable from this deployment, so there is
        nothing to deposit into right now. Everything above is live: that is a
        real order book on a real matching engine, with a real market maker
        quoting it. When the corridor is up, this panel becomes a form and a
        swap runs like this:
      </p>
      <ol className="mt-3 space-y-2 text-sm text-dim">
        {SWAP_STEPS.map((step, i) => (
          <li key={step.key} className="flex gap-3">
            <span className="font-mono text-xs text-dim">{i + 1}</span>
            <span>
              <span className="text-fg">{step.title}.</span>{" "}
              {OFFLINE_DETAIL[step.key]}
            </span>
          </li>
        ))}
      </ol>
      <p className="mt-3 text-xs text-dim">
        Every step is an ordinary Clobber API call: a credit, an IOC order on
        SOL-ADA, a withdrawal. The chain adapters are the only part that is
        specific to Solana or Cardano.
      </p>
    </div>
  );
}

const OFFLINE_DETAIL: Record<string, string> = {
  awaiting_deposit:
    "You pick a direction and give a destination address; the daemon mints a fresh deposit address on the sending chain, for your swap only.",
  confirming:
    "You send the coins. The watcher waits for the chain's finality policy: finalized commitment on Solana, fifteen blocks on Cardano.",
  credited:
    "The deposit is credited to the corridor's Clobber account, once, keyed by the deposit transaction.",
  filled:
    "An IOC order crosses the SOL-ADA book at the best price available, so the worst rate you can get is bounded before you send anything.",
  paying:
    "The proceeds go out on the other chain, under one withdrawal id, signed once and rebroadcast rather than resigned.",
  done: "The payout transaction lands and the page links it on the explorer.",
};

function SwapForm({ onStarted }: { onStarted: (s: StoredSwap) => void }) {
  const [direction, setDirection] = useState<SwapDirection>("ada_to_sol");
  const [address, setAddress] = useState("");
  const [touched, setTouched] = useState(false);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const addressRef = useRef<HTMLInputElement>(null);

  const spec = DIRECTIONS[direction];
  const trimmed = address.trim();
  const valid = spec.validate(trimmed);
  const showInvalid = touched && trimmed.length > 0 && !valid;

  async function submit(e: FormEvent) {
    e.preventDefault();
    setTouched(true);
    if (!valid) {
      setError(
        `That is not a ${spec.payoutChain} address. ${spec.addressHint}`,
      );
      addressRef.current?.focus();
      return;
    }
    setBusy(true);
    setError(null);
    try {
      const res = await fetch("/api/solada/swaps", {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({
          direction,
          to_address: trimmed,
          refund_note: "",
        }),
      });
      const body: unknown = await res.json().catch(() => ({}));
      if (!res.ok) {
        setError(
          errorText(
            body,
            "The corridor refused the swap. Try again in a moment.",
          ),
        );
        return;
      }
      const swap = body as SwapCreated;
      if (!swap.swap_id || !swap.deposit_address) {
        setError("The corridor answered without a deposit address.");
        return;
      }
      onStarted({ direction, toAddress: trimmed, swap });
    } catch {
      setError("Could not reach the corridor. Check your connection.");
    } finally {
      setBusy(false);
    }
  }

  return (
    <form onSubmit={submit} noValidate>
      <h3 className="text-sm font-semibold">Swap on the testnets</h3>
      <p className="mt-1 text-sm text-dim">
        No account, no signup. You get a deposit address for this swap only,
        good for about thirty minutes; the payout goes to the address you name
        here.
      </p>
      <div className="mt-4 grid gap-4 md:grid-cols-2">
        <div className="flex flex-col gap-3">
          <label className="text-xs text-dim" htmlFor="solada-direction">
            Direction
            <select
              id="solada-direction"
              className="input mt-1 w-full"
              value={direction}
              onChange={(e) => {
                setDirection(e.target.value as SwapDirection);
                setError(null);
                setTouched(false);
              }}
            >
              {DIRECTION_LIST.map((d) => (
                <option key={d.id} value={d.id}>
                  {d.label}
                </option>
              ))}
            </select>
          </label>
          <p className="text-xs text-dim">
            You send{" "}
            <span className="text-fg">
              {spec.depositCurrency} on {spec.depositChain}
            </span>{" "}
            and receive{" "}
            <span className="text-fg">
              {spec.payoutCurrency} on {spec.payoutChain}
            </span>
            .
          </p>
        </div>

        <div className="flex flex-col gap-3">
          <label className="text-xs text-dim" htmlFor="solada-address">
            {spec.addressLabel}
            <input
              id="solada-address"
              ref={addressRef}
              className="input mt-1 w-full font-mono text-xs"
              value={address}
              spellCheck={false}
              autoComplete="off"
              autoCapitalize="none"
              aria-invalid={showInvalid}
              aria-describedby="solada-address-hint"
              onChange={(e) => {
                setAddress(e.target.value);
                setError(null);
              }}
              onBlur={() => setTouched(true)}
              placeholder={
                spec.payoutCurrency === "SOL"
                  ? "Base58 address"
                  : "addr_test1..."
              }
            />
          </label>
          <p
            id="solada-address-hint"
            className={showInvalid ? "text-xs text-danger" : "text-xs text-dim"}
          >
            {showInvalid
              ? `This does not look like a ${spec.payoutChain} address. ${spec.addressHint}`
              : spec.addressHint}
          </p>
        </div>
      </div>

      <div className="mt-4 flex flex-wrap items-center gap-3">
        <button type="submit" className="btn btn-primary" disabled={busy}>
          {busy ? "Minting a deposit address..." : "Get a deposit address"}
        </button>
        <span className="text-xs text-dim">
          Nothing moves until you send to the address on the next screen.
        </span>
      </div>
      {error ? (
        <p className="mt-3 text-sm text-danger" role="alert">
          {error}
        </p>
      ) : null}
    </form>
  );
}

function SwapProgress({
  stored,
  status,
  statusError,
  now,
  settlementCurrency,
  onClear,
}: {
  stored: StoredSwap;
  status: SwapStatus | null;
  statusError: string | null;
  now: number;
  settlementCurrency: string;
  onClear: () => void;
}) {
  const spec = DIRECTIONS[stored.direction];
  const swap = stored.swap;
  const state = status?.state ?? "awaiting_deposit";
  const current = stepIndexFor(state);
  const expired = state === "expired";
  const failed = state === "failed";
  const left = countdown(swap.expires_at, now);
  const waiting = current <= 0 && !expired && !failed;

  return (
    <div>
      <div className="flex flex-wrap items-center justify-between gap-3">
        <h3 className="text-sm font-semibold">
          {spec.label}, swap{" "}
          <span className="font-mono text-xs text-dim">{swap.swap_id}</span>
        </h3>
        <button type="button" className="btn px-3 py-1 text-xs" onClick={onClear}>
          Start another swap
        </button>
      </div>

      <div className="mt-4 grid gap-6 md:grid-cols-2">
        <div>
          <h4 className="text-xs font-semibold uppercase tracking-wide text-dim">
            Deposit
          </h4>
          {expired ? (
            <p className="mt-2 text-sm text-danger">
              This deposit window closed before a deposit arrived. Nothing was
              sent and nothing is owed. Start another swap for a fresh address.
            </p>
          ) : (
            <p className="mt-2 text-sm text-dim">
              Send between{" "}
              <span className="font-mono text-fg">
                {formatMinor(swap.min_minor, spec.depositScale)}
              </span>{" "}
              and{" "}
              <span className="font-mono text-fg">
                {formatMinor(swap.max_minor, spec.depositScale)}
              </span>{" "}
              {spec.depositCurrency} on {spec.depositChain} to this address.
              It belongs to this swap alone.
            </p>
          )}
          <div className="mt-3 flex flex-wrap items-start gap-4">
            <QrCode
              text={swap.deposit_address}
              label={`QR code of the ${spec.depositChain} deposit address for this swap`}
            />
            <div className="min-w-0 flex-1">
              <p className="break-all font-mono text-xs text-fg">
                {swap.deposit_address}
              </p>
              <div className="mt-2 flex flex-wrap items-center gap-3">
                <CopyButton text={swap.deposit_address} label="Copy address" />
                {waiting && left ? (
                  <span className="font-mono text-xs text-dim">
                    {left === "expired"
                      ? "Deposit window closed"
                      : `Expires in ${left}`}
                  </span>
                ) : null}
              </div>
              <p className="mt-2 text-xs text-dim">
                Payout goes to your {spec.payoutChain} address{" "}
                <span className="break-all font-mono">{stored.toAddress}</span>{" "}
                once the order fills.
              </p>
            </div>
          </div>
        </div>

        <div>
          <h4 className="text-xs font-semibold uppercase tracking-wide text-dim">
            Progress
          </h4>
          {failed ? (
            <p className="mt-2 text-sm text-danger">
              The payout failed permanently. Your balance stays credited inside
              the corridor and is visible to the operator; it does not expire.
            </p>
          ) : null}
          <ol className="mt-2 space-y-3" aria-live="polite">
            {SWAP_STEPS.map((step, i) => {
              const done = state === "done" || current > i;
              const active = !expired && !failed && current === i;
              return (
                <li key={step.key} className="flex gap-3 text-sm">
                  <span
                    aria-hidden="true"
                    className={
                      done
                        ? "font-mono text-accent"
                        : active
                          ? "font-mono text-fg"
                          : "font-mono text-dim"
                    }
                  >
                    {done ? "✓" : active ? "●" : "○"}
                  </span>
                  <span className={done || active ? "" : "text-dim"}>
                    <span className={active ? "text-fg" : ""}>
                      {step.title}
                    </span>
                    <span className="sr-only">
                      {done ? " (done)" : active ? " (in progress)" : " (pending)"}
                    </span>
                    <StepDetail
                      step={step.key}
                      status={status}
                      spec={spec}
                      settlementCurrency={settlementCurrency}
                    />
                  </span>
                </li>
              );
            })}
          </ol>
          {statusError ? (
            <p className="mt-3 text-xs text-danger" role="status">
              {statusError}
            </p>
          ) : null}
        </div>
      </div>
    </div>
  );
}

function StepDetail({
  step,
  status,
  spec,
  settlementCurrency,
}: {
  step: string;
  status: SwapStatus | null;
  spec: DirectionSpec;
  settlementCurrency: string;
}) {
  if (!status) return null;
  const depositUrl = status.explorer?.deposit;
  const payoutUrl = status.explorer?.payout;

  if (step === "confirming") {
    if (!status.confirmations_needed && !isHttpUrl(depositUrl)) return null;
    return (
      <span className="block text-xs text-dim">
        {status.confirmations_needed ? (
          <span className="block font-mono">
            {status.confirmations ?? 0} of {status.confirmations_needed}{" "}
            confirmations
            {status.deposited_minor
              ? `, ${formatMinor(status.deposited_minor, spec.depositScale)} ${spec.depositCurrency} seen`
              : ""}
          </span>
        ) : null}
        {isHttpUrl(depositUrl) ? (
          <a
            className="text-accent underline"
            href={depositUrl}
            target="_blank"
            rel="noreferrer noopener"
          >
            Deposit on the explorer
          </a>
        ) : null}
      </span>
    );
  }

  if (step === "credited" && status.credited_minor) {
    return (
      <span className="block font-mono text-xs text-dim">
        {formatMinor(status.credited_minor, spec.depositScale)}{" "}
        {spec.depositCurrency} credited
      </span>
    );
  }

  if (step === "filled" && status.fill?.rate) {
    // Fees on a pair market are charged in the settlement currency, which is
    // the ADA side of SOL-ADA in both directions.
    return (
      <span className="block font-mono text-xs text-dim">
        Filled at {status.fill.rate} ADA per SOL
        {status.fill.fee_minor
          ? `, fee ${formatMinor(status.fill.fee_minor, SCALE_ADA)} ${settlementCurrency}`
          : ""}
      </span>
    );
  }

  if (step === "paying" && status.payout?.state) {
    return (
      <span className="block font-mono text-xs text-dim">
        Payout {status.payout.state}
      </span>
    );
  }

  if (step === "done" && (status.payout?.txid || isHttpUrl(payoutUrl))) {
    return (
      <span className="block text-xs text-dim">
        {status.payout?.txid ? (
          <span className="block break-all font-mono">
            {status.payout.txid}
          </span>
        ) : null}
        {isHttpUrl(payoutUrl) ? (
          <a
            className="text-accent underline"
            href={payoutUrl}
            target="_blank"
            rel="noreferrer noopener"
          >
            Payout on the explorer
          </a>
        ) : null}
      </span>
    );
  }

  return null;
}
