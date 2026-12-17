// The shareable market view: a page whose whole configuration is the link that opened it.
//
// Three rules shape it.
//
// 1. The credential travels in the fragment (`#k=pk_...`), never in the query. Browsers do not
//    send a fragment to the server, so the key stays between the people holding the link: this
//    origin's logs, its analytics and its cache never see it. Only a `pk_` is accepted, and a
//    pasted secret key is refused loudly instead of quietly working.
// 2. Identity is in the link, taste is in the browser. The link says which environment and which
//    market; the skin, the panels and the row counts live in localStorage, so the page a reader
//    comes back to is the one they left. A link that carries settings seeds them ONLY on a first
//    visit, which is what keeps somebody else's screenshot from repainting your page.
// 3. The page is a customer of the published package, exactly like the gallery: everything it
//    draws comes from window.ClobberUI, the same bundle a script tag downloads.

const UI = window.ClobberUI;

const SKINS = ["dashboard", "terminal", "neon", "contrast"];
const PANELS = ["summary", "chart", "book", "depth", "tape"];
const INTERVALS = ["1m", "5m", "1h", "1d"];
const DEPTHS = [8, 12, 16, 24];
const TAPES = [8, 14, 20, 30];
const STORE = "clobber.share.v1";
const KEY_RE = /^pk_(test|live)_[A-Za-z0-9._-]{4,}$/;

// The close codes from the contract's table, in the words a reader of this page needs. A code
// that is not here is a reconnect nobody has to be told about.
const CLOSES = {
  4001: "The feed refused this key. It may be revoked, it may belong to another environment, or it may not allow this page as an origin.",
  4003: "The feed closed the connection: a publishable key cannot read private channels.",
  4009: "This browser fell behind the feed and the venue dropped it. Reconnecting.",
  4029: "This environment is at its connection limit: too many people are watching on this key at once. Reconnecting.",
  4040: "The environment is moving to another cell. Reconnecting.",
};

const $ = (id) => document.getElementById(id);
const el = {
  bar: document.querySelector(".bar"),
  pick: $("pick"),
  light: $("light"),
  notice: $("notice"),
  view: $("view"),
  strip: $("strip"),
  market: $("market"),
  gate: $("gate"),
  form: $("form"),
  key: $("key"),
  env: $("env"),
  custom: $("custom"),
  customwrap: $("customwrap"),
  symbol: $("symbol"),
  gateErr: $("gate-err"),
  drawer: $("settings"),
  gear: $("gear"),
  copy: $("copy"),
};

// ------------------------------------------------------------------ settings

const DEFAULTS = {
  skin: "dashboard",
  panels: ["summary", "chart", "book", "depth", "tape"],
  interval: "1m",
  depth: 12,
  tape: 14,
  strip: true,
};

// Local storage throws rather than degrades in a private window and in a browser with site data
// blocked, and it can hand back anything at all, since it is a string somebody else may have
// written. Both ends are guarded and both fall back to the defaults.
function stored() {
  try {
    return JSON.parse(localStorage.getItem(STORE) || "null");
  } catch {
    return null;
  }
}

function remember(s) {
  try {
    localStorage.setItem(STORE, JSON.stringify(s));
  } catch {
    /* a viewer with storage blocked still gets the page, just not the memory of it */
  }
}

function forget() {
  try {
    localStorage.removeItem(STORE);
  } catch {
    /* nothing to forget */
  }
}

function clean(raw) {
  const s = { ...DEFAULTS, ...(raw && typeof raw === "object" ? raw : {}) };
  const panels = Array.isArray(s.panels) ? PANELS.filter((p) => s.panels.includes(p)) : [];
  return {
    skin: SKINS.includes(s.skin) ? s.skin : DEFAULTS.skin,
    panels: panels.length ? panels : DEFAULTS.panels,
    interval: INTERVALS.includes(s.interval) ? s.interval : DEFAULTS.interval,
    depth: DEPTHS.includes(Number(s.depth)) ? Number(s.depth) : DEFAULTS.depth,
    tape: TAPES.includes(Number(s.tape)) ? Number(s.tape) : DEFAULTS.tape,
    strip: s.strip !== false && s.strip !== "0",
  };
}

// ------------------------------------------------------------------ the link

// What a reader sees in the address bar is one id: `#s=<token>`. The package packs the
// environment, the endpoint and the market into it (ClobberUI.encodeShare), and the six
// characters below are this page's own business, the look, carried inside the same token when a
// link is copied on purpose. The token is an encoding and the page says so: a publishable key is
// made to be published, and the id only keeps a link from reading like a credential spill.
//
// The readable form (`#k=pk_...&u=wss://...&m=SYMBOL`) still works and always will: every link
// already shared stays good, a backend can build one by hand, and it is the form to reach for
// when something has to be debugged by eye.

const VIEW_LEN = 6;

function packView() {
  const bits = PANELS.reduce((acc, p, i) => acc | (settings.panels.includes(p) ? 1 << i : 0), 0);
  return [
    SKINS.indexOf(settings.skin),
    bits.toString(32),
    INTERVALS.indexOf(settings.interval),
    DEPTHS.indexOf(settings.depth),
    TAPES.indexOf(settings.tape),
    settings.strip ? 1 : 0,
  ].join("");
}

function unpackView(view) {
  if (!view || view.length !== VIEW_LEN) return null;
  const bits = parseInt(view[1], 32);
  if (!isFinite(bits)) return null;
  return {
    skin: SKINS[Number(view[0])],
    panels: PANELS.filter((_, i) => bits & (1 << i)),
    interval: INTERVALS[Number(view[2])],
    depth: DEPTHS[Number(view[3])],
    tape: TAPES[Number(view[4])],
    strip: view[5] !== "0",
  };
}

function readLink() {
  const p = new URLSearchParams(location.hash.replace(/^#/, ""));
  const token = (p.get("s") || "").trim();
  if (token) {
    const link = UI.decodeShare(token) || {};
    return {
      key: link.key || "",
      url: link.url || "",
      market: link.market || "",
      seed: unpackView(link.view),
      bad: !link.key && token.length > 0,
    };
  }
  const seeded = p.has("skin") || p.has("panels") || p.has("iv") || p.has("depth") || p.has("tape") || p.has("strip");
  return {
    key: (p.get("k") || "").trim(),
    url: (p.get("u") || "").trim(),
    market: (p.get("m") || "").trim(),
    seed: seeded
      ? {
          skin: p.get("skin"),
          panels: (p.get("panels") || "").split(",").filter(Boolean),
          interval: p.get("iv"),
          depth: p.get("depth"),
          tape: p.get("tape"),
          strip: p.get("strip") !== "0",
        }
      : null,
    bad: false,
  };
}

function shareId(withView) {
  try {
    return UI.encodeShare({
      key: cfg.key,
      url: cfg.url,
      market: cfg.market,
      view: withView ? packView() : undefined,
    });
  } catch {
    return "";
  }
}

// The address bar carries identity only, so a viewer's own taste never ends up in a link they
// did not mean to share. Copy link is the one that carries the look as well.
function writeLink() {
  const id = shareId(false);
  if (id) history.replaceState(null, "", location.pathname + "#s=" + id);
}

function shareLink() {
  const id = shareId(true);
  return location.origin + location.pathname + (id ? "#s=" + id : location.hash);
}

// ------------------------------------------------------------------ state

const link = readLink();
// A link's settings are a suggestion for a browser that has none of its own. Rule 2 above.
const settings = clean(stored() || link.seed);
let cfg = { key: link.key, url: link.url, market: link.market };
let page = null;
let venue = null;
let refused = 0;
let waiting = null;

const credential = () => ({ publishableKey: cfg.key });

function notice(text, kind) {
  el.notice.hidden = !text;
  el.notice.textContent = text || "";
  if (kind) el.notice.dataset.kind = kind;
  else delete el.notice.dataset.kind;
}

function light(status) {
  el.light.dataset.status = status;
  el.light.title = "feed: " + status;
}

// ------------------------------------------------------------------ the market page

function mountPage() {
  page?.destroy();
  page = null;
  if (!cfg.market) return;
  // The change needs something to be a change from, and a publishable key cannot fetch a 24
  // hour open: REST refuses it. So the baseline is the first price this connection saw and the
  // label says session, which is the kit's rule about never calling one the other.
  let baseline = false;
  page = UI.mountMarket({
    target: el.market,
    url: cfg.url,
    credential: credential(),
    market: cfg.market,
    panels: settings.panels,
    referenceLabel: "session",
    skin: settings.skin,
    interval: settings.interval,
    intervals: INTERVALS,
    depth: settings.depth,
    tapeRows: settings.tape,
    styles: false,
    onStatus: (s) => {
      light(s);
      if (s === "live") {
        refused = 0;
        notice("");
      }
    },
    onInterval: (iv) => {
      settings.interval = iv;
      remember(settings);
      paintDrawer();
    },
  });
  page.on("ticker", (t) => {
    if (!baseline && t.lastPrice) {
      baseline = true;
      page.setReference(t.lastPrice);
    }
  });
  page.on("disconnect", ({ code }) => {
    if (CLOSES[code]) notice(CLOSES[code]);
    // A refused credential is not a blip: retrying it forever would blink a status light at
    // somebody whose key is wrong. Three in a row and the page says so and asks for another.
    if (code === 4001 && ++refused >= 3) {
      teardown();
      openGate("The feed refused this key three times. Check that it belongs to this environment and that its allowed origins include " + location.host + ".");
    }
  });
}

function teardown() {
  page?.destroy();
  page = null;
  venue?.destroy();
  venue = null;
  if (waiting) clearTimeout(waiting);
  waiting = null;
}

// ------------------------------------------------------------------ the venue

// One connection for the environment (the strip and the market list) and one for the market on
// screen. The venue one is opened when it is needed and then kept: a page with the strip turned
// off and the picker untouched never subscribes venue wide at all.
function ensureVenue() {
  if (venue || !cfg.url || !cfg.key) return;
  venue = UI.mountVenueTicker({
    target: el.strip,
    url: cfg.url,
    credential: credential(),
    brand: brand(),
    speed: 45,
    styles: false,
    onSelect: (symbol) => choose(symbol),
    onMarkets: (markets) => paintMarkets(markets),
    onStatus: (s) => {
      if (!page) light(s);
    },
  });
  el.strip.hidden = !settings.strip;
}

// The strip's tab names the environment when the endpoint says which one it is, and says
// nothing clever when it does not: a tab reading "127" over an IP address is worse than a label.
function brand() {
  const host = cfg.url.replace(/^wss?:\/\//, "").split("/")[0];
  const named = /^feed-([a-z0-9-]+)\.clobberhq\.com/i.exec(host);
  if (named) return named[1].toUpperCase();
  if (/^feed\.clobberhq\.com/i.test(host)) return "CLOBBER";
  return "VENUE";
}

function paintMarkets(markets) {
  const symbols = markets.map((m) => m.symbol);
  // A market named in the link stays in the picker even when the environment has not mentioned
  // it, because the reader asked for that one and needs to see which one they are looking at.
  const known = !cfg.market || symbols.includes(cfg.market);
  if (!known) symbols.unshift(cfg.market);
  el.pick.innerHTML = "";
  if (!symbols.length) {
    const none = document.createElement("option");
    none.value = "";
    none.textContent = "no market yet";
    el.pick.appendChild(none);
    return;
  }
  for (const symbol of symbols) {
    const option = document.createElement("option");
    option.value = symbol;
    option.textContent = symbol;
    if (symbol === cfg.market) option.selected = true;
    el.pick.appendChild(option);
  }
  if (waiting) clearTimeout(waiting);
  waiting = null;
  if (!cfg.market) {
    // Nothing was named in the link, so the page opens on the first market the environment
    // reports rather than asking a reader to pick one before seeing anything.
    choose(symbols[0]);
  } else if (!known) {
    notice("This environment reports no market called " + cfg.market + ". Pick one from the list.");
  } else {
    notice("");
  }
}

function choose(symbol) {
  if (!symbol || symbol === cfg.market) return;
  cfg.market = symbol;
  writeLink();
  el.pick.value = symbol;
  mountPage();
}

// ------------------------------------------------------------------ the drawer

function paintDrawer() {
  $("skins").innerHTML = "";
  for (const skin of SKINS) {
    const b = document.createElement("button");
    b.type = "button";
    b.className = "chip";
    b.textContent = skin;
    b.setAttribute("aria-pressed", String(skin === settings.skin));
    b.addEventListener("click", () => {
      settings.skin = skin;
      document.body.dataset.clobberSkin = skin;
      page?.setSkin(skin);
      venue?.banner.retheme();
      remember(settings);
      paintDrawer();
    });
    $("skins").appendChild(b);
  }

  $("panels").innerHTML = "";
  for (const panel of PANELS) {
    const label = document.createElement("label");
    label.className = "check";
    const input = document.createElement("input");
    input.type = "checkbox";
    input.checked = settings.panels.includes(panel);
    input.addEventListener("change", () => {
      const next = PANELS.filter((p) => (p === panel ? input.checked : settings.panels.includes(p)));
      // A page with nothing on it is not a setting anybody means to choose.
      settings.panels = next.length ? next : [panel];
      remember(settings);
      page?.setPanels(settings.panels);
      paintDrawer();
    });
    const span = document.createElement("span");
    span.textContent = panel;
    label.append(input, span);
    $("panels").appendChild(label);
  }

  options($("interval"), INTERVALS, settings.interval, (v) => {
    settings.interval = v;
    remember(settings);
    mountPage();
  });
  options($("depth"), DEPTHS, settings.depth, (v) => {
    settings.depth = Number(v);
    remember(settings);
    mountPage();
  });
  options($("tape"), TAPES, settings.tape, (v) => {
    settings.tape = Number(v);
    remember(settings);
    mountPage();
  });

  const strip = $("strip-on");
  strip.checked = settings.strip;
  strip.onchange = () => {
    settings.strip = strip.checked;
    remember(settings);
    if (settings.strip) ensureVenue();
    el.strip.hidden = !settings.strip || !venue;
  };
}

function options(select, values, current, onPick) {
  select.innerHTML = "";
  for (const value of values) {
    const option = document.createElement("option");
    option.value = String(value);
    option.textContent = String(value);
    if (String(value) === String(current)) option.selected = true;
    select.appendChild(option);
  }
  select.onchange = () => onPick(select.value);
}

function drawer(open) {
  el.drawer.hidden = !open;
  el.gear.setAttribute("aria-expanded", String(open));
}

// ------------------------------------------------------------------ the gate

function openGate(message) {
  teardown();
  el.view.hidden = true;
  el.bar.hidden = true;
  el.gate.hidden = false;
  drawer(false);
  notice("");
  el.key.value = cfg.key || "";
  el.symbol.value = cfg.market || "";
  const known = Array.from(el.env.options).some((o) => o.value === cfg.url);
  if (cfg.url && !known) {
    el.env.value = "custom";
    el.custom.value = cfg.url;
    el.customwrap.hidden = false;
  } else if (cfg.url) {
    el.env.value = cfg.url;
  }
  gateError(message || "");
  el.key.focus();
}

function gateError(text) {
  el.gateErr.hidden = !text;
  el.gateErr.textContent = text || "";
}

function enter(next) {
  cfg = next;
  el.gate.hidden = true;
  el.bar.hidden = false;
  el.view.hidden = false;
  document.body.dataset.clobberSkin = settings.skin;
  writeLink();
  refused = 0;
  paintMarkets([]);
  if (cfg.market) {
    el.pick.value = cfg.market;
    mountPage();
  } else {
    notice("Looking for the markets in this environment.", "wait");
    // Nothing named and nothing arriving is a real state: an environment with no markets, or a
    // key that reaches a different one. Say so instead of spinning.
    waiting = setTimeout(() => {
      notice("No market has reported in yet. The environment may have none, or this key may not be the one that can see them.");
    }, 12000);
  }
  if (settings.strip || !cfg.market) ensureVenue();
  el.strip.hidden = !settings.strip;
}

el.env.addEventListener("change", () => {
  el.customwrap.hidden = el.env.value !== "custom";
  if (el.env.value === "custom") el.custom.focus();
});

el.form.addEventListener("submit", (event) => {
  event.preventDefault();
  const key = el.key.value.trim();
  if (/^(ck|sk)_/.test(key)) {
    gateError("That is a secret API key, not a publishable one. Rotate it now if it has been in a browser or a link, and paste the environment's pk_ key instead.");
    return;
  }
  if (!KEY_RE.test(key)) {
    gateError("A publishable key starts with pk_test_ or pk_live_. The dashboard shows it next to the environment's API keys.");
    return;
  }
  const url = el.env.value === "custom" ? el.custom.value.trim() : el.env.value;
  if (!/^wss?:\/\/.+/.test(url)) {
    gateError("The feed endpoint is a WebSocket URL, so it starts with wss://.");
    return;
  }
  enter({ key, url, market: el.symbol.value.trim().toUpperCase() });
});

el.pick.addEventListener("mousedown", ensureVenue);
el.pick.addEventListener("focus", ensureVenue);
el.pick.addEventListener("change", () => choose(el.pick.value));

el.gear.addEventListener("click", () => drawer(el.drawer.hidden));
$("close").addEventListener("click", () => drawer(false));
$("change").addEventListener("click", () => openGate(""));
$("forget").addEventListener("click", () => {
  forget();
  Object.assign(settings, DEFAULTS);
  document.body.dataset.clobberSkin = settings.skin;
  paintDrawer();
  mountPage();
  el.strip.hidden = !settings.strip;
  if (settings.strip) ensureVenue();
});

el.copy.addEventListener("click", async () => {
  const url = shareLink();
  const done = () => {
    el.copy.textContent = "Link copied";
    setTimeout(() => (el.copy.textContent = "Copy link"), 1600);
  };
  try {
    await navigator.clipboard.writeText(url);
    done();
  } catch {
    // Clipboard access is denied outside a secure context and in some embedded browsers. The
    // link is the whole product here, so it gets shown rather than lost.
    notice(url, "wait");
    el.copy.textContent = "Copy it above";
    setTimeout(() => (el.copy.textContent = "Copy link"), 2600);
  }
});

document.addEventListener("keydown", (event) => {
  if (event.key === "Escape") drawer(false);
});

// A link pasted into the address bar of a page that is already open changes the fragment and
// nothing else: no load event, no script run. Without this, pasting a share link over this page
// would leave the old market on screen, which is the one way this page can lie.
window.addEventListener("hashchange", () => {
  const next = readLink();
  if (next.key === cfg.key && next.url === cfg.url && next.market === cfg.market) return;
  if (KEY_RE.test(next.key) && /^wss?:\/\/.+/.test(next.url)) {
    teardown();
    enter({ key: next.key, url: next.url, market: next.market });
  }
});

// ------------------------------------------------------------------ boot

document.body.dataset.clobberSkin = settings.skin;
paintDrawer();

if (/^(ck|sk)_/.test(cfg.key)) {
  cfg = { key: "", url: cfg.url, market: cfg.market };
  openGate("That link carries a secret API key, not a publishable one. Rotate it: anyone who has the link has it. Then open the market with the environment's pk_ key.");
} else if (KEY_RE.test(cfg.key) && /^wss?:\/\/.+/.test(cfg.url)) {
  enter(cfg);
} else if (link.bad) {
  openGate("That share id is not one this page can read. It may have been cut short on its way here: ask for the link again, or open the market with the key below.");
} else {
  openGate(cfg.key || cfg.url ? "That link is missing a publishable key or a feed endpoint." : "");
}
