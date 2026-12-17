// Run with: npm test (node --test, type stripping, no runner to install).
//
// npm test carries --conditions=react-server for this file: api.ts imports "server-only", whose
// default entry point throws on purpose, and that condition is how the package resolves to its
// empty module. It is what Next does when it builds a server component, so the module under test
// is the module that ships.
//
// What this file guards is the request envelope, not the endpoints: which headers leave this
// client on which call. It exists because the Resend button on the webhook panel answered
// invalid_request from the day it shipped and no test could see it: request() put an
// Idempotency-Key on every POST, and POST /v1/webhooks/{id}/deliveries/{event}/retry REFUSES
// that header by contract, because it journals no command. A header policy that lives in one
// if statement and is exercised only against a live cell is a header policy nobody checks.

import assert from "node:assert/strict";
import { afterEach, test } from "node:test";
import {
  createWebhook,
  getWebhookDelivery,
  listWebhookDeliveries,
  placeOrder,
  retryWebhookDelivery,
} from "./api.ts";

interface Seen {
  url: string;
  method: string;
  headers: Record<string, string>;
  body?: string;
}

const realFetch = globalThis.fetch;

// Records the one request the call under test makes and answers it with an empty JSON object.
// Nothing here asserts on the response: the shapes are the API's and are tested against it.
function capture(): { seen: Seen[] } {
  const seen: Seen[] = [];
  globalThis.fetch = (async (input: unknown, init: RequestInit = {}) => {
    const headers: Record<string, string> = {};
    for (const [k, v] of Object.entries(
      (init.headers ?? {}) as Record<string, string>,
    )) {
      headers[k] = v;
    }
    seen.push({
      url: String(input),
      method: init.method ?? "GET",
      headers,
      body: typeof init.body === "string" ? init.body : undefined,
    });
    return new Response("{}", {
      status: 200,
      headers: { "Content-Type": "application/json" },
    });
  }) as typeof globalThis.fetch;
  return { seen };
}

afterEach(() => {
  globalThis.fetch = realFetch;
});

test("the delivery retry sends no Idempotency-Key: the endpoint refuses one", async () => {
  const { seen } = capture();
  await retryWebhookDelivery("ck_test", "wh_1", "evt_mkt_abc_402346");

  assert.equal(seen.length, 1);
  assert.equal(seen[0].method, "POST");
  assert.match(seen[0].url, /\/webhooks\/wh_1\/deliveries\/evt_mkt_abc_402346\/retry$/);
  assert.equal(
    seen[0].headers["Idempotency-Key"],
    undefined,
    "the retry endpoint answers invalid_request when this header is present",
  );
  // The POST carries no body at all, which is what the contract documents for it.
  assert.equal(seen[0].body, undefined);
});

test("every other mutating POST still carries an Idempotency-Key", async () => {
  const { seen } = capture();
  await createWebhook("ck_test", {
    url: "https://example.test/hook",
    events: ["order.filled"],
  });

  assert.equal(seen.length, 1);
  assert.equal(seen[0].method, "POST");
  assert.match(
    seen[0].headers["Idempotency-Key"] ?? "",
    /^[0-9a-f-]{36}$/,
    "a journaled POST replays instead of duplicating, which is what the key is for",
  );
});

test("acting as an account names it in the header, and keeps the key", async () => {
  const { seen } = capture();
  await placeOrder("ck_test", "acc_1", {
    market: "BTC-USD",
    side: "buy",
    type: "limit",
    qty: "1",
    price: "0.61",
  });

  assert.equal(seen[0].headers["Clobber-Account"], "acc_1");
  assert.ok(seen[0].headers["Idempotency-Key"]);
});

test("one delivery reads by event id, on the retry path without the suffix", async () => {
  const { seen } = capture();
  await getWebhookDelivery("ck_test", "wh_1", "evt_env_29");

  assert.equal(seen[0].method, "GET");
  assert.match(seen[0].url, /\/webhooks\/wh_1\/deliveries\/evt_env_29$/);
  // The id is escaped, because an event id is ours but the path is a URL either way.
  assert.equal(seen[0].headers["Idempotency-Key"], undefined);
});

test("a read carries neither header", async () => {
  const { seen } = capture();
  await listWebhookDeliveries("ck_test", "wh_1", { limit: 10, status: "failed" });

  assert.equal(seen[0].method, "GET");
  assert.equal(seen[0].headers["Idempotency-Key"], undefined);
  assert.equal(seen[0].headers["Clobber-Account"], undefined);
  assert.match(seen[0].url, /\?limit=10&status=failed$/);
});
