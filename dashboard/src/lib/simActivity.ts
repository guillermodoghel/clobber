// What the "Simulated activity" panel is allowed to say (CLO-109).
//
// The panel used to render one boolean under a sentence that claimed bots were
// trading in the environment. The boolean is only the FLEET's desired state:
// the `simulate_activity` column that clobbersim's -targets-url path polls
// (src/app/api/sim/targets/route.ts). An environment can be animated without
// it, and the demo tenant is: a static CLOBBERSIM_KEY on the cell box animates
// whatever environment that key belongs to, "toggle or no toggle"
// (cmd/clobbersim/main.go). Adopting such a tenant (CLO-105) therefore
// produced a panel reading Off over four markets that were visibly trading.
//
// So the panel carries two facts that are read from two places, the request
// and the traffic, and this module is the pure decision between them. No IO
// here: simActivity.test.ts drives it directly, the same split halts.ts and
// limits.ts use.
//
// The traffic reading is the environment's usage minutes, the same rows the
// overview screen draws, and they count every command the tenant sent, bots or
// not. Nothing here attributes traffic to the bots: the copy says "this
// environment is trading", never "the bots are trading", because the usage
// endpoint cannot tell a maker's quote from a customer's order.

import type { UsageRow } from "./usage.ts";

// clobbersim's -discover default: how often the fleet asks the dashboard which
// environments to animate, and so the floor on how long a request takes to
// become a quote.
export const FLEET_POLL_MS = 60_000;
// One poll plus animate()'s setup (currencies, two accounts, the faucet, the
// first requote). Past this, a request that produced no traffic is not slow,
// it is not being served.
export const FLEET_GRACE_MS = 5 * 60_000;
// How recent a command has to be for "this environment is trading" to be a
// statement about the present.
export const ACTIVE_WINDOW_MS = 10 * 60_000;

export interface ActivityReading {
  // Commands per second averaged over the minutes the control plane actually
  // wrote. Null when it wrote none: a cell that did not answer is not a tenant
  // that did nothing (controlplane/usage.go), so this never reads as 0.
  perSecond: number | null;
  // The most recent minute (RFC3339) that carried at least one command, or
  // null when no minute in the window did.
  lastActive: string | null;
  // The most recent minute the source wrote AT ALL, commands or not. This is
  // how fresh the source itself is, which is a different question from how
  // recently the tenant traded, and answering both with one field is what let
  // a deploy's stale minute stand in for a book that was moving (CLO-111).
  lastReading: string | null;
  // Which of the two sources answered. "usage" is the control plane's minute
  // rows, an hour of history; "metrics" is the cell's own counters sampled
  // over a second, the fallback the overview screen already falls back to when
  // usage has nothing. They are different measurements and the panel says
  // which one it is holding rather than blurring them into one sentence.
  source: "usage" | "metrics";
}

// readActivity collapses a window of usage minutes into the two numbers the
// panel needs. A minute with a row but zero commands is a reading (the cell
// answered, the tenant was idle); a minute with no row at all is a gap.
export function readActivity(rows: UsageRow[]): ActivityReading {
  let commands = 0;
  let minutes = 0;
  let lastActive: string | null = null;
  let lastActiveAt = -Infinity;
  let lastReading: string | null = null;
  let lastReadingAt = -Infinity;
  for (const row of rows) {
    const t = Date.parse(row.minute);
    if (Number.isNaN(t)) continue;
    minutes += 1;
    commands += row.commands;
    if (t > lastReadingAt) {
      lastReading = row.minute;
      lastReadingAt = t;
    }
    if (row.commands > 0 && t > lastActiveAt) {
      lastActive = row.minute;
      lastActiveAt = t;
    }
  }
  return {
    perSecond: minutes === 0 ? null : commands / (minutes * 60),
    lastActive,
    lastReading,
    source: "usage",
  };
}

// The fallback reading: the cell's own per tenant counters, sampled over a
// second (cp.ts's tenantMetrics). It carries no history, so a rate above zero
// is the only thing that can date it, and it dates it to now.
export function metricsReading(perSecond: number, now: Date): ActivityReading {
  return {
    perSecond,
    lastActive: perSecond > 0 ? now.toISOString() : null,
    lastReading: now.toISOString(),
    source: "metrics",
  };
}

export type SimStateKind =
  // The switch is on and the environment is trading.
  | "on_trading"
  // The switch was just turned on: the fleet has not polled yet.
  | "on_waiting"
  // The switch has been on for a while and nothing trades: the fleet is not
  // serving this environment.
  | "on_stalled"
  // The switch is off and the environment trades anyway: something outside the
  // fleet animates it. This is the demo tenant's state, and the reason the old
  // panel was a lie.
  | "off_trading"
  | "off_quiet"
  // The control plane did not answer. The switch is still knowable, the
  // traffic is not, and the panel says exactly that rather than assuming.
  | "unknown";

export interface SimState {
  kind: SimStateKind;
  perSecond: number | null;
  lastActive: string | null;
  // Which measurement the numbers above came from, null when neither source
  // answered.
  source: ActivityReading["source"] | null;
  // Milliseconds since the switch was turned on, null when it is off or when
  // the row predates simulate_activity_since (2026-09-02).
  requestedForMs: number | null;
}

function parseWhen(when: string | Date | null): number | null {
  if (when === null) return null;
  const t = when instanceof Date ? when.getTime() : Date.parse(when);
  return Number.isNaN(t) ? null : t;
}

// A healthy usage pipeline writes a minute every minute, so a reading whose
// newest row is older than this is not describing the present and the server
// side goes and samples the cell instead. Deliberately much tighter than
// ACTIVE_WINDOW_MS: on 2026-09-02 the demo tenant's newest usage row was five
// minutes old, written by a deploy, and it was recent enough to be believed
// and wrong enough to report 0.1 commands/s over a book doing 5.6 (CLO-110).
export const USAGE_FRESH_MS = 2 * 60_000;

// isUsageFresh asks about the SOURCE, not the tenant: did this reading's
// origin write anything recently. A tenant that has been idle all hour still
// has a fresh reading, as long as something wrote a minute for it.
export function isUsageFresh(reading: ActivityReading, now: Date): boolean {
  const t = parseWhen(reading.lastReading);
  return t !== null && now.getTime() - t <= USAGE_FRESH_MS;
}

// pickReading decides which of the two measurements gets to speak about the
// present (CLO-116). The cell's counters measure it directly, over a second,
// right now; the control plane's usage answers a different question, the shape
// of the last hour, and it has been wrong in three ways in one day: silent for
// hours, stale and believed, and finally fresh and false, when a blue-green
// deploy's migration wrote a five command minute for a tenant doing three
// hundred and forty (CLO-110). No freshness rule survives that last one, since
// the bad row is the newest one. So when the counters answered, they win, and
// usage keeps everything that IS about the hour: the sparkline, the refusal
// rate, the tiles.
//
// Except for one answer the counters cannot give: a zero. Their sample is 800
// ms wide, and a flow crowd paced at 30 actions a minute (CLO-286) leaves most
// such windows empty, so on 2026-09-27 the reservations demo's panel called a
// trading environment stalled on most renders. A silent sample says nothing
// about a slow tenant; when usage has seen commands inside ACTIVE_WINDOW_MS,
// usage speaks, and it says so in its own terms (an hour's average and the
// last command). A nonzero sample still always wins.
export function pickReading(
  metrics: ActivityReading | null,
  usage: ActivityReading | null,
  now: Date,
): ActivityReading | null {
  if (metrics === null) return usage;
  if (metrics.perSecond === 0 && usage !== null && isTradingNow(usage, now)) {
    return usage;
  }
  return metrics;
}

// isTradingNow is the other question: does this reading say the environment is
// trading at this moment, as opposed to having traded at some point in the
// window. simState asks it to pick the state.
export function isTradingNow(reading: ActivityReading, now: Date): boolean {
  const lastActiveMs = parseWhen(reading.lastActive);
  return lastActiveMs !== null && now.getTime() - lastActiveMs <= ACTIVE_WINDOW_MS;
}

export function simState(input: {
  enabled: boolean;
  // Null when the usage call failed. An empty reading is a different thing: it
  // means the control plane answered and had nothing to report.
  reading: ActivityReading | null;
  since: string | Date | null;
  now: Date;
}): SimState {
  const { enabled, reading, since, now } = input;
  const sinceMs = parseWhen(since);
  const requestedForMs =
    enabled && sinceMs !== null ? Math.max(0, now.getTime() - sinceMs) : null;

  if (reading === null) {
    return {
      kind: "unknown",
      perSecond: null,
      lastActive: null,
      source: null,
      requestedForMs,
    };
  }

  const trading = isTradingNow(reading, now);

  let kind: SimStateKind;
  if (enabled && trading) {
    kind = "on_trading";
  } else if (enabled) {
    // A row with no timestamp was turned on before the column existed, which
    // makes it old, not fresh: waiting is only claimed when the clock says so.
    kind =
      requestedForMs !== null && requestedForMs < FLEET_GRACE_MS
        ? "on_waiting"
        : "on_stalled";
  } else {
    kind = trading ? "off_trading" : "off_quiet";
  }

  return {
    kind,
    perSecond: reading.perSecond,
    lastActive: reading.lastActive,
    source: reading.source,
    requestedForMs,
  };
}

// agoLabel renders a past instant as the panel says it out loud. Coarse on
// purpose: the panel is a status line, not a clock.
export function agoLabel(when: string | Date | null, now: Date): string {
  const t = parseWhen(when);
  if (t === null) return "at an unknown time";
  return elapsedLabel(now.getTime() - t);
}

// elapsedLabel is agoLabel's other half, for the durations the panel already
// holds as a number (how long a request has been outstanding).
export function elapsedLabel(ms: number): string {
  if (ms < 45_000) return "just now";
  const minutes = Math.round(ms / 60_000);
  if (minutes <= 1) return "a minute ago";
  if (minutes < 60) return `${minutes} minutes ago`;
  const hours = Math.round(minutes / 60);
  if (hours === 1) return "an hour ago";
  if (hours < 24) return `${hours} hours ago`;
  const days = Math.round(hours / 24);
  return days === 1 ? "a day ago" : `${days} days ago`;
}

// rateLabel: commands per second, one decimal, or the honest absence of a
// reading. Never "0/s" for a window nobody measured.
export function rateLabel(perSecond: number | null): string {
  if (perSecond === null || !Number.isFinite(perSecond)) return "no reading";
  return `${perSecond.toFixed(1)} commands/s`;
}

// How loud the line is. "warn" is for something asked for that is not
// happening; "notice" is for a true statement the panel simply did not use to
// make (an environment animated from outside the fleet is normal for the demo
// tenant, so it is not painted as a failure).
export type SimTone = "live" | "pending" | "notice" | "warn" | "quiet";

export interface SimDescription {
  tone: SimTone;
  // The one line under the panel's title: what is true right now.
  text: string;
}

// describeSimState is the copy itself, kept here rather than in the component
// so that the sentences are unit tested: this whole card exists because a
// sentence in a component claimed something nothing checked.
export function describeSimState(state: SimState, now: Date): SimDescription {
  const rate = rateLabel(state.perSecond);
  // What the number IS, said in the terms of whichever source produced it: an
  // hour's average with a last command behind it, or a sample of the cell's
  // counters taken as the page rendered.
  const measured =
    state.source === "metrics"
      ? `${rate} measured now`
      : `${rate} on average over the last hour, last command ${agoLabel(
          state.lastActive,
          now,
        )}`;
  // And the same honesty when the number is an absence: a second of counters
  // cannot say anything about the last hour, so it does not claim to.
  const nothing =
    state.source === "metrics"
      ? "nothing is trading here at this moment"
      : "nothing has traded here in the last hour";
  switch (state.kind) {
    case "on_trading":
      return { tone: "live", text: `On, and trading: ${measured}.` };
    case "on_waiting":
      return {
        tone: "pending",
        text: `Requested ${elapsedLabel(
          state.requestedForMs ?? 0,
        )}. The fleet polls every minute and its bots need a moment to fund themselves, so nothing has traded yet.`,
      };
    case "on_stalled":
      return {
        tone: "warn",
        text: `On, but ${nothing}. The fleet is not picking this environment up: check that its management key still works and that the bot runner is up.`,
      };
    case "off_trading":
      return {
        tone: "notice",
        text: `Off, and trading anyway: ${measured}. Something outside the fleet is animating this environment, most likely a clobbersim started on the cell with its own key.`,
      };
    case "off_quiet":
      return {
        tone: "quiet",
        text: `Off. ${nothing.charAt(0).toUpperCase()}${nothing.slice(1)}.`,
      };
    case "unknown":
      return {
        tone: "quiet",
        text: "Neither the control plane's usage nor the cell's counters answered, so this panel can show what was requested but not what is actually trading.",
      };
  }
}

// Turning the fleet on for an environment that already trades without it is
// not a no-op: the cell box runs both paths at once (a static CLOBBERSIM_KEY
// and the targets listing), so the fleet's pair joins the pair that is already
// there, on the same tenant, doubling its request rate. The panel asks first.
export function needsDoubleBotsWarning(state: SimState, turningOn: boolean): boolean {
  return turningOn && state.kind === "off_trading";
}
