// The M6 gate's engine half, executable: a real clobberd, the package's own core client, a
// forced disconnect (the process restarts underneath it), and a clean resync proven by
// comparing the client's book with the REST book byte for byte.
//
// Usage: CLOBBERD_BIN=/path/to/clobberd node scripts/live-check.mjs
import { spawn } from "node:child_process";
import { mkdtempSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { FeedClient } from "../dist/core/feed.js";

const BIN = process.env.CLOBBERD_BIN;
if (!BIN) throw new Error("set CLOBBERD_BIN");
const dir = mkdtempSync(join(process.env.TMPDIR ?? tmpdir(), "clobber-ui-"));
const API = "http://127.0.0.1:18080";
const ADMIN = "http://127.0.0.1:19090";
const FEED = "ws://127.0.0.1:18081";

let proc = null;
let ck = "";

function startCell(bootstrap) {
  const args = [
    "-journal", join(dir, "journal"),
    "-listen", "127.0.0.1:18080",
    "-admin-listen", "127.0.0.1:19090",
    "-feed-listen", "127.0.0.1:18081",
    "-admin-token", "test-op",
  ];
  if (bootstrap) args.push("-bootstrap", "t_ui");
  proc = spawn(BIN, args, { stdio: ["ignore", "pipe", "pipe"] });
  let out = "";
  proc.stdout.on("data", (d) => (out = out + d.toString()));
  proc.stderr.on("data", () => {});
  return new Promise((resolve, reject) => {
    const deadline = Date.now() + 10_000;
    const poll = async () => {
      try {
        const r = await fetch(API + "/healthz");
        if (r.ok) return resolve(out.trim());
      } catch {}
      if (Date.now() > deadline) return reject(new Error("cell did not come up"));
      setTimeout(poll, 100);
    };
    poll();
  });
}

async function stopCell() {
  const p = proc;
  proc = null;
  p.kill("SIGTERM");
  await new Promise((r) => p.once("exit", r));
}

async function api(method, path, body, account) {
  const headers = { authorization: `Bearer ${ck}` };
  if (body) headers["content-type"] = "application/json";
  if (account) headers["clobber-account"] = account;
  const r = await fetch(API + path, { method, headers, body: body ? JSON.stringify(body) : undefined });
  const text = await r.text();
  if (!r.ok) throw new Error(`${method} ${path}: ${r.status} ${text}`);
  return text ? JSON.parse(text) : {};
}

function until(desc, fn, ms = 8000) {
  return new Promise((resolve, reject) => {
    const deadline = Date.now() + ms;
    const poll = () => {
      const v = fn();
      if (v) return resolve(v);
      if (Date.now() > deadline) return reject(new Error("timed out waiting for " + desc));
      setTimeout(poll, 50);
    };
    poll();
  });
}

// 1. Boot, provision, trade.
ck = await startCell(true);
if (!ck.startsWith("ck_")) throw new Error("no bootstrap key: " + ck);
const pkResp = await fetch(ADMIN + "/admin/v1/tenants/t_ui/publishable_keys", {
  method: "POST",
  headers: { authorization: "Bearer test-op", "content-type": "application/json" },
  body: JSON.stringify({}),
});
const pkBody = await pkResp.json();
const pk = pkBody.key?.secret ?? pkBody.key;
if (!pk?.startsWith("pk_")) throw new Error("no publishable key: " + JSON.stringify(pkBody));

await api("POST", "/v1/currencies", { code: "USDC", scale: 2 });
await api("POST", "/v1/markets", { symbol: "UI-MKT", kind: "binary", tick_size: "0.01", settlement_currency: "USDC" });
const a = (await api("POST", "/v1/accounts", { reference: "a" })).id;
const b = (await api("POST", "/v1/accounts", { reference: "b" })).id;
await api("POST", `/v1/accounts/${a}/credits`, { currency: "USDC", amount: "1000.00" });
await api("POST", `/v1/accounts/${b}/credits`, { currency: "USDC", amount: "1000.00" });
await api("POST", "/v1/orders", { market: "UI-MKT", side: "buy", type: "limit", price: "0.40", qty: "10" }, a);
await api("POST", "/v1/orders", { market: "UI-MKT", side: "buy", type: "limit", price: "0.39", qty: "5" }, a);
await api("POST", "/v1/orders", { market: "UI-MKT", side: "sell", type: "limit", price: "0.45", qty: "7" }, b);

// 2. The package's own client, publishable key, live book.
let latestBook = null;
let statuses = [];
const client = new FeedClient({
  url: FEED,
  credential: { publishableKey: pk },
  channels: ["book", "trades"],
  markets: ["UI-MKT"],
  onBook: (_m, book) => (latestBook = book),
  onStatus: (s) => statuses.push(s),
  minBackoffMs: 100,
});
client.connect();

const restBook = async () => api("GET", "/v1/markets/UI-MKT/book");
const sameAsRest = async () => {
  const rest = await restBook();
  const got = JSON.stringify({ bids: latestBook?.bids, asks: latestBook?.asks });
  const want = JSON.stringify({
    bids: rest.bids.map(([price, size]) => ({ price, size })),
    asks: rest.asks.map(([price, size]) => ({ price, size })),
  });
  return got === want;
};

await until("first snapshot", () => latestBook !== null);
if (!(await sameAsRest())) throw new Error("client book != REST book before the disconnect");
console.log("converged:", JSON.stringify(latestBook));

// 3. The forced disconnect: the cell restarts underneath the client.
await stopCell();
await startCell(false);
// Trades while the client reconnects change the book it must re-anchor onto.
await api("POST", "/v1/orders", { market: "UI-MKT", side: "sell", type: "limit", price: "0.40", qty: "4" }, b);
await api("POST", "/v1/orders", { market: "UI-MKT", side: "buy", type: "limit", price: "0.41", qty: "3" }, a);

let ok = false;
for (let i = 0; i < 300; i++) {
  if (latestBook !== null && (await sameAsRest())) {
    ok = true;
    break;
  }
  await new Promise((r) => setTimeout(r, 50));
}
if (!ok) throw new Error("client book != REST book after the forced disconnect");
console.log("resynced:", JSON.stringify(latestBook));
console.log("statuses:", statuses.join(" -> "));

client.close();
await stopCell();
console.log("live check: OK");
