// Run with: npm test (node --test, type stripping, no runner to install).
//
// Exercises the control plane client against a small fixture server
// (node:http) rather than cp.ts directly: cp.ts carries the "server-only"
// import guard (throws outside a Server Component), so the client logic
// lives in cp-client.ts, which this file imports instead, same pattern as
// members.ts/members.test.ts.

import assert from "node:assert/strict";
import http from "node:http";
import { test } from "node:test";
import {
  CellError,
  createKey,
  createPublishableKey,
  createTenant,
  listRegions,
  revokeKey,
  setTenantLimits,
} from "./cp-client.ts";

type Handler = (
  req: http.IncomingMessage,
  body: string,
) => { status: number; body?: unknown };

// withFixture starts a plain HTTP server, points CP_URL / CP_TOKEN at it for
// the duration of fn, and tears both down afterwards even if fn throws.
async function withFixture(
  handler: Handler,
  fn: () => Promise<void>,
): Promise<void> {
  const server = http.createServer((req, res) => {
    const chunks: Buffer[] = [];
    req.on("data", (c) => chunks.push(c));
    req.on("end", () => {
      const body = Buffer.concat(chunks).toString("utf8");
      let result: { status: number; body?: unknown };
      try {
        result = handler(req, body);
      } catch (err) {
        result = { status: 500, body: { error: String(err) } };
      }
      res.writeHead(result.status, { "Content-Type": "application/json" });
      res.end(result.body === undefined ? "" : JSON.stringify(result.body));
    });
  });
  await new Promise<void>((resolve) => server.listen(0, "127.0.0.1", resolve));
  const address = server.address();
  if (!address || typeof address === "string") {
    throw new Error("fixture server did not bind a port");
  }

  const prevUrl = process.env.CP_URL;
  const prevToken = process.env.CP_TOKEN;
  process.env.CP_URL = `http://127.0.0.1:${address.port}`;
  process.env.CP_TOKEN = "cp_test_token";
  try {
    await fn();
  } finally {
    process.env.CP_URL = prevUrl;
    process.env.CP_TOKEN = prevToken;
    await new Promise<void>((resolve) => server.close(() => resolve()));
  }
}

test("createTenant posts kind, tier and region, returns the cell's key material", async () => {
  let seen: { method?: string; path?: string; body?: unknown; auth?: string } = {};
  await withFixture(
    (req, body) => {
      seen = {
        method: req.method,
        path: req.url,
        body: JSON.parse(body),
        auth: req.headers.authorization,
      };
      return {
        status: 201,
        body: {
          env_id: "env_abc123",
          cell_id: "cell-1",
          region: "us-east",
          key: { id: "key_1", secret: "ck_test_xyz", role: "admin", kind: "test" },
        },
      };
    },
    async () => {
      const key = await createTenant("env_abc123", {
        kind: "sandbox",
        tier: "shared",
        region: "us-east",
      });
      assert.equal(key.id, "key_1");
      assert.equal(key.secret, "ck_test_xyz");
      assert.equal(key.role, "admin");
    },
  );
  assert.equal(seen.method, "POST");
  assert.equal(seen.path, "/cp/v1/environments");
  assert.equal(seen.auth, "Bearer cp_test_token");
  assert.deepEqual(seen.body, {
    env_id: "env_abc123",
    kind: "sandbox",
    tier: "shared",
    region: "us-east",
  });
});

test("createTenant falls back to the fleet's first region when none is given", async () => {
  let posted: unknown;
  await withFixture((req, body) => {
    if (req.method === "GET" && req.url === "/cp/v1/fleet") {
      return {
        status: 200,
        body: {
          cells: [
            { id: "cell-2", region: "eu-west" },
            { id: "cell-1", region: "us-east" },
          ],
        },
      };
    }
    posted = JSON.parse(body);
    return {
      status: 201,
      body: {
        env_id: "env_x",
        cell_id: "cell-2",
        region: "eu-west",
        key: { id: "key_1", secret: "ck_test_xyz", role: "admin", kind: "test" },
      },
    };
  }, async () => {
    await createTenant("env_x");
  });
  assert.equal((posted as { region?: string })?.region, "eu-west");
});

test("listRegions returns the fleet's distinct regions, sorted", async () => {
  await withFixture(
    () => ({
      status: 200,
      body: {
        cells: [
          { id: "cell-1", region: "us-east" },
          { id: "cell-2", region: "eu-west" },
          { id: "cell-3", region: "us-east" },
        ],
      },
    }),
    async () => {
      const regions = await listRegions();
      assert.deepEqual(regions, ["eu-west", "us-east"]);
    },
  );
});

test("createKey posts role and kind under the environment, unwraps the key", async () => {
  let seen: { path?: string; body?: unknown } = {};
  await withFixture(
    (req, body) => {
      seen = { path: req.url, body: JSON.parse(body) };
      return {
        status: 201,
        body: {
          tenant: "env_abc123",
          key: { id: "key_2", secret: "ck_test_222", role: "trading", kind: "test" },
        },
      };
    },
    async () => {
      const key = await createKey("env_abc123", "trading", "test");
      assert.equal(key.id, "key_2");
      assert.equal(key.secret, "ck_test_222");
    },
  );
  assert.equal(seen.path, "/cp/v1/environments/env_abc123/keys");
  assert.deepEqual(seen.body, { role: "trading", kind: "test" });
});

test("createPublishableKey posts to the publishable_keys route", async () => {
  let seen: { path?: string; method?: string } = {};
  await withFixture(
    (req) => {
      seen = { path: req.url, method: req.method };
      return {
        status: 201,
        body: {
          tenant: "env_abc123",
          key: { id: "pk_1", secret: "pk_test_abc", role: "", kind: "test" },
        },
      };
    },
    async () => {
      const key = await createPublishableKey("env_abc123");
      assert.equal(key.secret, "pk_test_abc");
    },
  );
  assert.equal(seen.path, "/cp/v1/environments/env_abc123/publishable_keys");
  assert.equal(seen.method, "POST");
});

test("revokeKey DELETEs the key under the environment", async () => {
  let seen: { path?: string; method?: string } = {};
  await withFixture(
    (req) => {
      seen = { path: req.url, method: req.method };
      return { status: 200, body: { id: "key_2", revoked: true } };
    },
    async () => {
      await revokeKey("env_abc123", "key_2");
    },
  );
  assert.equal(seen.method, "DELETE");
  assert.equal(seen.path, "/cp/v1/environments/env_abc123/keys/key_2");
});

test("setTenantLimits PUTs the preset, returns the cell's limits", async () => {
  let seen: { path?: string; method?: string; body?: unknown } = {};
  await withFixture(
    (req, body) => {
      seen = { path: req.url, method: req.method, body: JSON.parse(body) };
      return {
        status: 200,
        body: {
          tenant: "env_abc123",
          limits: {
            max_markets: 20,
            max_accounts: 1000,
            max_open_orders: 5000,
            max_open_orders_per_market: 2000,
          },
        },
      };
    },
    async () => {
      const limits = await setTenantLimits("env_abc123", "sandbox");
      assert.equal(limits.max_markets, 20);
    },
  );
  assert.equal(seen.method, "PUT");
  assert.equal(seen.path, "/cp/v1/environments/env_abc123/limits");
  assert.deepEqual(seen.body, { preset: "sandbox" });
});

test("a 409 error body from the control plane surfaces with its code", async () => {
  await withFixture(
    () => ({
      status: 409,
      body: {
        error: {
          code: "already_exists",
          message: "an environment with this id already exists",
          request_id: "req_abc",
        },
      },
    }),
    async () => {
      await assert.rejects(
        createTenant("env_dupe", { region: "us-east" }),
        (err: unknown) => {
          assert.ok(err instanceof CellError);
          assert.equal(err.status, 409);
          assert.equal(err.code, "already_exists");
          assert.match(err.message, /already exists/);
          return true;
        },
      );
    },
  );
});

test("createKey without CP_URL/CP_TOKEN refuses before making a request", async () => {
  const prevUrl = process.env.CP_URL;
  const prevToken = process.env.CP_TOKEN;
  delete process.env.CP_URL;
  delete process.env.CP_TOKEN;
  try {
    await assert.rejects(createKey("env_abc123", "admin", "test"), CellError);
  } finally {
    process.env.CP_URL = prevUrl;
    process.env.CP_TOKEN = prevToken;
  }
});
