// Run with: npm test (node --test, type stripping, no runner to install).

import assert from "node:assert/strict";
import { test } from "node:test";
import {
  ACCOUNT_SLUG,
  ACCOUNT_VIEW,
  CORRIDOR_SLUG,
  type ExampleContext,
  defaultExample,
  examplePath,
  exampleSlug,
  resolveExample,
} from "./demoExample.ts";

// A day of the demo: the reset's two date suffixed markets plus the pair one,
// and the corridor alongside them in its own environment.
const ctx: ExampleContext = {
  markets: [
    { symbol: "GEMS-PLAY", kind: "pair" },
    { symbol: "RAIN-BA-0917", kind: "binary" },
    { symbol: "TEMP-BA-0917", kind: "scalar" },
  ],
  corridor: "SOL-ADA",
};

test("a kind resolves to today's market of that kind", () => {
  assert.equal(resolveExample("binary", ctx), "RAIN-BA-0917");
  assert.equal(resolveExample("scalar", ctx), "TEMP-BA-0917");
  assert.equal(resolveExample("pair", ctx), "GEMS-PLAY");
});

test("the corridor and the account have their own names", () => {
  assert.equal(resolveExample(CORRIDOR_SLUG, ctx), "SOL-ADA");
  assert.equal(resolveExample("sol-ada", ctx), "SOL-ADA");
  assert.equal(resolveExample(ACCOUNT_SLUG, ctx), ACCOUNT_VIEW);
});

test("a symbol resolves to itself, whatever its case", () => {
  assert.equal(resolveExample("TEMP-BA-0917", ctx), "TEMP-BA-0917");
  assert.equal(resolveExample("temp-ba-0917", ctx), "TEMP-BA-0917");
});

test("no parameter, or one that names nothing, lands on the default tab", () => {
  assert.equal(resolveExample(null, ctx), "GEMS-PLAY");
  assert.equal(resolveExample("", ctx), "GEMS-PLAY");
  // Yesterday's symbol, which the reset closed this morning.
  assert.equal(resolveExample("TEMP-BA-0916", ctx), "GEMS-PLAY");
  assert.equal(resolveExample("nonsense", ctx), "GEMS-PLAY");
});

test("with no play markets open the corridor is the default", () => {
  const empty: ExampleContext = { markets: [], corridor: "SOL-ADA" };
  assert.equal(defaultExample(empty), "SOL-ADA");
  assert.equal(resolveExample("binary", empty), "SOL-ADA");
});

test("a deployment with neither has no tab to select", () => {
  const none: ExampleContext = { markets: [], corridor: null };
  assert.equal(resolveExample("pair", none), "");
  assert.equal(examplePath("", none), "/demo");
});

test("the corridor slug is inert where there is no corridor", () => {
  const noCorridor: ExampleContext = { ...ctx, corridor: null };
  assert.equal(resolveExample(CORRIDOR_SLUG, noCorridor), "GEMS-PLAY");
  assert.equal(exampleSlug("SOL-ADA", noCorridor), "SOL-ADA");
});

test("the URL carries the kind, and the symbol when a kind is shared", () => {
  assert.equal(exampleSlug("RAIN-BA-0917", ctx), "binary");
  assert.equal(examplePath("TEMP-BA-0917", ctx), "/demo?example=scalar");
  assert.equal(examplePath(ACCOUNT_VIEW, ctx), "/demo?example=account");
  assert.equal(examplePath("SOL-ADA", ctx), "/demo?example=corridor");

  const twoBinaries: ExampleContext = {
    ...ctx,
    markets: [...ctx.markets, { symbol: "SNOW-BA-0917", kind: "binary" }],
  };
  assert.equal(exampleSlug("RAIN-BA-0917", twoBinaries), "RAIN-BA-0917");
  assert.equal(
    examplePath("SNOW-BA-0917", twoBinaries),
    "/demo?example=SNOW-BA-0917",
  );
});

test("every tab's permalink comes back to that same tab", () => {
  const tabs = [...ctx.markets.map((m) => m.symbol), "SOL-ADA", ACCOUNT_VIEW];
  for (const view of tabs) {
    const slug = new URL(
      examplePath(view, ctx),
      "https://dashboard.clobberhq.com",
    ).searchParams.get("example");
    assert.equal(resolveExample(slug, ctx), view);
  }
});
