// Pure filtering and ordering over a page of markets (CLO-114). No IO: a
// node:test file (marketFilters.test.ts) drives it directly, house style
// (halts.ts, limits.ts, simActivity.ts).
//
// The contract's market status moves through draft, open, halted, closed,
// resolved, settled (api-contract.md, "Legal status moves"). The filter
// chips group the two terminal payout states together: resolved and settled
// both mean the market already paid out, and read the same to an operator
// scanning the list, so one "Resolved" chip covers both. draft carries no
// live book either, and CreateMarketForm never leaves one behind (it
// defaults new markets to open), so it has no chip of its own; for sorting
// it lands in the same settled bucket as closed and resolved markets rather
// than inventing a group nothing asked for.

export interface FilterableMarket {
  status: string;
}

export type MarketStatusFilter =
  | "all"
  | "open"
  | "halted"
  | "closed"
  | "resolved";

export const MARKET_STATUS_FILTERS: MarketStatusFilter[] = [
  "all",
  "open",
  "halted",
  "closed",
  "resolved",
];

export function isMarketStatusFilter(
  value: string | undefined,
): value is MarketStatusFilter {
  return (
    value !== undefined &&
    (MARKET_STATUS_FILTERS as string[]).includes(value)
  );
}

// The three sort groups: open first, halted second, everything else (closed,
// resolved, settled, draft) last, as "settled".
export type MarketGroup = "open" | "halted" | "settled";

const GROUP_RANK: Record<MarketGroup, number> = {
  open: 0,
  halted: 1,
  settled: 2,
};

export function marketGroup(status: string): MarketGroup {
  if (status === "open") return "open";
  if (status === "halted") return "halted";
  return "settled";
}

// matchesFilter is what a chip other than "all" tests a market's raw status
// against. "resolved" matches both resolved and settled; every other filter
// matches its own status exactly, so "closed" never picks up a market the
// engine has already paid out.
export function matchesFilter(
  status: string,
  filter: MarketStatusFilter,
): boolean {
  if (filter === "all") return true;
  if (filter === "resolved") return status === "resolved" || status === "settled";
  return status === filter;
}

export interface MarketFilterCounts {
  all: number;
  open: number;
  halted: number;
  closed: number;
  resolved: number;
}

// countByFilter drives the chip labels ("Open (3)"): each market counts
// toward exactly one chip's number, plus "all".
export function countByFilter<M extends FilterableMarket>(
  markets: M[],
): MarketFilterCounts {
  const counts: MarketFilterCounts = {
    all: markets.length,
    open: 0,
    halted: 0,
    closed: 0,
    resolved: 0,
  };
  for (const market of markets) {
    if (market.status === "open") counts.open += 1;
    else if (market.status === "halted") counts.halted += 1;
    else if (market.status === "closed") counts.closed += 1;
    else if (market.status === "resolved" || market.status === "settled")
      counts.resolved += 1;
  }
  return counts;
}

// sortMarkets: open first, then halted, then settled, stable within each
// group so markets that arrived in the API's own order keep that relative
// order rather than being re-shuffled by this pass.
export function sortMarkets<M extends FilterableMarket>(markets: M[]): M[] {
  return markets
    .map((market, index) => ({ market, index }))
    .sort((a, b) => {
      const byGroup =
        GROUP_RANK[marketGroup(a.market.status)] -
        GROUP_RANK[marketGroup(b.market.status)];
      return byGroup !== 0 ? byGroup : a.index - b.index;
    })
    .map((entry) => entry.market);
}

// filterAndSortMarkets is what the markets page calls: apply the chip, then
// the default order, in that order, so a filtered view is a smaller version
// of the same ordering rather than a different one.
export function filterAndSortMarkets<M extends FilterableMarket>(
  markets: M[],
  filter: MarketStatusFilter,
): M[] {
  const filtered =
    filter === "all" ? markets : markets.filter((m) => matchesFilter(m.status, filter));
  return sortMarkets(filtered);
}
