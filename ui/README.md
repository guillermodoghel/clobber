# @clobber/ui

Live market components for [Clobber](https://clobberhq.com): order book, depth, candles, trade
tape, venue ticker, market summary and a headless order ticket.

Plain DOM at the bottom, React at the top. The heavy lifting (reconnection, snapshot plus delta
book maintenance, gap detection on the `prev` chain, the documented resync) is implemented once,
in a framework-free core that speaks exactly the published feed protocol, and every component in
the package draws through the same widgets.

## Three ways in

A page with no build step. The gallery hands out the same two tags with the version pinned and an
integrity hash, which is what a production page should use:

```html
<link rel="stylesheet" href="https://unpkg.com/@clobber/ui/dist/clobber-ui.css">
<script src="https://unpkg.com/@clobber/ui"></script>
<div id="market"></div>
<script>
  ClobberUI.mountMarket({
    target: "#market",
    url: "wss://feed-sandbox.clobberhq.com",
    credential: { publishableKey: "pk_live_..." },
    market: "WILL-IT-RAIN-BA",
  });
</script>
```

Everything the script tag loads lives on the `ClobberUI` global: no imports, no build, the way
Bootstrap or jQuery arrive. With a bundler, the same functions are ES modules with their types:

```js
import { mountOrderBook } from "@clobber/ui/vanilla";
import "@clobber/ui/clobber-ui.css";

const book = mountOrderBook({ target: "#book", depth: 12 });
feedClient.onBook = (market, state) => book.update(state);
```

React:

```tsx
"use client";
import { useMarketFeed, MarketSummary, MarketChart, OrderBook, DepthChart, TradeTape } from "@clobber/ui";
import "@clobber/ui/clobber-ui.css";

export default function Market() {
  const feed = useMarketFeed({
    url: "wss://feed-sandbox.clobberhq.com",
    credential: { publishableKey: process.env.NEXT_PUBLIC_CLOBBER_PK! },
    market: "WILL-IT-RAIN-BA",
  });
  return (
    <div data-clobber-skin="terminal" style={{ display: "grid", gap: 12 }}>
      <MarketSummary feed={feed} market="WILL-IT-RAIN-BA" />
      <MarketChart feed={feed} />
      <OrderBook feed={feed} />
      <DepthChart feed={feed} />
      <TradeTape feed={feed} />
    </div>
  );
}
```

Which entry to import from:

| Entry | Needs React | For |
| --- | --- | --- |
| `@clobber/ui` | yes | the React components and the hooks |
| `@clobber/ui/vanilla` | no | the mount functions, plain DOM |
| `@clobber/ui/core` | no | the feed client and the decimal arithmetic, no markup |
| `@clobber/ui/clobber-ui.css` | no | the stylesheet and the skins |

React is an optional peer dependency, so a page that never imports the root never installs it.

## The widget contract

Every mount function returns the same four things, and that is the entire surface:

| | |
| --- | --- |
| `update(state)` | new data, cheap enough for every frame of the feed |
| `setStatus(status)` | the connection light: connecting, live, resyncing, closed |
| `retheme()` | re-read the skin, for the canvas widgets that cannot inherit a variable |
| `destroy()` | remove the markup, release observers and listeners |

`mountMarket` composes summary, chart, book, depth, tape and ticket over one connection and
coalesces painting into a single animation frame. `mountVenueTicker` runs the strip over its own.

`panels` is which of the six it draws, and the subscription follows the list rather than the
other way round: a page with no chart never asks for a candles channel, and one with no tape
never asks for trades. `setPanels` changes the set while the page runs and reconnects only when
the channels the new set needs are not the ones already subscribed. `setReference` hands the
summary a baseline it learned late (the first price of the session, an open its backend fetched
after the page was drawn), and `onInterval` reports the chart's own interval picker, which is
the only way a host knows what the chart is showing.

## Components

| Mount | React | What it is |
| --- | --- | --- |
| `mountOrderBook` | `<OrderBook>` | the ladder, cumulative totals in decimal, click a level for its price |
| `mountDepthChart` | `<DepthChart>` | cumulative depth as a shape, canvas, no charting dependency |
| `mountCandleChart` | `<MarketChart>` | candles and volume on lightweight-charts, forming bar updated in place |
| `mountTradeTape` | `<TradeTape>` | the public tape, coloured by the side that took liquidity |
| `mountMarketSummary` | `<MarketSummary>` | last, move, touch, 24h volume, lifecycle badge |
| `mountTickerBanner` | `<TickerBanner>` | the venue strip, fed by `VenueFeed` |
| `mountOrderTicket` | `<OrderTicket>` | the ticket, collateral priced per market kind |
| `mountMarket` | compose the hooks | the whole page in one call |
| `mountVenueTicker` | `<TickerBanner>` + `useVenueFeed` | the strip with its own connection |

React hooks: `useMarketFeed` (status, book, trades, ticker, candles, lifecycle for one market),
`useOrderBook`, `useTrades`, `useCandles`, `useMarket` (views of that same connection), and
`useVenueFeed` (a row per market of the environment, which is what `<TickerBanner>` takes).

Events, for everywhere else: `on(event, handler)` on a `FeedClient` or on the page `mountMarket`
returns, and it hands back its own unsubscribe. The events are `status`, `book`, `trade`,
`ticker`, `candle`, `market`, `disconnect`, and `message`, which is every frame as it arrived,
uninterpreted, for a log or a debugger. `disconnect` carries the close code the venue used
(`4001` a credential it refused, `4029` too many connections for that credential, `4040`
migrating, and the rest of the contract's table) so a page can say which one it was; the client
reconnects either way. A subscription taken on the page survives an interval change, which
rebuilds the connection underneath it. A handler that throws is reported and the others still run.

```js
const stop = feed.on("trade", (t) => tally(t));
feed.on("status", (s) => (light.dataset.status = s));
stop();
```

## Credentials

Read components take the environment's publishable key (`pk_`), or a short-lived feed token via a
`getToken` callback: your backend mints one with `POST /v1/feed_tokens`, and the client mints again
on every reconnect, so fifteen-minute tokens live forever from the component's point of view.

`OrderTicket` never accepts an API key, as a property of its types: orders go through a
`SubmitAdapter` function you supply, which calls your backend, which signs with your key. An API
key in a browser is every account on your platform.

That adapter is the whole write side, and the ticket is only the first thing that fills a
`SubmitOrder` in. A text message, a bot callback, a wallet signature and an agent's tool call
produce the same fields and end in the same `POST /v1/orders`, with your key on your backend or
the user's own account key in the client. The gallery's **Order channels** section runs five of
them (SMS, Telegram, WhatsApp, a browser wallet, an agent with a `place_order` tool) against the
simulated venue, with the webhook handler beside each one: what changes per channel is which
field names the sender and which one is safe as the idempotency key.

Two things a `pk_` cannot do, because REST refuses it by design:

- **Candle history.** The feed publishes the forming bucket and nothing older. Past candles come
  from `GET /v1/markets/{symbol}/candles` through your backend and reach the chart through
  `mountMarket`'s `history` callback.
- **A 24 hour open.** Pass `references` to `VenueFeed` or `reference` to the summary and the change
  is labelled 24h; with no reference the change is measured from the first price the connection saw
  and is labelled session. The kit never labels one as the other.

## Theming

Four skins ship: `dashboard` (light, the default), `terminal`, `neon`, `contrast`. Set
`data-clobber-skin` on any ancestor, or pass `skin` to a single widget.

A skin is a set of CSS variables and nothing else, so a host writes its own by declaring the
tokens: `--clobber-font`, `--clobber-mono`, `--clobber-bg`, `--clobber-panel`, `--clobber-sunken`,
`--clobber-fg`, `--clobber-muted`, `--clobber-grid`, `--clobber-grid-soft`, `--clobber-bid`,
`--clobber-ask`, `--clobber-bid-wash`, `--clobber-ask-wash`, `--clobber-accent`,
`--clobber-accent-fg`, `--clobber-badge`, `--clobber-radius`, `--clobber-pad`, `--clobber-row`.
Undeclared tokens fall back to the dashboard skin. Never reach into the markup.

## A market as a link

`demo/share/` is the package as a page rather than as a dependency: point it at an environment
with a publishable key and it draws the market live, for anyone who opens the link. It ships at
[docs.clobberhq.com/ui/share/](https://docs.clobberhq.com/ui/share/), beside the gallery, and
loads the same bundle one directory up.

Three properties are the whole design. The credential rides in the fragment, which browsers never
send to a server, so the host of the page never sees the key. Identity is in the link and taste is
in the browser: the link says which environment and which market, while the skin, the panels and
the row counts live in `localStorage`, and a link carrying settings seeds them only on a first
visit. And a secret key pasted into it is refused loudly rather than quietly working, because the
one thing worse than a page that does not open is a page that opens with a key that can trade.

The link itself is one id: `#s=<token>`, packed by `encodeShare` and read back by `decodeShare`,
both exported from `@clobber/ui/core` so anything that hands out links (a dashboard, a backend)
builds the same ones. The readable form `#k=pk_...&u=wss://...&m=SYMBOL` still works and always
will: links already shared stay good, and it is the form to build by hand or debug by eye. Be
clear about what the token is: an encoding, not a secret. Whoever holds the link reads the same
publishable key back out of it, which is what publishable means. What it buys is a shorter link,
one field instead of four, and a URL that does not read like a spilled credential to the next
person in the channel.

## The gallery

`demo/` is the component gallery and the documentation page: every component live, in all five
skins, with the code beside it, plus the order channels, whose surfaces are the page's own markup
and whose orders cross the simulated book like any other. It runs on a simulated venue that speaks the real wire protocol
into the real client, so the buttons that force a sequence gap or drop the connection exercise the
recovery paths for real.

```
npm run demo        # builds, then serves http://localhost:5173/demo/ and /demo/share/
```

The gallery's install snippet pins a version and carries subresource integrity hashes, so it is
generated rather than typed: `make cdn-snippet` (from the repo root) reads what the CDN actually
serves for the latest published version, verifies unpkg and jsDelivr return the same bytes, and
writes the snippet. **Run it after every publish**; `ci-ui.yml` fails when the page names an older
version than the registry does.

Every example in it carries both languages, a vanilla tab and a react tab, and the choice is one
choice for the whole page (`?lang=react` links straight to it).

`demo/` is the source of the published gallery, which is a section of the reference at
docs.clobberhq.com/ui/ rather than a site of its own. `make gallery` (from the repo root) builds
the package and copies the page plus the bundle into `site/docs/ui/`, whose content is committed;
pushing to main deploys it with the rest of the site. Editing `site/docs/ui/` by hand is always
wrong: the next render discards it.

## Development

```
npm install
npm test                              # protocol suite, decimal arithmetic, widgets as DOM,
                                      # and the gallery's parser, agent and simulated venue
npm run typecheck
npm run build                         # dist/ (ESM + types), the standalone bundle, the stylesheet
node scripts/check-exports.mjs        # the built package, loaded the way a customer loads it
CLOBBERD_BIN=path/to/clobberd node scripts/live-check.mjs   # the real-cell gate
```

`scripts/check-exports.mjs` imports every path in the exports map out of `dist` through Node's own
resolver. It exists because 0.1.1 shipped extensionless relative imports, which a bundler resolves
and Node does not, and neither the typecheck nor the test suite noticed: all three read the source
rather than the artifact. `npm publish` runs it, and a published version is forever.

`scripts/live-check.mjs` boots a real clobberd, drives the package's own client with a `pk_`, kills
and restarts the cell underneath it, trades while the client is down, and proves the resynced book
equals the REST book byte for byte. It runs in nightly, since it needs the Go toolchain.
