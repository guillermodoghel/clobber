"use client";

// The command log of one market, straight from the cell's journal: every
// command that named this market, in journal order, with the sequence number
// that is its position on the cell's tape. Newest first, older on demand,
// following live, and a jump to any moment the history still holds. This is
// the audit trail the product pitches, shown to a stranger.
//
// What it reads is /demo/api/tape, a proxy that pins the demo tenant and
// strips the private idempotency fields; the cell serves it from its disk
// while the records are there and from the shipped epochs in the bucket once
// local retention has moved them out. The bucket keeps thirty days on this
// sandbox: what the tape reaches is what the operator chose to keep.

import { useCallback, useEffect, useRef, useState } from "react";
import type { Market } from "@/lib/api";

const PAGE = 50;
const FOLLOW_MS = 4000;

interface Row {
  seq: number;
  issued_at: string;
  id: string;
  kind: string;
  idempotent?: boolean;
  body: Record<string, unknown>;
}

interface Page {
  data: Row[];
  source?: string;
  resume_before?: number;
  next_from?: number;
  exhausted: boolean;
  // unavailable is the proxy's word for a cell that does not serve the tape
  // yet; the panel renders nothing at all in that case.
  unavailable?: boolean;
}

// decimalsOf counts the decimals of a tick or lot string: "0.01" is 2, "1" is 0.
function decimalsOf(s: string): number {
  const dot = s.indexOf(".");
  return dot < 0 ? 0 : s.length - dot - 1;
}

// scaled renders an engine integer with the given decimals, no floats involved.
function scaled(v: unknown, decimals: number): string {
  if (typeof v !== "number" || !Number.isFinite(v)) return "-";
  const neg = v < 0;
  let digits = String(Math.abs(v));
  if (decimals === 0) return (neg ? "-" : "") + digits;
  digits = digits.padStart(decimals + 1, "0");
  const whole = digits.slice(0, digits.length - decimals);
  const frac = digits.slice(digits.length - decimals);
  return `${neg ? "-" : ""}${whole}.${frac}`;
}

function shortId(v: unknown): string {
  if (typeof v !== "string") return "";
  return v.length > 12 ? `${v.slice(0, 4)}…${v.slice(-6)}` : v;
}

function whenOf(iso: string): { time: string; date: string } {
  const d = new Date(iso);
  if (Number.isNaN(d.getTime())) return { time: iso, date: "" };
  const pad = (n: number) => String(n).padStart(2, "0");
  return {
    time: `${pad(d.getUTCHours())}:${pad(d.getUTCMinutes())}:${pad(d.getUTCSeconds())}`,
    date: `${d.getUTCFullYear()}-${pad(d.getUTCMonth() + 1)}-${pad(d.getUTCDate())}`,
  };
}

function describe(r: Row, priceDecimals: number, qtyDecimals: number): {
  label: string;
  tone: "buy" | "sell" | "dim" | "plain";
  detail: string;
} {
  const b = r.body;
  switch (r.kind) {
    case "place_order": {
      const side = b.side === "sell" ? "sell" : "buy";
      const type = String(b.type ?? "");
      const px = type === "market" ? "mkt" : scaled(b.price, priceDecimals);
      const flags = [
        String(b.time_in_force ?? ""),
        b.post_only ? "post_only" : "",
        b.reduce_only ? "reduce_only" : "",
      ]
        .filter(Boolean)
        .join(" ");
      return {
        label: `${side} ${type}`,
        tone: side,
        detail: `${scaled(b.qty, qtyDecimals)} @ ${px}  ${flags}`,
      };
    }
    case "cancel_all":
      return { label: "cancel all", tone: "dim", detail: "every resting order of the account in this market" };
    case "create_market":
      return {
        label: "market created",
        tone: "plain",
        detail: `${String(b.symbol ?? "")} ${String(b.market_kind ?? "")}, tick ${scaled(b.tick_size, priceDecimals)}, lot ${scaled(b.lot_size, qtyDecimals)}`,
      };
    case "update_market": {
      const parts: string[] = [];
      if (typeof b.status === "string") parts.push(`status ${b.status}`);
      if (typeof b.halt_reason === "string" && b.halt_reason) parts.push(b.halt_reason);
      if (typeof b.maker_fee_bps === "number") parts.push(`maker ${b.maker_fee_bps}bps`);
      if (typeof b.taker_fee_bps === "number") parts.push(`taker ${b.taker_fee_bps}bps`);
      return { label: "market updated", tone: "plain", detail: parts.join(", ") || "metadata" };
    }
    case "resolve_market":
      return { label: "resolved", tone: "plain", detail: String(b.outcome ?? "") };
    default:
      return { label: r.kind.replace(/_/g, " "), tone: "dim", detail: "" };
  }
}

export function TapeHistory({ market }: { market: Market }) {
  const priceDecimals = decimalsOf(market.tick_size);
  const qtyDecimals = decimalsOf(market.lot_size);

  const [rows, setRows] = useState<Row[]>([]);
  const [resumeBefore, setResumeBefore] = useState<number | null>(null);
  const [exhausted, setExhausted] = useState(false);
  const [source, setSource] = useState<string>("");
  const [loading, setLoading] = useState<"initial" | "older" | "jump" | null>("initial");
  const [error, setError] = useState<string | null>(null);
  const [live, setLive] = useState(true);
  const [unavailable, setUnavailable] = useState(false);
  const [jumpTo, setJumpTo] = useState("");
  const headRef = useRef<number>(0);
  const backoffRef = useRef<number>(0);

  const fetchPage = useCallback(
    async (params: Record<string, string>): Promise<Page | null> => {
      const q = new URLSearchParams({ market: market.id, limit: String(PAGE), ...params });
      const res = await fetch(`/demo/api/tape?${q.toString()}`);
      if (res.status === 429) {
        backoffRef.current = Date.now() + 6000;
        return null;
      }
      const body = (await res.json()) as Page & { error?: string };
      if (!res.ok) {
        throw new Error(body.error ?? `The tape answered ${res.status}.`);
      }
      return body;
    },
    [market.id],
  );

  const load = useCallback(
    async (params: Record<string, string>, mode: "initial" | "jump") => {
      setLoading(mode);
      setError(null);
      try {
        const page = await fetchPage(params);
        if (!page) return;
        if (page.unavailable) {
          setUnavailable(true);
          return;
        }
        setRows(page.data);
        setResumeBefore(page.resume_before ?? null);
        setExhausted(page.exhausted);
        setSource(page.source ?? "");
        headRef.current = page.data[0]?.seq ?? 0;
      } catch (err) {
        setError(err instanceof Error ? err.message : String(err));
      } finally {
        setLoading(null);
      }
    },
    [fetchPage],
  );

  useEffect(() => {
    void load({}, "initial");
  }, [load]);

  // Following: ask for what landed after the newest row, on a slow tick, only
  // while the panel shows the live end.
  useEffect(() => {
    if (!live) return;
    const t = window.setInterval(async () => {
      if (Date.now() < backoffRef.current) return;
      const from = headRef.current + 1;
      if (from <= 1) return;
      try {
        const page = await fetchPage({ from: String(from), order: "asc", limit: "200" });
        if (!page || page.data.length === 0) return;
        const fresh = page.data.slice().reverse();
        headRef.current = fresh[0].seq;
        setRows((cur) => [...fresh, ...cur].slice(0, 400));
      } catch {
        // a hiccup on the follow is not worth a banner; the next tick retries
      }
    }, FOLLOW_MS);
    return () => window.clearInterval(t);
  }, [live, fetchPage]);

  const older = useCallback(async () => {
    if (resumeBefore === null || exhausted) return;
    setLoading("older");
    setError(null);
    try {
      const page = await fetchPage({ before: String(resumeBefore) });
      if (!page) return;
      setRows((cur) => [...cur, ...page.data]);
      setResumeBefore(page.resume_before ?? null);
      setExhausted(page.exhausted);
      if (page.source) setSource(page.source);
    } catch (err) {
      setError(err instanceof Error ? err.message : String(err));
    } finally {
      setLoading(null);
    }
  }, [resumeBefore, exhausted, fetchPage]);

  const jump = useCallback(async () => {
    if (!jumpTo) return;
    const t = new Date(jumpTo);
    if (Number.isNaN(t.getTime())) return;
    setLive(false);
    await load({ at: t.toISOString() }, "jump");
  }, [jumpTo, load]);

  const backToLive = useCallback(async () => {
    setLive(true);
    setJumpTo("");
    await load({}, "initial");
  }, [load]);

  if (unavailable) return null;

  return (
    <div className="panel mt-4 p-4">
      <div className="flex flex-wrap items-start justify-between gap-3">
        <div>
          <h3 className="text-sm font-semibold">Command log</h3>
          <p className="mt-1 max-w-xl text-xs text-dim">
            Every command that named {market.symbol}, read from the cell&apos;s
            journal in the order it was written. The sequence is the position on
            the tape; the same tape ships to object storage every five seconds,
            and this sandbox keeps thirty days of it. Nothing here is a
            projection: it is the log the engine replays.
          </p>
        </div>
        <div className="flex flex-wrap items-center gap-2">
          <input
            type="datetime-local"
            value={jumpTo}
            onChange={(e) => setJumpTo(e.target.value)}
            className="rounded-md border border-edge bg-transparent px-2 py-1 font-mono text-xs"
            aria-label="Jump to a moment"
          />
          <button
            type="button"
            className="btn px-2 py-1 text-xs"
            onClick={() => void jump()}
            disabled={!jumpTo || loading !== null}
          >
            Jump
          </button>
          {live ? (
            <span className="rounded-md border border-accent/40 bg-accent/10 px-2 py-1 text-xs text-accent">
              live
            </span>
          ) : (
            <button
              type="button"
              className="btn px-2 py-1 text-xs"
              onClick={() => void backToLive()}
            >
              Back to live
            </button>
          )}
        </div>
      </div>

      {error ? <p className="mt-3 text-xs text-danger">{error}</p> : null}

      {loading === "initial" || loading === "jump" ? (
        <p className="mt-3 text-xs text-dim">Reading the tape…</p>
      ) : rows.length === 0 ? (
        <p className="mt-3 text-xs text-dim">Nothing on the tape for this market yet.</p>
      ) : (
        <div className="mt-3 overflow-x-auto">
          <table className="w-full text-left font-mono text-xs">
            <thead>
              <tr className="border-b border-edge text-dim">
                <th className="py-2 pr-4 font-medium">Seq</th>
                <th className="py-2 pr-4 font-medium">When (UTC)</th>
                <th className="py-2 pr-4 font-medium">Command</th>
                <th className="py-2 pr-4 font-medium">Detail</th>
                <th className="py-2 pr-4 font-medium">Account</th>
                <th className="py-2 font-medium">Idem</th>
              </tr>
            </thead>
            <tbody>
              {rows.map((r) => {
                const d = describe(r, priceDecimals, qtyDecimals);
                const w = whenOf(r.issued_at);
                const tone =
                  d.tone === "buy"
                    ? "text-accent"
                    : d.tone === "sell"
                      ? "text-danger"
                      : d.tone === "dim"
                        ? "text-dim"
                        : "";
                return (
                  <tr key={r.seq} className="border-b border-edge/50">
                    <td className="py-1.5 pr-4 text-dim">{r.seq}</td>
                    <td className="py-1.5 pr-4 whitespace-nowrap">
                      {w.time}
                      <span className="ml-2 text-dim">{w.date}</span>
                    </td>
                    <td className={`py-1.5 pr-4 whitespace-nowrap ${tone}`}>{d.label}</td>
                    <td className="py-1.5 pr-4 whitespace-nowrap">{d.detail}</td>
                    <td className="py-1.5 pr-4 text-dim" title={typeof r.body.account === "string" ? r.body.account : undefined}>
                      {shortId(r.body.account)}
                    </td>
                    <td className="py-1.5 text-dim">{r.idempotent ? "key" : ""}</td>
                  </tr>
                );
              })}
            </tbody>
          </table>
        </div>
      )}

      <div className="mt-3 flex items-center gap-3 text-xs text-dim">
        {exhausted ? (
          <span>That is the floor: nothing older is still kept.</span>
        ) : (
          <button
            type="button"
            className="btn px-2 py-1 text-xs"
            onClick={() => void older()}
            disabled={loading !== null || resumeBefore === null}
          >
            {loading === "older" ? "Reading…" : "Older"}
          </button>
        )}
        {source ? <span>reading from the {source === "bucket" ? "bucket" : "cell's disk"}</span> : null}
      </div>
    </div>
  );
}
