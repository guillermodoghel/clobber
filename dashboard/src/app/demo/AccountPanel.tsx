"use client";

// The visitor's own account, the view a wallet page owes its user: what you
// hold (total, held behind resting orders, available to spend), the positions
// you carry into today's settlement, every order resting anywhere, your side
// of the tape, and the double-entry ledger that explains each number. One
// aggregate read (/demo/api/account) fetched on entry and after every action,
// with a slow poll for the parts that move while the bots trade against you.

import { useCallback, useEffect, useMemo, useState } from "react";
import type { LedgerRow, Market } from "@/lib/api";
import { CopyButton } from "@/components/CopyButton";
import {
  DIRECTIONS,
  SWAP_STEPS,
  SWAP_STORAGE_KEY,
  formatMinor,
} from "@/lib/solada";
import type { DemoSwap } from "@/lib/demoSwaps";
import type { AccountView } from "./api/account/route";

const ANCHOR_KEY = "clobber_demo_anchor";
const POLL_MS = 5000;

function when(iso: string): string {
  return iso.replace("T", " ").slice(0, 19);
}

function clock(iso: string): string {
  return iso.slice(11, 16) + " UTC";
}

// shortAddress keeps both ends of a chain address, which is how a visitor
// recognises one; the title carries the whole thing.
function shortAddress(addr: string): string {
  return addr.length <= 18 ? addr : `${addr.slice(0, 8)}...${addr.slice(-6)}`;
}

// swapStateLabel words a state the way the corridor panel's timeline does,
// plus the endings the timeline does not show.
function swapStateLabel(state: string | null): string {
  if (state === null) return "Not read yet";
  const step = SWAP_STEPS.find((s) => s.states.includes(state));
  if (step) return step.title;
  if (state === "expired") return "Expired unfunded";
  if (state === "failed") return "Failed";
  if (state === "unknown") return "Unknown to the corridor";
  return state;
}

function ledgerKey(row: LedgerRow): string {
  return [row.seq, row.currency, row.event, row.delta, row.held_delta].join("|");
}

export function AccountPanel({
  markets,
  refreshKey,
  busy,
  onClaimFaucet,
  onChanged,
  onAccount,
  onFollowSwap,
}: {
  markets: Market[];
  refreshKey: number;
  busy: boolean;
  onClaimFaucet: () => Promise<void>;
  onChanged: () => Promise<void> | void;
  onAccount: (id: string) => void;
  // Opens the corridor tab; null when this deployment shows no corridor.
  onFollowSwap: (() => void) | null;
}) {
  const [view, setView] = useState<AccountView | null>(null);
  const [loadError, setLoadError] = useState<string | null>(null);
  const [ledgerPages, setLedgerPages] = useState<LedgerRow[][]>([]);
  const [ledgerCursor, setLedgerCursor] = useState<string | undefined>();
  const [olderBusy, setOlderBusy] = useState(false);
  const [notice, setNotice] = useState<{ ok: boolean; text: string } | null>(
    null,
  );
  const [identity, setIdentity] = useState<"passkey" | "token" | null>(null);

  useEffect(() => {
    const anchor = localStorage.getItem(ANCHOR_KEY) ?? "";
    setIdentity(anchor.startsWith("pk:") ? "passkey" : anchor ? "token" : null);
  }, []);

  // load("all") replaces the whole view and restarts the ledger walk;
  // load("live") refreshes only the parts that move between polls and leaves
  // the ledger pages the visitor has walked into alone.
  const load = useCallback(async (mode: "all" | "live") => {
    const res = await fetch(
      mode === "live" ? "/demo/api/account?include=live" : "/demo/api/account",
    );
    const body = (await res.json()) as AccountView & { error?: string };
    if (!res.ok) {
      setLoadError(body.error ?? "Could not read your account.");
      return;
    }
    setLoadError(null);
    onAccount(body.account);
    if (mode === "all") {
      setView(body);
      setLedgerPages(body.ledger ? [body.ledger.rows] : []);
      setLedgerCursor(body.ledger?.next_cursor);
      return;
    }
    // The live parts replace their previous answer outright, error included:
    // a section that recovered must not keep showing the failure it had.
    setView((prev) =>
      prev
        ? {
            ...prev,
            balances: undefined,
            balances_error: undefined,
            positions: undefined,
            positions_error: undefined,
            orders: undefined,
            orders_error: undefined,
            swaps: undefined,
            swaps_error: undefined,
            ...body,
          }
        : body,
    );
  }, [onAccount]);

  useEffect(() => {
    void load("all");
  }, [load, refreshKey]);

  useEffect(() => {
    const t = window.setInterval(() => {
      if (document.hidden) return;
      void load("live");
    }, POLL_MS);
    return () => window.clearInterval(t);
  }, [load]);

  async function older() {
    if (!ledgerCursor) return;
    setOlderBusy(true);
    try {
      const res = await fetch(
        `/demo/api/account?ledger_cursor=${encodeURIComponent(ledgerCursor)}`,
      );
      if (!res.ok) return;
      const body = (await res.json()) as AccountView;
      if (body.ledger) {
        const rows = body.ledger.rows;
        setLedgerPages((pages) => [...pages, rows]);
        setLedgerCursor(body.ledger.next_cursor);
      }
    } finally {
      setOlderBusy(false);
    }
  }

  async function cancel(id: string) {
    setNotice(null);
    const res = await fetch(`/demo/api/orders/${encodeURIComponent(id)}`, {
      method: "DELETE",
    });
    const body = (await res.json()) as { status?: string; error?: string };
    setNotice(
      res.ok
        ? { ok: true, text: `Order ${body.status}: its hold is back in available.` }
        : { ok: false, text: body.error ?? "Cancel refused." },
    );
    // onChanged bumps refreshKey, which is what reloads this panel.
    await onChanged();
  }

  async function claim() {
    setNotice(null);
    await onClaimFaucet();
  }

  // follow hands the swap back to the corridor panel exactly as the browser
  // that started it held it, then opens that tab.
  function follow(swap: DemoSwap) {
    localStorage.setItem(SWAP_STORAGE_KEY, JSON.stringify(swap.stored));
    onFollowSwap?.();
  }

  const kinds = useMemo(
    () => Object.fromEntries(markets.map((m) => [m.symbol, m.kind])),
    [markets],
  );

  // Pages can overlap when a movement lands between two walks; the newest
  // copy wins and the row shows once.
  const ledger = useMemo(() => {
    const seen = new Set<string>();
    const rows: LedgerRow[] = [];
    for (const page of ledgerPages) {
      for (const row of page) {
        const k = ledgerKey(row);
        if (seen.has(k)) continue;
        seen.add(k);
        rows.push(row);
      }
    }
    return rows;
  }, [ledgerPages]);

  if (loadError) {
    return (
      <div className="panel mt-4 p-6 text-sm text-danger">{loadError}</div>
    );
  }
  if (!view) {
    return <div className="panel mt-4 p-6 text-sm text-dim">Reading your account...</div>;
  }

  const balances = view.balances ?? [];
  const positions = view.positions ?? [];
  const orders = view.orders ?? [];
  const fills = view.fills ?? [];
  const swaps = view.swaps ?? [];

  return (
    <div className="mt-4">
      <div className="panel flex flex-wrap items-start justify-between gap-4 p-4">
        <div className="text-sm">
          <h3 className="text-sm font-semibold">Your account</h3>
          <div className="mt-2 flex flex-wrap items-center gap-2">
            <span className="font-mono text-xs">{view.account}</span>
            <CopyButton text={view.account} label="Copy id" />
          </div>
          <p className="mt-2 text-xs text-dim">
            {identity === "passkey"
              ? "Anchored to the passkey in this browser."
              : identity === "token"
                ? "Anchored to a token in this browser's storage: no passkey, so a cleared browser is a new account."
                : "Anchored to this browser."}
            {view.since ? ` Since ${when(view.since)} UTC.` : ""}
          </p>
        </div>
        <div className="text-sm">
          <h4 className="text-xs font-medium text-dim">Today&apos;s faucet</h4>
          {view.faucet.claimed_today ? (
            <p className="mt-1 text-xs">
              Claimed
              {view.faucet.last_claim
                ? ` at ${clock(view.faucet.last_claim)}`
                : ""}
              . <span className="text-dim">Next one after 00:00 UTC.</span>
            </p>
          ) : (
            <div className="mt-1 flex flex-wrap items-center gap-3">
              <span className="text-xs text-dim">
                {view.faucet.last_claim
                  ? `Last claimed ${when(view.faucet.last_claim)} UTC.`
                  : "Never claimed."}
              </span>
              <button
                type="button"
                className="btn btn-primary px-3 py-1 text-xs"
                onClick={() => void claim()}
                disabled={busy}
              >
                Claim
              </button>
            </div>
          )}
        </div>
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

      <h3 className="mt-6 text-sm font-semibold">Wallets</h3>
      <p className="mt-1 text-xs text-dim">
        One row per currency. Held is collateral locked behind your resting
        orders; cancel them and it returns to available.
      </p>
      <div className="panel mt-2 overflow-x-auto">
        {view.balances_error ? (
          <div className="p-5 text-sm text-danger">{view.balances_error}</div>
        ) : balances.length === 0 ? (
          <div className="p-5 text-sm text-dim">
            Nothing yet: claim the faucet for today&apos;s PLAY and GEMS.
          </div>
        ) : (
          <table className="w-full text-left text-sm">
            <thead>
              <tr className="border-b border-edge text-xs text-dim">
                <th className="px-5 py-2 font-medium">Currency</th>
                <th className="px-5 py-2 font-medium">Total</th>
                <th className="px-5 py-2 font-medium">Held</th>
                <th className="px-5 py-2 font-medium">Available</th>
              </tr>
            </thead>
            <tbody className="font-mono text-xs">
              {balances.map((b) => (
                <tr key={b.currency} className="border-b border-edge/50">
                  <td className="px-5 py-2">{b.currency}</td>
                  <td className="px-5 py-2">{b.total}</td>
                  <td className="px-5 py-2 text-dim">{b.held}</td>
                  <td className="px-5 py-2">{b.available}</td>
                </tr>
              ))}
            </tbody>
          </table>
        )}
      </div>

      <h3 className="mt-6 text-sm font-semibold">Positions</h3>
      <p className="mt-1 text-xs text-dim">
        Contracts you carry, marked against the last trade. A position leaves
        this table when its market settles: winners are paid 1.00 per contract
        from escrow, losers nothing, and the ledger below shows the payout.
      </p>
      <div className="panel mt-2 overflow-x-auto">
        {view.positions_error ? (
          <div className="p-5 text-sm text-danger">{view.positions_error}</div>
        ) : positions.length === 0 ? (
          <div className="p-5 text-sm text-dim">
            No open positions. Buy or sell contracts in a binary or scalar
            market and they show up here.
          </div>
        ) : (
          <table className="w-full text-left text-sm">
            <thead>
              <tr className="border-b border-edge text-xs text-dim">
                <th className="px-5 py-2 font-medium">Market</th>
                <th className="px-5 py-2 font-medium">Side</th>
                <th className="px-5 py-2 font-medium">Qty</th>
                <th className="px-5 py-2 font-medium">Avg price</th>
                <th className="px-5 py-2 font-medium">Unrealized pnl</th>
              </tr>
            </thead>
            <tbody className="font-mono text-xs">
              {positions.map((p) => {
                const short = p.qty.startsWith("-");
                return (
                  <tr key={p.market} className="border-b border-edge/50">
                    <td className="px-5 py-2">
                      {p.market}
                      {kinds[p.market] ? (
                        <span className="ml-2 text-dim">{kinds[p.market]}</span>
                      ) : null}
                    </td>
                    <td
                      className={
                        short ? "px-5 py-2 text-danger" : "px-5 py-2 text-accent"
                      }
                    >
                      {short ? "short" : "long"}
                    </td>
                    <td className="px-5 py-2">{p.qty}</td>
                    <td className="px-5 py-2">
                      {p.avg_price} <span className="text-dim">{p.currency}</span>
                    </td>
                    <td
                      className={
                        p.unrealized_pnl?.startsWith("-")
                          ? "px-5 py-2 text-danger"
                          : "px-5 py-2"
                      }
                    >
                      {p.unrealized_pnl ?? "-"}
                    </td>
                  </tr>
                );
              })}
            </tbody>
          </table>
        )}
      </div>

      <h3 className="mt-6 text-sm font-semibold">Open orders</h3>
      <p className="mt-1 text-xs text-dim">
        Everything resting on any book right now, in your name.
      </p>
      <div className="panel mt-2 overflow-x-auto">
        {view.orders_error ? (
          <div className="p-5 text-sm text-danger">{view.orders_error}</div>
        ) : orders.length === 0 ? (
          <div className="p-5 text-sm text-dim">Nothing resting.</div>
        ) : (
          <table className="w-full text-left text-sm">
            <thead>
              <tr className="border-b border-edge text-xs text-dim">
                <th className="px-5 py-2 font-medium">Market</th>
                <th className="px-5 py-2 font-medium">Side</th>
                <th className="px-5 py-2 font-medium">Type</th>
                <th className="px-5 py-2 font-medium">Price</th>
                <th className="px-5 py-2 font-medium">Filled</th>
                <th className="px-5 py-2 font-medium">Status</th>
                <th className="px-5 py-2" />
              </tr>
            </thead>
            <tbody className="font-mono text-xs">
              {orders.map((o) => (
                <tr key={o.id} className="border-b border-edge/50">
                  <td className="px-5 py-2">{o.market}</td>
                  <td
                    className={
                      o.side === "buy"
                        ? "px-5 py-2 text-accent"
                        : "px-5 py-2 text-danger"
                    }
                  >
                    {o.side}
                  </td>
                  <td className="px-5 py-2 text-dim">
                    {o.type} {o.time_in_force}
                  </td>
                  <td className="px-5 py-2">{o.price ?? "-"}</td>
                  <td className="px-5 py-2">
                    {o.filled_qty}
                    <span className="text-dim"> / {o.qty}</span>
                  </td>
                  <td className="px-5 py-2 text-dim">{o.status}</td>
                  <td className="px-5 py-2 text-right">
                    <button
                      type="button"
                      className="btn px-2 py-0.5 text-xs"
                      onClick={() => void cancel(o.id)}
                      disabled={busy}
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

      <h3 className="mt-6 text-sm font-semibold">Fills</h3>
      <p className="mt-1 text-xs text-dim">
        Your side of the tape, newest first: each execution with the fee it
        paid and whether you made or took the liquidity. This sandbox keeps
        six hours of it; the journal keeps everything.
      </p>
      <div className="panel mt-2 overflow-x-auto">
        {view.fills_error ? (
          <div className="p-5 text-sm text-danger">{view.fills_error}</div>
        ) : fills.length === 0 ? (
          <div className="p-5 text-sm text-dim">
            No fills in the last six hours.
          </div>
        ) : (
          <table className="w-full text-left text-sm">
            <thead>
              <tr className="border-b border-edge text-xs text-dim">
                <th className="px-5 py-2 font-medium">When</th>
                <th className="px-5 py-2 font-medium">Market</th>
                <th className="px-5 py-2 font-medium">Side</th>
                <th className="px-5 py-2 font-medium">Price</th>
                <th className="px-5 py-2 font-medium">Qty</th>
                <th className="px-5 py-2 font-medium">Liquidity</th>
                <th className="px-5 py-2 font-medium">Fee</th>
              </tr>
            </thead>
            <tbody className="font-mono text-xs">
              {fills.map((f) => (
                <tr key={f.id} className="border-b border-edge/50">
                  <td className="px-5 py-2 text-dim">{when(f.created_at)}</td>
                  <td className="px-5 py-2">{f.market}</td>
                  <td
                    className={
                      f.side === "buy"
                        ? "px-5 py-2 text-accent"
                        : "px-5 py-2 text-danger"
                    }
                  >
                    {f.side}
                  </td>
                  <td className="px-5 py-2">{f.price}</td>
                  <td className="px-5 py-2">{f.qty}</td>
                  <td className="px-5 py-2 text-dim">{f.liquidity}</td>
                  <td className="px-5 py-2">{f.fee}</td>
                </tr>
              ))}
            </tbody>
          </table>
        )}
      </div>

      <h3 className="mt-6 text-sm font-semibold">Swaps</h3>
      <p className="mt-1 text-xs text-dim">
        The testnet corridor swaps this identity started, newest first. Each
        one has its own deposit address; the corridor is the authority on its
        state, read again here until it ends.
        {view.corridor
          ? ""
          : " This deployment cannot reach the corridor, so states are the last ones read."}
      </p>
      <div className="panel mt-2 overflow-x-auto">
        {view.swaps_error ? (
          <div className="p-5 text-sm text-danger">{view.swaps_error}</div>
        ) : swaps.length === 0 ? (
          <div className="p-5 text-sm text-dim">
            No swaps yet. The SOL-ADA tab starts one: you get a deposit
            address for it alone, and the payout goes where you say.
          </div>
        ) : (
          <table className="w-full text-left text-sm">
            <thead>
              <tr className="border-b border-edge text-xs text-dim">
                <th className="px-5 py-2 font-medium">When</th>
                <th className="px-5 py-2 font-medium">Direction</th>
                <th className="px-5 py-2 font-medium">Deposit address</th>
                <th className="px-5 py-2 font-medium">Deposited</th>
                <th className="px-5 py-2 font-medium">Payout to</th>
                <th className="px-5 py-2 font-medium">State</th>
                <th className="px-5 py-2" />
              </tr>
            </thead>
            <tbody className="font-mono text-xs">
              {swaps.map((sw) => {
                const spec = DIRECTIONS[sw.direction];
                const deposited = sw.status?.deposited_minor;
                return (
                  <tr key={sw.swap_id} className="border-b border-edge/50">
                    <td className="px-5 py-2 text-dim">{when(sw.created_at)}</td>
                    <td className="px-5 py-2">{spec?.label ?? sw.direction}</td>
                    <td className="px-5 py-2">
                      <span title={sw.deposit_address}>
                        {shortAddress(sw.deposit_address)}
                      </span>
                      <span className="ml-2 text-dim">{sw.deposit_chain}</span>
                    </td>
                    <td className="px-5 py-2">
                      {deposited && spec
                        ? `${formatMinor(deposited, spec.depositScale)} ${spec.depositCurrency}`
                        : "-"}
                    </td>
                    <td className="px-5 py-2">
                      <span title={sw.to_address}>{shortAddress(sw.to_address)}</span>
                    </td>
                    <td
                      className={
                        sw.state === "done"
                          ? "px-5 py-2 text-accent"
                          : sw.state === "failed" || sw.state === "expired"
                            ? "px-5 py-2 text-danger"
                            : "px-5 py-2 text-dim"
                      }
                    >
                      {swapStateLabel(sw.state)}
                    </td>
                    <td className="px-5 py-2 text-right">
                      {onFollowSwap ? (
                        <button
                          type="button"
                          className="btn px-2 py-0.5 text-xs"
                          onClick={() => follow(sw)}
                        >
                          Follow
                        </button>
                      ) : null}
                    </td>
                  </tr>
                );
              })}
            </tbody>
          </table>
        )}
      </div>

      <h3 className="mt-6 text-sm font-semibold">Ledger</h3>
      <p className="mt-1 text-xs text-dim">
        The double-entry history behind every number above, newest first:
        faucet credits, holds, fills, fees and settlements, each with the seq
        that caused it. This is the endpoint a platform reconciles against.
        This sandbox keeps six hours of it (a per-cell setting); the journal
        keeps everything.
      </p>
      <div className="panel mt-2 overflow-x-auto">
        {view.ledger_error ? (
          <div className="p-5 text-sm text-danger">{view.ledger_error}</div>
        ) : ledger.length === 0 ? (
          <div className="p-5 text-sm text-dim">
            No movements in the last six hours.
          </div>
        ) : (
          <table className="w-full text-left text-sm">
            <thead>
              <tr className="border-b border-edge text-xs text-dim">
                <th className="px-5 py-2 font-medium">When</th>
                <th className="px-5 py-2 font-medium">Seq</th>
                <th className="px-5 py-2 font-medium">Event</th>
                <th className="px-5 py-2 font-medium">Market</th>
                <th className="px-5 py-2 font-medium">Delta</th>
                <th className="px-5 py-2 font-medium">Held delta</th>
                <th className="px-5 py-2 font-medium">Available after</th>
                <th className="px-5 py-2 font-medium">Note</th>
              </tr>
            </thead>
            <tbody className="font-mono text-xs">
              {ledger.map((row) => (
                <tr key={ledgerKey(row)} className="border-b border-edge/50">
                  <td className="px-5 py-2 text-dim">{when(row.created_at)}</td>
                  <td className="px-5 py-2 text-dim">{row.seq}</td>
                  <td className="px-5 py-2">{row.event}</td>
                  <td className="px-5 py-2 text-dim">{row.market ?? "-"}</td>
                  <td
                    className={
                      row.delta.startsWith("-")
                        ? "px-5 py-2 text-danger"
                        : "px-5 py-2"
                    }
                  >
                    {row.delta} {row.currency}
                  </td>
                  <td className="px-5 py-2 text-dim">{row.held_delta}</td>
                  <td className="px-5 py-2">{row.available}</td>
                  <td className="px-5 py-2 text-dim">{row.note ?? ""}</td>
                </tr>
              ))}
            </tbody>
          </table>
        )}
      </div>
      {ledgerCursor ? (
        <div className="mt-3">
          <button
            type="button"
            className="btn px-3 py-1 text-xs"
            onClick={() => void older()}
            disabled={olderBusy}
          >
            {olderBusy ? "Loading..." : "Older movements"}
          </button>
        </div>
      ) : null}
    </div>
  );
}
