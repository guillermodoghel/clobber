// The gallery's wiring. It uses the published bundle (window.ClobberUI, copied next to this
// file by the build), not the source, so the page is a customer of the same artifact a
// script tag downloads: if the bundle is broken, this page is broken, which is the point.

import { createSimVenue } from "./sim.js";
import { mountChannels } from "./channels.js";

const UI = window.ClobberUI;
const venue = createSimVenue();
const DEMO = "WILL-IT-RAIN-BA";
const PAGE_MARKET = "SOL-USDC";
const FEED_URL = "wss://feed.simulated.local";
const CREDENTIAL = { publishableKey: "pk_demo_gallery" };
const transport = () => venue.transport();

const stage = (name) => document.querySelector(`[data-stage="${name}"]`);
const log = document.getElementById("log");

function line(text, kind) {
  if (!log) return;
  const row = document.createElement("div");
  const at = new Date().toISOString().slice(11, 19);
  row.innerHTML = `<b>${at}</b> <span class="${kind ?? ""}">${text}</span>`;
  log.appendChild(row);
  while (log.childElementCount > 200) log.firstElementChild.remove();
  log.scrollTop = log.scrollHeight;
}

// ------------------------------------------------------------------ 24h opens
// A real page gets these from its own backend, which holds the key REST wants. Here the
// simulator's own past answers the same question, so the strip can honestly say 24h.
const references = {};
for (const m of venue.markets) {
  const past = venue.history(m.symbol, "1h", 24);
  if (past.length) references[m.symbol] = past[0].open;
}

// ------------------------------------------------------------------ the venue strip
// One strip, in the section that documents it. It used to run across the top of the page as well,
// which made the same component furniture and example at once and said nothing twice.
const banner = UI.mountVenueTicker({
  target: stage("banner2"),
  url: FEED_URL,
  credential: CREDENTIAL,
  references,
  webSocket: transport,
  brand: "CLOBBER SANDBOX",
  speed: 45,
  onSelect: (symbol) => line(`banner: clicked <b>${symbol}</b>`),
});

// ------------------------------------------------------------------ one market, five widgets
const book = UI.mountOrderBook({
  target: stage("book"),
  depth: 12,
  onPrice: (level) => {
    ticket.setPrice(level.price);
    ticket.setSide(level.side === "ask" ? "buy" : "sell");
    line(`book: took <b>${level.price}</b> into the ticket`);
  },
});
const depth = UI.mountDepthChart({ target: stage("depth"), depth: 40 });
const tape = UI.mountTradeTape({ target: stage("tape"), rows: 14 });
const summary = UI.mountMarketSummary({
  target: stage("summary"),
  market: DEMO,
  referenceLabel: "24h",
});
const chart = UI.mountCandleChart({
  target: stage("candles"),
  intervals: ["1m", "5m", "1h", "1d"],
  interval: "1m",
  onInterval: (iv) => {
    line(`chart: interval <b>${iv}</b>, resubscribing`);
    connect(iv);
  },
});
const DEMO_MARKET = {
  symbol: DEMO,
  kind: "binary",
  tickSize: "0.01",
  lotSize: "1",
  settlementCurrency: "USDC",
};

// The write side of the page is the simulator's book, not a timeout that answers ok. An order
// from the ticket crosses what is resting, prints on the tape, and comes back with the status it
// actually reached, which is the only way the rejections a ticket can produce (post only that
// would cross, fok with nothing behind it) are visible in a gallery.
function placeOnSim(order, via) {
  const result = venue.submit(order);
  line(
    `${via}: ${order.side} ${order.qty} ${order.market} @ ${order.price ?? "market"} ` +
      `-> ${result.ok ? result.status : result.error}`,
    result.ok ? "good" : "warn",
  );
  return result.ok ? { ok: true, orderId: result.orderId } : { ok: false, error: result.error };
}

const ticket = UI.mountOrderTicket({
  target: stage("ticket"),
  market: DEMO_MARKET,
  defaults: { qty: "25" },
  submit: async (order) => placeOnSim(order, "ticket"),
});

// ------------------------------------------------------------------ the skin gallery
const SKINS = ["dashboard", "terminal", "neon", "contrast"];
const gallery = [];
const grid = document.getElementById("skin-grid");
for (const skin of SKINS) {
  const cell = document.createElement("div");
  cell.className = "skin-cell";
  const name = document.createElement("div");
  name.className = "skin-name";
  name.textContent = skin;
  const host = document.createElement("div");
  host.className = "stage";
  host.dataset.clobberSkin = skin;
  host.dataset.pinned = "1";
  cell.append(name, host);
  grid.appendChild(cell);
  gallery.push({
    summary: UI.mountMarketSummary({ target: host, market: DEMO, title: "" }),
    book: UI.mountOrderBook({ target: host, depth: 6, title: "" }),
  });
}

// ------------------------------------------------------------------ the whole page
const page = UI.mountMarket({
  target: stage("page"),
  url: FEED_URL,
  credential: CREDENTIAL,
  webSocket: transport,
  market: {
    symbol: PAGE_MARKET,
    kind: "pair",
    tickSize: "0.01",
    lotSize: "0.01",
    settlementCurrency: "USDC",
    baseCurrency: "SOL",
  },
  interval: "1m",
  depth: 9,
  tapeRows: 12,
  reference: references[PAGE_MARKET],
  history: (iv) => venue.history(PAGE_MARKET, iv, 140),
  submit: async (order) => placeOnSim(order, "page ticket"),
});

// ------------------------------------------------------------------ order channels
// Five doors onto the same adapter. The surfaces are the gallery's own markup, not components:
// what the kit contributes here is the shape of the order and the tape the fill returns on.
const channelTape = UI.mountTradeTape({ target: stage("channel-tape"), rows: 8, title: "Public tape" });
const channels = mountChannels({
  root: stage("channels"),
  tabs: [...document.querySelectorAll(".chantab")],
  codes: [...document.querySelectorAll("[data-channels] pre[data-channel]")],
  venue,
  market: DEMO_MARKET,
  submit: (order) => venue.submit(order),
  log: line,
});

// ------------------------------------------------------------------ the shared connection
// Everything in the single-widget sections is painted from one client, the same discipline
// mountMarket follows internally: one socket, one book, one sequence.
let client = null;
let trades = [];
let candles = [];
let ticker = null;
let marketEvent = null;

function connect(interval) {
  client?.close();
  candles = venue.history(DEMO, interval, 140);
  chart.update(candles);
  client = new UI.FeedClient({
    url: FEED_URL,
    credential: CREDENTIAL,
    channels: ["book", "trades", "ticker", "markets", `candles.${interval}`],
    markets: [DEMO],
    webSocket: transport,
    onStatus: (status) => {
      for (const w of [book, depth, tape, summary, chart, channelTape]) w.setStatus(status);
      const kind = status === "live" ? "good" : status === "closed" ? "bad" : "warn";
      line(`feed: <b>${status}</b>`, kind);
    },
    onBook: (_market, state) => {
      book.update(state);
      depth.update(state);
      for (const cell of gallery) cell.book.update(state);
    },
    onTrade: (t) => {
      trades = [t, ...trades].slice(0, 40);
      tape.update(trades);
      channelTape.update(trades);
    },
    onTicker: (t) => {
      ticker = t;
      paintSummary();
    },
    onCandle: (c) => {
      const i = candles.findIndex((p) => p.time === c.time);
      if (i >= 0) candles[i] = c;
      else candles = [...candles, c].slice(-600);
      chart.update(candles);
    },
    onMarketEvent: (e) => {
      marketEvent = e;
      paintSummary();
      line(`markets: ${e.market} is <b>${e.status}</b>`, e.status === "open" ? "good" : "warn");
    },
  });
  client.connect();
}

function paintSummary() {
  const state = { ticker, event: marketEvent, reference: references[DEMO] };
  summary.update(state);
  for (const cell of gallery) cell.summary.update(state);
}

connect("1m");

// ------------------------------------------------------------------ the controls
// Each stage wears its own skin, picked next to it. A skin is a property of the component a
// reader is looking at, and one page wide switch cannot show two of them at once, which is the
// comparison this page exists to make. ?skin=neon still sets every stage, for a link or a
// screenshot.
const asked = new URLSearchParams(location.search).get("skin");
const START_SKIN = SKINS.includes(asked) ? asked : "dashboard";
document.body.dataset.clobberSkin = START_SKIN;

function pickerFor(stageEl, label, onPick) {
  const bar = document.createElement("div");
  bar.className = "stagebar";
  const tag = document.createElement("span");
  tag.className = "tl";
  tag.textContent = "skin";
  const select = document.createElement("select");
  select.setAttribute("aria-label", `skin for the ${label} demo`);
  for (const skin of SKINS) {
    const option = document.createElement("option");
    option.value = skin;
    option.textContent = skin;
    select.appendChild(option);
  }
  select.value = START_SKIN;
  stageEl.dataset.clobberSkin = START_SKIN;
  select.addEventListener("change", () => {
    stageEl.dataset.clobberSkin = select.value;
    onPick?.(select.value);
    line(`${label}: skin <b>${select.value}</b>`);
  });
  bar.append(tag, select);
  // The bar and its stage are one grid item. Inserted as a sibling it would take a cell of the
  // split by itself, pushing the stage into the column the code block lives in.
  const wrap = document.createElement("div");
  wrap.className = "demo";
  stageEl.parentElement.insertBefore(wrap, stageEl);
  wrap.append(bar, stageEl);
}

for (const [name, label, onPick] of [
  ["page", "market page", (skin) => page.setSkin(skin)],
  ["book", "order book"],
  ["depth", "depth"],
  ["candles", "candles"],
  ["tape", "trades"],
  ["summary", "summary"],
  ["banner2", "venue ticker"],
  ["ticket", "order ticket"],
]) {
  const stageEl = stage(name);
  if (stageEl) pickerFor(stageEl, label, onPick);
}

document.getElementById("speed").addEventListener("change", (ev) => {
  venue.setSpeed(Number(ev.target.value));
  line(`venue: speed <b>${ev.target.value}x</b>`);
});

document.getElementById("gap").addEventListener("click", () => {
  venue.forceGap(DEMO);
  line("venue: dropped a sequence on the wire, the client should re-anchor", "warn");
});

document.getElementById("drop").addEventListener("click", () => {
  venue.dropConnections();
  line("venue: closed every socket, the clients reconnect on their own backoff", "bad");
});

document.getElementById("halt").addEventListener("click", () => {
  const status = venue.halt(DEMO);
  line(`venue: ${DEMO} is now <b>${status}</b>`, status === "open" ? "good" : "warn");
});

// ------------------------------------------------------------------ chrome
// The page's own furniture, borrowed from the reference next door: the section the reader is in,
// the mobile menu, and the copy button on every code block.
const links = [...document.querySelectorAll('.sidebar a[href^="#"]')];
const spy = new IntersectionObserver(
  (entries) => {
    for (const entry of entries) {
      if (!entry.isIntersecting) continue;
      for (const a of links) a.classList.toggle("active", a.getAttribute("href") === `#${entry.target.id}`);
    }
  },
  { rootMargin: "-140px 0px -70% 0px" },
);
for (const section of document.querySelectorAll("section[id]")) spy.observe(section);

const menu = document.getElementById("menubtn");
const sidebar = document.getElementById("sidebar");
menu?.addEventListener("click", () => {
  const open = sidebar.classList.toggle("open");
  menu.setAttribute("aria-expanded", String(open));
});
sidebar?.addEventListener("click", (ev) => {
  if (ev.target instanceof HTMLAnchorElement) sidebar.classList.remove("open");
});

// The language tabs. One choice for the whole page, remembered, because a reader who works in
// React should not have to pick it once per example.
const LANG_KEY = "clobber-ui-lang";

function setLang(lang) {
  for (const block of document.querySelectorAll("[data-tabs]")) {
    for (const tab of block.querySelectorAll(".tab")) {
      tab.setAttribute("aria-selected", String(tab.dataset.lang === lang));
    }
    for (const pane of block.querySelectorAll("pre[data-lang]")) {
      pane.hidden = pane.dataset.lang !== lang;
    }
  }
  try {
    localStorage.setItem(LANG_KEY, lang);
  } catch {
    // a browser with storage blocked still gets the tabs, it just forgets the choice
  }
}

for (const tab of document.querySelectorAll(".tab")) {
  tab.addEventListener("click", () => setLang(tab.dataset.lang));
}

// React is the pane the markup ships selected, because it is what most readers want first.
// ?lang=vanilla links straight to the other one, and a click is remembered after that.
let wantLang = new URLSearchParams(location.search).get("lang");
if (wantLang !== "react" && wantLang !== "vanilla") {
  try {
    wantLang = localStorage.getItem(LANG_KEY);
  } catch {
    wantLang = null;
  }
}
if (wantLang === "vanilla") setLang("vanilla");

for (const button of document.querySelectorAll(".copy")) {
  button.addEventListener("click", () => {
    const block = button.closest(".codeblock");
    // the visible pane, so copy follows the tab
    const code = block?.querySelector("pre:not([hidden])") ?? block?.querySelector("pre");
    if (!code) return;
    void navigator.clipboard?.writeText(code.textContent ?? "").then(() => {
      button.classList.add("done");
      button.textContent = "copied";
      setTimeout(() => {
        button.classList.remove("done");
        button.textContent = "copy";
      }, 1400);
    });
  });
}

window.addEventListener("beforeunload", () => {
  client?.close();
  page.destroy();
  banner.destroy();
  channels.destroy();
  venue.stop();
});
