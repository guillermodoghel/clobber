// The demo's tab as a place you can link to. The tab used to be React state and
// nothing else, so /demo always opened on the first market and there was no way
// to send somebody the scalar one, or the corridor.
//
// The permalink is by KIND, not by symbol. The daily reset (POST
// /demo/api/reset) opens the binary and the scalar under date suffixed symbols
// (RAIN-BA-MMDD, TEMP-BA-MMDD), so a link carrying a symbol would rot every
// morning; `?example=scalar` is today's scalar whatever it ends up called. A
// symbol still resolves, as the escape hatch for linking one specific day's
// market while it is open, and it is what the URL carries when two open markets
// share a kind, because then the kind alone does not name one of them.
//
// A parameter that names nothing (yesterday's symbol, a typo) falls back to the
// default tab rather than to an error: the set of markets turns over daily, so
// a stale link landing on the demo is the useful answer.
//
// Pure and free of imports so node:test drives it, the same reason
// marketQuery.ts and demoToken.ts sit out here rather than inside the routes.

export const EXAMPLE_PARAM = "example";

// The account view shares the tab selector with the markets. No market symbol
// can start with an underscore, so the key cannot collide with one.
export const ACCOUNT_VIEW = "__account";

export const ACCOUNT_SLUG = "account";
export const CORRIDOR_SLUG = "corridor";

export interface ExampleMarket {
  symbol: string;
  kind: string;
}

export interface ExampleContext {
  // The play money markets in the tab strip, in the order they are drawn. The
  // corridor is never one of them: it lives in its own environment.
  markets: ExampleMarket[];
  // The testnet corridor's symbol, or null when this deployment has none.
  corridor: string | null;
}

// defaultExample is the tab /demo opens on with no parameter: the first play
// market, the corridor when the day's markets have not opened yet, nothing when
// the deployment has neither.
export function defaultExample(ctx: ExampleContext): string {
  return ctx.markets[0]?.symbol ?? ctx.corridor ?? "";
}

// resolveExample turns the URL's `example` into the tab to select.
export function resolveExample(
  param: string | null | undefined,
  ctx: ExampleContext,
): string {
  const want = (param ?? "").trim().toLowerCase();
  if (want) {
    // The account tab resolves even with no session yet: the session is
    // restored asynchronously, and the render falls back to the market view
    // until it lands, so the permalink survives the wait.
    if (want === ACCOUNT_SLUG) return ACCOUNT_VIEW;
    if (
      ctx.corridor &&
      (want === CORRIDOR_SLUG || want === ctx.corridor.toLowerCase())
    ) {
      return ctx.corridor;
    }
    const bySymbol = ctx.markets.find((m) => m.symbol.toLowerCase() === want);
    if (bySymbol) return bySymbol.symbol;
    const byKind = ctx.markets.find((m) => m.kind.toLowerCase() === want);
    if (byKind) return byKind.symbol;
  }
  return defaultExample(ctx);
}

// exampleSlug is what the URL calls a tab: the kind, unless two open markets
// share it, in which case only the symbol names one of them.
export function exampleSlug(view: string, ctx: ExampleContext): string {
  if (view === ACCOUNT_VIEW) return ACCOUNT_SLUG;
  if (ctx.corridor && view === ctx.corridor) return CORRIDOR_SLUG;
  const market = ctx.markets.find((m) => m.symbol === view);
  if (!market) return view;
  const kind = market.kind.toLowerCase();
  const shared =
    ctx.markets.filter((m) => m.kind.toLowerCase() === kind).length > 1;
  return shared ? market.symbol : kind;
}

// examplePath is the permalink for a tab, root relative so it goes straight
// into an href.
export function examplePath(view: string, ctx: ExampleContext): string {
  const slug = exampleSlug(view, ctx);
  if (!slug) return "/demo";
  return `/demo?${EXAMPLE_PARAM}=${encodeURIComponent(slug)}`;
}
