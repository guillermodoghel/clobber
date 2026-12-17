import Link from "next/link";
import { notFound } from "next/navigation";
import {
  describeApiError,
  getCandles,
  listCurrencies,
  listMarkets,
  type Market,
} from "@/lib/api";
import {
  ensurePublishableKey,
  loadEnvironment,
  managementKey,
} from "@/lib/environments";
import { buildHaltAlerts } from "@/lib/halts";
import {
  countByFilter,
  filterAndSortMarkets,
  isMarketStatusFilter,
  MARKET_STATUS_FILTERS,
  type MarketStatusFilter,
} from "@/lib/marketFilters";
import {
  capMarkets,
  MARKET_CANDLE_CAP,
  summarizeCandles,
  type MarketPerformanceEntry,
} from "@/lib/marketPerformance";
import { FEED_BASE_URL } from "@/lib/types";
import { CreateMarketForm } from "@/components/CreateMarketForm";
import { ManagementKeyNotice } from "@/components/ManagementKeyNotice";
import { MarketsLive } from "@/components/MarketsLive";

export const dynamic = "force-dynamic";

// The same bound the overview screen fetches (env/[id]/page.tsx). Filtering
// and ordering happen locally over this page, in src/lib/marketFilters.ts,
// rather than round tripping the cursor for every chip click.
const FETCH_LIMIT = 200;

const FILTER_LABEL: Record<MarketStatusFilter, string> = {
  all: "All",
  open: "Open",
  halted: "Halted",
  closed: "Closed",
  resolved: "Resolved",
};

export default async function MarketsPage({
  params,
  searchParams,
}: {
  params: { id: string };
  searchParams: { status?: string };
}) {
  const found = await loadEnvironment(params.id);
  if (!found.ok) {
    if (found.notFound) notFound();
    return <div className="panel p-6 text-sm text-dim">{found.error}</div>;
  }
  const env = found.env;

  const key = managementKey(env);
  if (!key.ok) {
    return <ManagementKeyNotice error={key.missing ? undefined : key.error} />;
  }
  const secret = key.secret;

  // The currency list feeds the settlement picker; a market cannot be created
  // without one, so its failure is reported rather than hidden.
  let currencies: string[] = [];
  let currencyError: string | null = null;
  try {
    currencies = (await listCurrencies(secret)).data.map((c) => c.code);
  } catch (err) {
    currencyError = describeApiError(err);
  }

  let fetched: Market[] = [];
  let hasMore = false;
  let marketError: string | null = null;
  try {
    const page = await listMarkets(secret, { limit: FETCH_LIMIT });
    fetched = page.data;
    hasMore = Boolean(page.next_cursor);
  } catch (err) {
    marketError = describeApiError(err);
  }

  const filter = isMarketStatusFilter(searchParams.status)
    ? searchParams.status
    : "all";
  const counts = countByFilter(fetched);
  const markets = filterAndSortMarkets(fetched, filter);

  // Bid, ask and last fill in live over the feed with the environment's
  // publishable key: one WebSocket for the page, zero per-row REST calls.
  const pk = await ensurePublishableKey(env);
  const feedUrl = process.env.CELL_FEED_URL ?? FEED_BASE_URL;

  // Per market performance, from one getCandles("1h") call per market over
  // the last 24h, bounded and parallel (CLO-118). markets is already open
  // first (marketFilters.ts's sortMarkets), so the cap keeps the markets an
  // operator is most likely to care about. This screen used to make up to
  // 25 REST calls per render before MarketsLive's feed switch removed that;
  // capMarkets is what stops candles from quietly bringing it back.
  const { fetch: candleTargets, skippedCount: candlesSkipped } =
    capMarkets(markets);
  const candlesFrom = new Date(Date.now() - 24 * 60 * 60 * 1000).toISOString();
  const performanceEntries = await Promise.all(
    candleTargets.map(async (m): Promise<[string, MarketPerformanceEntry]> => {
      try {
        const resp = await getCandles(secret, m.symbol, "1h", {
          from: candlesFrom,
        });
        return [m.symbol, { ok: true, data: summarizeCandles(resp.candles) }];
      } catch (err) {
        return [m.symbol, { ok: false, error: describeApiError(err) }];
      }
    }),
  );
  const performance: Record<string, MarketPerformanceEntry> =
    Object.fromEntries(performanceEntries);

  // Marks markets the circuit breaker has auto-halted right now (this page's
  // fetch of `fetched`, above). GET market has no "halted in the last 24 h"
  // history, so this is current state, not a history of halts.
  const haltAlerts = buildHaltAlerts(fetched);

  return (
    <section>
      {/* The create form is folded until asked for: most visits to this
          screen are to watch markets, and a form of nine fields above the
          table pushed the table off the first screen. */}
      <details className="group" open={!marketError && fetched.length === 0}>
        <summary className="flex cursor-pointer list-none items-center justify-between gap-4 [&::-webkit-details-marker]:hidden">
          <h2 className="text-lg font-semibold">Markets</h2>
          {/* The visibility lives on a wrapper: .btn sets its own display
              after the utilities, so hidden on the button itself loses. */}
          <span className="group-open:hidden">
            <span className="btn btn-primary px-3 py-1.5 text-xs">New market</span>
          </span>
          <span className="hidden group-open:inline">
            <span className="btn px-3 py-1.5 text-xs">Cancel</span>
          </span>
        </summary>
        <div className="mt-4">
          <CreateMarketForm envId={env.id} currencies={currencies} />
        </div>
      </details>

      {currencyError ? (
        <div className="mt-4 rounded-md border border-danger/40 bg-danger/10 px-3 py-2 text-sm text-danger">
          Currencies could not be listed, so the settlement picker is empty:{" "}
          {currencyError}
        </div>
      ) : null}

      {haltAlerts.length > 0 ? (
        <div className="mt-4 rounded-md border border-danger/40 bg-danger/10 px-3 py-2 text-sm text-danger">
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

      {marketError ? null : (
        <div className="mt-5 flex flex-wrap items-center gap-3">
          <div className="inline-flex flex-wrap rounded-md border border-edge bg-ink p-0.5">
          {MARKET_STATUS_FILTERS.map((f) => {
            const href =
              f === "all"
                ? `/dashboard/env/${env.id}/markets`
                : `/dashboard/env/${env.id}/markets?status=${f}`;
            const active = f === filter;
            return (
              <Link
                key={f}
                href={href}
                aria-current={active ? "page" : undefined}
                className={
                  active
                    ? "rounded bg-panel px-3 py-1 text-xs font-medium text-fg shadow-[0_0_0_1px_#D3D7D3]"
                    : "rounded px-3 py-1 text-xs text-dim hover:text-fg"
                }
              >
                {FILTER_LABEL[f]}{" "}
                <span className="font-mono tabular-nums text-dim">{counts[f]}</span>
              </Link>
            );
          })}
          </div>
          {hasMore ? (
            <span className="text-xs text-dim">
              showing the first {FETCH_LIMIT}, by the API&apos;s own order:
              there may be more markets and counts above only cover these
            </span>
          ) : null}
        </div>
      )}

      {/* The table used to break out of an 846px reading column (CLO-124); the
          environment screens are wide now, so it sits in its column and only
          scrolls sideways on a narrow window. */}
      <div className="panel mt-3 overflow-x-auto">
        {marketError ? (
          <div className="p-5 text-sm text-danger">
            Markets could not be listed: {marketError}
          </div>
        ) : fetched.length === 0 ? (
          <div className="p-5 text-sm text-dim">
            No markets yet. Create one with New market.
          </div>
        ) : markets.length === 0 ? (
          <div className="p-5 text-sm text-dim">
            No markets match the {FILTER_LABEL[filter].toLowerCase()} filter.
          </div>
        ) : pk.ok ? (
          <MarketsLive
            envId={env.id}
            markets={markets}
            feedUrl={feedUrl}
            feedKey={pk.key}
            showGroups={filter === "all"}
            performance={performance}
            candleCap={MARKET_CANDLE_CAP}
          />
        ) : (
          <div className="p-5 text-sm text-danger">
            The live view needs the environment&apos;s publishable key and none
            could be minted: {pk.error}
          </div>
        )}
      </div>
      {!marketError && candlesSkipped > 0 ? (
        <p className="mt-2 text-xs text-dim">
          24h columns cover the first {MARKET_CANDLE_CAP} markets listed, open
          first.
        </p>
      ) : null}
    </section>
  );
}
