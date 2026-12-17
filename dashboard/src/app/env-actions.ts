"use server";

import { revalidatePath } from "next/cache";
import {
  MODE_LABELS,
  describeRate,
  isSimMode,
  parseSimMode,
  validateRate,
} from "@/lib/simRate";
import { auth } from "@/auth";
import { db } from "@/lib/db";
import {
  createAccount,
  createCurrency,
  createMarket,
  creditAccount,
  describeApiError,
  getCandles,
  patchMarketStatus,
  resolveMarket,
  type Candle,
  type CreateMarketBody,
} from "@/lib/api";
import { setTenantLimits } from "@/lib/cp";
import {
  loadEnvironment,
  requireManagementKey,
  type EnvironmentRow,
} from "@/lib/environments";
import { isLimitPreset, LIMIT_PRESETS } from "@/lib/limits";
import {
  simActivitySnapshot,
  type SimActivitySnapshot,
} from "@/lib/simActivityRead";
import {
  tradingPanelSnapshot,
  type TradingPanelSnapshot,
} from "@/lib/tradingPanelRead";
import { isStaff } from "@/lib/staff";
import type { ActionResult } from "@/lib/types";

// Every management action here calls the PUBLIC documented API with the
// environment's stored management key, server-side only. The key never crosses
// to the client, and an API refusal is handed back with the code, message,
// param and request id the API wrote.

type EnvKey =
  | { ok: true; env: EnvironmentRow; secret: string }
  | { ok: false; error: string };

async function envKey(envId: string): Promise<EnvKey> {
  const found = await loadEnvironment(envId);
  if (!found.ok) {
    if (found.notFound) return { ok: false, error: "Unknown environment." };
    return { ok: false, error: found.error };
  }
  const key = requireManagementKey(found.env);
  if (!key.ok) {
    return { ok: false, error: key.error ?? "Management key unavailable." };
  }
  return { ok: true, env: found.env, secret: key.secret };
}

function field(formData: FormData, name: string): string {
  return String(formData.get(name) ?? "").trim();
}

function optional(formData: FormData, name: string): string | undefined {
  const value = field(formData, name);
  return value === "" ? undefined : value;
}

// optionalInt parses a bps field: absent means "let the API default it", a
// non-number is the user's mistake and is refused before any call.
function optionalInt(
  formData: FormData,
  name: string,
): { ok: true; value?: number } | { ok: false; error: string } {
  const raw = field(formData, name);
  if (raw === "") return { ok: true };
  const value = Number(raw);
  if (!Number.isInteger(value)) {
    return { ok: false, error: `${name} must be a whole number.` };
  }
  return { ok: true, value };
}

export async function createCurrencyAction(
  _prev: ActionResult | null,
  formData: FormData,
): Promise<ActionResult> {
  const envId = field(formData, "envId");
  const key = await envKey(envId);
  if (!key.ok) return { ok: false, error: key.error };

  const code = field(formData, "code").toUpperCase();
  if (!code) return { ok: false, error: "Give the currency a code." };
  const scaleRaw = field(formData, "scale");
  const scale = Number(scaleRaw);
  if (scaleRaw === "" || !Number.isInteger(scale)) {
    return { ok: false, error: "Scale must be a whole number between 0 and 8." };
  }

  try {
    const currency = await createCurrency(key.secret, {
      code,
      scale,
      name: optional(formData, "name"),
    });
    revalidatePath(`/dashboard/env/${envId}/currencies`);
    return {
      ok: true,
      message: `Currency ${currency.code} configured with scale ${currency.scale}.`,
    };
  } catch (err) {
    return { ok: false, error: describeApiError(err) };
  }
}

export async function createMarketAction(
  _prev: ActionResult | null,
  formData: FormData,
): Promise<ActionResult> {
  const envId = field(formData, "envId");
  const key = await envKey(envId);
  if (!key.ok) return { ok: false, error: key.error };

  const symbol = field(formData, "symbol");
  const kind = field(formData, "kind");
  const tickSize = field(formData, "tick_size");
  const settlement = field(formData, "settlement_currency");
  if (!symbol) return { ok: false, error: "Give the market a symbol." };
  if (!kind) return { ok: false, error: "Pick a market kind." };
  if (!tickSize) return { ok: false, error: "Give the market a tick size." };
  if (!settlement) {
    return { ok: false, error: "Pick a settlement currency." };
  }

  const maker = optionalInt(formData, "maker_fee_bps");
  if (!maker.ok) return { ok: false, error: maker.error };
  const taker = optionalInt(formData, "taker_fee_bps");
  if (!taker.ok) return { ok: false, error: taker.error };

  // closes_at is deliberately absent: the cell answers 501 for it today, so
  // offering the field would only produce a refusal.
  const body: CreateMarketBody = {
    symbol,
    kind,
    tick_size: tickSize,
    settlement_currency: settlement,
    base_currency: optional(formData, "base_currency"),
    lot_size: optional(formData, "lot_size"),
    min_price: optional(formData, "min_price"),
    max_price: optional(formData, "max_price"),
    maker_fee_bps: maker.value,
    taker_fee_bps: taker.value,
  };

  try {
    const market = await createMarket(key.secret, body);
    revalidatePath(`/dashboard/env/${envId}/markets`);
    return {
      ok: true,
      message: `Market ${market.symbol} created, status ${market.status}.`,
    };
  } catch (err) {
    return { ok: false, error: describeApiError(err) };
  }
}

const MARKET_STATUSES = ["open", "halted", "closed"] as const;
type MarketStatus = (typeof MARKET_STATUSES)[number];

// halt, resume and close are all one PATCH of the status field.
export async function setMarketStatusAction(
  envId: string,
  symbol: string,
  status: string,
): Promise<ActionResult> {
  const key = await envKey(envId);
  if (!key.ok) return { ok: false, error: key.error };
  if (!MARKET_STATUSES.includes(status as MarketStatus)) {
    return { ok: false, error: "Status must be open, halted or closed." };
  }

  try {
    const market = await patchMarketStatus(key.secret, symbol, status);
    revalidatePath(`/dashboard/env/${envId}/markets`);
    return { ok: true, message: `${market.symbol} is now ${market.status}.` };
  } catch (err) {
    return { ok: false, error: describeApiError(err) };
  }
}

export async function resolveMarketAction(
  _prev: ActionResult | null,
  formData: FormData,
): Promise<ActionResult> {
  const envId = field(formData, "envId");
  const key = await envKey(envId);
  if (!key.ok) return { ok: false, error: key.error };

  const symbol = field(formData, "symbol");
  const confirm = field(formData, "confirm");
  if (confirm !== symbol) {
    return {
      ok: false,
      error: `Type the symbol exactly (${symbol}) to confirm the resolution.`,
    };
  }
  const outcome = field(formData, "outcome");
  const scalarValue = field(formData, "scalar_value");
  const finalOutcome = outcome === "value" ? scalarValue : outcome;
  if (!finalOutcome) {
    return {
      ok: false,
      error:
        "Pick an outcome: yes, no, void, or a decimal value for a scalar market.",
    };
  }

  try {
    const market = await resolveMarket(key.secret, symbol, {
      outcome: finalOutcome,
    });
    revalidatePath(`/dashboard/env/${envId}/markets`);
    return {
      ok: true,
      message: `${market.symbol} resolved (${finalOutcome}), status ${market.status}.`,
    };
  } catch (err) {
    return { ok: false, error: describeApiError(err) };
  }
}

const CANDLE_INTERVALS = ["1m", "5m", "1h", "1d"] as const;

// The chart's history, fetched server-side with the management key: the
// browser holds only the publishable key, and REST refuses that shape by
// construction, so interval switches round-trip through this action.
export async function fetchCandlesAction(
  envId: string,
  symbol: string,
  interval: string,
): Promise<{ ok: true; candles: Candle[] } | { ok: false; error: string }> {
  const key = await envKey(envId);
  if (!key.ok) return { ok: false, error: key.error };
  if (!CANDLE_INTERVALS.includes(interval as (typeof CANDLE_INTERVALS)[number])) {
    return { ok: false, error: "Interval must be 1m, 5m, 1h or 1d." };
  }
  try {
    const resp = await getCandles(key.secret, symbol, interval);
    return { ok: true, candles: resp.candles };
  } catch (err) {
    return { ok: false, error: describeApiError(err) };
  }
}

// The sandbox bots toggle: a REQUEST the fleet polls, not a reading of what is
// trading (CLO-109). Sandbox environments only; production never simulates.
// The timestamp is written with it, because "on since 40 seconds ago" and "on
// since yesterday and still silent" are the two things the panel has to tell
// apart.
export async function setSimulateActivityAction(
  envId: string,
  enabled: boolean,
): Promise<ActionResult> {
  const found = await loadEnvironment(envId);
  if (!found.ok) {
    return {
      ok: false,
      error: found.notFound ? "Unknown environment." : found.error,
    };
  }
  if (found.env.kind !== "sandbox") {
    return { ok: false, error: "Only sandbox environments simulate activity." };
  }
  try {
    const sql = await db();
    await sql`
      update environments
      set simulate_activity = ${enabled},
          simulate_activity_since = ${enabled ? new Date() : null}
      where id = ${envId}
    `;
  } catch (err) {
    const detail = err instanceof Error ? err.message : String(err);
    return { ok: false, error: `Could not save the toggle: ${detail}` };
  }
  // Both the Simulated activity tab (the toggle itself) and the root Overview (the trading
  // headline, CLO-114, built from the same reading) show this state.
  revalidatePath(`/dashboard/env/${envId}/activity`);
  revalidatePath(`/dashboard/env/${envId}`);
  return {
    ok: true,
    message: enabled
      ? "Requested. The fleet polls every minute, so the first quotes take a moment."
      : "Off. The fleet stops its bots on its next poll and cancels their resting orders.",
  };
}

// The pace of the simulated activity (CLO-284): taker arrivals per second per
// market, from a few a second to one a day. Like the switch it is a request the
// fleet reads on its next poll, and it can be set while the switch is off, so
// turning it on starts at the pace already chosen.
export async function setSimRateAction(
  envId: string,
  rate: number,
): Promise<ActionResult> {
  const found = await loadEnvironment(envId);
  if (!found.ok) {
    return {
      ok: false,
      error: found.notFound ? "Unknown environment." : found.error,
    };
  }
  if (found.env.kind !== "sandbox") {
    return { ok: false, error: "Only sandbox environments simulate activity." };
  }
  const mode = parseSimMode(found.env.sim_mode);
  const bad = validateRate(rate, mode);
  if (bad) return { ok: false, error: bad };
  try {
    const sql = await db();
    await sql`update environments set sim_rate = ${rate} where id = ${envId}`;
  } catch (err) {
    const detail = err instanceof Error ? err.message : String(err);
    return { ok: false, error: `Could not save the pace: ${detail}` };
  }
  revalidatePath(`/dashboard/env/${envId}/activity`);
  return {
    ok: true,
    message: `Pace set to ${describeRate(rate, mode)}. The fleet picks it up on its next poll, about a minute.`,
  };
}

// The mode of the simulated activity (CLO-286): maker_taker (stored as null,
// the bots the fleet always ran) or flow, a crowd of traders acting against
// the book the environment already has, with no maker and no minted pair
// inventory. The pace column keeps its number and is read across the
// environment from then on. Changing it restarts the environment's bots on the
// fleet's next poll, with fresh accounts.
export async function setSimModeAction(
  envId: string,
  mode: string,
): Promise<ActionResult> {
  const found = await loadEnvironment(envId);
  if (!found.ok) {
    return {
      ok: false,
      error: found.notFound ? "Unknown environment." : found.error,
    };
  }
  if (found.env.kind !== "sandbox") {
    return { ok: false, error: "Only sandbox environments simulate activity." };
  }
  if (!isSimMode(mode)) return { ok: false, error: "Unknown simulation mode." };
  try {
    const sql = await db();
    await sql`
      update environments set sim_mode = ${mode === "flow" ? "flow" : null}
      where id = ${envId}
    `;
  } catch (err) {
    const detail = err instanceof Error ? err.message : String(err);
    return { ok: false, error: `Could not save the mode: ${detail}` };
  }
  revalidatePath(`/dashboard/env/${envId}/activity`);
  return {
    ok: true,
    message: `Mode set to ${MODE_LABELS[mode].toLowerCase()}, at ${describeRate(found.env.sim_rate, mode)}. The fleet restarts the bots on its next poll, about a minute.`,
  };
}

// What the panel is allowed to claim, read fresh: the switch, when it was
// asked for, and the traffic the control plane actually saw in the last hour.
// The panel polls this so that an environment animated from outside the fleet
// (the demo tenant's static key) stops reading as idle. The read itself is in
// simActivityRead.ts, off the action surface, and it runs only after
// loadEnvironment has resolved the environment against the caller's org.
export async function readSimActivityAction(
  envId: string,
): Promise<
  { ok: true; snapshot: SimActivitySnapshot } | { ok: false; error: string }
> {
  const found = await loadEnvironment(envId);
  if (!found.ok) {
    return {
      ok: false,
      error: found.notFound ? "Unknown environment." : found.error,
    };
  }
  return { ok: true, snapshot: await simActivitySnapshot(found.env) };
}

// The Trading panel's own poll (CLO-118): the same trading reading the
// headline uses plus the command mix behind it, read fresh every 30s while
// the overview page is open. Same shape as readSimActivityAction just
// above: it re-resolves envId against the caller's org rather than trusting
// a tenant id handed back from the client.
export async function readTradingPanelAction(
  envId: string,
): Promise<
  { ok: true; snapshot: TradingPanelSnapshot } | { ok: false; error: string }
> {
  const found = await loadEnvironment(envId);
  if (!found.ok) {
    return {
      ok: false,
      error: found.notFound ? "Unknown environment." : found.error,
    };
  }
  return { ok: true, snapshot: await tradingPanelSnapshot(found.env) };
}

export async function createAccountAction(
  _prev: ActionResult | null,
  formData: FormData,
): Promise<ActionResult> {
  const envId = field(formData, "envId");
  const key = await envKey(envId);
  if (!key.ok) return { ok: false, error: key.error };

  const reference = field(formData, "reference");
  if (!reference) {
    return { ok: false, error: "Give the account a reference." };
  }

  // display_name and metadata answer 501 today, so this form does not offer
  // them and this call does not send them.
  let account;
  try {
    account = await createAccount(key.secret, { reference });
  } catch (err) {
    return { ok: false, error: describeApiError(err) };
  }

  // The API has no list-accounts endpoint yet, so the dashboard remembers the
  // ids it created. A bookkeeping failure never turns into a fake failure: the
  // account exists, and the message says where it went.
  try {
    const sql = await db();
    await sql`
      insert into env_accounts (environment_id, account_id, reference)
      values (${envId}, ${account.id}, ${account.reference})
      on conflict (environment_id, account_id) do nothing
    `;
  } catch (err) {
    const detail = err instanceof Error ? err.message : String(err);
    return {
      ok: true,
      message: `Account ${account.id} created, but it could not be recorded in the dashboard list (${detail}). Keep the id: ${account.id}`,
    };
  }
  revalidatePath(`/dashboard/env/${envId}/accounts`);
  return {
    ok: true,
    message: `Account ${account.id} created for reference ${account.reference}.`,
  };
}

// setEnvironmentLimitsAction swaps the environment's cell tenant onto a named
// preset. STAFF ONLY, re-checked here on the server, never only by hiding the
// picker.
//
// It was admin-of-your-own-org until 2026-09-14, which was a privilege
// escalation open to the public the moment self-serve signup opened: signing
// in with GitHub creates your org and makes you its admin (lib/users.ts,
// lib/members.ts, "owner stays a member with admin"), so the gate was
// satisfied by everybody who could reach the page, on the environment they
// had just been given for free. A stranger's free sandbox could put itself on
// the Pro caps (8,000 markets, 2,000,000 accounts, 4,000,000 open orders) on
// sandbox-1, which is the one cell that is SHARED: those caps are sized for an
// im4gn.2xlarge holding one tenant, and sandbox-1 also carries the router, the
// control plane, the projection, the bots and every other free sandbox.
//
// Which plan an environment is entitled to is a billing fact, and billing does
// not live in this dashboard yet. Until it does, raising caps is an operator
// decision: the same staff flag the M5.4 ops screens use (lib/staff.ts,
// ADMIN_GITHUB_LOGINS, an env var precisely so staffness cannot be granted
// through the dashboard itself). A customer who needs a bigger ceiling asks,
// which is the honest shape of "upgrading is a purchase" while the purchase is
// a conversation.
//
// The caps a NEW environment is born with are not this path: the control plane
// applies its plan's preset at creation (controlplane/placement.go).
export async function setEnvironmentLimitsAction(
  _prev: ActionResult | null,
  formData: FormData,
): Promise<ActionResult> {
  const envId = field(formData, "envId");
  const preset = field(formData, "preset");
  if (!isLimitPreset(preset)) {
    return {
      ok: false,
      error: `Preset must be one of ${LIMIT_PRESETS.join(", ")}.`,
    };
  }

  const session = await auth();
  if (!session?.githubId) {
    return { ok: false, error: "You are signed out. Sign in again." };
  }
  if (!isStaff(session)) {
    return {
      ok: false,
      error:
        "Changing an environment's caps is an operator action. Ask us to move this environment onto another plan.",
    };
  }

  const found = await loadEnvironment(envId);
  if (!found.ok) {
    return { ok: false, error: found.notFound ? "Unknown environment." : found.error };
  }

  try {
    await setTenantLimits(found.env.cell_tenant_id, preset);
  } catch (err) {
    return { ok: false, error: describeApiError(err) };
  }

  revalidatePath(`/dashboard/env/${envId}`);
  return { ok: true, message: `Preset set to ${preset}.` };
}

export async function creditAccountAction(
  _prev: ActionResult | null,
  formData: FormData,
): Promise<ActionResult> {
  const envId = field(formData, "envId");
  const key = await envKey(envId);
  if (!key.ok) return { ok: false, error: key.error };

  const accountId = field(formData, "accountId");
  const currency = field(formData, "currency");
  const amount = field(formData, "amount");
  if (!accountId) return { ok: false, error: "Pick an account." };
  if (!currency) return { ok: false, error: "Pick a currency." };
  if (!amount) return { ok: false, error: "Give an amount." };

  try {
    const credit = await creditAccount(key.secret, accountId, {
      currency,
      amount,
      reason: optional(formData, "reason"),
    });
    revalidatePath(`/dashboard/env/${envId}/accounts`);
    return {
      ok: true,
      message: `Credited ${credit.amount} ${credit.currency}. Available is now ${credit.balance.available}.`,
    };
  } catch (err) {
    return { ok: false, error: describeApiError(err) };
  }
}
