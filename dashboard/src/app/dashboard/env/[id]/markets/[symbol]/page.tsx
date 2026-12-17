import Link from "next/link";
import { notFound } from "next/navigation";
import {
  ApiError,
  describeApiError,
  getCandles,
  getMarket,
  getTrades,
  type Candle,
  type Trade,
} from "@/lib/api";
import {
  ensurePublishableKey,
  loadEnvironment,
  managementKey,
} from "@/lib/environments";
import { FEED_BASE_URL } from "@/lib/types";
import { HaltReasonNotice } from "@/components/MarketActions";
import { ManagementKeyNotice } from "@/components/ManagementKeyNotice";
import { MarketView } from "@/components/MarketView";

export const dynamic = "force-dynamic";

// The market detail: REST (management key, server side) seeds the chart, tape
// and summary; the feed (publishable key, browser) keeps all of it moving.
export default async function MarketDetailPage({
  params,
}: {
  params: { id: string; symbol: string };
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
  const symbol = decodeURIComponent(params.symbol);

  let market;
  try {
    market = await getMarket(key.secret, symbol);
  } catch (err) {
    if (err instanceof ApiError && err.status === 404) notFound();
    return (
      <div className="panel p-6 text-sm text-danger">
        {describeApiError(err)}
      </div>
    );
  }

  // History reads degrade to empty panels: a cell without a projection still
  // shows the live book and tape, which come from the engine over the feed.
  let candles: Candle[] = [];
  try {
    candles = (await getCandles(key.secret, symbol, "5m")).candles;
  } catch {
    // the chart starts empty and fills as trades land
  }
  let trades: Trade[] = [];
  try {
    trades = (await getTrades(key.secret, symbol, 30)).data;
  } catch {
    // the tape seeds from the feed alone
  }

  const pk = await ensurePublishableKey(env);
  const feedUrl = process.env.CELL_FEED_URL ?? FEED_BASE_URL;

  return (
    <div>
      <Link
        href={`/dashboard/env/${env.id}/markets`}
        className="text-xs text-dim hover:text-fg"
      >
        &larr; Markets
      </Link>
      <div className="mt-3">
        <HaltReasonNotice market={market} />
        {pk.ok ? (
          <MarketView
            envId={env.id}
            market={market}
            initialCandles={candles}
            initialTrades={trades}
            feedUrl={feedUrl}
            feedKey={pk.key}
          />
        ) : (
          <div className="panel p-6 text-sm text-danger">
            The live view needs the environment&apos;s publishable key and none
            could be minted: {pk.error}
          </div>
        )}
      </div>
    </div>
  );
}
