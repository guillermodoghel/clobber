// The backend of a prediction market, in one file and with no dependencies.
//
// It is the part you would own in a real product: it holds the Clobber API key, decides who the
// user is, and is the only thing that can place an order or settle the market. The browser gets a
// read-only feed token for one market and nothing else.
import { randomUUID } from "node:crypto";
import { readFile } from "node:fs/promises";
import { createServer } from "node:http";

const API = process.env.CLOBBER_URL ?? "http://localhost:8080";
const FEED = process.env.CLOBBER_FEED_URL ?? "ws://localhost:8081";
const KEY = process.env.CLOBBER_KEY;
const SYMBOL = process.env.MARKET ?? "RAIN-TOMORROW";
const QUESTION = process.env.QUESTION ?? "Will it rain tomorrow?";
const PORT = Number(process.env.PORT ?? 3000);

if (!KEY) {
  console.error("Set CLOBBER_KEY first. The README shows how to get one.");
  process.exit(1);
}

class ApiError extends Error {
  constructor(status, error) {
    super(error?.message ?? `Clobber answered ${status}`);
    this.status = status;
    this.code = error?.code;
  }
}

async function clobber(path, { body, account } = {}) {
  const headers = { authorization: `Bearer ${KEY}` };
  if (account) headers["clobber-account"] = account;
  if (body) {
    headers["content-type"] = "application/json";
    headers["idempotency-key"] = randomUUID();
  }
  const res = await fetch(`${API}/v1${path}`, {
    method: body ? "POST" : "GET",
    headers,
    body: body && JSON.stringify(body),
  });
  const data = await res.json();
  if (!res.ok) throw new ApiError(res.status, data.error);
  return data;
}

// Create something, or carry on if an earlier run already did. Says which one happened.
async function ensure(path, body) {
  try {
    return await clobber(path, { body });
  } catch (err) {
    if (err.code === "already_exists") return null;
    throw err;
  }
}

// Step 1: a currency, a market, and one funded user.
async function setUp() {
  await ensure("/currencies", { code: "USDC", scale: 2 });
  await ensure("/markets", {
    symbol: SYMBOL,
    kind: "binary",
    tick_size: "0.01",
    settlement_currency: "USDC",
  });

  // A real app has one account per signed-in user. Here everybody is "demo-user".
  const created = await ensure("/accounts", { reference: "demo-user" });
  if (created) {
    await clobber(`/accounts/${created.id}/credits`, {
      body: { currency: "USDC", amount: "1000.00", reason: "play money" },
    });
    return created.id;
  }
  const { data } = await clobber("/accounts?reference=demo-user");
  return data[0].id;
}

const account = await setUp();

const routes = {
  "GET /api/config": async () => ({
    question: QUESTION,
    feed: FEED,
    market: await clobber(`/markets/${SYMBOL}`),
  }),

  // Step 2: the browser reads the live feed with a token that expires and cannot trade.
  "GET /api/feed-token": () => clobber("/feed_tokens", { body: { market: SYMBOL } }),

  "GET /api/candles": async (url) => {
    const interval = encodeURIComponent(url.searchParams.get("interval") ?? "1m");
    return clobber(`/markets/${SYMBOL}/candles?interval=${interval}`);
  },

  // Step 3: orders come through here, so the account is ours to choose and never the browser's.
  "POST /api/orders": (_url, order) =>
    clobber("/orders", {
      account,
      body: {
        market: SYMBOL,
        side: order.side,
        type: order.type,
        qty: order.qty,
        ...(order.type === "limit" && { price: order.price, post_only: order.postOnly }),
        time_in_force: order.timeInForce,
      },
    }),

  "GET /api/me": async () => {
    const [{ balances }, { positions }, market] = await Promise.all([
      clobber(`/accounts/${account}/balances`),
      clobber(`/accounts/${account}/positions`),
      clobber(`/markets/${SYMBOL}`),
    ]);
    return {
      balance: balances.find((b) => b.currency === "USDC"),
      position: positions.find((p) => p.market === SYMBOL) ?? null,
      status: market.status,
    };
  },

  // Step 4: the outcome. This pays everyone and cannot be undone, so a real product puts it behind
  // an operator login instead of a public button.
  "POST /api/resolve": (_url, { outcome }) =>
    clobber(`/markets/${SYMBOL}/resolve`, { body: { outcome } }),
};

async function readJson(req) {
  // Requiring JSON also keeps other sites from posting here with a plain HTML form.
  if (!req.headers["content-type"]?.startsWith("application/json")) {
    throw new ApiError(415, { message: "Send application/json." });
  }
  let text = "";
  for await (const chunk of req) {
    text += chunk;
    if (text.length > 10_000) throw new ApiError(413, { message: "Body too large." });
  }
  try {
    return JSON.parse(text);
  } catch {
    throw new ApiError(400, { message: "That is not valid JSON." });
  }
}

createServer(async (req, res) => {
  const send = (status, type, body) => res.writeHead(status, { "content-type": type }).end(body);
  const json = (status, value) => send(status, "application/json", JSON.stringify(value));
  try {
    const url = new URL(req.url, "http://localhost");
    if (req.method === "GET" && url.pathname === "/") {
      const page = await readFile(new URL("index.html", import.meta.url));
      return send(200, "text/html; charset=utf-8", page);
    }
    const route = routes[`${req.method} ${url.pathname}`];
    if (!route) return json(404, { error: "Not found." });
    const body = req.method === "POST" ? await readJson(req) : undefined;
    json(200, await route(url, body));
  } catch (err) {
    if (!(err instanceof ApiError)) console.error(err);
    json(err.status ?? 502, { error: err.status ? err.message : "Could not reach Clobber." });
  }
}).listen(PORT, "127.0.0.1", () => console.log(`${QUESTION} http://localhost:${PORT}`));
