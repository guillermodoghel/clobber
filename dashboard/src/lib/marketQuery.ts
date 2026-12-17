// The query string for GET /markets, and the loop that turns its pages into a
// whole list. Pure, so a node:test file drives it directly: api.ts is
// server-only and a test cannot import it, which is the same reason
// demoToken.ts exists next to demo.ts.
//
// The list is ordered by SYMBOL, not by creation (api-contract.md, "Lists
// markets, ordered by symbol, so pages stay stable while markets are being
// created"; gateway/reads.go). So a page is an alphabetical slice and never
// "the most recent ones", and a caller that asks for one page and then filters
// it in JS keeps whatever that slice happened to contain. The demo asked for 50
// and filtered for open, and the day's TEMP-BA market, which sorts after every
// RAIN-BA, fell off the end the day the environment passed fifty symbols
// (CLO-254). Ask the server for the status you want, or read every page.

export type MarketStatus =
  | "draft"
  | "open"
  | "halted"
  | "closed"
  | "resolved"
  | "settled";

export interface MarketListQuery {
  limit?: number;
  cursor?: string;
  status?: MarketStatus;
}

export function marketListQuery(opts: MarketListQuery = {}): string {
  const q = new URLSearchParams();
  if (opts.limit) q.set("limit", String(opts.limit));
  if (opts.cursor) q.set("cursor", opts.cursor);
  if (opts.status) q.set("status", opts.status);
  const query = q.toString();
  return query ? `?${query}` : "";
}

export interface Page<T> {
  data: T[];
  next_cursor?: string;
}

// Follows next_cursor to the end, for the caller that needs the whole symbol
// space rather than a page of it. The fetcher is an argument so this is
// testable, and the page cap is what keeps a cursor the server never stops
// handing back from turning a read into an infinite loop: it stops, with what
// it has, because a demo that draws four fifths of its markets beats a route
// that never answers.
export const MAX_PAGES = 20;

export async function collectPages<T>(
  fetchPage: (cursor?: string) => Promise<Page<T>>,
  maxPages: number = MAX_PAGES,
): Promise<T[]> {
  const all: T[] = [];
  let cursor: string | undefined;
  for (let i = 0; i < maxPages; i++) {
    const page = await fetchPage(cursor);
    all.push(...page.data);
    if (!page.next_cursor) return all;
    cursor = page.next_cursor;
  }
  return all;
}
