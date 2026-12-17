// A venue that never existed, speaking the protocol that does.
//
// The gallery has to run with no cell, no key and no network, and it still has to prove the
// parts of the kit that only show themselves on a real connection: the snapshot that anchors a
// book, the prev chain, the resync after a gap, the reconnect after a close. So the simulator is
// not a set of fixtures handed to the widgets. It is a transport: it implements the same
// WebSocketLike the FeedClient takes, and every frame it sends is shaped exactly like the wire's,
// per-market seq shared across book and trades, absolute sizes in deltas, derived channels
// unchained. The widgets on this page are driven by the real client, and the two buttons under
// the gallery (force a gap, drop the connection) exercise the recovery paths for real.
//
// Everything random here is seeded, so the page looks the same on every load and a screenshot
// taken today matches one taken tomorrow.

function mulberry32(seed) {
  let a = seed >>> 0;
  return function random() {
    a = (a + 0x6d2b79f5) >>> 0;
    let t = a;
    t = Math.imul(t ^ (t >>> 15), t | 1);
    t ^= t + Math.imul(t ^ (t >>> 7), t | 61);
    return ((t ^ (t >>> 14)) >>> 0) / 4294967296;
  };
}

const MARKETS = [
  { symbol: "WILL-IT-RAIN-BA", kind: "binary", tick: 0.01, scale: 2, qtyScale: 0, mid: 0.61, sigma: 0.006, size: 240 },
  { symbol: "FED-CUTS-MAR", kind: "binary", tick: 0.01, scale: 2, qtyScale: 0, mid: 0.72, sigma: 0.005, size: 900 },
  { symbol: "BTC-EOY-120K", kind: "binary", tick: 0.01, scale: 2, qtyScale: 0, mid: 0.38, sigma: 0.008, size: 520 },
  { symbol: "TEMP-BA-MAX", kind: "scalar", tick: 0.1, scale: 1, qtyScale: 0, mid: 28.4, sigma: 0.09, size: 140, min: "0.0", max: "45.0" },
  { symbol: "TURNOUT-PCT", kind: "scalar", tick: 0.1, scale: 1, qtyScale: 0, mid: 63.5, sigma: 0.07, size: 180, min: "0.0", max: "100.0" },
  { symbol: "SOL-USDC", kind: "pair", tick: 0.01, scale: 2, qtyScale: 2, mid: 142.3, sigma: 0.07, size: 38 },
  { symbol: "ETH-USDC", kind: "pair", tick: 0.1, scale: 1, qtyScale: 3, mid: 3124.6, sigma: 1.1, size: 12 },
];

const INTERVAL_SECONDS = { "1m": 60, "5m": 300, "1h": 3600, "1d": 86400 };

export function createSimVenue(options = {}) {
  const rand = mulberry32(options.seed ?? 20260914);
  const levels = options.levels ?? 14;
  const sockets = new Set();
  const state = new Map();

  for (const spec of MARKETS) {
    state.set(spec.symbol, {
      spec,
      mid: spec.mid,
      seq: 1000,
      prev: 0,
      last: spec.mid,
      volume: Math.round(2000 + rand() * 40000),
      status: "open",
      bids: new Map(),
      asks: new Map(),
      candles: new Map(),
      gap: false,
    });
  }

  const fmt = (value, scale) => value.toFixed(scale);
  const round = (value, tick) => Math.round(value / tick) * tick;

  /** quote rebuilds one side's ladder around the mid and returns only what changed, which is
   * what a delta is: an assignment per level, size zero to remove. */
  function quote(m, side) {
    const { spec } = m;
    const target = new Map();
    for (let i = 1; i <= levels; i++) {
      const price = side === "bid" ? m.mid - i * spec.tick : m.mid + i * spec.tick;
      if (spec.kind === "binary" && (price <= 0 || price >= 1)) continue;
      if (price <= 0) continue;
      const decay = 1 + i * 0.35;
      const noise = 0.6 + rand() * 0.9;
      const size = Math.max(1, Math.round((spec.size / decay) * noise));
      target.set(fmt(round(price, spec.tick), spec.scale), String(size));
    }
    const book = side === "bid" ? m.bids : m.asks;
    const changes = [];
    for (const [price, size] of target) {
      if (book.get(price) !== size) changes.push([price, size]);
    }
    for (const price of book.keys()) {
      if (!target.has(price)) changes.push([price, "0"]);
    }
    for (const [price, size] of changes) {
      if (size === "0") book.delete(price);
      else book.set(price, size);
    }
    return changes;
  }

  function levelsOf(m, side) {
    const book = side === "bid" ? m.bids : m.asks;
    const rows = [...book.entries()];
    rows.sort((a, b) => (side === "bid" ? Number(b[0]) - Number(a[0]) : Number(a[0]) - Number(b[0])));
    return rows;
  }

  function bump(m) {
    m.prev = m.seq;
    m.seq += m.gap ? 2 : 1; // a forced gap skips one, exactly what loss looks like to a client
    m.gap = false;
    return m.seq;
  }

  function broadcast(symbol, channel, frame) {
    for (const socket of sockets) {
      if (socket.wants(symbol, channel)) socket.deliver({ ...frame, channel, market: symbol, symbol });
    }
  }

  function candleFor(m, interval, at) {
    const secs = INTERVAL_SECONDS[interval];
    const bucket = Math.floor(at / (secs * 1000)) * secs;
    const key = `${interval}:${bucket}`;
    let c = m.candles.get(key);
    if (!c) {
      c = { bucket, open: m.last, high: m.last, low: m.last, close: m.last, volume: 0, trades: 0 };
      m.candles.set(key, c);
    }
    return c;
  }

  function trade(m, at) {
    const { spec } = m;
    const side = rand() > 0.5 ? "buy" : "sell";
    const rows = levelsOf(m, side === "buy" ? "ask" : "bid");
    if (rows.length === 0) return;
    const [price, size] = rows[0];
    const qty = Math.max(1, Math.round(Number(size) * (0.1 + rand() * 0.5)));
    const remaining = Math.max(0, Number(size) - qty);
    const book = side === "buy" ? m.asks : m.bids;
    if (remaining === 0) book.delete(price);
    else book.set(price, String(remaining));

    const ts = new Date(at).toISOString();
    const qtyText = spec.qtyScale > 0 ? (qty / 10 ** spec.qtyScale).toFixed(spec.qtyScale) : String(qty);
    broadcast(m.spec.symbol, "book", {
      seq: bump(m),
      prev: m.prev,
      bids: side === "sell" ? [[price, String(remaining)]] : [],
      asks: side === "buy" ? [[price, String(remaining)]] : [],
      ts,
    });
    broadcast(m.spec.symbol, "trades", {
      seq: bump(m),
      prev: m.prev,
      price,
      qty: qtyText,
      taker_side: side,
      ts,
    });
    m.last = Number(price);
    m.volume += qty;
    for (const interval of Object.keys(INTERVAL_SECONDS)) {
      const c = candleFor(m, interval, at);
      c.high = Math.max(c.high, m.last);
      c.low = Math.min(c.low, m.last);
      c.close = m.last;
      c.volume += qty;
      c.trades += 1;
    }
  }

  let timer = null;
  let tickerTimer = null;

  function step() {
    const at = Date.now();
    for (const m of state.values()) {
      if (m.status !== "open") continue;
      const { spec } = m;
      let next = m.mid + (rand() - 0.5) * 2 * spec.sigma;
      if (spec.kind === "binary") next = Math.min(0.97, Math.max(0.03, next));
      if (spec.kind === "scalar") {
        next = Math.min(Number(spec.max) * 0.95, Math.max(Number(spec.min) + spec.tick * 4, next));
      }
      m.mid = round(next, spec.tick);
      const bids = quote(m, "bid");
      const asks = quote(m, "ask");
      if (bids.length || asks.length) {
        broadcast(spec.symbol, "book", {
          seq: bump(m),
          prev: m.prev,
          bids,
          asks,
          ts: new Date(at).toISOString(),
        });
      }
      if (rand() < 0.55) trade(m, at);
    }
  }

  function tickers() {
    const at = new Date().toISOString();
    for (const m of state.values()) {
      const bid = levelsOf(m, "bid")[0];
      const ask = levelsOf(m, "ask")[0];
      broadcast(m.spec.symbol, "ticker", {
        seq: m.seq,
        best_bid: bid?.[0],
        bid_qty: bid?.[1],
        best_ask: ask?.[0],
        ask_qty: ask?.[1],
        last_price: fmt(m.last, m.spec.scale),
        volume_24h: String(m.volume),
        ts: at,
      });
      for (const interval of Object.keys(INTERVAL_SECONDS)) {
        const c = candleFor(m, interval, Date.now());
        broadcast(m.spec.symbol, `candles.${interval}`, {
          seq: m.seq,
          time: new Date(c.bucket * 1000).toISOString(),
          open: fmt(c.open, m.spec.scale),
          high: fmt(c.high, m.spec.scale),
          low: fmt(c.low, m.spec.scale),
          close: fmt(c.close, m.spec.scale),
          volume: String(c.volume),
          trades: c.trades,
          closed: false,
        });
      }
    }
  }

  function start(speed = 1) {
    stop();
    timer = setInterval(step, Math.max(80, 420 / speed));
    tickerTimer = setInterval(tickers, 1000);
  }

  function stop() {
    if (timer) clearInterval(timer);
    if (tickerTimer) clearInterval(tickerTimer);
    timer = null;
    tickerTimer = null;
  }

  // Seed every book once so a first subscriber gets a full snapshot rather than a blank ladder.
  for (const m of state.values()) {
    quote(m, "bid");
    quote(m, "ask");
  }
  start(options.speed ?? 1);

  /** transport is the WebSocketLike the FeedClient dials. One per connection, which is how the
   * page can run a market view and a venue banner side by side, each with its own subscription
   * and its own sequence bookkeeping, exactly as two browser tabs would. */
  function transport() {
    let closed = false;
    const subs = { all: new Set(), perMarket: new Map() };
    const socket = {
      onopen: null,
      onmessage: null,
      onclose: null,
      onerror: null,
      send(data) {
        const frame = JSON.parse(data);
        if (frame.op === "auth") return;
        if (frame.op !== "subscribe") return;
        const channels = frame.channels ?? [];
        const symbols = frame.markets && frame.markets.length ? frame.markets : [...state.keys()];
        if (!frame.markets || frame.markets.length === 0) {
          for (const ch of channels) subs.all.add(ch);
        } else {
          for (const symbol of symbols) {
            const set = subs.perMarket.get(symbol) ?? new Set();
            for (const ch of channels) set.add(ch);
            subs.perMarket.set(symbol, set);
          }
        }
        socket.deliver({ type: "subscribed", channels, markets: symbols });
        if (channels.includes("book")) {
          for (const symbol of symbols) {
            const m = state.get(symbol);
            if (!m) continue;
            socket.deliver({
              type: "snapshot",
              channel: "book",
              market: symbol,
              symbol,
              seq: m.seq,
              bids: levelsOf(m, "bid"),
              asks: levelsOf(m, "ask"),
              ts: new Date().toISOString(),
            });
          }
        }
      },
      close() {
        if (closed) return;
        closed = true;
        sockets.delete(socket);
        socket.onclose?.({ code: 1000 });
      },
      wants(symbol, channel) {
        if (closed) return false;
        if (subs.all.has(channel)) return true;
        return Boolean(subs.perMarket.get(symbol)?.has(channel));
      },
      deliver(frame) {
        if (closed) return;
        socket.onmessage?.({ data: JSON.stringify(frame) });
      },
    };
    sockets.add(socket);
    setTimeout(() => {
      if (!closed) socket.onopen?.();
    }, 0);
    return socket;
  }

  /** fmtLike writes a size the way the level it replaces was written, so a partially consumed
   * level does not suddenly grow decimals the rest of the ladder does not have. */
  function fmtLike(sample, value) {
    const places = sample.includes(".") ? sample.split(".")[1].length : 0;
    return value.toFixed(places);
  }

  /** submit is the write side of the simulator: it crosses an order against the resting book,
   * rests what is left of a gtc limit, and publishes both as ordinary frames. It is not the
   * engine and does not pretend to be one (no accounts, no holds, no fees, no self trade
   * prevention). It exists so an order placed on this page, from the ticket or from one of the
   * channel surfaces, moves the same ladder every widget here is drawing and comes back on the
   * public tape, which is the one claim the write side of the kit makes. */
  function submit(order) {
    const m = state.get(order.market);
    if (!m) return { ok: false, error: `unknown market ${order.market}` };
    if (m.status !== "open") return { ok: false, error: `${order.market} is ${m.status}` };
    const { spec } = m;
    const want = Number(order.qty);
    if (!Number.isFinite(want) || want <= 0) return { ok: false, error: "size must be positive" };
    const isLimit = order.type !== "market";
    const limit = isLimit ? Number(order.price) : null;
    if (isLimit && !Number.isFinite(limit)) return { ok: false, error: "price is required on a limit order" };

    const restingSide = order.side === "buy" ? "ask" : "bid";
    const reachable = levelsOf(m, restingSide).filter(([price]) =>
      limit === null || (order.side === "buy" ? Number(price) <= limit : Number(price) >= limit),
    );
    const available = reachable.reduce((sum, [, size]) => sum + Number(size), 0);
    if (order.postOnly && reachable.length > 0) {
      return { ok: false, error: "would_take_liquidity: a post only order may not cross" };
    }
    if (order.timeInForce === "fok" && available < want) {
      return { ok: false, error: `fok: only ${available} resting at your limit` };
    }
    if (!isLimit && available === 0) return { ok: false, error: "no resting liquidity to sweep" };

    const at = Date.now();
    const ts = new Date(at).toISOString();
    const book = restingSide === "ask" ? m.asks : m.bids;
    const touched = [];
    const fills = [];
    let left = want;
    let notional = 0;
    for (const [price, size] of reachable) {
      if (left <= 0) break;
      const take = Math.min(left, Number(size));
      const rest = Number(size) - take;
      const text = rest <= 0 ? "0" : fmtLike(size, rest);
      if (rest <= 0) book.delete(price);
      else book.set(price, text);
      touched.push([price, text]);
      fills.push([price, take]);
      left -= take;
      notional += take * Number(price);
    }

    // What rests is a level like any other, on our own side, at our own limit. The market maker
    // requotes around the mid on its next step, so a resting order here lives until the ladder
    // moves past it, exactly as one does on a real book with an active maker.
    let restingQty = 0;
    if (left > 0 && isLimit && (order.timeInForce ?? "gtc") === "gtc") {
      const own = order.side === "buy" ? m.bids : m.asks;
      const key = fmt(round(limit, spec.tick), spec.scale);
      const current = own.get(key);
      const total = (current ? Number(current) : 0) + left;
      own.set(key, fmtLike(current ?? "0", total));
      touched.push([key, own.get(key)]);
      restingQty = left;
      left = 0;
    }

    const ourSideChanges = touched.filter(([price]) => (order.side === "buy" ? m.bids.has(price) : m.asks.has(price)));
    const bids = order.side === "buy" ? ourSideChanges : touched.filter((t) => !ourSideChanges.includes(t));
    const asks = order.side === "buy" ? touched.filter((t) => !ourSideChanges.includes(t)) : ourSideChanges;
    if (touched.length) {
      broadcast(spec.symbol, "book", { seq: bump(m), prev: m.prev, bids, asks, ts });
    }
    for (const [price, qty] of fills) {
      const qtyText = spec.qtyScale > 0 ? qty.toFixed(spec.qtyScale) : String(qty);
      broadcast(spec.symbol, "trades", {
        seq: bump(m),
        prev: m.prev,
        price,
        qty: qtyText,
        taker_side: order.side,
        ts,
      });
      m.last = Number(price);
      m.volume += qty;
      for (const interval of Object.keys(INTERVAL_SECONDS)) {
        const c = candleFor(m, interval, at);
        c.high = Math.max(c.high, m.last);
        c.low = Math.min(c.low, m.last);
        c.close = m.last;
        c.volume += qty;
        c.trades += 1;
      }
    }

    const filled = want - left - restingQty;
    const status = filled >= want ? "filled" : restingQty > 0 ? (filled > 0 ? "partially_filled" : "open") : filled > 0 ? "partially_filled" : "expired";
    return {
      ok: true,
      orderId: "ord_" + Math.floor(rand() * 0xffffffff).toString(36).padStart(7, "0").slice(0, 7),
      status,
      market: spec.symbol,
      side: order.side,
      filledQty: spec.qtyScale > 0 ? filled.toFixed(spec.qtyScale) : String(filled),
      restingQty: spec.qtyScale > 0 ? restingQty.toFixed(spec.qtyScale) : String(restingQty),
      avgPrice: filled > 0 ? fmt(notional / filled, Math.max(spec.scale, 2)) : null,
      seq: m.seq,
    };
  }

  return {
    markets: MARKETS.map((m) => ({ ...m })),
    /** The touch, for a surface that has to name a price before it has a feed of its own. */
    top(symbol) {
      const m = state.get(symbol);
      if (!m) return null;
      const bid = levelsOf(m, "bid")[0];
      const ask = levelsOf(m, "ask")[0];
      return {
        bid: bid?.[0] ?? null,
        bidQty: bid?.[1] ?? null,
        ask: ask?.[0] ?? null,
        askQty: ask?.[1] ?? null,
        last: fmt(m.last, m.spec.scale),
        status: m.status,
      };
    },
    submit,
    market: (symbol) => MARKETS.find((m) => m.symbol === symbol),
    transport,
    /** The past, for the chart. A real page loads this from GET /v1/markets/{symbol}/candles
     * through its own backend, because a publishable key opens the feed and nothing else. */
    history(symbol, interval, buckets = 120) {
      const m = state.get(symbol);
      if (!m) return [];
      const secs = INTERVAL_SECONDS[interval] ?? 60;
      const now = Math.floor(Date.now() / (secs * 1000)) * secs;
      const walk = mulberry32(symbol.length * 7919 + secs);
      const out = [];
      // Walk backwards from where the market is now, then read the series forwards: a history
      // that walked forward from the current price would end somewhere else, and the chart would
      // show a step where the past meets the live candle.
      let price = m.mid;
      for (let i = 1; i <= buckets; i++) {
        const drift = (walk() - 0.5) * 2 * m.spec.sigma * 4;
        const close = price;
        const open = Math.max(m.spec.tick, round(close - drift, m.spec.tick));
        const high = Math.max(open, close) + walk() * m.spec.sigma * 2;
        const low = Math.max(m.spec.tick, Math.min(open, close) - walk() * m.spec.sigma * 2);
        out.unshift({
          interval,
          market: symbol,
          seq: 0,
          time: new Date((now - i * secs) * 1000).toISOString(),
          open: fmt(open, m.spec.scale),
          high: fmt(round(high, m.spec.tick), m.spec.scale),
          low: fmt(round(low, m.spec.tick), m.spec.scale),
          close: fmt(close, m.spec.scale),
          volume: String(Math.round(200 + walk() * 4000)),
          trades: Math.round(4 + walk() * 60),
          closed: true,
        });
        price = open;
      }
      return out;
    },
    /** Controls the gallery exposes, because a kit that claims to survive loss should be made to
     * prove it in front of the reader. */
    forceGap(symbol) {
      const m = symbol ? state.get(symbol) : [...state.values()][0];
      if (m) m.gap = true;
    },
    dropConnections() {
      for (const socket of [...sockets]) socket.close();
    },
    halt(symbol) {
      const m = state.get(symbol);
      if (!m) return;
      m.status = m.status === "open" ? "halted" : "open";
      broadcast(symbol, "markets", {
        event: m.status === "open" ? "market.resumed" : "market.halted",
        status: m.status,
        ts: new Date().toISOString(),
      });
      return m.status;
    },
    setSpeed(speed) {
      start(speed);
    },
    stop,
  };
}
