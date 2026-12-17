// The pace of an environment's simulated activity (CLO-284): how often the
// fleet's taker crosses the spread, per open market, from a few times a second
// to once a day. Stored per environment (environments.sim_rate, arrivals per
// second per market, null meaning the fleet's own default) and applied by
// clobbersim without a restart: cmd/clobbersim/pace.go is the other half.
//
// The mode (CLO-286, environments.sim_mode) changes what the same number
// counts. In maker_taker (null, the default) it is taker arrivals per market;
// in flow, a crowd of traders acting against the book the environment already
// has, it is ACTIONS across the whole environment, spread over its markets,
// and the panel reads it per minute. Same column, same bounds, same unit on
// the wire (per second), so the fleet's clamp is one clamp.
// cmd/clobbersim/flow.go is the other half.
//
// Pure and free of imports so node:test drives it.

// clobbersim's -taker-rate default, and so what a null column means. Also
// its -flow-rate default: 30 actions a minute across a flow environment.
export const DEFAULT_SIM_RATE = 0.5;
export const MIN_SIM_RATE = 1 / 86400; // once a day
export const MAX_SIM_RATE = 3; // the fleet spends 8 requests a second per environment

export type SimMode = "maker_taker" | "flow";
export const SIM_MODES: SimMode[] = ["maker_taker", "flow"];

export const MODE_LABELS: Record<SimMode, string> = {
  maker_taker: "Maker and taker bots",
  flow: "Traders against your own book",
};

// parseSimMode reads the column: null, and anything this build does not know,
// is maker_taker, which is what the fleet does with an absent mode.
export function parseSimMode(v: unknown): SimMode {
  return v === "flow" ? "flow" : "maker_taker";
}

// isSimMode is the action's guard on what a caller may store.
export function isSimMode(v: unknown): v is SimMode {
  return v === "maker_taker" || v === "flow";
}

// SimTarget is one entry of GET /api/sim/targets. rate and mode are present
// only when the environment set them, so an environment that never touched
// either is the same {env, key} it always was, and an older clobbersim that
// ignores mode keeps working.
export interface SimTarget {
  env: string;
  key: string;
  rate?: number;
  mode?: SimMode;
}

export function simTarget(
  env: string,
  key: string,
  rate: number | null,
  mode: string | null,
): SimTarget {
  return {
    env,
    key,
    ...(rate ? { rate } : {}),
    ...(parseSimMode(mode) === "flow" ? { mode: "flow" as const } : {}),
  };
}

export type RateUnit ="second" | "minute" | "hour" | "day";
export const UNIT_SECONDS: Record<RateUnit, number> = { second: 1, minute: 60, hour: 3600, day: 86400 };
export const UNITS: RateUnit[] = ["second", "minute", "hour", "day"];
// A flow environment is read per minute: "actions a second" across a whole
// environment is a number nobody pictures.
export const FLOW_UNITS: RateUnit[] = ["minute", "hour", "day"];

export function unitsFor(mode: SimMode): RateUnit[] {
  return mode === "flow" ? FLOW_UNITS : UNITS;
}

export interface RatePreset {
  label: string;
  rate: number;
}

export const RATE_PRESETS: RatePreset[] = [
  { label: "3 a second", rate: 3 },
  { label: "1 a second", rate: 1 },
  { label: "1 every 2 s (default)", rate: DEFAULT_SIM_RATE },
  { label: "10 a minute", rate: 10 / 60 },
  { label: "1 a minute", rate: 1 / 60 },
  { label: "10 an hour", rate: 10 / 3600 },
  { label: "1 an hour", rate: 1 / 3600 },
  { label: "6 a day", rate: 6 / 86400 },
  { label: "1 a day", rate: 1 / 86400 },
];

export const FLOW_RATE_PRESETS: RatePreset[] = [
  { label: "180 a minute", rate: 3 },
  { label: "60 a minute", rate: 1 },
  { label: "30 a minute (default)", rate: DEFAULT_SIM_RATE },
  { label: "10 a minute", rate: 10 / 60 },
  { label: "1 a minute", rate: 1 / 60 },
  { label: "10 an hour", rate: 10 / 3600 },
  { label: "1 an hour", rate: 1 / 3600 },
  { label: "6 a day", rate: 6 / 86400 },
  { label: "1 a day", rate: 1 / 86400 },
];

export function presetsFor(mode: SimMode): RatePreset[] {
  return mode === "flow" ? FLOW_RATE_PRESETS : RATE_PRESETS;
}

export function toRate(n: number, unit: RateUnit): number {
  return n / UNIT_SECONDS[unit];
}

// asCount picks the unit that reads as a whole-ish number of events: the
// largest rate unit (the first of `units`) in which there is at least one.
export function asCount(
  rate: number,
  units: RateUnit[] = UNITS,
): { n: number; unit: RateUnit } {
  for (const unit of units) {
    const n = rate * UNIT_SECONDS[unit];
    if (n >= 1 - 1e-9) return { n: Math.round(n * 100) / 100, unit };
  }
  return { n: Math.round(rate * 86400 * 100) / 100, unit: "day" };
}

export function describeRate(rate: number | null, mode: SimMode = "maker_taker"): string {
  const r = rate ?? DEFAULT_SIM_RATE;
  const { n, unit } = asCount(r, unitsFor(mode));
  const count = Number.isInteger(n) ? String(n) : n.toFixed(2).replace(/\.?0+$/, "");
  const per = unit === "hour" ? "an hour" : `a ${unit}`;
  if (mode === "flow") {
    return `${count} ${n === 1 ? "action" : "actions"} ${per} across the environment`;
  }
  return `${count} a ${unit} per market`;
}

export function validateRate(rate: number, mode: SimMode = "maker_taker"): string | null {
  if (!Number.isFinite(rate) || rate <= 0) return "The pace has to be a positive number.";
  const scope = mode === "flow" ? "across the environment" : "per market";
  // A hair of tolerance, so "1 a day" typed as a count is not refused by float noise.
  if (rate < MIN_SIM_RATE * (1 - 1e-9)) return `The slowest pace is once a day ${scope}.`;
  if (rate > MAX_SIM_RATE * (1 + 1e-9)) {
    return mode === "flow"
      ? `The fastest pace is ${MAX_SIM_RATE * 60} a minute ${scope}.`
      : `The fastest pace is ${MAX_SIM_RATE} a second ${scope}.`;
  }
  return null;
}

// What a pace costs the engine, roughly, in commands a second: the number the
// overview's Commands/s tile will read once the fleet is on. An estimate from
// the fleet's own arithmetic (cmd/clobbersim/pace.go and the budget table in
// deploy/sandbox/clobbersim.service), not a measurement, so the panel prints it
// with a "~". Reads (the taker's book, the wallets, discovery) are requests but
// not commands, and a batch is one request but a command per order.
//
// maker_taker, per open market: the taker places one order per arrival, and
// the maker requotes every 2 s at the default pace or faster, stretched in
// proportion below it (never slower than every 15 minutes); a requote is one
// cancel_all plus a ladder of up to 5 levels a side. The fleet's request
// budget, 8 a second per environment, is shared by every market, so past a
// handful of markets the budget, not the pace, sets the rate.
//
// flow: one order or one cancel per action, across the whole environment.
export const FLEET_REQUESTS_PER_SECOND = 8;
const REQUOTE_BASE_S = 2;
const REQUOTE_MAX_S = 15 * 60;
const LADDER_ORDERS = 2 * 5;
// Wallet, faucet and discovery reads, which the budget pays before any market.
const FLEET_OVERHEAD_RPS = 0.76;

export interface CommandEstimate {
  // Across the environment; null when the market count is unknown and the
  // mode needs it.
  perSecond: number | null;
  // maker_taker only: what one market costs on its own.
  perMarket: number | null;
  // The fleet's request budget, not the pace, is what binds.
  budgetBound: boolean;
}

export function estimateCommands(
  rate: number | null,
  mode: SimMode,
  markets: number | null,
): CommandEstimate {
  const r = rate ?? DEFAULT_SIM_RATE;
  if (mode === "flow") {
    return { perSecond: r, perMarket: null, budgetBound: false };
  }
  const requoteS =
    r >= DEFAULT_SIM_RATE
      ? REQUOTE_BASE_S
      : Math.min(REQUOTE_MAX_S, (REQUOTE_BASE_S * DEFAULT_SIM_RATE) / r);
  const requotes = 1 / requoteS;
  const perMarket = r + requotes * (1 + LADDER_ORDERS);
  if (markets === null) {
    return { perSecond: null, perMarket, budgetBound: false };
  }
  if (markets <= 0) return { perSecond: 0, perMarket, budgetBound: false };
  // Requests per market: the taker reads the book and places (2), a requote
  // is a cancel_all and one batch (2).
  const wanted = markets * (2 * r + 2 * requotes);
  const room = FLEET_REQUESTS_PER_SECOND - FLEET_OVERHEAD_RPS;
  const scale = wanted > room ? room / wanted : 1;
  return {
    perSecond: markets * perMarket * scale,
    perMarket,
    budgetBound: scale < 1,
  };
}

// commandsLabel: "~18 commands/s", with one decimal under ten and a floor
// that does not round a slow pace to a flat zero.
export function commandsLabel(perSecond: number): string {
  if (perSecond <= 0) return "0 commands/s";
  if (perSecond < 0.01) return "under 0.01 commands/s";
  const n =
    perSecond >= 10
      ? String(Math.round(perSecond))
      : perSecond >= 1
        ? perSecond.toFixed(1).replace(/\.0$/, "")
        : perSecond.toFixed(2).replace(/0$/, "");
  return `~${n} commands/s`;
}
