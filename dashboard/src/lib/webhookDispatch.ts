// What the status page can honestly say about webhook delivery, kept free of imports (like
// recovery.ts, limits.ts and halts.ts) so webhookDispatch.test.ts can exercise it directly under
// node --test: the moment this file imports @/lib/newrelic it inherits server-only and the path
// alias, and neither survives outside Next.
//
// Reading is the structural shape of newrelic.ts's MetricReading, not the type itself, for the
// same reason.
export interface Reading {
  value: number;
  windowS: number;
}

// The cell's own reading of its delivery queue. The per tenant series next to these (queue depth,
// give-ups) cannot answer for a healthy cell: they are rendered from maps that are empty when
// nothing is queued and nothing was abandoned, so they publish no samples and a row reading them
// is pinned to "no reading" forever. That is what the old webhook row did (CLO-203, CLO-204), and
// it is why the cell publishes a summary of its own.
//
// The backlog is deliberately NOT here. A queue depth on a status page is a number about the
// customer's endpoint being down, dressed up as a number about us: the queue is durable, the
// retry window is long, and a delivery sitting in it is the contract working. What this page
// answers is whether delivery is running, which is the deadman, plus what it has actually done.
export interface WebhookDispatch {
  // ageS is the widest gap in the window between a completed pass and the moment the reading was
  // taken: the deadman. The dispatcher ticks every two seconds, so on a live cell this stays at a
  // couple of seconds however quiet the queue is, and it is the only reading that separates
  // "nothing to deliver" from "the dispatcher stopped".
  ageS: number;
  // delivered and gaveUp are monotone counts since the cell's process started, absent on a build
  // that does not publish them yet. A give-up is a customer who never heard about an event.
  delivered: number | null;
  gaveUp: number | null;
  windowS: number;
}

export function webhookDispatch(m: Record<string, Reading | undefined>): WebhookDispatch | null {
  const age = m.webhook_dispatch_age_seconds;
  // No deadman, no row. A cell with no webhook root configured publishes nothing here, which is
  // the documented 501 surface: a system that is not serving yet is not listed, the same rule
  // that took the engine's row off this page.
  if (!age) return null;
  return {
    ageS: age.value,
    delivered: m.webhook_delivered ? Math.round(m.webhook_delivered.value) : null,
    gaveUp: m.webhook_gave_up ? Math.round(m.webhook_gave_up.value) : null,
    windowS: age.windowS,
  };
}

// A pass every two seconds, a metrics push every sixty, so the widest deadman reading a healthy
// cell produces is a couple of seconds. Thirty missed passes is not a slow tick, it is a
// dispatcher that stopped.
export const DISPATCH_STALE_S = 60;

// The state of webhook DELIVERY, which is a claim about this cell and not about the endpoints it
// posts to. Only the deadman moves it. A give-up is dominated by the customer's own endpoint
// being down (it is what the contract promises at the end of the retry window), so publishing it
// as a degraded system would put our page in the red for somebody else's server, and keep it
// there: it is a monotone count that only a restart clears. It belongs in the sentence, not in
// the light.
export function dispatchState(d: WebhookDispatch): "operational" | "degraded" {
  return d.ageS > DISPATCH_STALE_S ? "degraded" : "operational";
}
