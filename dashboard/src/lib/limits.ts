// Pure mapping from the cell admin API's limits shape to the environment
// overview's view model, plus preset validation. No server-only import here
// on purpose (unlike cell.ts): this is exercised directly by limits.test.ts
// (node:test), the same reason members.ts stays free of it.
//
// gateway/admin.go's setLimits accepts a preset name but its response (and
// GET /admin/v1/tenants) only ever echoes the four numbers back, never the
// name. So "which preset is this tenant on" is answered here, by comparing
// the numbers against the named presets mirrored from engine/limits.go. A
// tenant whose numbers match none of them (an explicit, hand-set cap, or the
// all-zero "no cap" of a tenant that predates limits) reads as "custom", and
// the caps table prints "no cap" per row where the cap is zero.
//
// These numbers are a MIRROR, and a mirror that lags is worse than no mirror:
// between the 2026-09-06 ladder change and 2026-09-14 this table still held
// the pre-change values, so the picker's labels promised caps the engine did
// not apply and every live tenant read back as "custom". engine/limits.go is
// the authority; limits.test.ts pins these against it.

// The current ladder (2026-09-06): Sandbox, Basic, Pro. The engine still
// accepts "production" and "dedicated" forever as aliases (engine/limits.go,
// PresetLegacyBasic / PresetLegacyPro), but nothing here emits them: a name
// that means one thing on the price sheet and another in a picker is how the
// labels came to lie in the first place.
export const LIMIT_PRESETS = ["sandbox", "basic", "pro"] as const;
export type LimitPreset = (typeof LIMIT_PRESETS)[number];

export function isLimitPreset(value: unknown): value is LimitPreset {
  return (
    typeof value === "string" &&
    (LIMIT_PRESETS as readonly string[]).includes(value)
  );
}

// The wire shape both GET /admin/v1/tenants (per row, as `limits`) and PUT
// .../limits (as `limits` on the response) use.
export interface RawLimits {
  max_markets: number;
  max_accounts: number;
  max_open_orders: number;
  max_open_orders_per_market: number;
}

export interface LimitsViewModel {
  maxMarkets: number;
  maxAccounts: number;
  maxOpenOrders: number;
  maxOpenOrdersPerMarket: number;
  // "custom" when the four numbers match none of the three named presets.
  preset: LimitPreset | "custom";
}

// Mirrors engine/limits.go's LimitsSandbox / LimitsBasic / LimitsPro, which
// carry the derivation (each plan's box, a quarter of its RSS ceiling for the
// book). Pro is a real ceiling, not the empty Limits it held while the plan
// was called Dedicated: a plan with no cap has no circuit breaker.
const PRESET_VALUES: Record<LimitPreset, RawLimits> = {
  sandbox: {
    max_markets: 20,
    max_accounts: 1_000,
    max_open_orders: 5_000,
    max_open_orders_per_market: 2_000,
  },
  basic: {
    max_markets: 1_000,
    max_accounts: 250_000,
    max_open_orders: 500_000,
    max_open_orders_per_market: 250_000,
  },
  pro: {
    max_markets: 8_000,
    max_accounts: 2_000_000,
    max_open_orders: 4_000_000,
    max_open_orders_per_market: 2_000_000,
  },
};

// Exported for limits.test.ts's drift test only: it is the mirror itself, and
// the test's whole job is to compare it against engine/limits.go. Nothing in
// the app reads it directly (the app asks limitsToViewModel).
export const PRESET_VALUES_FOR_TEST = PRESET_VALUES;

function samePreset(raw: RawLimits, preset: RawLimits): boolean {
  return (
    raw.max_markets === preset.max_markets &&
    raw.max_accounts === preset.max_accounts &&
    raw.max_open_orders === preset.max_open_orders &&
    raw.max_open_orders_per_market === preset.max_open_orders_per_market
  );
}

export function limitsToViewModel(raw: RawLimits): LimitsViewModel {
  let preset: LimitPreset | "custom" = "custom";
  for (const name of LIMIT_PRESETS) {
    if (samePreset(raw, PRESET_VALUES[name])) {
      preset = name;
      break;
    }
  }
  return {
    maxMarkets: raw.max_markets,
    maxAccounts: raw.max_accounts,
    maxOpenOrders: raw.max_open_orders,
    maxOpenOrdersPerMarket: raw.max_open_orders_per_market,
    preset,
  };
}

// capsSummary is the four numbers on one line, for the operator's tenants
// table (CLO-281), where the preset NAME is the cell and the numbers are what
// it means. Zero reads as "no cap", the same reading planUseLabel gives it:
// engine/limits.go takes its zero value as unlimited.
export function capsSummary(raw: RawLimits): string {
  const n = (v: number) => (v > 0 ? v.toLocaleString() : "no cap");
  return [
    `markets ${n(raw.max_markets)}`,
    `accounts ${n(raw.max_accounts)}`,
    `open orders ${n(raw.max_open_orders)}`,
    `per market ${n(raw.max_open_orders_per_market)}`,
  ].join(", ");
}

// --- The plan summary the Trading panel shows beside the rate (CLO-123) ---
//
// "3.8 commands/s" is a number with no denominator. The caps are already on
// the screen, in the table further down, so this is the glance version: what
// each cap holds, out of what, and how close that is. Pure, so limits.test.ts
// drives it; the page only renders what comes back.

export interface PlanUseRow {
  label: string;
  // Null when nothing could be read for that cap: the row says so rather than
  // showing a zero nobody measured.
  used: number | null;
  // The cap itself. Zero is engine/limits.go's "no cap" (it reads its zero
  // value as unlimited), so it is never a divisor. No plan is zero any more;
  // a tenant that predates limits still can be.
  limit: number;
  // used/limit as a fraction, null when either half is missing or the cap is
  // unlimited.
  fraction: number | null;
}

export interface PlanSummary {
  preset: LimitsViewModel["preset"];
  rows: PlanUseRow[];
}

export function planSummary(
  raw: RawLimits,
  used: {
    openOrders: number | null;
    markets: number | null;
    accounts: number | null;
  },
): PlanSummary {
  const row = (label: string, u: number | null, limit: number): PlanUseRow => ({
    label,
    used: u,
    limit,
    fraction:
      u === null || !Number.isFinite(u) || !Number.isFinite(limit) || limit <= 0
        ? null
        : u / limit,
  });
  return {
    preset: limitsToViewModel(raw).preset,
    rows: [
      row("Open orders", used.openOrders, raw.max_open_orders),
      row("Markets", used.markets, raw.max_markets),
      row("Accounts", used.accounts, raw.max_accounts),
    ],
  };
}

// planUseLabel is the one string per row: "8 / 50,000 (0%)", or the honest
// absence of either half. Percentages round to whole numbers except under one
// percent, where "0%" would hide the difference between empty and nearly so.
export function planUseLabel(row: PlanUseRow): string {
  const used = row.used === null ? "no reading" : row.used.toLocaleString();
  if (row.limit <= 0) return `${used} / no cap`;
  const limit = row.limit.toLocaleString();
  if (row.fraction === null) return `${used} / ${limit}`;
  const pct = row.fraction * 100;
  const shown = pct > 0 && pct < 1 ? "<1%" : `${Math.round(pct)}%`;
  return `${used} / ${limit} (${shown})`;
}
