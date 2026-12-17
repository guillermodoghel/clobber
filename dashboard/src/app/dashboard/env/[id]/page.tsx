import Link from "next/link";
import { notFound } from "next/navigation";
import { auth } from "@/auth";
import type { ReactNode } from "react";
import { describeApiError, listAccounts, listMarkets } from "@/lib/api";
import {
  environmentUsage,
  tenantLimits,
  tenantMetrics,
  type TenantLimits,
  type TenantMetrics,
  type UsageMinuteRow,
} from "@/lib/cp";
import { commandMix } from "@/lib/commandMix";
import { loadEnvironment, managementKey } from "@/lib/environments";
import { buildHaltAlerts, type HaltAlert } from "@/lib/halts";
import { limitsToViewModel, planSummary, planUseLabel } from "@/lib/limits";
import { activityHeadline } from "@/lib/overviewActivity";
import {
  metricsReading,
  pickReading,
  readActivity,
  type SimTone,
} from "@/lib/simActivity";
import type { TradingPanelSnapshot } from "@/lib/tradingPanelRead";
import {
  capLevel,
  engineSecondsSum,
  latestRow,
  nonNullPoints,
  ordersPerSecondSeries,
  refusalRate,
} from "@/lib/usage";
import { isStaff } from "@/lib/staff";
import { ManagementKeyNotice } from "@/components/ManagementKeyNotice";
import { LimitsPresetForm } from "@/components/LimitsPresetForm";
import { Sparkline } from "@/components/Sparkline";
import { TradingLiveSeries } from "@/components/TradingLiveSeries";

export const dynamic = "force-dynamic";

const HOUR_MS = 60 * 60 * 1000;

// Same tone-to-color mapping SimulateActivityToggle uses (CLO-109), so a
// warning line reads the same shade of danger on both the Simulated activity tab and here.
const TONE_CLASS: Record<SimTone, string> = {
  live: "text-accent",
  pending: "text-dim",
  notice: "text-fg",
  warn: "text-danger",
  quiet: "text-dim",
};

// The M5.1 environment overview, landed on directly now (CLO-114): the
// numbers an operator glances at, with a hierarchy over them. The headline
// answers "is it trading right now" first, built from the same usage
// reading and the same simActivity.ts wording the Simulated activity tab's panel
// uses (CLO-109), so the two screens never disagree about it. Everything
// else, the caps, the engine time placement signal, follows underneath as
// secondary detail.
export default async function OverviewPage({ params }: { params: { id: string } }) {
  // Staffness decides one thing on this page: whether the caps panel carries
  // the preset picker. The gate that matters is the server action's.
  const staff = isStaff(await auth());
  const found = await loadEnvironment(params.id);
  if (!found.ok) {
    if (found.notFound) notFound();
    return <div className="panel p-6 text-sm text-dim">{found.error}</div>;
  }
  const env = found.env;
  const tenant = env.cell_tenant_id;

  const key = managementKey(env);
  if (!key.ok) {
    return <ManagementKeyNotice error={key.missing ? undefined : key.error} />;
  }

  // The old per-tenant /metrics reading. Only used now as the operator fallback for when the
  // control plane's usage endpoint is unreachable, and only ever the source for WS connections
  // (cell-wide, never in usage_minutes; see usage.go's gaugeByTenant comment).
  let metrics: TenantMetrics | null = null;
  let metricsError: string | null = null;
  try {
    metrics = await tenantMetrics(tenant);
  } catch (err) {
    metricsError = err instanceof Error ? err.message : String(err);
  }

  const now = new Date();
  const from = new Date(now.getTime() - HOUR_MS);
  let usageRows: UsageMinuteRow[] | null = null;
  let usageError: string | null = null;
  try {
    usageRows = await environmentUsage(tenant, from, now);
  } catch (err) {
    usageError = err instanceof Error ? err.message : String(err);
  }

  let limits: TenantLimits | null = null;
  try {
    limits = await tenantLimits(tenant);
  } catch {
    limits = null; // the caps panel simply hides; the stat row already told the story
  }

  let openMarkets = 0;
  let totalMarkets = 0;
  let marketsError: string | null = null;
  // Markets currently auto-halted by the circuit breaker (non-empty
  // halt_reason). GET market has no "halted in the last 24 h" history field,
  // so this is the current state of this same fetch, not a rolling window.
  let haltAlerts: HaltAlert[] = [];
  try {
    const res = await listMarkets(key.secret, { limit: 200 });
    totalMarkets = res.data.length;
    openMarkets = res.data.filter((m) => m.status === "open").length;
    haltAlerts = buildHaltAlerts(res.data);
  } catch (err) {
    marketsError = describeApiError(err);
  }

  let totalAccounts = 0;
  let accountsError: string | null = null;
  try {
    const res = await listAccounts(key.secret, { limit: 200 });
    totalAccounts = res.data.length;
  } catch (err) {
    accountsError = describeApiError(err);
  }

  // usageRows is the primary source: the last hour's minute rows off the control plane. When
  // that call failed, fall back to the old per-tenant /metrics reading (only when
  // CELL_ADMIN_URL is configured, i.e. metrics actually came back), and otherwise show dashes,
  // never a fake zero, per the card.
  const usageOk = usageRows !== null;
  const rows = usageRows ?? [];
  const latest = usageOk ? latestRow(rows) : null;

  // The headline reading: the cell's own counters when they answered, usage otherwise, through
  // the same pickReading the Simulated activity tab's panel uses, so the two screens never disagree about
  // whether this environment is trading (CLO-116). The counters measure the present; usage keeps
  // the rest of this screen, which is all about the hour.
  const activityReading = pickReading(
    metrics ? metricsReading(metrics.commandsPerSecond, now) : null,
    usageOk ? readActivity(rows) : null,
    now,
  );
  const headline = activityHeadline(activityReading, now);

  const sparklinePoints = usageOk
    ? nonNullPoints(ordersPerSecondSeries(rows, from, now))
    : [];

  // The Trading panel's initial reading (CLO-118), built from the
  // metrics/usage this page already fetched above rather than a second call:
  // the poll every 30s (TradingLiveSeries) is what re-fetches after this.
  const initialTradingSnapshot: TradingPanelSnapshot = {
    reading: activityReading,
    mix: metrics ? commandMix(metrics.commandsByKind) : null,
    mixError: metrics ? null : metricsError,
  };
  const refusalPct = usageOk
    ? refusalRate(rows)
    : metrics
      ? metrics.refusalRate
      : null;
  // The two GAUGES answer "right now", so they follow the same precedence the headline does
  // (CLO-116, extended here by CLO-123): the cell's own counters when they answered, the usage
  // minute otherwise. They used to take usage whenever the CALL succeeded, and an empty answer
  // counts as success, so while CLO-110 keeps the pipeline silent they drew a dash over a
  // tenant holding eight resting orders. The readings below them are about the HOUR (refusals,
  // engine time, the sparkline) and keep usage as their source.
  const openOrders = metrics
    ? metrics.restingOrders
    : latest
      ? latest.restingOrders
      : null;
  const priceLevels = metrics
    ? metrics.priceLevels
    : latest
      ? latest.priceLevels
      : null;
  const engineSeconds = usageOk
    ? engineSecondsSum(rows)
    : metrics
      ? metrics.engineSeconds
      : null;
  const wsConnections = metrics ? metrics.wsConnections : null;
  // The caps beside the rate (CLO-123). Null when the cell did not answer with limits at all,
  // in which case the panel simply does not claim a plan.
  const plan = limits
    ? planSummary(limits, {
        openOrders,
        markets: marketsError ? null : totalMarkets,
        accounts: accountsError ? null : totalAccounts,
      })
    : null;


  const fmt = (v: number | null, digits = 0): string =>
    v === null ? "-" : v.toLocaleString(undefined, { maximumFractionDigits: digits });

  const stat = (label: string, value: string, hint?: string, spark?: ReactNode) => (
    <div className="panel px-4 py-3">
      <div className="text-xs text-dim">{label}</div>
      <div className="mt-1 font-mono text-lg tabular-nums">{value}</div>
      {hint ? <div className="mt-0.5 text-xs text-dim">{hint}</div> : null}
      {spark}
    </div>
  );

  // The caps, one bar each. They used to be said twice on this screen: a
  // compact line inside the Trading panel and a table below it.
  const planRows = plan
    ? [
        ...plan.rows,
        ...(limits
          ? [
              {
                label: "Open orders per market",
                used: null,
                limit: limits.max_open_orders_per_market,
                fraction: null,
              },
            ]
          : []),
      ]
    : [];

  return (
    <section>
      {haltAlerts.length > 0 ? (
        <div className="mb-4 rounded-md border border-danger/40 bg-danger/10 px-3 py-2 text-sm text-danger">
          <div className="font-medium">
            {haltAlerts.length === 1
              ? "1 market is auto-halted (circuit breaker):"
              : `${haltAlerts.length} markets are auto-halted (circuit breaker):`}
          </div>
          <ul className="mt-1 list-inside list-disc">
            {haltAlerts.map((a) => (
              <li key={a.symbol}>
                <Link
                  href={`/dashboard/env/${env.id}/markets/${encodeURIComponent(a.symbol)}`}
                  className="underline hover:no-underline"
                >
                  {a.symbol}
                </Link>
                : {a.reason}
              </li>
            ))}
          </ul>
        </div>
      ) : null}

      {!usageOk ? (
        <div className="mb-4 rounded-md border border-danger/40 bg-danger/10 px-3 py-2 text-sm text-danger">
          The control plane&apos;s usage is unreachable: {usageError}
          {metrics
            ? " Showing the cell's own per-tenant metrics instead (operator fallback)."
            : " No CELL_ADMIN_URL fallback is configured, so the stats below read as dashes."}
        </div>
      ) : null}

      {/* The one thing this page has to answer first: is it trading right now. */}
      <div className="panel p-5">
        <div className="flex flex-wrap items-baseline justify-between gap-2">
          <div className={`text-base font-medium ${TONE_CLASS[headline.tone]}`}>
            {headline.text}
          </div>
          <div className="text-xs text-dim">Orders per second, last hour</div>
        </div>
        {usageOk ? (
          sparklinePoints.length >= 2 ? (
            <Sparkline
              points={sparklinePoints}
              format={(v) => `${v.toFixed(1)}/s`}
              height={88}
              className="mt-4"
            />
          ) : (
            <div className="mt-4 flex h-[88px] items-center justify-center rounded-md border border-dashed border-edge text-xs text-dim">
              The chart appears after a few minutes of activity.
            </div>
          )
        ) : (
          <div className="mt-4 flex h-[88px] items-center justify-center rounded-md border border-dashed border-edge text-xs text-dim">
            No last-hour series: usage is unreachable.
          </div>
        )}
        <TradingLiveSeries envId={env.id} initial={initialTradingSnapshot} />
      </div>

      <div className="mt-4 grid grid-cols-2 gap-3 md:grid-cols-3">
        {stat(
          "Open orders",
          fmt(openOrders),
          "resting now",
        )}
        {stat(
          "Active markets",
          marketsError ? "-" : `${openMarkets}`,
          marketsError ?? `of ${totalMarkets} total`,
        )}
        {stat(
          "Error rate",
          refusalPct === null ? "-" : `${(refusalPct * 100).toFixed(2)}%`,
          usageOk ? "refused commands, last hour" : "refused commands, lifetime",
        )}
        {stat("Price levels", fmt(priceLevels), "across all books")}
        {stat(
          "WS connections",
          metricsError ? "-" : fmt(wsConnections),
          metricsError ? "no reading" : "cell-wide",
        )}
        {stat(
          "Engine time",
          engineSeconds === null ? "-" : `${engineSeconds.toFixed(2)}s`,
          usageOk ? "last hour" : "sampled",
        )}
      </div>

      {plan ? (
        <div className="panel mt-4 p-5">
          <div className="flex items-baseline justify-between">
            <h3 className="text-sm font-semibold">Plan usage</h3>
            <span className="rounded border border-edge px-1.5 py-px font-mono text-[11px] text-dim">
              {plan.preset}
            </span>
          </div>
          <ul className="mt-4 space-y-3">
            {planRows.map((row) => {
              const level = capLevel(row.used, row.limit);
              const pct =
                row.fraction === null ? 0 : Math.min(100, Math.max(row.fraction * 100, 0));
              return (
                <li key={row.label}>
                  <div className="flex items-baseline justify-between gap-3 text-xs">
                    <span className="text-dim">{row.label}</span>
                    <span
                      className={`font-mono tabular-nums ${level === "warn" ? "text-danger" : "text-fg"}`}
                    >
                      {row.used === null
                        ? `limit ${row.limit.toLocaleString()}`
                        : planUseLabel(row)}
                    </span>
                  </div>
                  {row.used !== null ? (
                    <div className="mt-1.5 h-1 overflow-hidden rounded-full bg-edge/60">
                      <div
                        className={`h-full rounded-full ${level === "warn" ? "bg-danger" : "bg-fg/70"}`}
                        style={{ width: `${pct > 0 ? Math.max(pct, 0.75) : 0}%` }}
                      />
                    </div>
                  ) : null}
                </li>
              );
            })}
          </ul>

          {/* Operator only. Which plan an environment is entitled to is a
              billing fact, and this picker is not billing: it is the operator
              applying a decision already made. It was visible to any org admin
              until 2026-09-14, which meant everybody, because signing up makes
              you the admin of your own org. env-actions.ts holds the whole
              story and the server-side gate; this is only the navigation half. */}
          {staff && limits ? (
            <div className="mt-5 border-t border-edge pt-4">
              <LimitsPresetForm
                envId={params.id}
                currentPreset={limitsToViewModel(limits).preset}
              />
            </div>
          ) : null}
        </div>
      ) : null}
    </section>
  );
}
