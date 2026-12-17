"use client";

import { useEffect, useState } from "react";
import {
  loadDeliveriesAction,
  loadDeliveryAction,
  retryDeliveryAction,
} from "@/app/webhook-actions";
import {
  DELIVERY_STATUSES,
  type WebhookDeliveryView,
} from "@/lib/types";

// The delivery panel for one registration. This is the screen a customer opens when an event
// never arrived, so it answers that question in the order they ask it: what state is it in, how
// many times did we try, when do we try again, and, once a row is open, what their own endpoint
// actually said (CLO-266: last_status, last_duration_ms, last_error, last_body).
//
// Everything it shows is what GET /v1/webhooks/{id}/deliveries publishes. It still does not show
// the payload WE sent: the contract does not carry it yet (CLO-268), and inventing it here would
// mean a backdoor into the cell, which M5.1 forbids.
//
// Resend (CLO-267) is the one action on this panel, and since 2026-09-14 it is on every row: on
// a finished one it sends the event again, on a pending one it pulls the next attempt forward
// off the backoff ladder. It calls the published endpoint through the environment's management
// key, then follows the row until it settles.

// useNow is null until the component mounts, then ticks. Relative times cannot be rendered on
// the server pass: the server's "now" and the browser's differ by the flight time, and React
// would call that a hydration mismatch. Null means "render the absolute time", which is correct
// at any moment and needs no clock.
function useNow(everyMs = 15_000): number | null {
  const [now, setNow] = useState<number | null>(null);
  useEffect(() => {
    setNow(Date.now());
    const id = setInterval(() => setNow(Date.now()), everyMs);
    return () => clearInterval(id);
  }, [everyMs]);
  return now;
}

function absolute(iso: string): string {
  return new Date(iso).toLocaleString("en-US");
}

// A span of milliseconds in the largest unit that still says something true. Under a minute
// stays in seconds, because a retry backoff that starts at a few seconds is exactly what
// somebody watching this panel is timing.
function span(ms: number): string {
  // A delivery that landed in under a second is the healthy case, and rounding it to "0s" reads
  // like a missing number rather than a fast one.
  if (ms < 1000) return "<1s";
  const s = Math.round(ms / 1000);
  if (s < 60) return `${s}s`;
  const m = Math.floor(s / 60);
  if (m < 60) return s % 60 === 0 ? `${m}m` : `${m}m ${s % 60}s`;
  const h = Math.floor(m / 60);
  if (h < 24) return m % 60 === 0 ? `${h}h` : `${h}h ${m % 60}m`;
  const d = Math.floor(h / 24);
  return h % 24 === 0 ? `${d}d` : `${d}d ${h % 24}h`;
}

function ago(iso: string, now: number | null): string {
  if (now === null) return absolute(iso);
  const delta = now - new Date(iso).getTime();
  if (delta < 0) return "just now";
  if (delta < 5000) return "just now";
  return `${span(delta)} ago`;
}

// The four states, and what each one means to somebody whose event never arrived. signal is a
// MARK colour in this design system (1.6:1 on paper), so pending carries it as a dot and never
// as text.
const BADGE: Record<string, { label: string; className: string; dot: string }> = {
  delivered: {
    label: "delivered",
    className: "border-accent/40 bg-accent/10 text-accent",
    dot: "bg-accent",
  },
  failed: {
    label: "failed",
    className: "border-danger/40 bg-danger/10 text-danger",
    dot: "bg-danger",
  },
  pending: {
    label: "pending",
    className: "border-edge bg-ink text-fg",
    dot: "bg-signal",
  },
  cancelled: {
    label: "cancelled",
    className: "border-edge bg-ink text-dim",
    dot: "bg-dim",
  },
};

function StatusBadge({ status }: { status: string }) {
  const badge = BADGE[status] ?? {
    label: status,
    className: "border-edge bg-ink text-dim",
    dot: "bg-dim",
  };
  return (
    <span
      className={`inline-flex shrink-0 items-center gap-1.5 rounded border px-2 py-0.5 text-[11px] font-medium ${badge.className}`}
    >
      <span className={`h-1.5 w-1.5 rounded-full ${badge.dot}`} aria-hidden />
      {badge.label}
    </span>
  );
}

// The one line that explains this delivery's timing, which is different per state: a pending one
// is counting down, a delivered one took a measurable time, a failed one gave up after a window.
function Timing({
  delivery,
  now,
}: {
  delivery: WebhookDeliveryView;
  now: number | null;
}) {
  const created = new Date(delivery.created_at).getTime();

  if (delivery.status === "delivered" && delivery.delivered_at) {
    const took = new Date(delivery.delivered_at).getTime() - created;
    return (
      <span
        title={`Delivered ${absolute(delivery.delivered_at)}, ${span(Math.max(took, 0))} after the event was queued.`}
      >
        delivered {ago(delivery.delivered_at, now)}
        {took >= 0 ? `, in ${span(took)}` : ""}
      </span>
    );
  }

  if (delivery.status === "pending" && delivery.next_attempt) {
    const next = new Date(delivery.next_attempt).getTime();
    if (now !== null && next > now) {
      return (
        <span title={absolute(delivery.next_attempt)}>
          next attempt in {span(next - now)}
        </span>
      );
    }
    return (
      <span title={absolute(delivery.next_attempt)}>
        next attempt due {now === null ? absolute(delivery.next_attempt) : "now"}
      </span>
    );
  }

  if (delivery.status === "failed") {
    return (
      <span title="The 24 hour retry window closed with no 2xx from the endpoint.">
        gave up, queued {ago(delivery.created_at, now)}
      </span>
    );
  }

  if (delivery.status === "cancelled") {
    return (
      <span title="The registration was deleted while this delivery was still queued.">
        cancelled, never sent
      </span>
    );
  }

  return <span title={absolute(delivery.created_at)}>queued {ago(delivery.created_at, now)}</span>;
}

// The event id is what a customer greps their own logs for, so it copies on click. An inline
// affordance rather than a button per row: five buttons down the right edge was the noisiest
// thing on the old screen, and it pushed the timing column out of alignment.
function CopyableId({ id, title }: { id: string; title: string }) {
  const [copied, setCopied] = useState(false);

  async function copy() {
    try {
      await navigator.clipboard.writeText(id);
      setCopied(true);
      setTimeout(() => setCopied(false), 1500);
    } catch {
      window.prompt("Copy manually:", id);
    }
  }

  return (
    <button
      type="button"
      onClick={copy}
      title={`${title} Click to copy.`}
      className="truncate text-left font-mono text-[11px] text-dim underline decoration-edge decoration-dotted underline-offset-2 hover:text-fg hover:decoration-dim"
    >
      {copied ? "copied" : id}
    </button>
  );
}

// Every row has the button, in two flavours. On a finished one it is a resend: the event goes
// out again, which is how you replay one your handler dropped, and the contract already asks
// handlers to be idempotent on the event id. On a pending one it is "retry now", and what it
// moves is the backoff: the ladder caps at an hour, and somebody who has just restarted the
// endpoint it is waiting on should not have to sit through the rest of that hour.
function retryLabel(status: string): string {
  return status === "pending" ? "retry now" : "resend";
}

function retryTitle(status: string): string {
  if (status === "pending") {
    return "Try this delivery again now instead of waiting out the backoff. Nothing else about the row changes.";
  }
  if (status === "delivered") {
    return "Send this event again. Your handler will see it twice, so it must be idempotent on the event id.";
  }
  return "Put this delivery back in the queue, due now, with a fresh 24 hour retry window.";
}

// How the panel follows a delivery it just resent: every WATCH_EVERY_MS, at most WATCH_READS
// times. The dispatcher's own cadence is two seconds, so three is slower than the thing it is
// watching on purpose, and twelve reads is a minute of watching, which covers a healthy endpoint
// answering and the first rungs of a failing one's ladder.
const WATCH_EVERY_MS = 3000;
const WATCH_READS = 12;

// An HTTP status the way the person reading it classifies it. 0 is not a status at all: it is
// the API saying the request never got a response, and it reads as danger because a request that
// never landed is the worst of the three.
function statusTone(code: number): string {
  if (code >= 200 && code < 300) return "border-accent/40 bg-accent/10 text-accent";
  if (code >= 300 && code < 400) return "border-edge bg-ink text-dim";
  return "border-danger/40 bg-danger/10 text-danger";
}

// A duration the endpoint took, in the unit that reads: sub second answers are the healthy case
// and belong in milliseconds, anything above it is a handler doing work in the request.
function took(ms: number): string {
  if (ms < 1000) return `${ms} ms`;
  const s = ms / 1000;
  return s < 10 ? `${s.toFixed(2)} s` : `${Math.round(s)} s`;
}

// A labelled fact in the detail panel. Two columns so the labels line up down the left and the
// values stay scannable, which is how somebody compares two deliveries.
function Fact({ label, children }: { label: string; children: React.ReactNode }) {
  return (
    <div className="flex gap-2">
      <span className="w-28 shrink-0 text-dim">{label}</span>
      <span className="min-w-0 break-words text-fg">{children}</span>
    </div>
  );
}

// The open row: what the endpoint answered, and the timestamps the collapsed line had no space
// for. The response half is the reason this panel exists, so it is first and it says which of
// the three things happened: it answered, it did not answer, or we have not called yet.
function DeliveryDetail({ delivery }: { delivery: WebhookDeliveryView }) {
  const code = delivery.last_status;
  const answered = typeof code === "number";
  const body = delivery.last_body ?? "";
  // A row with no response is two different rows. One is still queued and we have not called
  // yet; the other finished before the queue kept responses at all (every delivery older than
  // CLO-266, which is also why its attempt count reads 0). Saying "not attempted yet" on a row
  // whose own badge says delivered is the panel contradicting itself, which is what this screen
  // is here to stop doing.
  const unattempted = delivery.status === "pending" && delivery.attempts === 0;

  return (
    <div className="border-t border-edge/50 bg-ink/40 px-4 py-3 text-[11px]">
      <div className="grid gap-x-8 gap-y-1.5 md:grid-cols-2">
        <div className="space-y-1.5">
          <Fact label="Response">
            {!answered ? (
              <span className="text-dim">
                {unattempted ? "not attempted yet" : "not recorded for this delivery"}
              </span>
            ) : code === 0 ? (
              <span className="inline-flex items-center gap-2">
                <span
                  className={`inline-flex items-center rounded border px-1.5 py-0.5 font-mono ${statusTone(0)}`}
                >
                  no response
                </span>
                {typeof delivery.last_duration_ms === "number" ? (
                  <span className="text-dim">after {took(delivery.last_duration_ms)}</span>
                ) : null}
              </span>
            ) : (
              <span className="inline-flex items-center gap-2">
                <span
                  className={`inline-flex items-center rounded border px-1.5 py-0.5 font-mono ${statusTone(code)}`}
                >
                  HTTP {code}
                </span>
                {typeof delivery.last_duration_ms === "number" ? (
                  <span className="text-dim">in {took(delivery.last_duration_ms)}</span>
                ) : null}
              </span>
            )}
          </Fact>
          {delivery.last_error ? (
            <Fact label="Error">
              <span className="font-mono text-danger">{delivery.last_error}</span>
            </Fact>
          ) : null}
          <Fact label="Attempts">
            {delivery.attempts > 0
              ? delivery.attempts
              : unattempted
                ? "none yet"
                : "not recorded"}
          </Fact>
        </div>
        <div className="space-y-1.5">
          <Fact label="Event">
            <span className="font-mono">{delivery.event}</span>
          </Fact>
          <Fact label="Queued">{absolute(delivery.created_at)}</Fact>
          {delivery.delivered_at ? (
            <Fact label="Delivered">{absolute(delivery.delivered_at)}</Fact>
          ) : null}
          {delivery.status === "pending" && delivery.next_attempt ? (
            <Fact label="Next attempt">{absolute(delivery.next_attempt)}</Fact>
          ) : null}
        </div>
      </div>

      <div className="mt-3">
        <div className="mb-1 flex items-center gap-2">
          <span className="text-dim">Response body</span>
          {body.length >= 512 ? (
            <span className="text-dim" title="The queue keeps the first 512 bytes of what your endpoint writes back.">
              first 512 bytes
            </span>
          ) : null}
        </div>
        {answered && body ? (
          <pre className="max-h-48 overflow-auto rounded border border-edge bg-ink px-2 py-1.5 font-mono text-[11px] leading-relaxed text-fg">
            {body}
          </pre>
        ) : (
          <span className="text-dim">
            {answered
              ? "Your endpoint answered with an empty body."
              : unattempted
                ? "Nothing to show until an attempt reaches your endpoint."
                : "This delivery finished before the queue started keeping responses."}
          </span>
        )}
      </div>
    </div>
  );
}

function DeliveryRow({
  envId,
  webhookId,
  delivery,
  now,
  onRetried,
  onError,
}: {
  envId: string;
  webhookId: string;
  delivery: WebhookDeliveryView;
  now: number | null;
  onRetried: (d: WebhookDeliveryView) => void;
  onError: (message: string) => void;
}) {
  const [sending, setSending] = useState(false);
  const [open, setOpen] = useState(false);
  // Set by a resend, cleared when the row settles or the watch gives up. A resend puts the row
  // back in the queue due now, so the answer arrives a couple of seconds later: without this the
  // button repaints the row as "pending, next attempt due now" and then nothing ever moves,
  // which reads exactly like a button that did nothing.
  const [watching, setWatching] = useState(false);

  async function resend() {
    if (sending) return;
    setSending(true);
    onError("");
    const res = await retryDeliveryAction(envId, webhookId, delivery.event);
    setSending(false);
    if (!res.ok) {
      onError(res.error);
      return;
    }
    onRetried(res.delivery);
    setWatching(true);
  }

  // The watch: read the one row until it stops being pending. The dispatcher ticks every two
  // seconds, so the common case is one or two reads; the ceiling exists because an endpoint that
  // is refusing us climbs a backoff ladder measured in minutes, and a panel left open must not
  // poll for the rest of the afternoon. Giving up is not a failure: the row keeps the attempt it
  // has, and the next attempt is on the queue whether anybody is looking or not.
  useEffect(() => {
    if (!watching) return;
    let live = true;
    let timer: ReturnType<typeof setTimeout>;
    let reads = 0;

    async function look() {
      const res = await loadDeliveryAction(envId, webhookId, delivery.event);
      if (!live) return;
      if (!res.ok) {
        // A read that fails says nothing about the delivery, so it stops the watch quietly
        // rather than painting the row red over a hiccup in this panel's own request.
        setWatching(false);
        return;
      }
      onRetried(res.delivery);
      if (res.delivery.status !== "pending" || (reads += 1) >= WATCH_READS) {
        setWatching(false);
        return;
      }
      timer = setTimeout(look, WATCH_EVERY_MS);
    }

    timer = setTimeout(look, WATCH_EVERY_MS);
    return () => {
      live = false;
      clearTimeout(timer);
    };
    // delivery.event is the identity of this row; onRetried is stable enough for this walk and
    // re-running the watch when the parent repaints would restart the ladder on every read.
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [watching, envId, webhookId, delivery.event]);

  // The status code, folded into the collapsed line: an endpoint answering 500 is the reason
  // somebody is on this screen, and making them open every row to find it would be the same
  // omission this panel just stopped making.
  const code = delivery.last_status;

  return (
    <li className="border-b border-edge/50 last:border-b-0">
      <div className="flex flex-wrap items-center gap-x-3 gap-y-1 px-4 py-2.5">
        <button
          type="button"
          onClick={() => setOpen((v) => !v)}
          aria-expanded={open}
          title={open ? "Hide the response" : "Show what your endpoint answered"}
          className="flex w-[6.5rem] shrink-0 items-center gap-1.5 text-left"
        >
          <span
            aria-hidden
            className={`text-dim transition-transform ${open ? "rotate-90" : ""}`}
          >
            &rsaquo;
          </span>
          <StatusBadge status={delivery.status} />
        </button>
        <span className="w-52 shrink-0 truncate font-mono text-xs text-fg">
          {delivery.type}
        </span>
        <CopyableId
          id={delivery.event}
          title={`Queued ${absolute(delivery.created_at)}.`}
        />
        <span className="ml-auto flex shrink-0 items-center gap-4 text-[11px] text-dim">
          <span className="w-16 text-right font-mono">
            {typeof code === "number" ? (code === 0 ? "no reply" : code) : ""}
          </span>
          <span className="w-20 text-right tabular-nums">
            {delivery.attempts === 1 ? "1 attempt" : `${delivery.attempts} attempts`}
          </span>
          <span className="w-52 text-right">
            {watching ? (
              <span title="Sent again. This row is being read back until the queue has an answer.">
                sent again, waiting
              </span>
            ) : (
              <Timing delivery={delivery} now={now} />
            )}
          </span>
          <span className="w-20 text-right">
            {watching ? (
              <span className="text-[11px] text-dim">watching</span>
            ) : (
              <button
                type="button"
                onClick={resend}
                disabled={sending}
                title={retryTitle(delivery.status)}
                className="whitespace-nowrap text-[11px] text-dim underline decoration-edge decoration-dotted underline-offset-2 hover:text-fg hover:decoration-dim disabled:opacity-50"
              >
                {sending ? "sending" : retryLabel(delivery.status)}
              </button>
            )}
          </span>
        </span>
      </div>
      {open ? <DeliveryDetail delivery={delivery} /> : null}
    </li>
  );
}

export function WebhookDeliveries({
  envId,
  webhookId,
  initial,
  initialCursor,
  error,
}: {
  envId: string;
  webhookId: string;
  initial: WebhookDeliveryView[];
  initialCursor?: string;
  error?: string;
}) {
  const now = useNow();
  const [status, setStatus] = useState<string>("");
  const [rows, setRows] = useState<WebhookDeliveryView[]>(initial);
  const [cursor, setCursor] = useState<string | undefined>(initialCursor);
  const [busy, setBusy] = useState(false);
  const [failure, setFailure] = useState<string | null>(error ?? null);

  // Changing the filter restarts the walk: the cursor belongs to the previous query's total
  // order and means nothing under a different one.
  async function filterBy(next: string) {
    if (next === status || busy) return;
    setStatus(next);
    setBusy(true);
    setFailure(null);
    const res = await loadDeliveriesAction(envId, webhookId, { status: next });
    setBusy(false);
    if (!res.ok) {
      setFailure(res.error);
      return;
    }
    setRows(res.data);
    setCursor(res.nextCursor);
  }

  async function loadMore() {
    if (!cursor || busy) return;
    setBusy(true);
    setFailure(null);
    const res = await loadDeliveriesAction(envId, webhookId, { status, cursor });
    setBusy(false);
    if (!res.ok) {
      setFailure(res.error);
      return;
    }
    setRows((prev) => [...prev, ...res.data]);
    setCursor(res.nextCursor);
  }

  // A resent row is repainted where it stands rather than by reloading the page: the walk the
  // reader is in the middle of (a filter, three pages deep) is theirs, and a status filter that
  // the row no longer matches is not this panel's business to enforce mid-read.
  function retried(next: WebhookDeliveryView) {
    setRows((prev) => prev.map((d) => (d.event === next.event ? next : d)));
  }

  const filters: { value: string; label: string }[] = [
    { value: "", label: "All" },
    ...DELIVERY_STATUSES.map((s) => ({ value: s, label: s })),
  ];

  return (
    <div className="border-t border-edge">
      <div className="flex flex-wrap items-center gap-2 px-4 py-2.5">
        <span className="text-xs font-medium text-fg">Deliveries</span>
        <span className="flex flex-wrap gap-1">
          {filters.map((f) => (
            <button
              key={f.value}
              type="button"
              onClick={() => filterBy(f.value)}
              disabled={busy}
              aria-pressed={status === f.value}
              className={`rounded border px-2 py-0.5 text-[11px] transition-colors disabled:opacity-50 ${
                status === f.value
                  ? "border-fg bg-fg text-ink"
                  : "border-edge bg-panel text-dim hover:border-dim"
              }`}
            >
              {f.label}
            </button>
          ))}
        </span>
        {busy ? <span className="text-[11px] text-dim">Loading...</span> : null}
      </div>

      {failure ? (
        <div className="px-4 pb-3 text-xs text-danger">{failure}</div>
      ) : rows.length === 0 ? (
        <div className="px-4 pb-3 text-xs text-dim">
          {status
            ? `No ${status} deliveries for this endpoint.`
            : "Nothing sent yet. Deliveries appear here as soon as an event this endpoint subscribes to happens."}
        </div>
      ) : (
        <>
          <ul className="border-t border-edge/50">
            {rows.map((d) => (
              <DeliveryRow
                key={d.event}
                envId={envId}
                webhookId={webhookId}
                delivery={d}
                now={now}
                onRetried={retried}
                onError={(message) => setFailure(message || null)}
              />
            ))}
          </ul>
          {cursor ? (
            <div className="px-4 py-2.5">
              <button
                type="button"
                className="btn px-3 py-1 text-xs"
                onClick={loadMore}
                disabled={busy}
              >
                {busy ? "Loading..." : "Load more"}
              </button>
            </div>
          ) : null}
        </>
      )}
    </div>
  );
}
