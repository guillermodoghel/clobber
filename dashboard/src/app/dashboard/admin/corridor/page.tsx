import {
  corridorConfigured,
  corridorLiquidity,
  type Flow,
  type FlowLeg,
  type Liquidity,
} from "@/lib/corridorLiquidity";
import {
  corridorTrendKey,
  corridorTrends,
  metricsConfigured,
  type CorridorGauge,
  type Trend,
} from "@/lib/newrelic";
import { Sparkline } from "@/components/Sparkline";
import { AutoRefresh } from "@/components/AutoRefresh";

export const dynamic = "force-dynamic";

// The Solada corridor's money: what each vault holds on chain against what the
// ledger owes in that currency, the market maker's share of it, the daemon's
// limits, and every swap as a movement in and out of the vaults. The numbers
// come from soladad's GET /liquidity (its own monitor, the same readings it
// pushes); the trends come back from New Relic, three hours of them,
// so a reading has a direction and not just a value.

const CORRIDOR = "SOL-ADA";
const TREND_MINUTES = 180;
// The margin panel's own window: long enough to show the corridor's reserves
// actually trending rather than just wobbling, short enough that a testnet
// corridor instrumented since 2026-08-26 (see deploy/INVENTORY.md) has real
// points across most of it.
const PNL_TREND_MINUTES = 1440;
// The corridor's dashboard (deploy/newrelic/solada-dashboard.json,
// applied 2026-08-26 as nw5-6st-gnb, see deploy/INVENTORY.md). An env var wins
// when set, so a re-created dashboard needs no code change.
const CORRIDOR_DASHBOARD_URL =
  process.env.NEW_RELIC_CORRIDOR_DASHBOARD_URL ||
  "https://one.newrelic.com/redirect/entity/MzI4ODI5MHxWSVp8REFTSEJPQVJEfGRhOjEzMTEzNjE4";

const CHAIN_LABEL: Record<string, string> = {
  solana: "Solana devnet",
  cardano: "Cardano preprod",
};

const DIRECTION_LABEL: Record<string, string> = {
  ada_to_sol: "ADA to SOL",
  sol_to_ada: "SOL to ADA",
};

function chainLabel(chain: string): string {
  return CHAIN_LABEL[chain] ?? chain;
}

function decimals(value: string | null): number {
  return value?.split(".")[1]?.length ?? 2;
}

function fmtAt(v: number, digits: number): string {
  return v.toFixed(digits);
}

function when(iso: string): string {
  return iso.replace("T", " ").replace("Z", "");
}

function age(seconds: number | undefined): string {
  if (seconds == null) return "never";
  if (seconds < 90) return `${Math.round(seconds)}s ago`;
  if (seconds < 5400) return `${Math.round(seconds / 60)}m ago`;
  return `${(seconds / 3600).toFixed(1)}h ago`;
}

function shortAddress(addr: string): string {
  return addr.length <= 18 ? addr : `${addr.slice(0, 8)}...${addr.slice(-6)}`;
}

function negative(v: string | null): boolean {
  return v !== null && v.startsWith("-");
}

export default async function AdminCorridorPage() {
  if (!corridorConfigured()) {
    return (
      <section>
        <h2 className="text-base font-semibold">{CORRIDOR} corridor</h2>
        <div className="panel mt-4 p-5 text-sm text-dim">
          SOLADA_URL is not set on this deployment, so there is no daemon to
          read. The corridor runs on the sandbox box; see deploy/INVENTORY.md.
        </div>
      </section>
    );
  }

  const [liq, trendsResult, marginTrendResult] = await Promise.allSettled([
    corridorLiquidity(),
    metricsConfigured()
      ? corridorTrends(CORRIDOR, ["SOL", "ADA"], TREND_MINUTES)
      : Promise.resolve<Record<string, Trend>>({}),
    metricsConfigured()
      ? corridorTrends(CORRIDOR, ["SOL", "ADA"], PNL_TREND_MINUTES, ["margin"])
      : Promise.resolve<Record<string, Trend>>({}),
  ]);
  const data: Liquidity | null = liq.status === "fulfilled" ? liq.value : null;
  const liqError =
    liq.status === "rejected"
      ? liq.reason instanceof Error
        ? liq.reason.message
        : String(liq.reason)
      : null;
  const trends: Record<string, Trend> =
    trendsResult.status === "fulfilled" ? trendsResult.value : {};
  const trendsError =
    trendsResult.status === "rejected"
      ? trendsResult.reason instanceof Error
        ? trendsResult.reason.message
        : String(trendsResult.reason)
      : null;
  const marginTrends: Record<string, Trend> =
    marginTrendResult.status === "fulfilled" ? marginTrendResult.value : {};

  const tile = (
    label: string,
    value: string | null,
    hint: string,
    trend?: { gauge: CorridorGauge; currency: string },
    tone: "plain" | "danger" | "accent" = "plain",
  ) => {
    const t = trend ? trends[corridorTrendKey(trend.gauge, trend.currency)] : undefined;
    const digits = decimals(value);
    return (
      <div className="panel px-5 py-4">
        <div className="text-xs text-dim">{label}</div>
        <div
          className={
            tone === "danger"
              ? "mt-1 font-mono text-xl text-danger"
              : tone === "accent"
                ? "mt-1 font-mono text-xl text-accent"
                : "mt-1 font-mono text-xl"
          }
        >
          {value ?? "-"}
        </div>
        {t ? (
          <Sparkline
            points={t.points}
            format={(v) => fmtAt(v, digits)}
            label="last 3 hours"
          />
        ) : null}
        <div className="mt-1 text-xs text-dim">{hint}</div>
      </div>
    );
  };

  return (
    <section>
      <div className="flex flex-wrap items-baseline justify-between gap-2">
        <h2 className="text-base font-semibold">{CORRIDOR} corridor</h2>
        <div className="flex items-center gap-3">
          <AutoRefresh seconds={60} />
          <a
            href={CORRIDOR_DASHBOARD_URL}
            target="_blank"
            rel="noreferrer"
            className="text-xs text-dim underline-offset-2 hover:text-fg hover:underline"
          >
            Open in New Relic
          </a>
        </div>
      </div>
      <p className="mt-1 text-sm text-dim">
        Each vault plus its chain&apos;s escrow contract must together hold at
        least what the ledger owes in that currency: that difference is the
        proof-of-reserves margin, and below zero the corridor owes more than
        it can pay. Readings are the daemon&apos;s own monitor (collected at
        most once a minute); trends are read back from New Relic.
      </p>

      {liqError ? (
        <div className="mt-4 rounded-md border border-danger/40 bg-danger/10 px-3 py-2 text-sm text-danger">
          The corridor daemon is unreachable: {liqError}
        </div>
      ) : null}
      {trendsError ? (
        <div className="mt-2 text-xs text-dim">
          Trends unavailable: {trendsError}
        </div>
      ) : null}

      {data ? (
        <>
          <div className="mt-3 flex flex-wrap items-center gap-x-4 gap-y-1 text-xs text-dim">
            <span>collected {when(data.at)} UTC</span>
            {!data.ledger_ok ? (
              <span className="text-danger">
                a ledger read failed this collection: owed and margin withheld
              </span>
            ) : null}
            {data.quote ? (
              <span>
                quote mid{" "}
                <span className="font-mono text-fg">{data.quote.mid}</span>{" "}
                ADA per SOL, spread{" "}
                <span className="font-mono text-fg">{data.quote.spread_bps}</span>{" "}
                bps
              </span>
            ) : (
              <span>no quote: one side of the book is empty</span>
            )}
            {Object.entries(CHAIN_LABEL).map(([chain, label]) => (
              <span key={chain}>
                {label} watcher{" "}
                <span className="font-mono text-fg">
                  {age(data.watcher_age_seconds[chain])}
                </span>
              </span>
            ))}
          </div>

          {data.currencies.map((c) => {
            const marginTone = negative(c.por_margin)
              ? "danger"
              : c.por_margin !== null
                ? "accent"
                : "plain";
            return (
              <div key={c.currency}>
                <h3 className="mt-8 text-sm font-semibold">
                  {c.currency}{" "}
                  <span className="font-normal text-dim">
                    {chainLabel(c.chain)} vault
                  </span>
                </h3>
                <div className="mt-2 grid grid-cols-2 gap-3 md:grid-cols-5">
                  {tile(
                    "Vault on chain",
                    c.vault_onchain,
                    c.vault_onchain === null
                      ? "no vault address configured, or the chain read failed"
                      : "what the chain says the vault holds",
                    { gauge: "vault", currency: c.currency },
                  )}
                  {tile(
                    "Escrow on chain",
                    c.escrow_onchain,
                    c.escrow_onchain === null
                      ? "escrow payout mode is off for this chain, or the read failed"
                      : "what the escrow contract holds while a payout is in flight",
                    { gauge: "escrow", currency: c.currency },
                  )}
                  {tile(
                    "Ledger owed",
                    c.ledger_owed,
                    "every account's total in this currency, held included",
                    { gauge: "owed", currency: c.currency },
                  )}
                  {tile(
                    "Market maker inventory",
                    c.mm_inventory,
                    "the part of the ledger that is ours: what a swap can fill against",
                    { gauge: "mm", currency: c.currency },
                  )}
                  {tile(
                    "Proof of reserves margin",
                    c.por_margin,
                    negative(c.por_margin)
                      ? "below zero: the corridor owes more than it holds"
                      : "vault plus escrow minus owed; must stay above zero",
                    { gauge: "margin", currency: c.currency },
                    marginTone,
                  )}
                </div>
              </div>
            );
          })}

          <h3 className="mt-8 text-sm font-semibold">
            Margin, last {Math.round(PNL_TREND_MINUTES / 60)} hours
          </h3>
          <p className="mt-1 text-xs text-dim">
            The same proof-of-reserves margin above (vault plus escrow minus
            owed), over a window long enough to show it trending rather than
            just wobbling: whether the corridor is accumulating a cushion or
            burning one down.
          </p>
          {marginTrendResult.status === "rejected" ? (
            <div className="mt-2 text-xs text-dim">
              Margin trend unavailable:{" "}
              {marginTrendResult.reason instanceof Error
                ? marginTrendResult.reason.message
                : String(marginTrendResult.reason)}
            </div>
          ) : null}
          <div className="mt-2 grid grid-cols-1 gap-3 md:grid-cols-2">
            {data.currencies.map((c) => {
              const t = marginTrends[corridorTrendKey("margin", c.currency)];
              const digits = decimals(c.por_margin);
              return (
                <div key={c.currency} className="panel px-5 py-4">
                  <div className="text-xs text-dim">{c.currency} margin</div>
                  {t ? (
                    <Sparkline
                      points={t.points}
                      format={(v) => v.toFixed(digits)}
                      label={`last ${Math.round(PNL_TREND_MINUTES / 60)} hours`}
                    />
                  ) : (
                    <div className="mt-2 text-xs text-dim">
                      Not enough history yet.
                    </div>
                  )}
                </div>
              );
            })}
          </div>

          <h3 className="mt-8 text-sm font-semibold">Limits</h3>
          <p className="mt-1 text-xs text-dim">
            What the page shows a visitor per deposit chain. The maximum is a
            display bound only: the daemon accepts any deposit above the
            minimum, so the real cap on a swap is the market maker inventory
            on the other side, and a deposit beyond it is filled partially and
            the remainder stays credited on the ledger.
          </p>
          <div className="panel mt-2 overflow-x-auto">
            <table className="w-full text-left text-sm">
              <thead>
                <tr className="border-b border-edge text-xs text-dim">
                  <th className="px-5 py-2 font-medium">Deposit chain</th>
                  <th className="px-5 py-2 font-medium">Min</th>
                  <th className="px-5 py-2 font-medium">Max (shown)</th>
                  <th className="px-5 py-2 font-medium">Min payout</th>
                  <th className="px-5 py-2 font-medium">Confirmations</th>
                </tr>
              </thead>
              <tbody className="font-mono text-xs">
                {data.limits.map((l) => (
                  <tr key={l.chain} className="border-b border-edge/50">
                    <td className="px-5 py-2">{chainLabel(l.chain)}</td>
                    <td className="px-5 py-2">
                      {l.min} {l.currency}
                    </td>
                    <td className="px-5 py-2">
                      {l.max} {l.currency}
                    </td>
                    <td className="px-5 py-2">
                      {l.min_payout} {l.currency}
                    </td>
                    <td className="px-5 py-2">{l.confirmations}</td>
                  </tr>
                ))}
              </tbody>
            </table>
          </div>

          <h3 className="mt-8 text-sm font-semibold">Swaps by state</h3>
          <div className="mt-2 flex flex-wrap gap-2">
            {Object.keys(data.swaps_by_state).length === 0 ? (
              <span className="text-sm text-dim">No swaps in the state file.</span>
            ) : (
              Object.entries(data.swaps_by_state)
                .sort(([a], [b]) => a.localeCompare(b))
                .map(([state, n]) => (
                  <span
                    key={state}
                    className="rounded border border-edge px-2 py-1 font-mono text-xs"
                  >
                    {state} <span className="text-dim">{n}</span>
                  </span>
                ))
            )}
          </div>

          <h3 className="mt-8 text-sm font-semibold">Movements</h3>
          <p className="mt-1 text-xs text-dim">
            Every swap that moved funds, newest first: what came into the
            deposit chain&apos;s vault and what left the payout chain&apos;s
            vault, with the transaction that did it. Fees are in ADA, the
            settlement currency.
            {data.flows_total > data.flows.length
              ? ` Showing ${data.flows.length} of ${data.flows_total}.`
              : ""}
          </p>
          <div className="panel mt-2 overflow-x-auto">
            {data.flows.length === 0 ? (
              <div className="p-5 text-sm text-dim">Nothing has moved yet.</div>
            ) : (
              <table className="w-full text-left text-sm">
                <thead>
                  <tr className="border-b border-edge text-xs text-dim">
                    <th className="px-5 py-2 font-medium">Updated (UTC)</th>
                    <th className="px-5 py-2 font-medium">Swap</th>
                    <th className="px-5 py-2 font-medium">State</th>
                    <th className="px-5 py-2 font-medium">In (to vault)</th>
                    <th className="px-5 py-2 font-medium">Out (from vault)</th>
                    <th className="px-5 py-2 font-medium">Rate</th>
                    <th className="px-5 py-2 font-medium">Fee</th>
                  </tr>
                </thead>
                <tbody className="font-mono text-xs">
                  {data.flows.map((f) => (
                    <FlowRow key={f.swap_id} flow={f} />
                  ))}
                </tbody>
              </table>
            )}
          </div>
        </>
      ) : null}
    </section>
  );
}

function LegCell({ leg, sign }: { leg: FlowLeg | null; sign: "+" | "-" }) {
  if (!leg) return <td className="px-5 py-2 text-dim">-</td>;
  return (
    <td className="px-5 py-2">
      <div className={sign === "+" ? "text-accent" : "text-danger"}>
        {sign}
        {leg.amount} {leg.currency}
      </div>
      <div className="text-dim">
        {chainLabel(leg.chain)}{" "}
        <span title={leg.address}>{shortAddress(leg.address)}</span>
      </div>
      <div className="text-dim">
        {leg.txid ? (
          leg.explorer ? (
            <a
              href={leg.explorer}
              target="_blank"
              rel="noreferrer"
              className="underline-offset-2 hover:text-fg hover:underline"
              title={leg.txid}
            >
              tx {shortAddress(leg.txid)}
            </a>
          ) : (
            <span title={leg.txid}>tx {shortAddress(leg.txid)}</span>
          )
        ) : leg.state === "below_minimum" ? (
          "below the minimum, not accepted"
        ) : (
          "not sent yet"
        )}
        {leg.state && leg.state !== "below_minimum" ? ` (${leg.state})` : ""}
      </div>
    </td>
  );
}

function FlowRow({ flow }: { flow: Flow }) {
  return (
    <tr className="border-b border-edge/50 align-top">
      <td className="px-5 py-2 text-dim">{when(flow.updated_at)}</td>
      <td className="px-5 py-2">
        <div>{flow.swap_id}</div>
        <div className="text-dim">
          {DIRECTION_LABEL[flow.direction] ?? flow.direction}
        </div>
      </td>
      <td
        className={
          flow.state === "done"
            ? "px-5 py-2 text-accent"
            : flow.state === "failed" || flow.state === "expired"
              ? "px-5 py-2 text-danger"
              : "px-5 py-2 text-dim"
        }
      >
        {flow.state}
        {flow.fail_reason ? (
          <div className="max-w-xs whitespace-normal font-sans text-xs text-dim">
            {flow.fail_reason}
          </div>
        ) : null}
      </td>
      <LegCell leg={flow.in} sign="+" />
      <LegCell leg={flow.out} sign="-" />
      <td className="px-5 py-2">{flow.rate ?? "-"}</td>
      <td className="px-5 py-2">{flow.fee ?? "-"}</td>
    </tr>
  );
}
