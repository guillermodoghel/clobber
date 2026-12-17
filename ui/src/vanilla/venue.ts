// mountVenueTicker: the banner with its own connection, which is all a venue strip needs.
//
// One subscribe with no market filter covers the environment, so a page that shows twelve
// markets moving costs one WebSocket and one publishable key. A host that already runs a
// VenueFeed (a page with its own state) mounts the banner directly and feeds it instead.

import { Credential, FeedStatus, WebSocketLike } from "../core/feed.js";
import { VenueFeed, VenueMarket } from "../core/venue.js";
import { TickerBannerOptions, TickerBannerWidget, mountTickerBanner } from "./ticker.js";

export interface VenueTickerOptions extends TickerBannerOptions {
  url: string;
  credential: Credential;
  /** Restrict to these symbols. Omitted means every market of the environment. */
  markets?: string[];
  /** Known reference prices per symbol, which is what makes the change a 24 hour number. */
  references?: Record<string, string>;
  webSocket?: (url: string) => WebSocketLike;
  onStatus?: (status: FeedStatus) => void;
  onMarkets?: (markets: VenueMarket[]) => void;
}

export interface VenueTicker {
  readonly el: HTMLElement;
  readonly banner: TickerBannerWidget;
  markets(): VenueMarket[];
  destroy(): void;
}

export function mountVenueTicker(opts: VenueTickerOptions): VenueTicker {
  const banner = mountTickerBanner(opts);
  const feed = new VenueFeed({
    url: opts.url,
    credential: opts.credential,
    markets: opts.markets,
    references: opts.references,
    webSocket: opts.webSocket,
    onStatus: (s) => {
      banner.setStatus(s);
      opts.onStatus?.(s);
    },
    onUpdate: (markets) => {
      banner.update(markets);
      opts.onMarkets?.(markets);
    },
  });
  feed.connect();
  return {
    el: banner.el,
    banner,
    markets: () => feed.markets(),
    destroy() {
      feed.close();
      banner.destroy();
    },
  };
}
